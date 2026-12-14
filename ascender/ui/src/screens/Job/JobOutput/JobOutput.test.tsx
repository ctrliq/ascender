import type { ApiResponse } from 'api/Base';
import { UNATTENDED_REQUEST } from 'api/Base';
import type { AnyJob, Paginated } from 'types/api';
import React from 'react';
import {
  act,
  fireEvent,
  screen,
  waitFor,
  waitForElementToBeRemoved,
  within,
} from '@testing-library/react';
import { JobsAPI } from 'api';
import { renderWithContexts } from '../../../../testUtils/rtlContexts';
import JobOutput, {
  computeOverscanIndices,
  MAX_SELECTION_OVERSCAN,
} from './JobOutput';
import type { JobEvent } from './useJobEvents';
import mockJobData from '../shared/data.job.json';
import mockJobEventsData from './data.job_events.json';

// Under jsdom the PF Tooltip wrapping the OutputToolbar action buttons measures
// 0 size and never renders queryable content, yet its focus/hover-driven entry
// timer fires setVisible *after* the virtualized tree unmounts — tripping
// setupTests' console-error trap with no settle-able tooltip. None of these
// tests assert tooltip content, so render the Tooltip as a passthrough (no
// timers) to keep the delete-flow assertions intact.
vi.mock('@patternfly/react-core', async () => {
  const actual = await vi.importActual<typeof import('@patternfly/react-core')>(
    '@patternfly/react-core'
  );
  return {
    ...actual,
    Tooltip: ({ children }: { children: React.ReactNode }) => children,
  };
});

vi.mock('../../../api');

const applyJobEventMock = (mockJobEvents: Paginated<JobEvent>) => {
  const mockReadEvents = async (
    jobId: number | string,
    params: { order_by?: string }
  ) => {
    const [...results] = mockJobEvents.results;
    if (params.order_by && params.order_by.includes('-')) {
      results.reverse();
    }
    return {
      data: {
        results,
        count: mockJobEvents.count,
      },
    };
  };
  JobsAPI.readEvents = vi.fn().mockImplementation(mockReadEvents);
  JobsAPI.readChildrenSummary = vi.fn().mockResolvedValue({
    data: {
      1: [0, 100],
    },
  });
  JobsAPI.destroy = vi.fn().mockResolvedValue({});
};

// Wait until JobOutput's initial events load settles (the output area's
// ContentLoading spinner is removed) so all async state updates land in act.
async function waitForLoaded() {
  await waitFor(() =>
    expect(vi.mocked(JobsAPI.readEvents).mock.calls.length).toBeGreaterThan(0)
  );
  // Only wait for the spinner when one is actually present, and let a real
  // timeout fail the test rather than swallowing it with .catch().
  if (document.querySelector('[role="progressbar"]')) {
    await waitForElementToBeRemoved(
      () => document.querySelector('[role="progressbar"]'),
      { timeout: 4000 }
    );
  }
}

describe('<JobOutput />', () => {
  const mockJob = mockJobData as unknown as AnyJob;

  beforeEach(() => {
    applyJobEventMock(mockJobEventsData);
    Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
      configurable: true,
      value: 200,
    });
    Object.defineProperty(HTMLElement.prototype, 'offsetWidth', {
      configurable: true,
      value: 100,
    });
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  test('should make expected api call for delete', async () => {
    const { user } = renderWithContexts(<JobOutput job={mockJob} />);
    await waitForLoaded();

    await user.click(screen.getByRole('button', { name: 'Delete' }));
    // DeleteButton opens an AlertModal titled "Delete Job".
    await screen.findByRole('dialog', { name: /Delete Job/ });
    await user.click(
      await screen.findByRole('button', { name: 'Confirm Delete' })
    );
    await waitFor(() => expect(JobsAPI.destroy).toHaveBeenCalledTimes(1));
  });

  test('should show error dialog for failed deletion', async () => {
    vi.mocked(JobsAPI.destroy).mockRejectedValue(new Error('delete failed'));
    const { user } = renderWithContexts(<JobOutput job={mockJob} />);
    await waitForLoaded();

    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await user.click(
      await screen.findByRole('button', { name: 'Confirm Delete' })
    );

    // The failed delete surfaces a "Job Delete Error" AlertModal.
    const errorModal = await screen.findByRole('dialog', {
      name: /Job Delete Error/,
    });
    expect(JobsAPI.destroy).toHaveBeenCalledTimes(1);

    await user.click(
      within(errorModal).getByRole('button', { name: /close/i })
    );
    await waitFor(() =>
      expect(
        screen.queryByRole('dialog', { name: /Job Delete Error/ })
      ).not.toBeInTheDocument()
    );
  });

  test('filter should be enabled after job finishes', async () => {
    renderWithContexts(<JobOutput job={mockJob} />);
    await waitForLoaded();
    expect(screen.getByLabelText('Search text input')).toBeEnabled();
  });

  test('filter should be disabled while job is running', async () => {
    renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
    await waitForLoaded();
    expect(screen.getByLabelText('Search text input')).toBeDisabled();
  });

  test('should throw error', async () => {
    JobsAPI.readEvents = () => Promise.reject(new Error());
    const { container } = renderWithContexts(<JobOutput job={mockJob} />);
    // ContentError renders a PF empty state.
    await waitFor(() =>
      expect(
        container.querySelector('.pf-v6-c-empty-state')
      ).toBeInTheDocument()
    );
  });

  test('should show failed empty output screen', async () => {
    vi.mocked(JobsAPI.readEvents).mockResolvedValue({
      data: {
        count: 0,
        next: null,
        previous: null,
        results: [],
      },
    } as unknown as ApiResponse<Paginated<JobEvent>>);
    renderWithContexts(<JobOutput job={{ ...mockJob, status: 'failed' }} />);
    // EmptyOutput renders a PF empty state once the (empty) load settles.
    await waitFor(() =>
      expect(document.querySelector('.pf-v6-c-empty-state')).toBeInTheDocument()
    );
  });

  test('scrolling with the page controls keeps the live socket', async () => {
    // A new socket drops whatever the job sends until it is subscribed, and
    // nothing backfills it: the page controls used to close and reopen the
    // socket on every click.
    const sockets: string[] = [];
    function CountingSocket(url: string) {
      sockets.push(url);
      return { send: () => {}, close: () => {} };
    }
    vi.stubGlobal('WebSocket', CountingSocket);
    try {
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      const opened = sockets.length;
      expect(opened).toBeGreaterThan(0);

      ['Scroll first', 'Scroll next', 'Scroll previous'].forEach((name) => {
        fireEvent.click(screen.getByRole('button', { name }));
      });
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 50);
        });
      });

      expect(sockets).toHaveLength(opened);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  describe('after a reconnect', () => {
    type Handler = ((e: unknown) => void) | null;
    interface DrivenSocket {
      onopen: Handler;
      onmessage: Handler;
      onclose: Handler;
      onerror: Handler;
    }
    let sockets: DrivenSocket[];

    beforeEach(() => {
      sockets = [];
      function DrivenWebSocket() {
        const socket: DrivenSocket & { send: () => void; close: () => void } = {
          onopen: null,
          onmessage: null,
          onclose: null,
          onerror: null,
          send: () => {},
          close: () => {},
        };
        sockets.push(socket);
        return socket;
      }
      vi.stubGlobal('WebSocket', DrivenWebSocket);
    });

    afterEach(() => {
      vi.unstubAllGlobals();
    });

    // A job event as the socket and the API both give it.
    const event = (counter: number, stdout: string) => ({
      ...mockJobEventsData.results[0],
      id: 90000 + counter,
      counter,
      stdout,
      start_line: counter,
      end_line: counter + 1,
      uuid: `uuid-${counter}`,
    });

    // What the server sends: the subscription's acknowledgement, then a
    // notice per relay that came back.
    async function receive(...messages: object[]) {
      const socket = sockets[sockets.length - 1];
      await act(async () => {
        messages.forEach((message) =>
          socket?.onmessage?.({ data: JSON.stringify(message) })
        );
      });
    }

    test('relays returning together share one status check', async () => {
      let answer: (value: unknown) => void = () => {};
      JobsAPI.readDetail = vi.fn().mockReturnValue(
        new Promise((resolve) => {
          answer = resolve;
        })
      );
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true },
        { relay_reconnected: true }
      );

      expect(JobsAPI.readDetail).toHaveBeenCalledTimes(1);
      // Polling for as long as the socket is quiet must not count as
      // activity, or an abandoned tab is never logged out.
      expect(JobsAPI.readDetail).toHaveBeenCalledWith(mockJob.id, {
        headers: { 'X-WS-Session-Quiet': '1' },
      });
      await act(async () => {
        answer({ data: { status: 'running' } });
      });
    });

    test('events sent out of order during the outage are filled in', async () => {
      // The callback workers each publish on their own flush, so 102 can go
      // out while the socket is away and 101 only after it is back.
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      const readEarlier = JobsAPI.readEvents;
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: {
              count: 102,
              results: [event(102, 'sent during the outage')],
            },
          });
        }
        return params?.counter__gte === 101 && params?.counter__lte === 102
          ? Promise.resolve({
              data: {
                count: 2,
                results: [
                  event(101, 'arrived after reconnect'),
                  event(102, 'sent during the outage'),
                ],
              },
            })
          : readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true },
        {
          ...event(101, 'arrived after reconnect'),
          group_name: 'job_events',
        }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });

      expect(JobsAPI.readEvents).toHaveBeenCalledWith(
        mockJob.id,
        expect.objectContaining({ counter__gte: 101 }),
        UNATTENDED_REQUEST
      );
      // Look at the end of the output, where the socket's rows are.
      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() => {
        expect(document.body.textContent).toContain('arrived after reconnect');
        expect(document.body.textContent).toContain('sent during the outage');
      });
    });

    test('a late event from below the recovery cutoff stays with the API rows', async () => {
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      const readEarlier = JobsAPI.readEvents;
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: { results: [event(101, 'arrived after reconnect')] },
          });
        }
        if (params?.counter__gte === 101) {
          return Promise.resolve({
            data: { results: [event(101, 'arrived after reconnect')] },
          });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true },
        { ...event(101, 'arrived after reconnect'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });
      // A slower callback worker publishes 100 after the recovery began. The
      // API rows, read below 101, are where it belongs.
      await receive({
        ...event(100, 'late from below the cutoff'),
        group_name: 'job_events',
      });
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });

      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() =>
        expect(document.body.textContent).toContain('arrived after reconnect')
      );
      expect(document.body.textContent).not.toContain(
        'late from below the cutoff'
      );
    });

    test('output written during the outage shows while the job is quiet', async () => {
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      await receive(
        { groups_current: ['job_events-2'] },
        { ...event(100, 'before the outage'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });
      const readEarlier = JobsAPI.readEvents;
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: { results: [event(102, 'then a long quiet task')] },
          });
        }
        if (params?.counter__gt === 100 && params?.counter__lte === 102) {
          return Promise.resolve({
            data: {
              results: [
                event(101, 'written during the outage'),
                event(102, 'then a long quiet task'),
              ],
            },
          });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      // The relay comes back, and the job sends nothing more for a while.
      await receive({ relay_reconnected: true });

      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() => {
        expect(document.body.textContent).toContain(
          'written during the outage'
        );
        expect(document.body.textContent).toContain('then a long quiet task');
      });
    });

    test('a relay coming back rereads from before the outage', async () => {
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      await receive(
        { groups_current: ['job_events-2'] },
        { ...event(100, 'before the outage'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });
      // One worker has saved 102; another has yet to save 101.
      const saved = [event(102, 'saved first')];
      const readEarlier = JobsAPI.readEvents;
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({ data: { results: [saved[0]] } });
        }
        if (typeof params?.counter__gt === 'number') {
          const from = params.counter__gt;
          return Promise.resolve({
            data: {
              results: saved
                .filter((e) => e.counter > from)
                .sort((a, b) => a.counter - b.counter),
            },
          });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      // The socket is back; its check reads what is saved so far.
      await receive({ relay_reconnected: true });
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 100);
        });
      });
      // 101 is saved and published before the last relay is back, so the
      // socket never sees it.
      saved.push(event(101, 'saved late by a slower worker'));
      await receive({ relay_reconnected: true });

      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() => {
        expect(document.body.textContent).toContain('saved first');
        expect(document.body.textContent).toContain(
          'saved late by a slower worker'
        );
      });
    });

    test('output written during the outage shows when the socket had sent nothing', async () => {
      // The page opened on a quiet job: its rows all came from the API (the
      // fixture's events, all below 101).
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      await receive({ groups_current: ['job_events-2'] });
      const readEarlier = JobsAPI.readEvents;
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: { results: [event(102, 'then a long quiet task')] },
          });
        }
        if (
          typeof params?.counter__gt === 'number' &&
          params.counter__gt < 101 &&
          params.counter__lte === 102
        ) {
          return Promise.resolve({
            data: {
              results: [
                event(101, 'written during the outage'),
                event(102, 'then a long quiet task'),
              ],
            },
          });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      await receive({ relay_reconnected: true });

      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() => {
        expect(document.body.textContent).toContain(
          'written during the outage'
        );
        expect(document.body.textContent).toContain('then a long quiet task');
      });
    });

    test('with live updates off, a reconnect reads no output back', async () => {
      // The server sends a running job's output to nobody: reading it from
      // the API instead would undo the setting. Only the status check runs.
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(
        <JobOutput job={{ ...mockJob, status: 'running' }} />,
        {
          context: { config: { ui_live_updates_enabled: false } },
        }
      );
      await waitForLoaded();
      await receive(
        { groups_current: ['job_events-2'] },
        { ...event(100, 'a task header'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });
      vi.mocked(JobsAPI.readEvents).mockClear();

      await receive(
        { relay_reconnected: true },
        { ...event(101, 'the next task header'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });

      expect(JobsAPI.readDetail).toHaveBeenCalledWith(
        mockJob.id,
        UNATTENDED_REQUEST
      );
      expect(JobsAPI.readEvents).not.toHaveBeenCalled();
    });

    test('more saved events than a page are all read back', async () => {
      // A fast job saves far more than one page in the second this covers.
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      const readEarlier = JobsAPI.readEvents;
      const firstPage = Array.from({ length: 200 }, (_, i) =>
        event(101 + i, `line ${101 + i}`)
      );
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: {
              count: 301,
              results: [event(301, 'beyond the first page')],
            },
          });
        }
        if (params?.counter__gte === 101) {
          return Promise.resolve({ data: { count: 201, results: firstPage } });
        }
        if (params?.counter__gt === 300) {
          return Promise.resolve({
            data: { count: 1, results: [event(301, 'beyond the first page')] },
          });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true },
        { ...event(101, 'line 101'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });

      expect(JobsAPI.readEvents).toHaveBeenCalledWith(
        mockJob.id,
        expect.objectContaining({ counter__gt: 300 }),
        UNATTENDED_REQUEST
      );
      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      scroller.scrollTop = 1_000_000;
      fireEvent.scroll(scroller);
      await waitFor(() =>
        expect(document.body.textContent).toContain('beyond the first page')
      );
    });

    test('saved events are read only up to the newest one at recovery', async () => {
      // A busy job keeps saving: every page past the cutoff comes back full.
      JobsAPI.readDetail = vi
        .fn()
        .mockResolvedValue({ data: { status: 'running' } });
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      const readEarlier = JobsAPI.readEvents;
      const fullPage = (from: number) =>
        Array.from({ length: 200 }, (_, i) =>
          event(from + i, `line ${from + i}`)
        );
      JobsAPI.readEvents = vi.fn((jobId, params) => {
        if (params?.order_by === '-counter') {
          return Promise.resolve({
            data: { count: 450, results: [event(450, 'line 450')] },
          });
        }
        if (params?.counter__gte === 101) {
          return Promise.resolve({
            data: { count: 900, results: fullPage(101) },
          });
        }
        if (typeof params?.counter__gt === 'number') {
          const from = params.counter__gt + 1;
          const results = fullPage(from).filter(
            (e) =>
              params.counter__lte === undefined ||
              e.counter <= Number(params.counter__lte)
          );
          return Promise.resolve({ data: { count: 900, results } });
        }
        return readEarlier(jobId, params);
      }) as typeof JobsAPI.readEvents;

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true },
        { ...event(101, 'line 101'), group_name: 'job_events' }
      );
      await act(async () => {
        await new Promise((resolve) => {
          setTimeout(resolve, 700);
        });
      });

      const pages = vi
        .mocked(JobsAPI.readEvents)
        .mock.calls.filter(
          ([, params]) =>
            params?.order_by === 'counter' && params.counter__lt === undefined
        );
      // The reconnect check's backfill reads from where the page's rows
      // ended; the recovery on the first event then reads 101-300 and
      // 301-450: nothing past the newest event at recovery.
      const recoveryPages = pages.slice(
        pages.findIndex(([, params]) => params?.counter__gte === 101)
      );
      expect(recoveryPages.map(([, params]) => params?.counter__gt)).toEqual([
        undefined,
        300,
      ]);
      pages.forEach(([, params]) => {
        expect(params?.counter__lte).toBe(450);
        // Read as slices, which skip the count and any page-size cap.
        expect(params?.limit).toBe(200);
        expect(params?.page_size).toBeUndefined();
      });
      expect(JobsAPI.readEvents).toHaveBeenCalledWith(
        mockJob.id,
        { order_by: '-counter', limit: 1 },
        UNATTENDED_REQUEST
      );
      // Recovery runs with nobody at the page: none of it may keep the
      // session from timing out.
      pages.forEach(([, , config]) => {
        expect(config).toBe(UNATTENDED_REQUEST);
      });
    });

    test('the screen shows the end of the job the check found', async () => {
      const finished = {
        status: 'successful',
        finished: '2026-12-12T06:00:42Z',
        elapsed: 42,
      };
      JobsAPI.readDetail = vi
        .fn()
        // The reconnect check: event processing is still under way, so the
        // output reload (and the parent's refetch) has not happened yet.
        .mockResolvedValueOnce({
          data: { ...finished, event_processing_finished: false },
        })
        // The poll for event processing that follows has to end within this
        // test: a retry left running outlives it and finds the mock reset.
        .mockResolvedValue({
          data: { ...finished, event_processing_finished: true },
        });
      renderWithContexts(
        <JobOutput
          job={{ ...mockJob, status: 'running', finished: null, elapsed: '0' }}
        />
      );
      await waitForLoaded();
      const header = document.querySelector(
        '.ascender-job-output__header-title'
      ) as HTMLElement;
      expect(within(header).getByText('Running')).toBeInTheDocument();

      await receive(
        { groups_current: ['job_events-2'] },
        { relay_reconnected: true }
      );

      await waitFor(() =>
        expect(within(header).getByText('Successful')).toBeInTheDocument()
      );
      // The rest of the screen goes by the same status as the label, and the
      // clock stops at how long the job ran.
      expect(screen.getByLabelText('Search text input')).toBeEnabled();
      expect(screen.getByText('00:00:42')).toBeInTheDocument();
      // The check, then the poll's one call that finds processing done.
      await waitFor(() => expect(JobsAPI.readDetail).toHaveBeenCalledTimes(2));
    });
  });

  describe('follow mode', () => {
    // Renders a running job (follow mode starts enabled → "Unfollow" button)
    // and returns the scroll container with a scrollable geometry mocked in,
    // scrolled to an established mid-output position.
    async function renderFollowingJob() {
      renderWithContexts(<JobOutput job={{ ...mockJob, status: 'running' }} />);
      await waitForLoaded();
      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();

      const scroller = document.querySelector(
        '.ascender-output-scroll'
      ) as HTMLElement;
      Object.defineProperty(scroller, 'clientHeight', {
        configurable: true,
        value: 200,
      });
      Object.defineProperty(scroller, 'scrollHeight', {
        configurable: true,
        value: 1000,
      });
      scroller.scrollTop = 500;
      fireEvent.scroll(scroller);
      return scroller;
    }

    test('is not disabled by a programmatic upward scroll', async () => {
      const scroller = await renderFollowingJob();

      // An upward scroll with no user gesture in progress — what the
      // virtualizer's corrective ResizeObserver scrolls look like. Follow
      // must survive it (this made the button flicker on live output).
      scroller.scrollTop = 480;
      fireEvent.scroll(scroller);

      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();
    });

    test('is disabled by scrolling up with the wheel', async () => {
      const scroller = await renderFollowingJob();

      fireEvent.wheel(scroller, { deltaY: -50 });

      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();
    });

    // PageUp delivered through the real click→focus path is covered by the
    // test above; this one focuses the container directly (as a keyboard user
    // who tabbed to it would) and sweeps the remaining key bindings.
    test('is disabled by each upward-scrolling key, not by downward ones', async () => {
      const scroller = await renderFollowingJob();
      scroller.focus();

      // Downward-scrolling keys must not touch follow mode.
      fireEvent.keyDown(scroller, { key: 'ArrowDown' });
      fireEvent.keyDown(scroller, { key: 'End' });
      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();

      [
        { key: 'ArrowUp' },
        { key: 'Home' },
        { key: ' ', shiftKey: true },
      ].forEach((keyInit) => {
        // Re-enable follow by returning to the bottom before each key.
        scroller.scrollTop = 800;
        fireEvent.scroll(scroller);
        expect(
          screen.getByRole('button', { name: 'Unfollow' })
        ).toBeInTheDocument();

        fireEvent.keyDown(scroller, keyInit);
        expect(
          screen.getByRole('button', { name: 'Follow' })
        ).toBeInTheDocument();
      });
    });

    test('is disabled by an upward-scrolling key after clicking the output', async () => {
      const scroller = await renderFollowingJob();

      // Clicking the output must focus the scroll container, so that
      // keyboard-scroll keys target it (and not <body>, which would scroll
      // the container in Chromium without ever reaching handleKeyDown).
      fireEvent.mouseDown(scroller);
      expect(scroller).toHaveFocus();
      fireEvent.mouseUp(window);

      fireEvent.keyDown(document.activeElement!, { key: 'PageUp' });

      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();
    });

    test('is disabled by an upward scroll while the pointer is held down', async () => {
      const scroller = await renderFollowingJob();

      fireEvent.mouseDown(scroller);
      scroller.scrollTop = 480;
      fireEvent.scroll(scroller);

      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();
    });

    test('is not disabled by an upward scroll after the pointer is released', async () => {
      const scroller = await renderFollowingJob();

      fireEvent.mouseDown(scroller);
      fireEvent.mouseUp(window);
      scroller.scrollTop = 480;
      fireEvent.scroll(scroller);

      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();
    });

    test('is re-enabled by scrolling to the bottom', async () => {
      const scroller = await renderFollowingJob();

      fireEvent.wheel(scroller, { deltaY: -50 });
      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();

      scroller.scrollTop = 800;
      fireEvent.scroll(scroller);

      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();
    });

    test('is re-enabled by reaching a fractional-pixel bottom', async () => {
      const scroller = await renderFollowingJob();

      fireEvent.wheel(scroller, { deltaY: -50 });
      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();

      // Still meaningfully above the bottom: follow must stay off.
      scroller.scrollTop = 780;
      fireEvent.scroll(scroller);
      expect(
        screen.getByRole('button', { name: 'Follow' })
      ).toBeInTheDocument();

      // Browsers report fractional scrollTop against integer scrollHeight/
      // clientHeight, so the true bottom can read as 0 < distance < 1px.
      scroller.scrollTop = 799.5;
      fireEvent.scroll(scroller);

      expect(
        screen.getByRole('button', { name: 'Unfollow' })
      ).toBeInTheDocument();
    });
  });

  // computeOverscanIndices is the pure core of the selection-aware overscan
  // logic. JobOutput drives it through react-virtualized's <List>, which
  // measures 0 height under jsdom and renders no rows — so the List prop /
  // selectionchange wiring has no observable DOM. We exercise the behavior
  // directly through the exported pure function instead.
  describe('selection-aware overscanning', () => {
    test('computeOverscanIndices returns default range when no selection', () => {
      const result = computeOverscanIndices(
        {
          cellCount: 100,
          overscanCellsCount: 20,
          startIndex: 10,
          stopIndex: 30,
        },
        null
      );
      expect(result.overscanStartIndex).toBe(0);
      expect(result.overscanStopIndex).toBe(50);
    });

    test('computeOverscanIndices clamps large selections to MAX_SELECTION_OVERSCAN', () => {
      const result = computeOverscanIndices(
        {
          cellCount: 3000,
          overscanCellsCount: 20,
          startIndex: 1000,
          stopIndex: 1020,
        },
        { start: 0, end: 2000 }
      );
      // viewMid = 1010, halfBudget = 250 → clampedStart=760, clampedEnd=1260
      expect(result.overscanStartIndex).toBe(760);
      expect(result.overscanStopIndex).toBe(1260);
      expect(result.overscanStopIndex - result.overscanStartIndex).toBe(
        MAX_SELECTION_OVERSCAN
      );
    });

    test('computeOverscanIndices preserves small selection when viewport is nearby', () => {
      const result = computeOverscanIndices(
        {
          cellCount: 1000,
          overscanCellsCount: 20,
          startIndex: 100,
          stopIndex: 120,
        },
        { start: 10, end: 30 }
      );
      expect(result.overscanStartIndex).toBe(10);
      expect(result.overscanStopIndex).toBe(140);
      expect(result.overscanStartIndex).toBeLessThanOrEqual(10);
      expect(result.overscanStopIndex).toBeGreaterThanOrEqual(30);
    });

    test('computeOverscanIndices falls back when small selection is far from viewport', () => {
      const result = computeOverscanIndices(
        {
          cellCount: 10000,
          overscanCellsCount: 20,
          startIndex: 5000,
          stopIndex: 5020,
        },
        { start: 10, end: 30 }
      );
      expect(result.overscanStartIndex).toBe(4760);
      expect(result.overscanStopIndex).toBe(5040);
      expect(
        result.overscanStopIndex - result.overscanStartIndex
      ).toBeLessThanOrEqual(MAX_SELECTION_OVERSCAN);
    });
  });
});
