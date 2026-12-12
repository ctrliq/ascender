import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';
import connectJobSocket from './connectJobSocket';

class FakeSocket {
  static instances: FakeSocket[] = [];

  sent: string[] = [];

  onopen: (() => void) | null = null;

  onmessage: ((e: { data: string }) => void) | null = null;

  onclose: ((e: { code: number }) => void) | null = null;

  onerror: ((e: unknown) => void) | null = null;

  constructor(public url: string) {
    FakeSocket.instances.push(this);
  }

  send(data: string) {
    this.sent.push(data);
  }

  close() {
    // A close() without a code is reported to the page as 1005.
    this.onclose?.({ code: 1005 });
  }

  // What the server does on connect and on a subscribe.
  serve() {
    this.onopen?.();
    this.onmessage?.({ data: JSON.stringify({ accept: true, user: 1 }) });
    this.onmessage?.({
      data: JSON.stringify({ groups_current: ['job_events-7'] }),
    });
  }

  drop() {
    this.onclose?.({ code: 1006 });
  }
}

function socketAt(index: number): FakeSocket {
  const socket = FakeSocket.instances[index];
  if (!socket) {
    throw new Error(`no socket #${index}`);
  }
  return socket;
}

describe('connectJobSocket', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    FakeSocket.instances = [];
    vi.stubGlobal('WebSocket', FakeSocket);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  test('subscribes to the job and passes its messages on', () => {
    const onMessage = vi.fn();
    connectJobSocket({ type: 'job', id: 7 }, onMessage);
    const socket = socketAt(0);
    socket.serve();

    expect(JSON.parse(socket.sent[0] ?? '{}').groups).toEqual({
      jobs: ['summary', 'status_changed'],
      job_events: [7],
    });
    socket.onmessage?.({
      data: JSON.stringify({ group_name: 'job_events', counter: 3 }),
    });
    expect(onMessage).toHaveBeenLastCalledWith({
      group_name: 'job_events',
      counter: 3,
    });
  });

  test('keeps reconnecting and reports each reconnect once subscribed', () => {
    const onReconnect = vi.fn();
    connectJobSocket({ type: 'job', id: 7 }, vi.fn(), onReconnect);
    socketAt(0).serve();
    expect(onReconnect).not.toHaveBeenCalled();

    // The web server goes away: every attempt fails until it is back.
    socketAt(0).drop();
    for (let attempt = 1; attempt <= 8; attempt++) {
      vi.advanceTimersByTime(1000);
      expect(FakeSocket.instances).toHaveLength(attempt + 1);
      socketAt(attempt).onerror?.(new Event('error'));
    }
    expect(onReconnect).not.toHaveBeenCalled();

    vi.advanceTimersByTime(1000);
    const socket = socketAt(9);
    socket.onopen?.();
    expect(onReconnect).not.toHaveBeenCalled();
    socket.onmessage?.({
      data: JSON.stringify({ groups_current: ['job_events-7'] }),
    });
    expect(onReconnect).toHaveBeenCalledTimes(1);
  });

  test('a relay coming back on a socket that stayed up counts as a reconnect', () => {
    const onMessage = vi.fn();
    const onReconnect = vi.fn();
    connectJobSocket({ type: 'job', id: 7 }, onMessage, onReconnect);
    const socket = socketAt(0);
    socket.serve();
    onMessage.mockClear();

    socket.onmessage?.({ data: JSON.stringify({ relay_reconnected: true }) });

    expect(onReconnect).toHaveBeenCalledTimes(1);
    expect(onMessage).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(1);
  });

  test('close() stops the socket it is on now, and any reconnect', () => {
    const handle = connectJobSocket({ type: 'job', id: 7 }, vi.fn());
    socketAt(0).serve();
    socketAt(0).drop();
    vi.advanceTimersByTime(1000);
    const replacement = socketAt(1);
    const closeSpy = vi.spyOn(replacement, 'close');

    handle.close();
    vi.advanceTimersByTime(10000);

    expect(closeSpy).toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(2);
  });

  test('close() during the wait before a reconnect cancels it', () => {
    const handle = connectJobSocket({ type: 'job', id: 7 }, vi.fn());
    socketAt(0).drop();

    handle.close();
    vi.advanceTimersByTime(10000);

    expect(FakeSocket.instances).toHaveLength(1);
  });

  test('a server that ends the session normally is not retried', () => {
    connectJobSocket({ type: 'job', id: 7 }, vi.fn());
    socketAt(0).onclose?.({ code: 1000 });
    vi.advanceTimersByTime(10000);

    expect(FakeSocket.instances).toHaveLength(1);
  });
});
