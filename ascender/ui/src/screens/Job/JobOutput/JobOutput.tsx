import type { AnyJob, DetailedError, Job, Paginated } from 'types/api';
import type { ApiResponse } from 'api/Base';
import type { SearchableKey } from 'components/PaginatedTable';
import React, {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { useLocation, useNavigate } from 'react-router';
import { useLingui } from '@lingui/react/macro';
import { useVirtualizer, defaultRangeExtractor } from '@tanstack/react-virtual';
import { Button, Alert } from '@patternfly/react-core';

import AlertModal from 'components/AlertModal';
import { CardBody } from 'components/Card';
import ContentError from 'components/ContentError';
import ContentLoading from 'components/ContentLoading';
import ErrorDetail from 'components/ErrorDetail';
import StatusLabel from 'components/StatusLabel';
import { JobsAPI } from 'api';
import { UNATTENDED_REQUEST } from 'api/Base';
import { useConfig } from 'contexts/Config';

import { getJobModel, isJobRunning } from 'util/jobs';
import useRequest, { useDismissableError } from 'hooks/useRequest';
import useInterval from 'hooks/useInterval';
import { parseQueryString, getQSConfig } from 'util/qs';
import type { QSParams } from 'util/qs';
import useIsMounted from 'hooks/useIsMounted';
import JobEvent from './JobEvent';
import JobEventSkeleton from './JobEventSkeleton';
import PageControls from './PageControls';
import HostEventModal from './HostEventModal';
import JobOutputSearch from './JobOutputSearch';
import EmptyOutput from './EmptyOutput';
import { HostStatusBar, OutputToolbar } from './shared';
import getLineTextHtml from './getLineTextHtml';
import connectJobSocket from './connectJobSocket';
import type { JobSocketMessage } from './connectJobSocket';
import getEventRequestParams from './getEventRequestParams';
import isHostEvent from './isHostEvent';
import { prependTraceback } from './loadJobEvents';
import useJobEvents from './useJobEvents';
import type { JobEvent as OutputEvent, JobEventNode } from './useJobEvents';
import type { LineTextHtml } from './getLineTextHtml';
import './JobOutput.css';

const QS_CONFIG = getQSConfig('job_output', {
  order_by: 'counter',
});

// One source of truth for the gutter width: the scroll container paints it as a
// background so it reaches the bottom of a short output, and the virtualized
// content draws its own strip over the rows. The two have to agree.
const GUTTER_WIDTH = 85;

/** The per job ANSI classes, as one stylesheet scoped to the output wrapper. */
const ansiRules = (cssMap: Record<string, string>) =>
  Object.keys(cssMap)
    .map((name) => `.ascender-job-output__wrapper .${name}{${cssMap[name]}}`)
    .join('\n');

export const MAX_SELECTION_OVERSCAN = 500;

// How the events saved while the socket was away are read back: a page at a
// time, and no more than this many pages (10,000 events) in all.
const SAVED_PAGE_SIZE = 200;
const MAX_SAVED_PAGES = 50;

/** The window of rows the virtualizer asks about, before any overscan. */
export interface OverscanRange {
  cellCount: number;
  overscanCellsCount: number;
  startIndex: number;
  stopIndex: number;
}

/** The rows a text selection spans, which have to stay mounted to hold it. */
export interface SelectedRowRange {
  start: number;
  end: number;
}

export function computeOverscanIndices(
  { cellCount, overscanCellsCount, startIndex, stopIndex }: OverscanRange,
  selectedRowRange: SelectedRowRange | null
) {
  const defaultStart = Math.max(0, startIndex - overscanCellsCount);
  const defaultStop = Math.min(cellCount - 1, stopIndex + overscanCellsCount);
  if (!selectedRowRange) {
    return {
      overscanStartIndex: defaultStart,
      overscanStopIndex: defaultStop,
    };
  }
  const selectionSpan = selectedRowRange.end - selectedRowRange.start;
  if (selectionSpan <= MAX_SELECTION_OVERSCAN) {
    const candidateStart = Math.min(
      defaultStart,
      Math.max(0, selectedRowRange.start)
    );
    const candidateStop = Math.max(
      defaultStop,
      Math.min(cellCount - 1, selectedRowRange.end)
    );
    if (candidateStop - candidateStart <= MAX_SELECTION_OVERSCAN) {
      return {
        overscanStartIndex: candidateStart,
        overscanStopIndex: candidateStop,
      };
    }
  }
  const viewMid = Math.floor((startIndex + stopIndex) / 2);
  const halfBudget = Math.floor(MAX_SELECTION_OVERSCAN / 2);
  const clampedStart = Math.max(selectedRowRange.start, viewMid - halfBudget);
  const clampedEnd = Math.min(selectedRowRange.end, viewMid + halfBudget);
  return {
    overscanStartIndex: Math.min(defaultStart, Math.max(0, clampedStart)),
    overscanStopIndex: Math.max(
      defaultStop,
      Math.min(cellCount - 1, clampedEnd)
    ),
  };
}

export interface JobOutputProps {
  job: AnyJob;
  eventRelatedSearchableKeys?: string[];
  eventSearchableKeys?: SearchableKey[];
  onJobRefresh?: () => void;
  [key: string]: unknown;
}

function JobOutput({
  job,
  eventRelatedSearchableKeys,
  eventSearchableKeys,
  onJobRefresh,
}: JobOutputProps) {
  const { t } = useLingui();
  const location = useLocation();
  const parentRef = useRef<HTMLDivElement>(null);
  const jobSocketCounter = useRef(0);
  const isMounted = useIsMounted();
  const scrollTop = useRef(0);
  // True while a pointer/touch gesture that can drag the scrollbar or pan the
  // output is in progress — see the user-intent comment above handleScroll.
  const isPointerDown = useRef(false);
  const isTouchActive = useRef(false);
  const navigate = useNavigate();
  const eventByUuidRequests = useRef<
    Record<string, Promise<ApiResponse<Paginated<OutputEvent>>> | null>
  >({});
  const eventsProcessedDelay = useRef(250);
  // Set when the socket had to be replaced: what the job sent in between never
  // arrived, and only the API has it.
  const missedSocketEvents = useRef(false);
  // With live updates turned off the server sends a running job's output to
  // nobody, to spare a large cluster the load: recovering it from the API
  // after a reconnect would undo that. Older servers leave it out: on.
  const { ui_live_updates_enabled: liveUpdatesSetting } = useConfig();
  const liveUpdates = liveUpdatesSetting !== false;
  const outputRef = useRef<HTMLDivElement>(null);
  const totalRowsRef = useRef(0);
  const scrollToEndTimeout = useRef<ReturnType<typeof setTimeout> | null>(null);

  const fetchEventByUuid = async (uuid: string) => {
    let promise = eventByUuidRequests.current[uuid];
    if (!promise) {
      promise = getJobModel(job.type).readEvents(job.id, { uuid });
      eventByUuidRequests.current[uuid] = promise;
    }
    const { data } = await promise;
    eventByUuidRequests.current[uuid] = null;
    return data.results[0] || null;
  };

  const fetchChildrenSummary = () => JobsAPI.readChildrenSummary(job.id);

  const [jobStatus, setJobStatus] = useState(job.status ?? 'waiting');
  // The screen above learns of the end of the job from its own socket, which
  // also misses it while a relay is away. Until it refetches the job after
  // the output reload, everything shown here goes by the end this screen's
  // own status check found.
  // When the check found the end, it also brought when the job finished and
  // how long it ran, which the toolbar's clock stops on.
  const [recoveredEnd, setRecoveredEnd] = useState<Pick<
    AnyJob,
    'finished' | 'elapsed'
  > | null>(null);
  const shownJob = useMemo(
    () =>
      isJobRunning(job.status) && !isJobRunning(jobStatus)
        ? { ...job, ...recoveredEnd, status: jobStatus }
        : job,
    [job, jobStatus, recoveredEnd]
  );
  const [forceFlatMode, setForceFlatMode] = useState(false);
  const isFlatMode =
    isJobRunning(jobStatus) || location.search.length > 1 || job.type !== 'job';
  const [isTreeReady, setIsTreeReady] = useState(false);
  const [onReadyEvents, setOnReadyEvents] = useState<OutputEvent[]>([]);

  const {
    addEvents,
    toggleNodeIsCollapsed,
    toggleCollapseAll,
    getEventForRow,
    getNumCollapsedEvents,
    getCounterForRow,
    getEvent,
    clearLoadedEvents,
    rebuildEventsTree,
    isAllCollapsed,
  } = useJobEvents(
    {
      fetchEventByUuid,
      fetchChildrenSummary,
      setForceFlatMode,
      setJobTreeReady: () => setIsTreeReady(true),
    },
    job.id,
    isFlatMode || forceFlatMode
  );
  const [wsEvents, setWsEvents] = useState<OutputEvent[]>([]);
  const [cssMap, setCssMap] = useState<Record<string, string>>({});
  const [remoteRowCount, setRemoteRowCount] = useState(0);
  const [contentError, setContentError] = useState<unknown>(null);
  const [currentlyLoading, setCurrentlyLoading] = useState<number[]>([]);
  const [hasContentLoading, setHasContentLoading] = useState(true);
  const [hostEvent, setHostEvent] = useState<OutputEvent | null>(null);
  const [isHostModalOpen, setIsHostModalOpen] = useState(false);
  const [showCancelModal, setShowCancelModal] = useState(false);
  const [highestLoadedCounter, setHighestLoadedCounter] = useState(0);
  const [isFollowModeEnabled, setIsFollowModeEnabled] = useState(
    isJobRunning(job.status)
  );
  const [isMonitoringWebsocket, setIsMonitoringWebsocket] = useState(false);
  const [showEventsRefresh, setShowEventsRefresh] = useState(false);
  const [selectedRowRange, setSelectedRowRange] =
    useState<SelectedRowRange | null>(null);

  const totalNonCollapsedRows = Math.max(
    remoteRowCount - getNumCollapsedEvents(),
    0
  );
  totalRowsRef.current = totalNonCollapsedRows + wsEvents.length;
  const rowCount = totalNonCollapsedRows + wsEvents.length;

  // Selection-aware range extractor: always render the default visible range
  // plus, when there is an active text selection, the rows that span it (so the
  // browser selection is not collapsed by unmounting). Wired through the
  // preserved computeOverscanIndices pure function.
  const rangeExtractor = useCallback(
    (range: {
      count: number;
      overscan: number;
      startIndex: number;
      endIndex: number;
    }) => {
      const { overscanStartIndex, overscanStopIndex } = computeOverscanIndices(
        {
          cellCount: range.count,
          overscanCellsCount: range.overscan,
          startIndex: range.startIndex,
          stopIndex: range.endIndex,
        },
        selectedRowRange
      );
      const set = new Set(defaultRangeExtractor(range));
      for (let i = overscanStartIndex; i <= overscanStopIndex; i++) {
        set.add(i);
      }
      return Array.from(set).sort((a, b) => a - b);
    },
    [selectedRowRange]
  );

  // useVirtualizer() returns functions the React Compiler can't memoize; this
  // component predates React Compiler, matching the rules already off in
  // eslint.config.mjs (set-state-in-effect, immutability, refs, purity).
  // eslint-disable-next-line react-hooks/incompatible-library
  const rowVirtualizer = useVirtualizer({
    count: rowCount,
    getScrollElement: () => parentRef.current,
    estimateSize: () => 25,
    overscan: 20,
    rangeExtractor,
    // A stable starting viewport so the virtualizer doesn't thrash when no live
    // ResizeObserver updates the rect (jsdom/tests). The real browser's
    // ResizeObserver updates this to the true size on mount.
    initialRect: { width: 1000, height: 600 },
  });

  // Passed to JobEvent / JobEventSkeleton as `measure` so they can request a
  // remeasure on content/image load — replacing react-virtualized's CellMeasurer
  // measure callback. This is intentionally a no-op: react-virtual's
  // measureElement attaches a ResizeObserver to every rendered row, so a row that
  // changes height (image load, expand/collapse) is re-measured automatically.
  //
  // It must NOT call rowVirtualizer.measure(): that resets the ENTIRE size cache
  // back to the 25px estimate, and a ResizeObserver only re-fires for rows whose
  // box actually changes — so already-settled rows stay stuck at the estimate.
  // On a live job, streaming JobEvents fire this constantly, which collapsed
  // every measured height and left the absolutely-positioned rows overlapping
  // (garbled / overlapping / missing rows).
  const remeasure = useCallback(() => {}, []);

  const scrollToRow = (rowIndex: number) => {
    // Read the row count from the ref so this works correctly even when invoked
    // from a memoized callback (scrollToEnd) that captured an earlier render.
    const currentRowCount = totalRowsRef.current;
    if (currentRowCount === 0) {
      return;
    }
    if (rowIndex < 0) {
      rowVirtualizer.scrollToIndex(currentRowCount - 1, { align: 'end' });
    } else {
      rowVirtualizer.scrollToIndex(Math.min(rowIndex, currentRowCount - 1), {
        align: 'auto',
      });
    }
  };

  const scrollToEnd = useCallback(() => {
    // Cancel any pending follow-up scroll before scheduling a new one, so rapid
    // scrollToEnd calls (live output) don't pile up timers. The handle is kept
    // in a ref because the previous `let timeout` was never assigned, making the
    // clearTimeout a no-op.
    if (scrollToEndTimeout.current) {
      clearTimeout(scrollToEndTimeout.current);
      scrollToEndTimeout.current = null;
    }
    scrollToRow(-1);
    if (isFollowModeEnabled) {
      // A second scroll after layout settles, so late dynamic-height row
      // measurements don't leave the view a little short of the end.
      scrollToEndTimeout.current = setTimeout(() => scrollToRow(-1), 100);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isFollowModeEnabled]);

  useEffect(
    () => () => {
      if (scrollToEndTimeout.current) {
        clearTimeout(scrollToEndTimeout.current);
      }
    },
    []
  );

  useEffect(() => {
    if (!isTreeReady || !onReadyEvents.length) {
      return;
    }
    addEvents(onReadyEvents);
    setOnReadyEvents([]);
    if (isFollowModeEnabled) {
      setTimeout(() => {
        scrollToEnd();
      }, 0);
    }
  }, [isTreeReady, onReadyEvents]); // eslint-disable-line react-hooks/exhaustive-deps

  useInterval(
    () => {
      monitorJobSocketCounter();
    },
    isMonitoringWebsocket ? 5000 : null
  );

  useEffect(() => {
    const pendingRequests = Object.values(eventByUuidRequests.current || {});
    setHasContentLoading(true); // prevents "no content found" screen from flashing
    if (location.search) {
      setIsFollowModeEnabled(false);
    }
    Promise.allSettled(pendingRequests).then(() => {
      setRemoteRowCount(0);
      clearLoadedEvents();
      loadJobEvents();
    });
  }, [location.search]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    rebuildEventsTree();
  }, [isFlatMode]); // eslint-disable-line react-hooks/exhaustive-deps

  const pollForEventsProcessed = useCallback(async () => {
    const {
      data: { event_processing_finished },
    } = await getJobModel(job.type).readDetail(job.id);
    if (event_processing_finished) {
      setWsEvents([]);
      setRemoteRowCount(0);
      clearLoadedEvents();
      loadJobEvents();
      if (onJobRefresh) {
        onJobRefresh();
      }
      return;
    }
    const fiveMinutes = 1000 * 60 * 5;
    if (eventsProcessedDelay.current >= fiveMinutes) {
      return;
    }
    setTimeout(pollForEventsProcessed, eventsProcessedDelay.current);
    eventsProcessedDelay.current *= 2;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [job.id, job.type]);

  useEffect(() => {
    if (!isJobRunning(jobStatus)) {
      if (wsEvents.length || missedSocketEvents.current) {
        missedSocketEvents.current = false;
        pollForEventsProcessed();
      }
      return;
    }
    let isActive = true;
    let batchTimeout: ReturnType<typeof setTimeout>;
    let statusTimeout: ReturnType<typeof setTimeout> | undefined;
    let batchedEvents: OutputEvent[] = [];
    // False from a reconnect until a message shows the job's messages reach
    // the new socket. They can take a while: the other nodes relay a group
    // only once they have heard that this one wants it.
    let isStreamLive = true;
    // Where the socket's rows began at the last recovery: events below it are
    // the API's, which read them when it rebuilt its rows (the reload at the
    // end of the job has any it read too early).
    let recoveryCutoff = 0;
    // The highest counter among the socket's rows, and a count of recoveries
    // so that a read begun before the latest one leaves its rows alone.
    let highestShown = 0;
    let recoveryGeneration = 0;
    // Where the socket's rows stood when the outage began. A read during the
    // outage moves highestShown past any event a slower worker has yet to
    // save, so each notice that a socket or relay is back reads again from
    // here; rows already shown are merged by id.
    let outageFrom = 0;
    let rescanFromOutage = false;
    // Reads every event saved from a counter up to the newest one saved when
    // recovery began, a page at a time in counter order, and merges each page
    // into the socket's rows by id. A fast job saves far more than a page in
    // the second or so this covers. Each page starts after the last counter
    // read, so an event a slower worker saves late cannot shift a page
    // boundary and be skipped: it is published on the socket once saved. The
    // upper bound keeps a busy job's new events, which the socket brings
    // anyway, from keeping every page full.
    const mergeSavedEvents = (
      params: QSParams,
      upTo: number,
      pagesLeft: number,
      generation: number
    ) => {
      getJobModel(job.type)
        .readEvents(
          job.id,
          {
            ...params,
            counter__lte: upTo,
            order_by: 'counter',
            // A plain slice: no count of the rest, and no cap from the
            // server's largest page size to end the read early.
            limit: SAVED_PAGE_SIZE,
          },
          // Like the status check, these run with nobody at the page.
          UNATTENDED_REQUEST
        )
        .then(({ data }) => {
          if (!isActive || generation !== recoveryGeneration) {
            return;
          }
          const saved = (data.results ?? []) as OutputEvent[];
          let savedCssMap: Record<string, string> = {};
          saved.forEach((event) => {
            savedCssMap = {
              ...savedCssMap,
              ...getLineTextHtml(event).lineCssMap,
            };
          });
          setCssMap((prevCssMap) => ({ ...prevCssMap, ...savedCssMap }));
          setWsEvents((oldWsEvents) => {
            const seen = new Set(oldWsEvents.map((event) => event.id));
            return oldWsEvents
              .concat(saved.filter((event) => !seen.has(event.id)))
              .sort((x, y) => x.counter - y.counter);
          });
          const last = saved[saved.length - 1];
          if (last && last.counter > highestShown) {
            highestShown = last.counter;
          }
          if (
            last &&
            last.counter < upTo &&
            saved.length === SAVED_PAGE_SIZE &&
            pagesLeft > 1
          ) {
            mergeSavedEvents(
              { counter__gt: last.counter },
              upTo,
              pagesLeft - 1,
              generation
            );
          }
        })
        .catch(() => {
          // The socket's rows stay as they are; the reload at the end of the
          // job puts in anything still missing.
        });
    };
    const readNewestCounter = async () => {
      const { data } = await getJobModel(job.type).readEvents(
        job.id,
        { order_by: '-counter', limit: 1 },
        UNATTENDED_REQUEST
      );
      return (data.results?.[0] as OutputEvent | undefined)?.counter;
    };
    // A job that wrote output while the socket was away and has gone quiet
    // since sends nothing to start the recovery below. Until something does,
    // read what has been saved past the socket's rows. The recovery still
    // runs on the first event, for any the workers sent out of order.
    const backfillWhileQuiet = () => {
      const from = rescanFromOutage ? outageFrom : highestShown;
      rescanFromOutage = false;
      const generation = recoveryGeneration;
      if (!from) {
        return;
      }
      readNewestCounter()
        .then((newest) => {
          if (
            isActive &&
            generation === recoveryGeneration &&
            missedSocketEvents.current &&
            newest !== undefined &&
            newest > from
          ) {
            mergeSavedEvents(
              { counter__gt: from },
              newest,
              MAX_SAVED_PAGES,
              generation
            );
          }
        })
        .catch(() => {
          // The status check runs again, and the recovery after it.
        });
    };
    const addBatchedEvents = () => {
      // The callback workers publish up to a second out of order, so one
      // from below the cutoff can still turn up after a recovery: added
      // here, it would repeat an API row or sit after later ones.
      batchedEvents = batchedEvents.filter(
        (event) => event.counter >= recoveryCutoff
      );
      if (!batchedEvents.length) {
        return;
      }
      let min = 0;
      let max = 0;
      let newCssMap: Record<string, string> = {};
      batchedEvents.forEach((event) => {
        if (!min || event.counter < min) {
          min = event.counter;
        }
        if (!max || event.counter > max) {
          max = event.counter;
        }
        const { lineCssMap } = getLineTextHtml(event);
        newCssMap = {
          ...newCssMap,
          ...lineCssMap,
        };
      });
      if (missedSocketEvents.current && liveUpdates) {
        // The first events since the socket came back. Everything before them
        // is read again from the API, which has the ones the socket missed,
        // and they start the socket's share of the rows afresh.
        missedSocketEvents.current = false;
        const batch = [...batchedEvents].sort((a, b) => a.counter - b.counter);
        setWsEvents(batch);
        recoveryCutoff = min;
        highestShown = max;
        recoveryGeneration += 1;
        const generation = recoveryGeneration;
        jobSocketCounter.current = max;
        loadJobEvents(min);
        setCssMap((prevCssMap) => ({
          ...prevCssMap,
          ...newCssMap,
        }));
        batchedEvents = [];
        // Each callback worker publishes what it has saved on its own flush,
        // so events numbered after these can have gone out while the socket
        // was away. Whatever is saved after the newest event read here is
        // published to the socket, which is back.
        readNewestCounter()
          .then((newest) => {
            if (
              isActive &&
              generation === recoveryGeneration &&
              newest !== undefined &&
              newest >= min
            ) {
              mergeSavedEvents(
                { counter__gte: min },
                newest,
                MAX_SAVED_PAGES,
                generation
              );
            }
          })
          .catch(() => {
            // As above: the reload at the end of the job fills any gap.
          });
        return;
      }
      setWsEvents((oldWsEvents) => {
        const newEvents: OutputEvent[] = [];
        batchedEvents.forEach((event) => {
          if (!oldWsEvents.find((e) => e.id === event.id)) {
            newEvents.push(event);
          }
        });
        const updated = oldWsEvents.concat(newEvents);
        jobSocketCounter.current = updated.length;
        if (!oldWsEvents.length && min > remoteRowCount + 1) {
          loadJobEvents(min);
        }
        return updated.sort((a, b) => a.counter - b.counter);
      });
      setCssMap((prevCssMap) => ({
        ...prevCssMap,
        ...newCssMap,
      }));
      if (max > jobSocketCounter.current) {
        jobSocketCounter.current = max;
      }
      if (max > highestShown) {
        highestShown = max;
      }
      batchedEvents = [];
    };

    // While the socket is being replaced the job may finish, and the status
    // message saying so is lost with the rest: ask the API until the socket
    // is seen to be getting messages again.
    // One check at a time: several nodes' relays come back within moments
    // of each other, and each notice used to start a polling loop of its own.
    let isCheckingStatus = false;
    const checkStatus = async () => {
      isCheckingStatus = true;
      let detail: AnyJob | undefined;
      try {
        ({ data: detail } = await getJobModel(job.type).readDetail(
          job.id,
          // This can go on for as long as the socket stays quiet, so it must
          // not keep an abandoned tab signed in.
          UNATTENDED_REQUEST
        ));
      } catch {
        // The API can still be on its way back up; try again below.
      } finally {
        isCheckingStatus = false;
      }
      if (!isActive) {
        return;
      }
      if (detail?.status && !isJobRunning(detail.status)) {
        setRecoveredEnd({ finished: detail.finished, elapsed: detail.elapsed });
        setJobStatus(detail.status as typeof jobStatus);
        return;
      }
      if (missedSocketEvents.current && liveUpdates) {
        backfillWhileQuiet();
      }
      if (!isStreamLive) {
        statusTimeout = setTimeout(checkStatus, 5000);
      }
    };
    const handleReconnect = () => {
      if (!missedSocketEvents.current) {
        outageFrom = highestShown;
      }
      rescanFromOutage = true;
      missedSocketEvents.current = true;
      isStreamLive = false;
      if (isCheckingStatus) {
        // The check under way carries on polling once it has its answer.
        return;
      }
      clearTimeout(statusTimeout);
      checkStatus();
    };

    // The rows the API gave as the page opened end at the newest event saved
    // then. Until the socket brings one, that is where a backfill after an
    // outage starts: without it, a job quiet since the page opened would
    // show nothing it wrote during the outage.
    if (liveUpdates) {
      readNewestCounter()
        .then((newest) => {
          if (
            isActive &&
            !highestShown &&
            !missedSocketEvents.current &&
            newest !== undefined
          ) {
            highestShown = newest;
          }
        })
        .catch(() => {
          // Then only a socket event sets the starting point, as before.
        });
    }

    // The socket has to be held on to, so that the cleanup below can close
    // it: left open, the connection outlived the screen.
    const jobSocket = connectJobSocket(
      job,
      (data: JobSocketMessage) => {
        if (data.group_name) {
          isStreamLive = true;
        }
        if (data.group_name === `${job.type}_events`) {
          batchedEvents.push(data);
          clearTimeout(batchTimeout as ReturnType<typeof setTimeout>);
          if (batchedEvents.length >= 10) {
            addBatchedEvents();
          } else {
            batchTimeout = setTimeout(addBatchedEvents, 500);
          }
        }
        if (data.group_name === 'jobs' && data.unified_job_id === job.id) {
          if (data.final_counter) {
            jobSocketCounter.current = data.final_counter;
          }
          if (data.status) {
            setJobStatus(data.status as typeof jobStatus);
          }
        }
      },
      handleReconnect
    );
    setIsMonitoringWebsocket(true);

    // eslint-disable-next-line consistent-return
    return function cleanup() {
      isActive = false;
      clearTimeout(batchTimeout as ReturnType<typeof setTimeout>);
      clearTimeout(statusTimeout);
      jobSocket.close();
      setIsMonitoringWebsocket(false);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isJobRunning(jobStatus), pollForEventsProcessed, liveUpdates]);

  useEffect(() => {
    if (isFollowModeEnabled) {
      scrollToEnd();
    }
  }, [wsEvents.length, isFollowModeEnabled]); // eslint-disable-line react-hooks/exhaustive-deps

  // NOTE: do NOT add an effect here that calls rowVirtualizer.measure() on
  // content changes (currentlyLoading/cssMap/remoteRowCount/wsEvents). measure()
  // clears the ENTIRE itemSizeCache back to the 25px estimateSize, and the
  // per-row ResizeObserver installed by measureElement only re-fires for rows
  // whose box actually changes — so already-settled rows stay stuck at the
  // estimate and the absolutely-positioned multi-line rows overlap. New/changed
  // rows are measured automatically when they mount or reflow.

  useEffect(() => {
    if (!jobStatus || isJobRunning(jobStatus)) {
      return;
    }

    if (isMonitoringWebsocket) {
      setIsMonitoringWebsocket(false);
    }

    if (isFollowModeEnabled) {
      setTimeout(() => setIsFollowModeEnabled(false), 1000);
    }
  }, [jobStatus]); // eslint-disable-line react-hooks/exhaustive-deps

  const {
    error: cancelError,
    isLoading: isCancelling,
    request: cancelJob,
  } = useRequest(
    useCallback(async () => {
      await getJobModel(job.type).cancel(job.id);
    }, [job.id, job.type]),
    undefined
  );

  const { error: dismissableCancelError, dismissError: dismissCancelError } =
    useDismissableError(cancelError);

  const {
    request: deleteJob,
    isLoading: isDeleting,
    error: deleteError,
  } = useRequest(
    useCallback(async () => {
      await getJobModel(job.type).destroy(job.id);

      navigate('/jobs');
    }, [job.type, job.id, navigate])
  );

  const { error: dismissableDeleteError, dismissError: dismissDeleteError } =
    useDismissableError(deleteError);

  // When the user has text selected inside the output area, expand the
  // virtualized render range to cover those rows so they are not
  // unmounted (which would collapse the browser selection).
  useEffect(() => {
    let rafId: number | null = null;
    const handleSelectionChange = () => {
      if (rafId) return;
      rafId = requestAnimationFrame(() => {
        rafId = null;
        handleSelectionChangeWork();
      });
    };
    const handleSelectionChangeWork = () => {
      const selection = window.getSelection();
      if (
        !outputRef.current ||
        !selection ||
        selection.isCollapsed ||
        selection.rangeCount === 0
      ) {
        setSelectedRowRange(null);
        return;
      }
      try {
        const range = selection.getRangeAt(0);
        if (!outputRef.current.contains(range.commonAncestorContainer)) {
          setSelectedRowRange(null);
          return;
        }
        const gridEl = parentRef.current;
        if (!gridEl) {
          setSelectedRowRange(null);
          return;
        }
        const containerRect = gridEl.getBoundingClientRect();
        const selRect = range.getBoundingClientRect();
        const currentScrollTop = scrollTop.current;
        const topAbs = selRect.top - containerRect.top + currentScrollTop;
        const bottomAbs = selRect.bottom - containerRect.top + currentScrollTop;

        // Map the selection's top/bottom pixel offsets to row indices using the
        // virtualizer's measurements (replaces the manual cumulative walk of
        // CellMeasurerCache.rowHeight). Pad by 1 like the original.
        const count = totalRowsRef.current;
        const topItem = rowVirtualizer.getVirtualItemForOffset(topAbs);
        const bottomItem = rowVirtualizer.getVirtualItemForOffset(bottomAbs);
        const startIdx = Math.max(0, (topItem ? topItem.index : 0) - 1);
        const endIdx = Math.min(
          count - 1,
          (bottomItem ? bottomItem.index : count - 1) + 1
        );
        setSelectedRowRange((prev) => {
          if (prev && prev.start === startIdx && prev.end === endIdx) {
            return prev;
          }
          return { start: startIdx, end: endIdx };
        });
      } catch (_) {
        setSelectedRowRange(null);
      }
    };
    document.addEventListener('selectionchange', handleSelectionChange);
    return () => {
      document.removeEventListener('selectionchange', handleSelectionChange);
      if (rafId) cancelAnimationFrame(rafId);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const monitorJobSocketCounter = () => {
    if (
      jobSocketCounter.current === remoteRowCount &&
      !isJobRunning(job.status)
    ) {
      setIsMonitoringWebsocket(false);
    }
  };

  const loadJobEvents = async (firstWsCounter: number | null = null) => {
    const [params, loadRange] = getEventRequestParams(job, 50, [1, 50]);

    if (isMounted.current) {
      setHasContentLoading(true);
      setCurrentlyLoading((prevCurrentlyLoading) =>
        prevCurrentlyLoading.concat(loadRange)
      );
    }

    if (isFlatMode) {
      params.not__stdout = '';
    }
    if (firstWsCounter) {
      params.counter__lt = firstWsCounter;
    }
    const qsParams = parseQueryString(QS_CONFIG, location.search);
    const eventPromise = getJobModel(job.type).readEvents(job.id, {
      ...params,
      ...qsParams,
    });

    try {
      const {
        data: { count, results: fetchedEvents = [] },
      } = await eventPromise;

      if (!isMounted.current) {
        return;
      }
      let newCssMap: Record<string, string> = {};
      let rowNumber = 0;
      const { events, countOffset } = prependTraceback(
        job as Job,
        fetchedEvents
      );
      events.forEach((event) => {
        event.rowNumber = rowNumber;
        rowNumber++;
        const { lineCssMap } = getLineTextHtml(event);
        newCssMap = {
          ...newCssMap,
          ...lineCssMap,
        };
      });
      setCssMap((prevCssMap) => ({
        ...prevCssMap,
        ...newCssMap,
      }));
      const lastCounter = events[events.length - 1]?.counter || 50;
      if (isTreeReady) {
        addEvents(events);
      } else {
        setOnReadyEvents((prev) => prev.concat(events));
      }
      setHighestLoadedCounter(lastCounter);
      setRemoteRowCount(count + countOffset);
    } catch (err) {
      setContentError(err);
    } finally {
      if (isMounted.current) {
        setHasContentLoading(false);
        setCurrentlyLoading((prevCurrentlyLoading) =>
          prevCurrentlyLoading.filter((n) => !loadRange?.includes(n))
        );
      }
    }
  };

  const isRowLoaded = ({ index }: { index: number }) => {
    let counter;
    try {
      counter = getCounterForRow(index);
    } catch (e) {
      console.error(e); // eslint-disable-line no-console
      return false;
    }
    if (counter !== undefined && getEvent(counter)) {
      return true;
    }
    if (index >= remoteRowCount && index < remoteRowCount + wsEvents.length) {
      return true;
    }
    return counter !== undefined && currentlyLoading.includes(counter);
  };

  const handleHostEventClick = (hostEventToOpen: OutputEvent) => {
    setHostEvent(hostEventToOpen);
    setIsHostModalOpen(true);
  };

  const handleHostModalClose = () => {
    setIsHostModalOpen(false);
  };

  const renderRow = (index: number) => {
    let event: OutputEvent | null = null;
    let node: JobEventNode | null = null;
    try {
      const eventForRow = getEventForRow(index);
      event = eventForRow?.event ?? null;
      node = eventForRow?.node ?? null;
    } catch (e) {
      event = null;
    }
    if (
      !event &&
      index >= remoteRowCount &&
      index < remoteRowCount + wsEvents.length
    ) {
      event = wsEvents[index - remoteRowCount] ?? null;
      node = {
        eventIndex: event?.counter ?? 0,
        isCollapsed: false,
        children: [],
      };
    }
    let actualLineTextHtml: LineTextHtml[] = [];
    if (event) {
      const { lineTextHtml } = getLineTextHtml(event);
      actualLineTextHtml = lineTextHtml;
    }

    // The wrapping virtual-row div (measureElement) owns the absolute
    // positioning, so JobEvent/JobEventSkeleton get an empty style — their
    // internal layout is unchanged.
    return event ? (
      <JobEvent
        isClickable={isHostEvent(event)}
        onJobEventClick={() => handleHostEventClick(event)}
        className="row"
        style={{}}
        lineTextHtml={actualLineTextHtml}
        index={index}
        event={event}
        measure={remeasure}
        isCollapsed={node?.isCollapsed ?? false}
        hasChildren={(node?.children.length ?? 0) > 0}
        onToggleCollapsed={() => {
          toggleNodeIsCollapsed(event.uuid);
        }}
        jobStatus={jobStatus}
      />
    ) : (
      <JobEventSkeleton
        className="row"
        style={{}}
        counter={index}
        contentLength={80}
        measure={remeasure}
      />
    );
  };

  const loadMoreRows = async ({
    startIndex,
    stopIndex,
  }: {
    startIndex: number;
    stopIndex: number;
  }) => {
    if (!isMounted.current) {
      return;
    }
    if (startIndex === 0 && stopIndex === 0) {
      return;
    }

    if (isMounted.current) {
      setCurrentlyLoading((prevCurrentlyLoading) =>
        prevCurrentlyLoading.concat(loadRange)
      );
    }

    let range: [number, number] = [startIndex, stopIndex];
    if (!isFlatMode) {
      const diff = stopIndex - startIndex;
      // The tree answers with the counter of the row asked for, or its best
      // guess at one for a row that has not loaded.
      const startCounter = getCounterForRow(startIndex) ?? startIndex;
      range = [startCounter, startCounter + diff];
    }

    const [requestParams, loadRange] = getEventRequestParams(
      job,
      remoteRowCount,
      range
    );
    const qs = parseQueryString(QS_CONFIG, location.search);
    const params = {
      ...requestParams,
      ...qs,
    };
    if (isFlatMode) {
      params.not__stdout = '';
    }

    const model = getJobModel(job.type);

    let response;
    try {
      response = await model.readEvents(job.id, params);
    } catch (error) {
      if ((error as DetailedError).response?.status === 404) {
        return;
      }
      throw error;
    }
    if (!isMounted.current) {
      return;
    }
    const events = response.data.results;
    const firstIndex = (params.page - 1) * params.page_size;

    let newCssMap: Record<string, string> = {};
    let rowNumber = firstIndex;
    events.forEach((event: OutputEvent) => {
      event.rowNumber = rowNumber;
      rowNumber++;
      const { lineCssMap } = getLineTextHtml(event);
      newCssMap = {
        ...newCssMap,
        ...lineCssMap,
      };
    });
    setCssMap((prevCssMap) => ({
      ...prevCssMap,
      ...newCssMap,
    }));

    const lastCounter = events[events.length - 1]?.counter || 50;
    addEvents(events);
    if (lastCounter > highestLoadedCounter) {
      setHighestLoadedCounter(lastCounter);
    }
    setCurrentlyLoading((prevCurrentlyLoading) =>
      prevCurrentlyLoading.filter((n) => !loadRange?.includes(n))
    );
    if (isFollowModeEnabled) {
      scrollToEnd();
    }
  };

  // Infinite-load driver (no @tanstack/react-virtual equivalent of
  // react-virtualized's InfiniteLoader): whenever the rendered range changes,
  // find the first unloaded row within it and load a batch of >= 50 rows
  // around it. currentlyLoading guards against duplicate concurrent loads.
  const virtualItems = rowVirtualizer.getVirtualItems();
  // Rendered range as primitives — depending on the getVirtualItems() array ref
  // would re-run this effect every render and churn loads endlessly.
  const renderedStart = virtualItems.length ? (virtualItems[0]?.index ?? 0) : 0;
  const renderedStop = virtualItems.length
    ? (virtualItems[virtualItems.length - 1]?.index ?? 0)
    : 0;
  // Dedupe: don't re-request the same unloaded boundary while it is in flight.
  const lastLoadStartRef = useRef(-1);
  useEffect(() => {
    if (hasContentLoading || rowCount === 0 || !virtualItems.length) {
      return;
    }
    // No viewport (e.g. jsdom, or a not-yet-laid-out container) => nothing is
    // really visible, so don't drive infinite-load (which would otherwise loop).
    if (!parentRef.current || parentRef.current.clientHeight === 0) {
      return;
    }
    let firstUnloaded = -1;
    for (let i = renderedStart; i <= renderedStop; i++) {
      if (!isRowLoaded({ index: i })) {
        firstUnloaded = i;
        break;
      }
    }
    if (firstUnloaded === -1) {
      lastLoadStartRef.current = -1;
      return;
    }
    if (firstUnloaded === lastLoadStartRef.current) {
      // already requested this boundary; wait for it to resolve
      return;
    }
    lastLoadStartRef.current = firstUnloaded;
    const minimumBatchSize = 50;
    const startIndex = firstUnloaded;
    const stopIndex = Math.min(
      rowCount - 1,
      Math.max(renderedStop, startIndex + minimumBatchSize - 1)
    );
    loadMoreRows({ startIndex, stopIndex });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    renderedStart,
    renderedStop,
    hasContentLoading,
    rowCount,
    remoteRowCount,
    currentlyLoading,
  ]);

  const handleScrollPrevious = () => {
    const startIndex = rowVirtualizer.range?.startIndex ?? 0;
    const stopIndex = rowVirtualizer.range?.endIndex ?? 0;
    const scrollRange = stopIndex - startIndex;
    scrollToRow(Math.max(0, startIndex - scrollRange));
    setIsFollowModeEnabled(false);
  };

  const handleScrollNext = () => {
    const startIndex = rowVirtualizer.range?.startIndex ?? 0;
    const stopIndex = rowVirtualizer.range?.endIndex ?? 0;
    const scrollRange = stopIndex - startIndex;
    scrollToRow(stopIndex + scrollRange);
  };

  const handleScrollFirst = () => {
    scrollToRow(0);
    setIsFollowModeEnabled(false);
  };

  const handleScrollLast = () => {
    scrollToEnd();
    setIsFollowModeEnabled(true);
  };

  // Follow mode must only be disabled by a *user* upward scroll, but the
  // scroll container also receives programmatic scrolls: scrollToEnd, and —
  // more subtly — corrective scrolls from react-virtual, which imperatively
  // scrolls up inside its ResizeObserver callback when a row above the
  // viewport measures shorter than recorded. That correction lands before the
  // inner div's height re-commits, so from inside a scroll event it is
  // indistinguishable from the user scrolling up (scrollTop down, scrollHeight
  // unchanged) and made the Follow button flicker on live output. So instead
  // of inferring intent from scroll deltas alone, follow is only disabled by
  // a real input gesture: wheel up, an upward-scrolling key, or an upward
  // scroll while the pointer/touch is held down (scrollbar or touch drag).
  const handleWheel = (e: React.WheelEvent<HTMLDivElement>) => {
    if (e.deltaY < 0) {
      setIsFollowModeEnabled(false);
    }
  };

  const handleKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    if (
      e.key === 'ArrowUp' ||
      e.key === 'PageUp' ||
      e.key === 'Home' ||
      (e.key === ' ' && e.shiftKey)
    ) {
      setIsFollowModeEnabled(false);
    }
  };

  const handleMouseDown = (e: React.MouseEvent<HTMLDivElement>) => {
    isPointerDown.current = true;
    // Focus the container (it carries tabIndex={-1}) so subsequent
    // PageUp/Home/ArrowUp keystrokes reach handleKeyDown. Without this,
    // clicking the output leaves focus on <body>: Chromium still scrolls the
    // container for those keys, but the keydown never targets it, so follow
    // mode would stay on and snap the view back on the next event batch.
    // preventScroll keeps the focus call from scrolling the container itself.
    e.currentTarget.focus({ preventScroll: true });
  };

  // A scrollbar drag can end with the pointer outside the container, so the
  // matching mouseup is listened for on the window.
  useEffect(() => {
    const handleMouseUp = () => {
      isPointerDown.current = false;
    };
    window.addEventListener('mouseup', handleMouseUp);
    return () => window.removeEventListener('mouseup', handleMouseUp);
  }, []);

  const handleTouchStart = () => {
    isTouchActive.current = true;
  };

  const handleTouchEnd = () => {
    isTouchActive.current = false;
  };

  const handleScroll = (e: React.UIEvent<HTMLDivElement>) => {
    const target = e.currentTarget;
    if (
      isFollowModeEnabled &&
      scrollTop.current > target.scrollTop &&
      (isPointerDown.current || isTouchActive.current)
    ) {
      setIsFollowModeEnabled(false);
    }
    scrollTop.current = target.scrollTop;
    // scrollHeight and clientHeight are rounded integers while scrollTop is
    // fractional (the virtualizer's ResizeObserver row measurements make the
    // content height sub-pixel), so a strict >= can miss the true bottom by
    // under a pixel forever and never re-enable follow. Within 2px is
    // visually at the bottom.
    const distanceFromBottom =
      target.scrollHeight - (target.scrollTop + target.clientHeight);
    if (distanceFromBottom <= 2) {
      setIsFollowModeEnabled(true);
    }
  };

  // Width changes are handled automatically by measureElement: every rendered
  // row carries a per-element ResizeObserver, so when the container width
  // changes the visible rows reflow and are re-measured individually. We must
  // NOT call rowVirtualizer.measure() here — it clears the whole size cache back
  // to the 25px estimate and, since the per-row observers only re-fire for rows
  // whose box actually changes, unchanged rows stay stuck at the estimate and
  // the multi-line rows overlap.

  const handleExpandCollapseAll = () => {
    toggleCollapseAll(!isAllCollapsed);
  };

  if (contentError) {
    return <ContentError error={contentError} />;
  }

  const showEmptyOutput =
    !hasContentLoading && remoteRowCount + wsEvents.length === 0;

  return (
    <>
      <CardBody className="ascender-job-output__card-body">
        {isHostModalOpen && (
          <HostEventModal
            onClose={handleHostModalClose}
            isOpen={isHostModalOpen}
            hostEvent={hostEvent ?? undefined}
          />
        )}
        <div className="ascender-job-output__header">
          <div className="ascender-job-output__header-title">
            <h1>{job.name}</h1>
            <StatusLabel status={shownJob.status} />
          </div>
          <OutputToolbar
            job={shownJob}
            jobStatus={jobStatus}
            onCancel={() => setShowCancelModal(true)}
            onDelete={deleteJob}
            isDeleteDisabled={isDeleting}
          />
        </div>
        <HostStatusBar
          counts={(job.host_status_counts as Record<string, number>) || {}}
        />
        <JobOutputSearch
          qsConfig={QS_CONFIG}
          job={shownJob}
          eventRelatedSearchableKeys={eventRelatedSearchableKeys}
          eventSearchableKeys={eventSearchableKeys}
          scrollToEnd={scrollToEnd}
          isFollowModeEnabled={isFollowModeEnabled}
          setIsFollowModeEnabled={setIsFollowModeEnabled}
        />
        {showEventsRefresh ? (
          <Alert
            variant="custom"
            title={
              <>
                {t`Events processing complete.`}{' '}
                <Button
                  variant="link"
                  isInline
                  onClick={() => {
                    loadJobEvents().then(() => {
                      setWsEvents([]);
                    });
                    setShowEventsRefresh(false);
                  }}
                >
                  {t`Reload output`}
                </Button>
              </>
            }
          />
        ) : null}
        <PageControls
          onScrollFirst={handleScrollFirst}
          onScrollLast={handleScrollLast}
          onScrollNext={handleScrollNext}
          onScrollPrevious={handleScrollPrevious}
          toggleExpandCollapseAll={handleExpandCollapseAll}
          isFlatMode={isFlatMode || forceFlatMode}
          isTemplateJob={job.type === 'job'}
          isAllCollapsed={isAllCollapsed}
        />
        <div
          ref={outputRef}
          className="ascender-output-wrapper ascender-job-output__wrapper"
        >
          <style>{ansiRules(cssMap)}</style>
          {showEmptyOutput ? (
            <EmptyOutput
              job={job}
              hasQueryParams={location.search.length > 1}
              isJobRunning={isJobRunning(jobStatus)}
              // EmptyOutput calls onUnmount on every render (its effect has no
              // dep array), so this must not trigger a re-render. The original
              // called listRef.current?.recomputeRowHeights() which was a no-op
              // here (no <List> mounted in the empty branch); react-virtual
              // re-measures automatically when real content mounts.
              onUnmount={() => {}}
            />
          ) : (
            /* eslint-disable-next-line jsx-a11y/no-static-element-interactions */
            <div
              style={
                {
                  '--ascender-job-output-gutter-width': `${GUTTER_WIDTH}px`,
                } as React.CSSProperties
              }
              ref={parentRef}
              // Programmatically focusable so handleMouseDown can direct
              // keyboard-scroll keys here (see handleMouseDown); -1 keeps it
              // out of the tab order (browsers that support keyboard-focusable
              // scrollers already make it tabbable natively).
              tabIndex={-1}
              onScroll={handleScroll}
              onWheel={handleWheel}
              onKeyDown={handleKeyDown}
              onMouseDown={handleMouseDown}
              onTouchStart={handleTouchStart}
              onTouchEnd={handleTouchEnd}
              onTouchCancel={handleTouchEnd}
              className="ascender-output-scroll ascender-job-output__scroll-container"
            >
              {hasContentLoading ? (
                <ContentLoading />
              ) : (
                <div
                  style={{
                    height: `${rowVirtualizer.getTotalSize()}px`,
                    width: '100%',
                    position: 'relative',
                  }}
                >
                  <div
                    style={{
                      position: 'absolute',
                      top: 0,
                      left: 0,
                      bottom: 0,
                      width: GUTTER_WIDTH,
                      backgroundColor: 'var(--ascender-gutter-bg, #e8e8e8)',
                      zIndex: 0,
                    }}
                  />
                  {rowVirtualizer.getVirtualItems().map((virtualItem) => (
                    <div
                      key={virtualItem.key}
                      data-index={virtualItem.index}
                      ref={rowVirtualizer.measureElement}
                      style={{
                        position: 'absolute',
                        top: 0,
                        left: 0,
                        width: '100%',
                        transform: `translateY(${Math.round(virtualItem.start)}px)`,
                      }}
                    >
                      {renderRow(virtualItem.index)}
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
        </div>
      </CardBody>
      {showCancelModal && isJobRunning(shownJob.status) && (
        <AlertModal
          isOpen={showCancelModal}
          variant="danger"
          onClose={() => setShowCancelModal(false)}
          title={t`Cancel Job`}
          label={t`Cancel Job`}
          actions={[
            <Button
              id="cancel-job-confirm-button"
              key="delete"
              variant="danger"
              isDisabled={isCancelling}
              aria-label={t`Cancel job`}
              onClick={cancelJob}
            >
              {t`Cancel job`}
            </Button>,
            <Button
              id="cancel-job-return-button"
              key="cancel"
              variant="secondary"
              aria-label={t`Return`}
              onClick={() => setShowCancelModal(false)}
            >
              {t`Return`}
            </Button>,
          ]}
        >
          {t`Are you sure you want to submit the request to cancel this job?`}
        </AlertModal>
      )}
      {dismissableDeleteError && (
        <AlertModal
          isOpen={dismissableDeleteError}
          variant="danger"
          onClose={dismissDeleteError}
          title={t`Job Delete Error`}
          label={t`Job Delete Error`}
        >
          <ErrorDetail error={dismissableDeleteError} />
        </AlertModal>
      )}
      {dismissableCancelError && (
        <AlertModal
          isOpen={dismissableCancelError}
          variant="danger"
          onClose={dismissCancelError}
          title={t`Job Cancel Error`}
          label={t`Job Cancel Error`}
        >
          <ErrorDetail error={dismissableCancelError} />
        </AlertModal>
      )}
    </>
  );
}

export default JobOutput;
