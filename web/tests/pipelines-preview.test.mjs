// @vitest-environment happy-dom
import { act, createElement as h, Fragment, StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { App } from '../src/App';
import { api } from '../src/lib/api';
import { isPreview } from '../src/preview/mode';
import { installPreview, PreviewSwitcher } from '../src/preview';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

vi.hoisted(() => history.replaceState(null, '', '/?preview=1#/pipelines'));
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const transport = { ...api };
let root, host, client, network, sockets;
const get = (sel) => host.querySelector(sel);
const click = async (item) => {
  await act(async () => {
    item.click();
    if (item.getAttribute('role') === 'tab') window.dispatchEvent(new Event('hashchange'));
  });
  await act(async () => vi.advanceTimersByTimeAsync(10));
};

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  network = vi.fn(async () => { throw new Error('unexpected network request'); });
  sockets = vi.fn();
  vi.stubGlobal('fetch', network);
  vi.stubGlobal('WebSocket', sockets);
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, networkMode: 'always' } } });
  store.setState({ sidebarCollapsed: false, review: null, curfewActive: false, hubMigration: null });
});

afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  Object.assign(api, transport);
});

for (const phase of ['', 'coasting', 'umbra']) {
  test.each(['listeners', 'backplane'])(`preview ${phase || 'default'} · %s has no live transports across both routes`, async (face) => {
    const back = face === 'backplane';
    const url = '/?preview=1' + (phase ? '&phase=' + phase : '') + '#/pipelines' + (back ? '?view=backplane' : '');
    history.replaceState(null, '', url);
    expect(isPreview).toBe(true);
    installPreview();
    await act(async () => root.render(h(StrictMode, null, h(QueryClientProvider, { client },
      h(Fragment, null, h(App), h(PreviewSwitcher))))));
    await act(async () => vi.advanceTimersByTimeAsync(10));
    await act(async () => vi.advanceTimersByTimeAsync(50));
    expect(get('[role=tab][aria-selected=true]').textContent).toBe(back ? '背部管道' : '监听条件');
    expect(get('.quick .on').textContent).toBe('管道');
    expect(get('.mtabs .on, select')).toBeNull();
    expect(get('#pipe-armed')).not.toBeNull();
    if (back) {
      await click(get('#tab-listeners'));
      await act(async () => vi.advanceTimersByTimeAsync(10));
    }
    await click(get('[aria-label="RSS Orbit 发布记录"]'));
    const poll = [...host.querySelectorAll('button')].find((b) => b.textContent === '立即抓取');
    expect(poll.disabled).toBe(!!phase);
    await click(poll);
    await click(get('#tab-backplane'));
    await click(get('#panel-backplane [aria-label="个人 ADE 视觉与无感漫游"]'));
    await click([...host.querySelectorAll('button')].find((b) => b.textContent.includes('查看未读直达')));
    expect(get('.pipe-peek').textContent).toContain('未读总量 23');
    await act(async () => vi.advanceTimersByTimeAsync(65_000));
    expect(get('#pipe-armed').textContent).toContain('门 A');
    if (phase === 'coasting') expect(get('.pipe-toolbar').textContent).toContain('上次更新');
    if (phase === 'umbra') await expect(api.deleteBusWebhook('build')).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
    await expect(api.requestDesktopAuthHandoff()).rejects.toThrow();
    await expect(api.createWSTicket()).rejects.toThrow();
    await expect(api.getRyugiArtifactContent('lunar', 'doc')).rejects.toThrow();
    expect(network).not.toHaveBeenCalled();
    expect(sockets).not.toHaveBeenCalled();
  });
}
