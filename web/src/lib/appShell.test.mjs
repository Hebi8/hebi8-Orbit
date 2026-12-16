// @vitest-environment happy-dom
import { afterEach, expect, test, vi } from 'vitest';
import { registerAppShell } from './appShell';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

const mode = vi.hoisted(() => ({ isPreview: false, workspaceKey: (key) => key }));
vi.mock('../preview/mode', () => mode);

afterEach(() => {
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
  const serviceWorker = { register: vi.fn().mockResolvedValue({}), addEventListener: vi.fn() };
  vi.stubGlobal('navigator', { serviceWorker });
  const reload = vi.spyOn(window.location, 'reload').mockImplementation(() => {});
  registerAppShell();
  expect(serviceWorker.register).toHaveBeenCalledExactlyOnceWith('/sw.js');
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
