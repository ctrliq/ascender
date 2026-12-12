import type { Mock } from 'vitest';
import type { Http } from '../Base';
import Base, { UNATTENDED_REQUEST } from '../Base';
import Runnable from './Runnable.mixin';

describe('Runnable', () => {
  const RunnableAPI = Runnable(Base);
  let get: Mock;
  let api: InstanceType<typeof RunnableAPI>;

  beforeEach(() => {
    get = vi.fn(() => Promise.resolve({ data: {} }));
    api = new RunnableAPI({ get } as unknown as Http, '/api/v2/jobs/');
  });

  test('readEvents sends its params', async () => {
    await api.readEvents(1, { limit: 1 });

    expect(get).toHaveBeenCalledWith('/api/v2/jobs/1/events/', {
      params: { limit: 1 },
    });
  });

  test('readEvents passes request options on', async () => {
    await api.readEvents(1, { limit: 1 }, UNATTENDED_REQUEST);

    expect(get).toHaveBeenCalledWith('/api/v2/jobs/1/events/', {
      headers: { 'X-WS-Session-Quiet': '1' },
      params: { limit: 1 },
    });
  });
});
