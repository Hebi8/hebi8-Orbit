import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';
import { expect, test, vi } from 'vitest';

const origin = 'https://orbit.example.ts.net';
const html = (hash) => `<html>
  <script type="module" src="/assets/app-${hash}.js"></script>
  <link rel="modulepreload" href='/assets/shared.js'>
  <link href="/assets/${hash}.css" rel="stylesheet">
  <link rel="icon" href="/favicon.svg">
</html>`;
const doc = (hash) => new Response(html(hash), { headers: { 'Content-Type': 'text/html' } });
const workerSource = readFileSync('public/sw.js', 'utf8');

function worker() {
  const handlers = {};
  const data = new Map();
  const key = (req) => new URL(req.url ?? req, origin).href;
  const cache = {
    match: async (req) => {
      const entry = data.get(key(req));
      return entry && new Response(entry.body, entry.init);
    },
    put: async (req, res) => {
      const copy = res.clone();
      data.set(key(req), {
        body: await copy.arrayBuffer(),
        init: { status: copy.status, statusText: copy.statusText, headers: [...copy.headers] },
      });
    },
    keys: async () => [...data.keys()].map((url) => new Request(url)),
    delete: async (req) => data.delete(key(req)),
  };
  const clients = ['', '?preview=1'].map((suffix, index) => ({ id: 'tab-' + index, url: origin + '/' + suffix, postMessage: vi.fn() }));
  const fetch = vi.fn(async (req) => key(req).includes('/assets/') ? new Response(key(req)) : doc('v1'));
  const opened = vi.fn();
  const skipWaiting = vi.fn(async () => {});
  const claim = vi.fn(async () => {});
  const self = {
    addEventListener(type, fn) { handlers[type] = fn; },
    skipWaiting,
    location: { origin }, clients: { matchAll: async () => clients, get: opened, claim },
  };
  runInNewContext(workerSource, { self, caches: { open: async () => cache }, fetch, URL, Response });
  const check = (client, hash, refresh = false) => {
    let task;
    handlers.message({
      source: client, waitUntil: (promise) => { task = promise; },
      data: { type: 'ORBIT_SHELL_CHECK', assets: ['/assets/app-' + hash + '.js', '/assets/' + hash + '.css'], refresh },
    });
    return task;
  };
  const install = () => new Promise((resolve) => handlers.install({ waitUntil: resolve }));
  const activate = () => new Promise((resolve) => handlers.activate({ waitUntil: resolve }));
  const get = (url, opts = {}, resultingClientId) => {
    const event = {
      resultingClientId,
      request: { url: key(url), method: 'GET', mode: 'navigate', ...opts },
      respondWith: vi.fn(), waitUntil: vi.fn(),
    };
    handlers.fetch(event);
    return {
      response: event.respondWith.mock.calls[0]?.[0],
      update: event.waitUntil.mock.calls[0]?.[0],
    };
  };
  return { get, install, activate, skipWaiting, claim, cache, data, fetch, clients, opened, check };
}

test('preview, APIs, sockets, Git, other origins and non-GET traffic bypass the worker', () => {
  const { get, fetch } = worker();
  for (const [url, opts] of [
    ['/?preview=1'], ['/assets/entry.js?preview=0&preview=1'], ['/api/tasks'], ['/ws/client'], ['/git/repo'],
    ['/arm?setup=tok'], ['/arm/req_123'],
    ['/sw.js?version=1'], ['https://outside.example/assets/app.js'], ['/', { method: 'POST' }],
    ['/favicon.svg', { mode: 'no-cors' }],
  ]) {
    expect(get(url, opts)).toEqual({ response: undefined, update: undefined });
  }
  expect(fetch).not.toHaveBeenCalled();
});

test('install warms the next desktop launch, activates immediately, and identical revalidation stays silent', async () => {
  const { install, activate, skipWaiting, claim, fetch, get, clients } = worker();
  await install();
  expect(skipWaiting).toHaveBeenCalledTimes(1);
  await activate();
  expect(claim).toHaveBeenCalledTimes(1);
  expect(fetch).toHaveBeenCalledTimes(4);
  fetch.mockClear();
  const page = get('/?orbitDesktop=1&desktopHelper=1234');
  expect(await (await page.response).text()).toBe(html('v1'));
  await page.update;
  expect(fetch).toHaveBeenCalledExactlyOnceWith('/index.html', { cache: 'no-cache' });
  expect(clients[0].postMessage).not.toHaveBeenCalled();
  expect(await (await get('/assets/app-v1.js', { mode: 'cors' }).response).text()).toBe(origin + '/assets/app-v1.js');
  expect(fetch).toHaveBeenCalledTimes(1);
});

test('cold navigation stores one canonical shell and only commits after every asset arrives', async () => {
  const { get, cache, fetch, data, clients } = worker();
  const initial = get('/?orbitDesktop=1&desktopHelper=1111');
  expect(await (await initial.response).text()).toBe(html('v1'));
  await initial.update;
  expect([...data.keys()].filter((url) => !url.includes('/assets/'))).toEqual([origin + '/']);
  const next = Promise.withResolvers();
  const css = Promise.withResolvers();
  fetch.mockClear().mockImplementation(async (req) => {
    if (req === '/index.html') return next.promise;
    return req.endsWith('v2.css') ? css.promise : new Response(req);
  });
  const warm = get('/?orbitDesktop=1&desktopHelper=2222');
  const secondWindow = get('/deep/link');
  expect(await (await warm.response).text()).toBe(html('v1'));
  expect(await (await secondWindow.response).text()).toBe(html('v1'));
  expect(fetch).toHaveBeenCalledTimes(1);
  next.resolve(doc('v2'));
  await vi.waitFor(() => expect(fetch).toHaveBeenCalledTimes(3));
  expect(await (await cache.match('/')).text()).toBe(html('v1'));
  expect(clients[0].postMessage).not.toHaveBeenCalled();
  css.resolve(new Response('css'));
  await Promise.all([warm.update, secondWindow.update]);
  expect(await (await cache.match('/')).text()).toBe(html('v2'));
  expect(await cache.match('/assets/app-v1.js')).toBeDefined();
  expect(await cache.match('/assets/shared.js')).toBeDefined();
  expect(await cache.match('/assets/v2.css')).toBeDefined();
  expect(clients[0].postMessage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: 'ORBIT_SHELL_UPDATED' }));
  expect(clients[1].postMessage).not.toHaveBeenCalled();
});

test.each(['offline', 'missing', 'html'])('keeps the previous shell on %s asset download', async (failure) => {
  const { install, get, cache, fetch, clients } = worker();
  await install();
  fetch.mockImplementation(async (req) => {
    if (req === '/index.html') return doc('v2');
    if (failure === 'offline') throw new Error('offline');
    return failure === 'missing' ? new Response('', { status: 404 }) : doc('fallback');
  });
  const page = get('/index.html');
  expect(await (await page.response).text()).toBe(html('v1'));
  await page.update;
  expect(await (await cache.match('/')).text()).toBe(html('v1'));
  expect(await cache.match('/assets/app-v1.js')).toBeDefined();
  expect(clients[0].postMessage).not.toHaveBeenCalled();
});

test('a late registration detects an already published shell, retaining old entry and lazy chunks until all windows switch', async () => {
  const { install, get, cache, fetch, clients, opened, check } = worker();
  await install();
  await get('/assets/ReviewOverlay-v1.js').update;
  const ready = Promise.withResolvers();
  opened.mockReturnValue(ready.promise);
  fetch.mockResolvedValueOnce(doc('v2'));
  const page = get('/', {}, 'opening');
  expect(await (await page.response).text()).toBe(html('v1'));
  await vi.waitFor(() => expect(opened).toHaveBeenCalledWith('opening'));
  expect(await cache.match('/assets/app-v1.js')).toBeDefined();
  expect(clients[0].postMessage).not.toHaveBeenCalled();
  ready.resolve(clients[0]);
  await page.update;
  expect(await cache.match('/assets/app-v1.js')).toBeDefined();
  expect(await cache.match('/assets/ReviewOverlay-v1.js')).toBeDefined();
  expect(await (await cache.match('/')).text()).toBe(html('v2'));
  clients[0].postMessage.mockClear(); // The first notification preceded the page listener.
  await check(clients[0], 'v1');
  expect(clients[0].postMessage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: 'ORBIT_SHELL_UPDATED' }));
  const next = { id: 'next', url: origin + '/', postMessage: vi.fn() };
  clients.push(next);
  fetch.mockResolvedValueOnce(doc('v2'));
  await get('/').update;
  await check(next, 'v2');
  expect(next.postMessage).not.toHaveBeenCalled();
  expect(await cache.match('/assets/app-v1.js')).toBeDefined();
  expect(await cache.match('/assets/ReviewOverlay-v1.js')).toBeDefined();
  fetch.mockRejectedValue(new Error('old hashes removed from Hub'));
  expect((await get('/assets/ReviewOverlay-v1.js').response).status).toBe(200);
  clients.shift();
  await check(next, 'v2');
  expect(await cache.match('/assets/app-v1.js')).toBeUndefined();
  expect(await cache.match('/assets/ReviewOverlay-v1.js')).toBeUndefined();
  expect(await cache.match('/assets/app-v2.js')).toBeDefined();
  expect(await cache.match('/assets/shared.js')).toBeDefined();
});

test('only caches successful assets, including lazy chunks', async () => {
  const { get, cache, fetch } = worker();
  fetch.mockResolvedValueOnce(new Response('', { status: 503 }));
  const url = '/assets/review.js';
  const failed = get(url);
  expect((await failed.response).status).toBe(503);
  await failed.update;
  expect(await cache.match(url)).toBeUndefined();
  await get(url).update;
  expect(await (await get(url).response).text()).toBe(origin + url);
  expect(fetch).toHaveBeenCalledTimes(2);
});

test('prefetched ReviewOverlay chunk is pre-cached with the shell, survives Hub upgrade before first open, and resolves ?retry= queries', async () => {
  const htmlWithPrefetch = (hash) => `<html>
    <script type="module" src="/assets/app-${hash}.js"></script>
    <link rel="modulepreload" href="/assets/shared.js">
    <link rel="prefetch" as="script" crossorigin href="/assets/ReviewOverlay-${hash}.js">
    <link href="/assets/${hash}.css" rel="stylesheet">
  </html>`;
  const docWithPrefetch = (hash) => new Response(htmlWithPrefetch(hash), { headers: { 'Content-Type': 'text/html' } });
  const { install, get, cache, fetch, clients, check } = worker();
  fetch.mockImplementation(async (req) => String(req.url ?? req).includes('/assets/')
    ? new Response(String(req.url ?? req))
    : docWithPrefetch('v1'));

  // 1. Cold install warms ReviewOverlay-v1.js without the user ever opening Source Review.
  await install();
  expect(await cache.match('/assets/ReviewOverlay-v1.js')).toBeDefined();

  // 2. Hub upgrades to v2 and deletes all v1 hashes; forced refresh check stages v2 and notifies v1 window.
  fetch.mockImplementation(async (req) => {
    const u = String(req.url ?? req);
    if (!u.includes('/assets/')) return docWithPrefetch('v2');
    if (u.includes('-v1.')) return new Response('not found', { status: 404 });
    return new Response(u);
  });
  await check(clients[0], 'v1', true);
  expect(clients[0].postMessage).toHaveBeenCalledExactlyOnceWith({
    type: 'ORBIT_SHELL_UPDATED',
    assets: ['/assets/app-v2.js', '/assets/v2.css'],
  });

  // 3. Before the v1 window reloads, opening Source Review (and ?retry= cache-busting) still hits v1 from cache!
  expect((await get('/assets/ReviewOverlay-v1.js', { mode: 'cors' }).response).status).toBe(200);
  expect((await get('/assets/ReviewOverlay-v1.js?retry=1797450000', { mode: 'cors' }).response).status).toBe(200);

  // 4. Once the window reloads onto v2, retired v1 ReviewOverlay chunk is cleaned up while v2 stays cached.
  await check(clients[0], 'v2');
  expect(await cache.match('/assets/ReviewOverlay-v1.js')).toBeUndefined();
  expect(await cache.match('/assets/ReviewOverlay-v2.js')).toBeDefined();
});
