import { isPreview } from '../preview/mode';
import { toast } from '../store/useWorkbenchStore';

function currentEntryAssets(): string[] {
  return [...document.querySelectorAll<HTMLScriptElement | HTMLLinkElement>('script[src], link[rel="stylesheet"][href]')]
    .map((el) => new URL('src' in el ? el.src : el.href))
    .filter((url) => url.origin === location.origin && url.pathname.startsWith('/assets/'))
    .map((url) => url.pathname).sort();
}

export function recheckAppShell() {
  if (isPreview || !['http:', 'https:'].includes(window.location.protocol) || !('serviceWorker' in navigator)) return;
  navigator.serviceWorker.controller?.postMessage({
    type: 'ORBIT_SHELL_CHECK',
    assets: currentEntryAssets(),
    refresh: true,
  });
}

export function registerAppShell() {
  if (isPreview || !['http:', 'https:'].includes(window.location.protocol) || !('serviceWorker' in navigator)) return;
  const workers = navigator.serviceWorker;
  const assets = currentEntryAssets();
  const check = (worker: ServiceWorker | null) => worker?.postMessage({ type: 'ORBIT_SHELL_CHECK', assets });
  const notified = new Set<string>();
  workers.addEventListener('message', ({ data }) => {
    if (data?.type !== 'ORBIT_SHELL_UPDATED') return;
    const version = JSON.stringify(data.assets);
    if (notified.has(version)) return;
    notified.add(version);
    toast('工作台界面已更新', 'info', { label: '刷新', onClick: () => window.location.reload() });
  });
  workers.startMessages?.();
  workers.addEventListener('controllerchange', () => check(workers.controller));
  check(workers.controller);
  // A WebView without worker storage can still load the app directly.
  void workers.register('/sw.js', { updateViaCache: 'none' }).then(async (registration) => {
    const active = registration.active ?? (await workers.ready).active;
    if (active !== workers.controller) check(active);
  }).catch(() => {});
}
