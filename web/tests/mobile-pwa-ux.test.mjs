// @vitest-environment happy-dom
import { existsSync, readFileSync } from 'node:fs';
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { App } from '../src/App';
import { api } from '../src/lib/api';
import { navigate, paths } from '../src/lib/router';
import { installPreview } from '../src/preview';
import { applyThemeToDocument, useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { forbidNetwork } from './support/noNetwork.mjs';

vi.hoisted(() => history.replaceState(null, '', '/?preview=1#/'));
forbidNetwork();
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const live = { ...api };
let root, host, client;

const tick = (ms = 20) => act(async () => vi.advanceTimersByTimeAsync(ms));
const click = (el) => act(async () => el.click());
const go = async (hash) => {
  await act(async () => {
    navigate(hash);
    window.dispatchEvent(new Event('hashchange'));
  });
  await tick(30);
};

beforeEach(async () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  history.replaceState(null, '', '/?preview=1#/');
  installPreview();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, networkMode: 'always' } } });
  store.setState({
    curfewActive: false,
    previewPhase: null,
    wsStatus: 'live',
    review: null,
    mobileNavOpen: false,
    mobileDockOpen: false,
  });
});

afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  document.querySelectorAll('.mobile-sheet-scrim, meta[name="theme-color"]').forEach((el) => el.remove());
  localStorage.clear();
  Object.assign(api, live);
  vi.restoreAllMocks();
  vi.useRealTimers();
});

test('PWA standalone manifest, iOS tags, icons, and dynamic theme-color stay synchronized', () => {
  const indexHtml = readFileSync('index.html', 'utf8');
  expect(indexHtml).toContain('rel="manifest" href="/manifest.webmanifest"');
  expect(indexHtml).toContain('name="apple-mobile-web-app-capable" content="yes"');
  expect(indexHtml).toContain('rel="apple-touch-icon"');
  expect(indexHtml).toContain('name="theme-color" content="#10141c"');

  const manifest = JSON.parse(readFileSync('public/manifest.webmanifest', 'utf8'));
  expect(manifest.display).toBe('standalone');
  expect(manifest.start_url).toBe('/');
  expect(manifest.icons.map((i) => i.src)).toEqual(['/favicon.svg', '/icon-192.png', '/icon-512.png']);
  expect(existsSync('public/apple-touch-icon.png')).toBe(true);
  expect(existsSync('public/icon-192.png')).toBe(true);
  expect(existsSync('public/icon-512.png')).toBe(true);

  const meta = document.createElement('meta');
  meta.setAttribute('name', 'theme-color');
  meta.setAttribute('content', '#10141c');
  document.head.appendChild(meta);

  applyThemeToDocument('light');
  expect(meta.getAttribute('content')).toBe('#f5f7fa');
  applyThemeToDocument('dark');
  expect(meta.getAttribute('content')).toBe('#10141c');
});

test('mobile stack navigation hides primary tabs on subpages, opens slide-over drawer, and navigates back', async () => {
  await act(async () => root.render(h(QueryClientProvider, { client }, h(App))));
  await tick(40);

  const appEl = () => host.querySelector('.app');
  expect(appEl().classList.contains('is-mobile-subpage')).toBe(false);

  // Open mobile slide-over workspace drawer from top-level header
  await click(host.querySelector('.mobile-nav-btn'));
  expect(store.getState().mobileNavOpen).toBe(true);
  expect(host.querySelector('.side.mobile-open')).not.toBeNull();

  // Navigating to a session auto-closes the drawer and marks the shell as a mobile subpage
  await go(paths.session('lunar'));
  expect(store.getState().mobileNavOpen).toBe(false);
  expect(appEl().classList.contains('is-mobile-subpage')).toBe(true);

  // Session header provides mobile back button and on-demand metadata toggle
  const metaToggle = host.querySelector('.topbar-meta-toggle');
  expect(metaToggle).not.toBeNull();
  expect(host.querySelector('.thead-session').classList.contains('is-mobile-meta-open')).toBe(false);
  await click(metaToggle);
  expect(host.querySelector('.thead-session').classList.contains('is-mobile-meta-open')).toBe(true);

  // Tapping mobile back returns cleanly to Home and restores top-level tab mode
  await act(async () => {
    host.querySelector('.mobile-back-btn').click();
    window.dispatchEvent(new Event('hashchange'));
  });
  await tick(20);
  expect(location.hash).toBe('#/');
  expect(appEl().classList.contains('is-mobile-subpage')).toBe(false);
});

test('mobile compact composer tune trigger opens runtime bottom sheet and updates overrides', async () => {
  history.replaceState(null, '', '/?preview=1#/t/lunar');
  window.dispatchEvent(new Event('hashchange'));
  await act(async () => root.render(h(QueryClientProvider, { client }, h(App))));
  await tick(50);

  const tuneBtn = host.querySelector('.composer-mobile-tune');
  expect(tuneBtn).not.toBeNull();
  await click(tuneBtn);

  const sheet = document.body.querySelector('.mobile-sheet');
  expect(sheet).not.toBeNull();
  expect(sheet.textContent).toContain('运行与上下文');
  expect(sheet.textContent).toContain('当前对话上下文');
  expect(sheet.textContent).toContain('5 小时额度');

  // Switch permission to a YOLO/full-bypass option if present and verify warning highlight on tune trigger
  const yoloPill = [...sheet.querySelectorAll('.mobile-sheet-pill.is-yolo')].at(-1);
  if (yoloPill) {
    await click(yoloPill);
    expect(host.querySelector('.composer-mobile-tune').classList.contains('is-yolo')).toBe(true);
  }

  await click(sheet.querySelector('[aria-label="关闭会话配置"]'));
  expect(document.body.querySelector('.mobile-sheet')).toBeNull();
});
