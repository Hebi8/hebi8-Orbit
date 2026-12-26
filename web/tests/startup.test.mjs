// @vitest-environment happy-dom
import { act, createElement as h, StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { App } from '../src/App';
import {
  api, detectAndRememberDesktopShell, getStoredClientToken, getStoredDevToken,
  readBootSnapshot, setStoredClientToken, setStoredDevToken,
} from '../src/lib/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { createPreviewApi } from '../src/preview/api';
import { composerDrafts } from '../src/lib/drafts';
import { readHebi8Main, readProjectTasks, readTimeline, saveBootSnapshot, saveHebi8Main, saveProjectTasks, saveTimeline } from '../src/lib/viewCache';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const key = 'orbit.bootSnapshot.v1';
const boot = {
  workspaceName: 'Fresh workspace', projects: [], machines: [], openInboxItems: [], activeTasks: [],
  paThreads: [], paState: {}, snapshotSeq: 42, setup: { needsOnboarding: false, currentMachineId: 'mac-node' },
};
const cached = {
  ...boot, workspaceName: 'Saved workspace', snapshotSeq: 999,
  setup: { needsOnboarding: true, currentMachineId: 'aux-node' },
};
const json = (body, status = 200) => new Response(JSON.stringify(body), { status });
let root, host, qc, sockets, http;
const render = async () => {
  await act(async () => root.render(h(StrictMode, null, h(QueryClientProvider, { client: qc }, h(App)))));
  await tick();
};
const tick = () => act(async () => vi.advanceTimersByTimeAsync(10));

function enterDesktop() {
  window.history.replaceState(null, '', '/?orbitDesktop=1&desktopHelper=4321#/');
  detectAndRememberDesktopShell();
}

beforeEach(() => {
  vi.useFakeTimers();
  window.history.replaceState(null, '', '/#/');
  store.setState({ localMachineId: 'hub-node', wsStatus: 'connecting', hubLatency: undefined, seenTasks: {}, toast: null });
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  sockets = [];
  vi.stubGlobal('WebSocket', class {
    static OPEN = 1;
    constructor(url) { sockets.push(url); }
    close() {}
  });
  http = vi.fn();
  vi.stubGlobal('fetch', http);
  vi.spyOn(api, 'createWSTicket').mockResolvedValue({ ticket: 'short-lived' });
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  composerDrafts.clear('hebi8');
  host.remove();
  localStorage.clear();
  sessionStorage.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

test.each(['client', 'dev'])('renders the %s snapshot without trusting its cursor, onboarding or identity', async (kind) => {
  if (kind === 'client') setStoredClientToken('client-test');
  else setStoredDevToken('dev-test');
  localStorage.setItem(key, JSON.stringify(cached));
  const pending = Promise.withResolvers();
  http.mockImplementation(async (url) => url === '/api/bootstrap' ? pending.promise : json({ ok: true }));
  await render();
  expect(host.querySelector('.host-row').textContent).toContain(cached.workspaceName);
  expect(host.querySelector('.app-stage')).not.toBeNull();
  expect(host.textContent).not.toContain('连接中');
  expect(location.hash).toBe('#/');
  expect(store.getState().localMachineId).toBe('hub-node');
  expect(api.createWSTicket).not.toHaveBeenCalled();
  expect(sockets).toEqual([]);
  expect(qc.getQueryData(['bootstrap'])).toBeUndefined();
  pending.resolve(json(boot));
  await tick();
  expect(location.hash).toBe('#/');
  expect(host.textContent).toContain(boot.workspaceName);
  expect(store.getState().localMachineId).toBe('mac-node');
  expect(sockets).toHaveLength(1);
  expect(sockets[0]).toContain('/ws/client?sinceSeq=42&ticket=short-lived');
  expect(JSON.parse(localStorage.getItem(key))).toMatchObject({
    __orbitSnapshotV2: 1,
    data: boot,
    hubSeq: 42,
    savedAt: expect.any(Number),
  });
});

test('requires credentials to display a saved workspace and clears it on logout and unauthorized responses', async () => {
  localStorage.setItem(key, JSON.stringify(cached));
  expect(readBootSnapshot()).toBeUndefined();
  setStoredClientToken('client-test');
  http.mockResolvedValueOnce(json({}));
  await api.logoutClient();
  expect(localStorage.getItem(key)).toBeNull();
  localStorage.setItem(key, JSON.stringify(cached));
  setStoredClientToken('');
  expect(localStorage.getItem(key)).toBeNull();
  setStoredDevToken('expired');
  localStorage.setItem(key, JSON.stringify(cached));
  http.mockResolvedValueOnce(json({}, 401));
  await render();
  expect(localStorage.getItem(key)).toBeNull();
  expect(host.querySelector('.auth-gate')).not.toBeNull();
  expect(http.mock.calls.map(([url]) => url)).toEqual(['/api/auth/logout', '/api/bootstrap']);
  expect(sockets).toEqual([]);
});

test.each([false, true])('desktop obtains a code before pairing UI, expired credential=%s', async (expired) => {
  enterDesktop();
  if (expired) setStoredDevToken('expired');
  const helper = 'http://127.0.0.1:4321/api/local-auth/handoff';
  const calls = [];
  const pending = Promise.withResolvers();
  http.mockImplementation(async (url, opts) => {
    const headers = new Headers(opts.headers);
    calls.push(url);
    if (url === helper) return pending.promise;
    if (url === '/api/auth/handoff/claim') return json({ clientToken: 'client-new', machineId: 'mac-node' });
    if (url === '/api/bootstrap') {
      return headers.get('Authorization') === 'Bearer client-new'
        ? json({ ...boot, setup: {} }) : json({}, 401);
    }
    return json({ ok: true });
  });
  await render();
  expect(calls).toEqual(expired ? ['/api/bootstrap', helper] : [helper]);
  expect(host.querySelector('.auth-gate')).toBeNull();
  const helperOpts = http.mock.calls.at(-1)[1];
  expect(helperOpts.method).toBe('POST');
  expect(helperOpts.headers['X-Orbit-Request']).toBe('1');
  expect(new Headers(helperOpts.headers).has('Authorization')).toBe(false);
  expect(new Headers(helperOpts.headers).has('X-Orbit-Dev-Token')).toBe(false);
  pending.resolve(json({ code: 'temporary' }));
  await tick();
  expect(calls.filter((u) => u === helper)).toHaveLength(1);
  expect(JSON.parse(http.mock.calls.find(([u]) => u === '/api/auth/handoff/claim')[1].body)).toEqual({ code: 'temporary' });
  expect(getStoredClientToken()).toBe('client-new');
  expect(getStoredDevToken()).toBe('');
  expect(store.getState().localMachineId).toBe('mac-node');
  expect(host.textContent).toContain(boot.workspaceName);
  expect(sockets).toHaveLength(1);
});

test('a rejected replacement token cannot cause a desktop authentication loop', async () => {
  enterDesktop();
  setStoredClientToken('expired');
  localStorage.setItem(key, JSON.stringify(cached));
  const handoff = vi.spyOn(api, 'requestDesktopAuthHandoff').mockResolvedValue({ code: 'once' });
  const claim = vi.spyOn(api, 'claimAuthHandoff').mockResolvedValue({ clientToken: 'rejected' });
  http.mockImplementation(async () => json({}, 401));
  await render();
  await act(async () => qc.refetchQueries({ queryKey: ['bootstrap'] }));
  await tick();
  expect(handoff).toHaveBeenCalledTimes(1);
  expect(claim).toHaveBeenCalledExactlyOnceWith('once');
  expect(localStorage.getItem(key)).toBeNull();
  expect(host.querySelector('.auth-gate')).not.toBeNull();
  expect(sockets).toEqual([]);
});

test('desktop download events offer a reveal action only for completed files', async () => {
  enterDesktop();
  setStoredClientToken('client-test');
  http.mockImplementation(async (url) => json(url === '/api/bootstrap' ? boot : { ok: true }));
  await render();
  const dispatch = (detail) => act(async () => {
    window.dispatchEvent(new CustomEvent('orbit:desktop-download', { detail }));
  });
  const file = { name: 'report (2).md', path: '/home/orbit/Downloads/report (2).md' };
  await dispatch({ ...file, phase: 'done' });
  expect(host.querySelector('.toast').textContent).toContain('已下载 report (2).md');
  await act(async () => host.querySelector('.toast-act').click());
  expect(http).toHaveBeenCalledWith('http://127.0.0.1:4321/api/local-downloads/reveal', expect.objectContaining({
    method: 'POST', body: JSON.stringify({ path: file.path }), credentials: 'omit',
  }));
  await dispatch({ ...file, phase: 'error', error: 'disk full' });
  expect(host.querySelector('.toast.err').textContent).toBe('下载失败：disk full');
  expect(host.querySelector('.toast-act')).toBeNull();
});

test('a rejected review chunk closes only the overlay and a later open retries the import', async () => {
  http.mockImplementation(async (url) => json(url === '/api/bootstrap' ? boot : { ok: true }));
  await render();
  const stage = host.querySelector('.app-stage');
  expect(stage).not.toBeNull();
  const open = async () => {
    await act(async () => store.getState().openReview('code', 'task', undefined, undefined, 'step'));
    await act(async () => vi.dynamicImportSettled());
    await tick();
  };
  const failedImport = vi.fn(async () => { throw new Error('Review chunk unavailable'); });
  vi.doMock('../src/windows/ReviewOverlay', failedImport);
  const preload = document.createElement('link');
  preload.rel = 'modulepreload';
  preload.href = '/assets/ReviewOverlay-fixture.js';
  let retryUrl;
  try {
    const report = vi.spyOn(console, 'error').mockImplementation(() => {});
    await open();
    report.mockRestore();
    expect(failedImport).toHaveBeenCalledTimes(1);
    expect(store.getState().review).toBeNull();
    expect(host.querySelector('.app-stage')).toBe(stage);
    expect(host.querySelector('.toast.err > span').textContent).toBe('载入审阅视图失败，请检查连接或刷新页面');
    expect(host.querySelector('.toast.err .toast-act').textContent).toBe('刷新');

    // WebKit retains the first failed module URL even after the connection recovers.
    document.head.appendChild(preload);
    retryUrl = `${preload.getAttribute('href')}?retry=${Date.now()}`;
    vi.doMock(retryUrl, () => ({
      ReviewOverlay: () => h('div', { role: 'dialog' }, 'Review loaded'),
    }));
    await open();
    expect(host.querySelector('[role="dialog"]').textContent).toBe('Review loaded');
    expect(host.querySelector('.app-stage')).toBe(stage);
    expect(sockets).toHaveLength(1);
  } finally {
    preload.remove();
    if (retryUrl) vi.doUnmock(retryUrl);
    vi.doUnmock('../src/windows/ReviewOverlay');
    await act(async () => store.getState().closeReview());
  }
});

test('native-only startup claims the handoff and offers download reveal without a helper port', async () => {
  const call = vi.fn(async () => ({ code: 'native-once' }));
  vi.stubGlobal('mygo', { call });
  http.mockImplementation(async (url) => {
    if (url === '/api/auth/handoff/claim') return json({ clientToken: 'client-new', machineId: 'mac-node' });
    return json(url === '/api/bootstrap' ? boot : {});
  });
  await render();
  expect(call).toHaveBeenCalledExactlyOnceWith('OrbitDesktop.RequestAuthHandoff');
  expect(getStoredClientToken()).toBe('client-new');
  const path = '/Users/orbit/Downloads/orbit.md';
  await act(async () => window.dispatchEvent(new CustomEvent('orbit:desktop-download', {
    detail: { phase: 'done', name: 'orbit.md', path },
  })));
  await act(async () => host.querySelector('.toast-act').click());
  expect(call).toHaveBeenLastCalledWith('OrbitDesktop.RevealDownload', path);
  expect(http.mock.calls.some(([url]) => url.startsWith('http://127.0.0.1:'))).toBe(false);
});

async function savedWorkbench() {
  setStoredClientToken('client-test');
  const source = createPreviewApi(Date.now());
  const main = await source.getHebi8Main();
  const timeline = await source.getTaskTimeline('hebi8');
  const raw = await source.getAttemptRaw(timeline.attempts[0].attemptId, 0);
  const projects = (await source.bootstrap()).projects.filter((p) => p.projectId === 'orbit');
  const tasks = await source.listProjectTasks('orbit');
  store.setState({ expandedProjects: { orbit: true } });
  saveBootSnapshot({ ...cached, projects });
  saveHebi8Main(main);
  saveProjectTasks('orbit', tasks);
  saveTimeline({ ...timeline, events: raw.events });
  composerDrafts.set('hebi8', { text: 'Offline draft', refIds: [] });
  window.history.replaceState(null, '', '/#/hebi8');
  return { main, timeline, raw, tasks, projects };
}

test.each(['network', '502', 'bootstrap-only'])('an online browser retains a read-only workspace on %s and recovers in place', async (failure) => {
  const { main, timeline, raw, tasks, projects } = await savedWorkbench();
  expect(navigator.onLine).toBe(true);
  let available = false;
  http.mockImplementation(async (url) => {
    if (!available && (failure !== 'bootstrap-only' || url === '/api/bootstrap')) {
      if (failure === 'network') throw new TypeError('Failed to fetch');
      return json({}, 502);
    }
    if (url === '/api/bootstrap') return json({ ...boot, projects });
    if (url === '/api/hebi8/main') return json(main);
    if (url.startsWith('/api/tasks/hebi8/timeline')) return json(timeline);
    if (url.startsWith('/api/attempts/')) return json(raw);
    if (url.startsWith('/api/projects/orbit/tasks')) return json({ tasks });
    return json({ ok: true, tasks: [], unavailable: [] });
  });
  await render();
  const textarea = host.querySelector('textarea');
  expect(textarea.value).toBe('Offline draft');
  await act(async () => vi.advanceTimersByTimeAsync(3500));
  expect(host.querySelector('.auth-gate')).toBeNull();
  expect(host.querySelector('.host-row').textContent).toContain(cached.workspaceName);
  expect(host.querySelector('.projects').textContent).toContain(tasks.find((t) => t.taskId === 'context').title);
  expect(host.textContent).toContain(timeline.task.goal);
  expect(host.textContent).toContain('两处工作可以接着看');
  expect(host.querySelector('textarea')).toBe(textarea);
  expect(textarea.disabled).toBe(false);
  expect(host.querySelector('.send-icon-btn').disabled).toBe(true);
  expect(store.getState().seenTasks.hebi8).toBeUndefined();
  expect(store.getState().localMachineId).toBe('hub-node');
  expect(host.textContent).toContain('INERTIAL COAST');
  expect(qc.getQueryData(['bootstrap'])).toBeUndefined();
  expect(sockets).toHaveLength(0);
  expect(api.createWSTicket).not.toHaveBeenCalled();
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(textarea, 'Edited offline');
    textarea.dispatchEvent(new Event('input', { bubbles: true }));
  });
  available = true;
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(host.querySelector('.host-row').textContent).toContain(boot.workspaceName);
  expect(host.querySelector('textarea').value).toBe('Edited offline');
  expect(host.querySelector('.send-icon-btn').disabled).toBe(false);
  expect(qc.getQueryData(['attempt-raw', timeline.attempts[0].attemptId])).toEqual(raw.events);
  expect(readTimeline('hebi8').events.some((e) => e.kind === 'acp.message_batch')).toBe(true);
  expect(store.getState().seenTasks.hebi8).toBeDefined();
  expect(sockets).toHaveLength(1);
  expect(sockets[0]).toContain('/ws/client?sinceSeq=42');
});

test.each(['/api/bootstrap', '/api/hebi8/main', '/api/tasks/hebi8/timeline', '/api/projects/orbit/tasks'])(
  '401 from %s clears all saved views and opens pairing, even when other reads are pending',
  async (path) => {
    const { main, tasks } = await savedWorkbench();
    const waiting = Promise.withResolvers();
    http.mockImplementation(async (url) => {
      if (url.startsWith(path)) return json({}, 401);
      await waiting.promise;
      if (url === '/api/bootstrap') return json(boot);
      if (url === '/api/hebi8/main') return json(main);
      if (url.startsWith('/api/projects/')) return json({ tasks });
      return json({ tasks: [], events: [] });
    });
    await render();
    await tick();
    expect(host.querySelector('.auth-gate')).not.toBeNull();
    expect(host.querySelector('.app-stage')).toBeNull();
    waiting.resolve();
    await tick();
    expect(host.querySelector('.auth-gate')).not.toBeNull();
    expect(readBootSnapshot()).toBeUndefined();
    expect(readTimeline('hebi8')).toBeUndefined();
    expect(readHebi8Main()).toBeUndefined();
    expect(readProjectTasks()).toEqual({});
    expect(sockets).toHaveLength(0);
  },
);

test('an expired project read cannot strand a successful desktop handoff at the pairing screen', async () => {
  await savedWorkbench();
  enterDesktop();
  const handoff = Promise.withResolvers();
  const request = vi.spyOn(api, 'requestDesktopAuthHandoff').mockReturnValue(handoff.promise);
  vi.spyOn(api, 'claimAuthHandoff').mockResolvedValue({ clientToken: 'replacement', machineId: 'mac-node' });
  http.mockImplementation(async (url, opts) => {
    if (new Headers(opts.headers).get('Authorization') !== 'Bearer replacement') return json({}, 401);
    if (url === '/api/bootstrap') return json(boot);
    return json({ ok: true, tasks: [], unavailable: [] });
  });
  await render();
  expect(request).toHaveBeenCalledOnce();
  handoff.resolve({ code: 'temporary' });
  await tick();
  await tick();
  expect(host.querySelector('.auth-gate')).toBeNull();
  expect(host.querySelector('.host-row').textContent).toContain(boot.workspaceName);
  expect(sockets).toHaveLength(1);
});
