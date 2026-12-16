// Public, content-addressed shell files only. Authenticated data stays with the application.
const SHELL_CACHE = 'orbit-shell-v1';
const UPDATE_MESSAGE = 'ORBIT_SHELL_UPDATED';
let refreshing;

function isPreviewURL(url) {
  return url.searchParams.getAll('preview').includes('1');
}

function shellAssets(html) {
  const urls = new Set();
  for (const tag of html.matchAll(/<(script|link)\b[^>]*>/gi)) {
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
  // A missing hash on a newer Hub can return the SPA fallback with status 200.
  return response.status === 200 && !response.headers.get('Content-Type')?.includes('text/html');
}

async function publishShell(cache, response, previous, openingClientId) {
  if (response.status !== 200) return;
  const html = await response.clone().text();
  if (previous && html === await previous.text()) return;

  const assets = shellAssets(html);
  await Promise.all([...assets].map(async (url) => {
    if (await cache.match(url)) return;
    const asset = await fetch(url);
    if (!isAsset(asset)) throw new Error('Shell asset unavailable');
    await cache.put(url, asset);
  }));
  // Commit the entry point last. Failed or interrupted transfers leave the old shell usable.
  await cache.put('/', response);
  if (!previous) return;
  // Fast revalidation can finish while matchAll still sees only the outgoing
  // document. Wait for the new window before retiring its assets and notifying it.
  if (openingClientId) await self.clients.get(openingClientId);
  const keys = await cache.keys();
  await Promise.all(keys.filter(({ url }) =>
    new URL(url).pathname.startsWith('/assets/') && !assets.has(url),
  ).map((request) => cache.delete(request)));
  const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  for (const client of windows) {
    if (!isPreviewURL(new URL(client.url))) client.postMessage({ type: UPDATE_MESSAGE });
  }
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
  }));
});

async function serve(request, asset, openingClientId) {
  const cache = await caches.open(SHELL_CACHE).catch(() => undefined);
  if (!cache) return { response: await fetch(request) };
  const cached = await cache.match(asset ? request : '/');
  if (cached) {
    return { response: cached, update: asset ? undefined : refreshShell(cache, cached.clone(), openingClientId) };
  }
  const response = await fetch(request);
  if (asset) {
    return { response, update: isAsset(response) && cache.put(request, response.clone()) };
  }
  return { response, update: publishShell(cache, response.clone()) };
}

self.addEventListener('fetch', (event) => {
  const { request } = event;
  const url = new URL(request.url);
  if (request.method !== 'GET' || url.origin !== self.location.origin || isPreviewURL(url) ||
      /^\/(api|ws|git)(\/|$)/.test(url.pathname) || url.pathname === '/sw.js') return;
  const asset = url.pathname.startsWith('/assets/');
  if (!asset && request.mode !== 'navigate' && url.pathname !== '/' && url.pathname !== '/index.html') return;

  const result = serve(request, asset, event.resultingClientId);
  event.respondWith(result.then(({ response }) => response));
  // A stale or uncached response is usable even when the background update fails.
  event.waitUntil(result.then(({ update }) => update).catch(() => {}));
});
