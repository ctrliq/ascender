import type { JobEvent } from './useJobEvents';

/**
 * What the job websocket pushes down. Two groups share the one socket: the
 * jobs group, which reports a job's status, and the per type events group,
 * whose messages are job events with the group name added.
 */
export type JobSocketMessage = JobEvent & {
  group_name?: string;
  unified_job_id?: number;
  final_counter?: number;
  status?: string;
  groups_current?: string[];
  relay_reconnected?: boolean;
};

/** The job the socket subscribes for: its type names the events group. */
export interface JobSocketTarget {
  type?: string | null;
  id?: number;
}

/** The live connection, across however many sockets it takes. */
export interface JobSocket {
  /** Closes the current socket and stops reconnecting. */
  close: () => void;
}

const RECONNECT_DELAY_MS = 1000;

/**
 * Subscribes to a job's events and status, and keeps doing so.
 *
 * A dropped socket (the web server restarting, say) is replaced a second
 * later, as often as it takes. Whatever the job sent while no socket was up is
 * gone, so `onReconnect` is called once each replacement is subscribed: the
 * caller has to fetch what it missed. It is also called when the server says
 * another node's relay has just come back (that node restarting, say): the
 * socket stayed up, but what that node sent in the meantime never arrived.
 */
export default function connectJobSocket(
  { type, id }: JobSocketTarget,
  onMessage: (message: JobSocketMessage) => void,
  onReconnect?: () => void
): JobSocket {
  let socket: WebSocket | null = null;
  let isClosed = false;
  let hasSubscribed = false;
  let retryTimeout: ReturnType<typeof setTimeout> | undefined;

  const open = () => {
    const ws = new WebSocket(
      `${window.location.protocol === 'http:' ? 'ws:' : 'wss:'}//${
        window.location.host
      }${window.location.pathname}websocket/`
    );
    socket = ws;

    ws.onopen = () => {
      const xrftoken = `; ${document.cookie}`
        .split('; csrftoken=')
        .pop()
        ?.split(';')
        .shift();
      const eventGroup = `${type}_events`;
      ws.send(
        JSON.stringify({
          xrftoken,
          groups: { jobs: ['summary', 'status_changed'], [eventGroup]: [id] },
        })
      );
    };

    ws.onmessage = (e) => {
      const message = JSON.parse(e.data as string) as JobSocketMessage;
      if (message.groups_current) {
        // The server has joined the groups, so anything sent from here on
        // arrives; a fetch made now cannot leave a hole behind it.
        if (hasSubscribed) {
          onReconnect?.();
        }
        hasSubscribed = true;
        return;
      }
      if (message.relay_reconnected) {
        if (hasSubscribed) {
          onReconnect?.();
        }
        return;
      }
      onMessage(message);
    };

    ws.onclose = (e) => {
      // Our own close() reports 1005 (no status), not 1000, which is why this
      // checks isClosed: going by the code alone reopened the socket after
      // the screen had gone.
      if (isClosed || e.code === 1000) {
        return;
      }
      // eslint-disable-next-line no-console
      console.debug('Socket closed. Reconnecting...', e);
      retryTimeout = setTimeout(open, RECONNECT_DELAY_MS);
    };

    ws.onerror = (err) => {
      // eslint-disable-next-line no-console
      console.debug('Socket error: ', err, 'Disconnecting...');
      ws.close();
    };
  };

  open();

  return {
    close() {
      isClosed = true;
      clearTimeout(retryTimeout);
      socket?.close();
    },
  };
}
