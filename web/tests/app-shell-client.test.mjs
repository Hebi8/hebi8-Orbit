// @vitest-environment happy-dom
import { afterEach, expect, test, vi } from 'vitest';
import { recheckAppShell, registerAppShell } from '../src/lib/appShell';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';

const mode = vi.hoisted(() => ({ isPreview: false, workspaceKey: (key) => key }));
vi.mock('../src/preview/mode', () => mode);

afterEach(() => {
  useWorkbenchStore.setState({ toast: null });
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  mode.isPreview = false;
});

test('never registers in preview, unsupported browsers or local file pages', () => {
  const serviceWorker = { register: vi.fn(), addEventListener: vi.fn() };
  vi.stubGlobal('navigator', {});
  registerAppShell();
  vi.stubGlobal('navigator', { serviceWorker });
  mode.isPreview = true;
  registerAppShell();
  mode.isPreview = false;
  vi.stubGlobal('window', { location: { protocol: 'file:' } });
  registerAppShell();
  expect(serviceWorker.register).not.toHaveBeenCalled();
  expect(serviceWorker.addEventListener).not.toHaveBeenCalled();
});

test('shell notification offers a manual reload only', () => {
  const serviceWorker = { register: vi.fn().mockResolvedValue({ active: null }), ready: Promise.resolve({ active: null }), addEventListener: vi.fn() };
  vi.stubGlobal('navigator', { serviceWorker });
  const reload = vi.spyOn(window.location, 'reload').mockImplementation(() => {});
  registerAppShell();
  expect(serviceWorker.register).toHaveBeenCalledExactlyOnceWith('/sw.js', { updateViaCache: 'none' });
  const onMessage = serviceWorker.addEventListener.mock.calls[0][1];
  onMessage({ data: { type: 'OTHER' } });
  expect(useWorkbenchStore.getState().toast).toBeNull();
  onMessage({ data: { type: 'ORBIT_SHELL_UPDATED' } });
  const { text, action } = useWorkbenchStore.getState().toast;
  expect(text).toBe('工作台界面已更新');
  expect(action.label).toBe('刷新');
  expect(reload).not.toHaveBeenCalled();
  action.onClick();
  expect(reload).toHaveBeenCalledOnce();
});

test('checks current and replacement workers after installing the listener and deduplicates by generation', async () => {
  const head = document.createElement('div');
  head.innerHTML = `
    <script src="/assets/app-v1.js"></script>
    <link rel="stylesheet" href="/assets/v1.css">
    <link rel="modulepreload" href="/assets/shared.js">
    <script src="https://external.example/assets/other.js"></script>
    <script src="/other.js"></script>`;
  vi.spyOn(document, 'querySelectorAll').mockImplementation((selector) => head.querySelectorAll(selector));
  const active = { postMessage: vi.fn() };
  const listeners = {};
  const serviceWorker = {
    controller: { postMessage: vi.fn() },
    register: vi.fn().mockResolvedValue({ active }),
    addEventListener: (type, cb) => { listeners[type] = cb; },
    startMessages: vi.fn(() => expect(listeners.message).toBeDefined()),
  };
  vi.stubGlobal('navigator', { serviceWorker });
  registerAppShell();
  await Promise.resolve();
  expect(serviceWorker.startMessages).toHaveBeenCalledOnce();
  const request = { type: 'ORBIT_SHELL_CHECK', assets: ['/assets/app-v1.js', '/assets/v1.css'] };
  expect(serviceWorker.controller.postMessage).toHaveBeenCalledWith(request);
  expect(active.postMessage).toHaveBeenCalledWith(request);
  serviceWorker.controller = { postMessage: vi.fn() };
  listeners.controllerchange();
  expect(serviceWorker.controller.postMessage).toHaveBeenCalledWith(request);
  const notify = (version) => listeners.message({ data: { type: 'ORBIT_SHELL_UPDATED', assets: ['/assets/app-' + version + '.js'] } });
  notify('v2');
  const first = useWorkbenchStore.getState().toast;
  notify('v2');
  expect(useWorkbenchStore.getState().toast).toBe(first);
  notify('v3');
  expect(useWorkbenchStore.getState().toast.id).not.toBe(first.id);
});

test('the first uncontrolled document checks the worker when it becomes active', async () => {
  const ready = Promise.withResolvers();
  const active = { postMessage: vi.fn() };
  vi.stubGlobal('navigator', { serviceWorker: {
    controller: null, addEventListener: vi.fn(), ready: ready.promise,
    register: vi.fn().mockResolvedValue({ active: null }),
  } });
  registerAppShell();
  await Promise.resolve();
  ready.resolve({ active });
  await Promise.resolve();
  expect(active.postMessage).toHaveBeenCalledExactlyOnceWith({ type: 'ORBIT_SHELL_CHECK', assets: [] });
});

test('recheckAppShell asks the controlling worker to refresh and verify current entry assets', () => {
  const head = document.createElement('div');
  head.innerHTML = `<script src="/assets/app-v1.js"></script><link rel="prefetch" href="/assets/ReviewOverlay-v1.js"><link rel="stylesheet" href="/assets/v1.css">`;
  vi.spyOn(document, 'querySelectorAll').mockImplementation((selector) => head.querySelectorAll(selector));
  const controller = { postMessage: vi.fn() };
  vi.stubGlobal('navigator', { serviceWorker: { controller } });
  recheckAppShell();
  expect(controller.postMessage).toHaveBeenCalledExactlyOnceWith({
    type: 'ORBIT_SHELL_CHECK',
    assets: ['/assets/app-v1.js', '/assets/v1.css'],
    refresh: true,
  });
});
