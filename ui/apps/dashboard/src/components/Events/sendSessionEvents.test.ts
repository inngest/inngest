import { expect, it, vi } from 'vitest';
import { createInngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { sendSessionEvents } from './sendSessionEvents';

it.each(['production', 'test', 'branch-preview'])(
  'sends to the selected environment %s without an event key',
  async (slug) => {
    const send = vi.fn<typeof fetch>().mockResolvedValue(new Response());
    vi.stubGlobal('fetch', send);
    vi.stubEnv('VITE_API_URL', 'https://api.example.test');
    try {
      const api = createInngestAPIFetch(async () => 'session', slug);
      const event = { name: 'demo', data: { id: 1 }, id: 'original' };
      await sendSessionEvents(api, event);
      const [url, init] = send.mock.calls[0];
      expect(String(url)).toBe('https://api.example.test/v2/events');
      expect(init?.method).toBe('POST');
      expect(new Headers(init?.headers).get('X-Inngest-Env')).toBe(slug);
      expect(new Headers(init?.headers).get('Authorization')).toBe(
        'Bearer session',
      );
      expect(init?.body).toBe(JSON.stringify(event));
    } finally {
      vi.unstubAllGlobals();
      vi.unstubAllEnvs();
    }
  },
);

it('stops a batch after an error and reports confirmed sends', async () => {
  const api = vi
    .fn()
    .mockResolvedValueOnce(new Response())
    .mockResolvedValueOnce(new Response(null, { status: 403 }));
  await expect(
    sendSessionEvents(api, [{ name: 'a' }, { name: 'b' }, { name: 'c' }]),
  ).rejects.toThrow('Confirmed 1 of 3');
  expect(api).toHaveBeenCalledTimes(2);
});

it('checks the whole batch for unsupported versions before sending', async () => {
  const api = vi.fn();
  const batch = [{ name: 'a' }, { name: 'b', v: '1' }];
  await expect(sendSessionEvents(api, batch)).rejects.toThrow(
    'Remove the "v" field',
  );
  expect(api).not.toHaveBeenCalled();
});
