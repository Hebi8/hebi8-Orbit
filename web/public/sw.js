// Public, content-addressed shell files only. Authenticated data stays with the application.
const SHELL_CACHE = 'orbit-shell-v1';
const UPDATE_MESSAGE = 'ORBIT_SHELL_UPDATED';
const RETIRED_ASSETS = '/.orbit-retired-assets';
const reported = new Map();
let refreshing;

function isPreviewURL(url) {
  return url.searchParams.getAll('preview').includes('1');
}

function shellAssets(html, entriesOnly = false) {
  const urls = new Set();
  for (const tag of html.matchAll(/<(script|link)\b[^>]*>/gi)) {
    if (entriesOnly && tag[1].toLowerCase() === 'link' && !/\srel\s*=\s*["']stylesheet["']/i.test(tag[0])) continue;
    const attr = tag[1].toLowerCase() === 'script' ? /\ssrc\s*=\s*["']([^"']+)["']/i : /\shref\s*=\s*["']([^"']+)["']/i;
    const value = tag[0].match(attr)?.[1];
    if (!value) continue;
    const url = new URL(value, self.location.origin);
    if (url.origin === self.location.origin && url.pathname.startsWith('/assets/') && !isPreviewURL(url)) {
      urls.add(url.href);
    }
  }
  return urls;
}

function isAsset(response) {
  // Older Hubs can still return the document for a missing hash.
  return response.status === 200 && !response.headers.get('Content-Type')?.includes('text/html');
}

function entryPaths(html) {
  return [...shellAssets(html, true)].map((url) => new URL(url).pathname).sort();
}

async function workbenchWindows() {
  const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  return windows.filter((client) => !isPreviewURL(new URL(client.url)));
}

async function checkShell(source, paths, refresh = false) {
  const cache = await caches.open(SHELL_CACHE);
  let shell = await cache.match('/');
  let broadcast = false;
  if (refresh) {
    broadcast = await refreshShell(cache, shell?.clone()).catch(() => false);
    shell = await cache.match('/');
  }
  if (!shell) return;
  const assets = entryPaths(await shell.text());
  const version = JSON.stringify(assets);
  reported.set(source.id, JSON.stringify(paths.sort()));
  if (reported.get(source.id) !== version) {
    if (!broadcast) source.postMessage({ type: UPDATE_MESSAGE, assets });
    return;
  }
  const retired = await cache.match(RETIRED_ASSETS);
  if (!retired) return;
  const pending = await retired.json();
  if (pending.version !== version) return;
  // Unknown windows may still be loading the old entry or using its lazy imports.
  const windows = await workbenchWindows();
  if (windows.some((client) => reported.get(client.id) !== version)) return;
  await Promise.all(pending.urls.map((url) => cache.delete(url)));
  await cache.delete(RETIRED_ASSETS);
}

self.addEventListener('message', (event) => {
  if (event.data?.type !== 'ORBIT_SHELL_CHECK' || !event.source || isPreviewURL(new URL(event.source.url))) return;
  event.waitUntil(checkShell(event.source, event.data.assets, event.data.refresh === true));
});

async function publishShell(cache, response, previous, openingClientId) {
  if (response.status !== 200) return;
  const html = await response.text();
  if (previous && html === await previous.text()) return;

  const assets = shellAssets(html);
  await Promise.all([...assets].map(async (url) => {
    if (await cache.match(url)) return;
    const asset = await fetch(url);
    if (!isAsset(asset)) throw new Error('Shell asset unavailable');
    await cache.put(url, asset);
  }));
  // Capture candidates before the new window can request any lazy chunks.
  const retired = previous && (await cache.keys()).map(({ url }) => url).filter((url) =>
    new URL(url).pathname.startsWith('/assets/') && !assets.has(url));
  // Commit the entry point last. Failed or interrupted transfers leave the old shell usable.
  await cache.put('/', new Response(html, {
    status: response.status,
    statusText: response.statusText,
    headers: response.headers,
  }));
  if (!previous) return;
  const entries = entryPaths(html);
  await cache.put(RETIRED_ASSETS, Response.json({ version: JSON.stringify(entries), urls: retired }));
  // The new document may not have installed its listener yet. Its own check
  // will compare the entry assets again once the application has started.
  if (openingClientId) await self.clients.get(openingClientId);
  for (const client of await workbenchWindows()) {
    client.postMessage({ type: UPDATE_MESSAGE, assets: entries });
  }
  return true;
}

function refreshShell(cache, previous, openingClientId) {
  if (!refreshing) {
    refreshing = fetch('/index.html', { cache: 'no-cache' })
      .then((response) => publishShell(cache, response, previous, openingClientId))
      .finally(() => { refreshing = undefined; });
  }
  return refreshing;
}

// The registering page is already loading. Warm the shell now for the very next launch.
self.addEventListener('install', (event) => {
  event.waitUntil(caches.open(SHELL_CACHE).then(async (cache) => {
    if (!await cache.match('/')) await refreshShell(cache);
    await self.skipWaiting?.();
  }));
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients?.claim?.() ?? Promise.resolve());
});

async function serve(request, asset, openingClientId) {
  const cache = await caches.open(SHELL_CACHE).catch(() => undefined);
  if (!cache) return { response: await fetch(request) };
  const pathname = asset ? new URL(request.url).pathname : '/';
  const cached = (await cache.match(asset ? request : '/')) ?? (asset ? await cache.match(pathname) : undefined);
  if (cached) {
    return { response: cached, update: asset ? undefined : refreshShell(cache, cached.clone(), openingClientId) };
  }
  const response = await fetch(request);
  if (asset) {
    return { response, update: isAsset(response) && cache.put(pathname, response.clone()) };
  }
  return { response, update: publishShell(cache, response.clone()) };
}

self.addEventListener('fetch', (event) => {
  const { request } = event;
  const url = new URL(request.url);
  if (request.method !== 'GET' || url.origin !== self.location.origin || isPreviewURL(url) ||
      /^\/(api|ws|git|arm)(\/|$)/.test(url.pathname) || url.pathname === '/sw.js') return;
  const asset = url.pathname.startsWith('/assets/');
  if (!asset && request.mode !== 'navigate' && url.pathname !== '/' && url.pathname !== '/index.html') return;

  const result = serve(request, asset, event.resultingClientId);
  event.respondWith(result.then(({ response }) => response));
  // A stale or uncached response is usable even when the background update fails.
  event.waitUntil(result.then(({ update }) => update).catch(() => {}));
});
