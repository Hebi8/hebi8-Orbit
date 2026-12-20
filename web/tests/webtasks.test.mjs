// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { WebTasksPage } from '../src/pages/WebTasksPage';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { parseHash, paths } from '../src/lib/router';
import { apiFetch } from '../src/lib/api';

vi.mock('../src/lib/api', async (importOriginal) => ({ ...(await importOriginal()), apiFetch: vi.fn() }));
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
let host, root, client, requests;
const get = (s) => host.querySelector(s);
const button = (label) =>
  Array.from(host.querySelectorAll('button')).find((b) => b.textContent.trim() === label);
const tick = async (fn) =>
  act(async () => {
    if (fn) fn();
    await vi.advanceTimersByTimeAsync(20);
  });
const click = (el) => tick(() => el.click());
const card = { id: 'proof', text: '读取公开样例', auto: true, actionable: true };
const task = {
  id: 'test',
  version: 3,
  machineId: 'b',
  origin: 'a',
  policy: 'manual',
  phase: 'waiting',
  events: [],
  archive: 'pending',
  prompt: 'sample',
  createdAt: 100,
  updatedAt: 101,
  card,
  bound: true,
  fixture: true,
};
const render = async (id) => {
  await tick(() => root.render(h(QueryClientProvider, { client }, h(WebTasksPage, { id }))));
  await tick();
};
beforeEach(() => {
  vi.useFakeTimers();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  requests = [];
  store.setState({ curfewActive: false, previewPhase: null, wsStatus: 'live', hubLatency: 10 });
  apiFetch.mockImplementation(async (path, options) => {
    expect(path).toBe('/api/webtasks');
    if (!options?.json) return { machines: ['a', 'b'], tasks: [task] };
    requests.push(options.json);
    if (options.json.op === 'preview')
      return {
        ticket: 'ticket',
        machineId: options.json.machineId,
        characters: 42,
        scope: 'demo',
        rev: 9,
        archive: true,
        fixture: true,
        reviewer: false,
      };
    return task;
  });
});
afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  vi.resetAllMocks();
  vi.useRealTimers();
});
test('web task navigation is stable on mobile and desktop', () => {
  expect(parseHash(paths.webtasks('abc'))).toEqual({ name: 'webtasks', id: 'abc' });
});
test('the preview is machine-specific, all requires a separate confirmation', async () => {
  await render();
  const field = get('textarea');
  await tick(() => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(field, 'demo prompt');
    field.dispatchEvent(new Event('input', { bubbles: true }));
  });
  await click(button('核对账号和开场'));
  expect(requests[0]).toEqual({ op: 'preview', machineId: 'a', inject: true });
  await click(get('[aria-label="权限模式"]'));
  await click(button('本任务全同意'));
  expect(button('运行演示').disabled).toBe(true);
  await click(get('input[type="checkbox"]'));
  expect(button('运行演示').disabled).toBe(false);
  await click(get('[aria-label="执行设备"]'));
  await click(button('b'));
  expect(get('.wt-proof')).toBeNull();
  expect(get('input[type="checkbox"]').checked).toBe(false);
  expect(button('发送任务').disabled).toBe(true);
});
test('a remote decision carries the displayed card and generation, even when the owner differs', async () => {
  await render('test');
  await click(button('允许一次'));
  expect(requests).toEqual([{ id: 'test', op: 'allow', cardId: 'proof', version: 3 }]);
});
test('a native-only card cannot be actioned in Orbit', async () => {
  apiFetch.mockResolvedValue({ machines: ['a'], tasks: [{ ...task, card: { ...card, actionable: false } }] });
  await render('test');
  expect(button('允许一次')).toBeUndefined();
  expect(button('拒绝')).toBeUndefined();
  expect(host.textContent).toContain('原生界面');
});
