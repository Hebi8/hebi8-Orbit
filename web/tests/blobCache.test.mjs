// @vitest-environment happy-dom
import { afterEach, expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { blobPath, cachedBlob } from '../src/lib/blobCache';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

afterEach(() => {
  vi.useRealTimers();
});

test('reuses stored bytes across loads and never persists auth headers', async () => {
  const values = new Map();
  const cache = {
    match: vi.fn(async (key) => values.get(key)?.clone()),
    put: vi.fn(async (key, response) => values.set(key, response)),
  };
  const open = vi.fn(async () => cache);
  vi.stubGlobal('caches', { open });
  const sha = 'a'.repeat(64);
  const load = vi.fn(async () => new Blob(['orbit'], { type: 'text/plain' }));
  const [first, concurrent] = await Promise.all([cachedBlob(sha, load), cachedBlob(sha, load)]);
  expect(first).toBe(concurrent);
  expect(open).toHaveBeenCalledWith('orbit-blobs-v1');
  expect(blobPath(sha)).toBe('/api/v1/blobs/' + sha);
  expect([...values.keys()]).toEqual([blobPath(sha)]);
  expect(values.get(blobPath(sha)).headers.has('Authorization')).toBe(false);
  const next = await cachedBlob(sha, load);
  expect(next.type).toBe('text/plain');
  expect(await next.text()).toBe('orbit');
  expect(cache.match).toHaveBeenCalledTimes(2);
  expect(load).toHaveBeenCalledTimes(1);
});

test.each([
  ['missing', undefined],
  ['denied', { open: async () => { throw new Error('denied'); } }],
  ['full', { open: async () => ({ match: async () => undefined, put: async () => { throw new Error('full'); } }) }],
])('falls back to memory when CacheStorage is %s', async (id, storage) => {
  vi.stubGlobal('caches', storage);
  const load = vi.fn(async () => new Blob([id]));
  await cachedBlob(id, load);
  expect(await (await cachedBlob(id, load)).text()).toBe(id);
  expect(load).toHaveBeenCalledTimes(1);
});

test('backs off twice on transport failure and 503, then caches the third response', async () => {
  vi.useFakeTimers();
  const load = vi.fn().mockRejectedValueOnce(new TypeError('network'))
    .mockRejectedValueOnce({ status: 503 }).mockResolvedValue(new Blob(['ok']));
  const pending = cachedBlob('retry', load);
  await vi.advanceTimersByTimeAsync(349);
  expect(load).toHaveBeenCalledTimes(1);
  await vi.advanceTimersByTimeAsync(700);
  expect(load).toHaveBeenCalledTimes(2);
  await vi.advanceTimersByTimeAsync(1);
  expect(await (await pending).text()).toBe('ok');
  expect(load).toHaveBeenCalledTimes(3);
});

test('an offline miss stops after three attempts and a manual retry gets a fresh promise', async () => {
  vi.useFakeTimers();
  const load = vi.fn(async () => { throw new TypeError('offline'); });
  const failed = expect(cachedBlob('offline', load)).rejects.toThrow('offline');
  await vi.runAllTimersAsync();
  await failed;
  expect(load).toHaveBeenCalledTimes(3);
  const recovered = await cachedBlob('offline', async () => new Blob(['online']));
  expect(await recovered.text()).toBe('online');
});

test('does not retry or cache a missing or unauthorized object', async () => {
  for (const status of [401, 403, 404]) {
    const load = vi.fn().mockRejectedValue({ status });
    await expect(cachedBlob('missing-object', load)).rejects.toMatchObject({ status });
    expect(load).toHaveBeenCalledTimes(1);
  }
});

test('api.fetchBlob falls back to unversioned /api/blobs on pre-upgrade Hubs and caches under canonical key', async () => {
  const values = new Map();
  const cache = {
    match: vi.fn(async (key) => values.get(key)?.clone()),
    put: vi.fn(async (key, response) => values.set(key, response)),
  };
  vi.stubGlobal('caches', { open: vi.fn(async () => cache) });
  const sha = 'b'.repeat(64);
  const fetchMock = vi.fn()
    .mockResolvedValueOnce(new Response('not found', { status: 404 }))
    .mockResolvedValueOnce(new Response(new Blob(['legacy-hub-bytes']), { status: 200 }));
  vi.stubGlobal('fetch', fetchMock);
  const blob = await api.fetchBlob(sha);
  expect(await blob.text()).toBe('legacy-hub-bytes');
  expect(fetchMock).toHaveBeenCalledTimes(2);
  expect(fetchMock.mock.calls[0][0]).toBe(`/api/v1/blobs/${sha}`);
  expect(fetchMock.mock.calls[1][0]).toBe(`/api/blobs/${sha}`);
  expect([...values.keys()]).toEqual([`/api/v1/blobs/${sha}`]);
});

test.each(['headers', 'body'])('each stalled blob %s read has its own timeout and shares the three-attempt budget', async (stage) => {
  vi.useFakeTimers();
  const request = vi.fn(async (_path, { signal }) => {
    const stall = () => new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason)));
    if (stage === 'headers') return stall();
    return { ok: true, blob: stall };
  });
  vi.stubGlobal('fetch', request);
  const sha = (stage === 'headers' ? 'c' : 'd').repeat(64);
  const first = api.fetchBlob(sha);
  expect(api.fetchBlob(sha)).toBe(first);
  const failure = expect(first).rejects.toMatchObject({ status: 408, code: 'ERR_BLOB_TIMEOUT', message: '读取文件超时' });
  await vi.advanceTimersByTimeAsync(19_999);
  expect(request.mock.calls[0][1].signal.aborted).toBe(false);
  await vi.advanceTimersByTimeAsync(1);
  expect(request.mock.calls[0][1].signal.aborted).toBe(true);
  await vi.runAllTimersAsync();
  await failure;
  expect(request).toHaveBeenCalledTimes(3);
  expect(new Set(request.mock.calls.map(([, init]) => init.signal)).size).toBe(3);
});
