// @vitest-environment happy-dom
import { act, createElement, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { DirBrowseModal } from '../src/components/DirBrowseModal';
import { api, ApiError } from '../src/lib/api';
import { activeBrowseRoot, browseRoots, candidateBrowseRoot } from '../src/lib/browseRoots';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

const home = '/home/orbit';
const denied = new ApiError(403, 'ERR_PATH_OUTSIDE_ROOT', 'outside');
const list = (path, machineId = 'mac-node', entries = []) => ({ path, machineId, entries, homePath: home });
const entry = { path: '/data/repos', name: 'repos', isGitRepo: true, branch: 'master' };
const machine = (id, roots) => ({ machineId: id, displayName: id, os: 'linux', status: 'online', transportMode: 'remote_ws', allowedRoots: roots });
let host, root, client, dirs, machines, patch, confirm;
const get = (selector) => host.querySelector(selector);
const input = () => get('.cdx-path-in');
const click = (selector) => act(async () => get(selector).click());
const type = async (value) => {
  if (!input()) await click('[aria-label="编辑路径"]');
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input(), value);
    input().dispatchEvent(new Event('input', { bubbles: true }));
  });
};
const key = (el, name, composing = false) => act(async () => {
  el.dispatchEvent(new KeyboardEvent('keydown', { key: name, bubbles: true, cancelable: true, isComposing: composing }));
});

beforeEach(() => {
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient();
  dirs = vi.spyOn(api, 'listMachineDirs');
  machines = vi.spyOn(api, 'listMachines');
  patch = vi.spyOn(api, 'updateMachine');
  confirm = vi.fn();
  store.setState({ curfewActive: false, previewPhase: null });
});

afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  vi.restoreAllMocks();
});

async function render(allowedRoots = [], initialPath, os = 'linux') {
  const opening = [{ ...machine('mac-node', allowedRoots), os }, machine('aux-node', ['/data'])];
  client.setQueryData(['bootstrap'], { machines: opening, workspaceName: 'Test' });
  function Modal() {
    const [open, setOpen] = useState(true);
    return createElement(DirBrowseModal, {
      machines: opening, initialPath, open, onClose: () => setOpen(false), onConfirm: confirm,
    });
  }
  await act(async () => root.render(createElement(QueryClientProvider, { client }, createElement(Modal))));
}

test('root normalization follows the remote platform, without granting volumes or inventing home', () => {
  expect(browseRoots([], home, false, '/data/repos/demo')).toEqual(['~', '/data/repos/demo']);
  expect(browseRoots(['/data/', '/data/.', '/data/repos'], home, false)).toEqual(['/data', '/data/repos']);
  expect(browseRoots(['~', home, '~/work', '/data/'], home, false, '/data')).toEqual(['~', home + '/work', '/data']);
  expect(activeBrowseRoot(['~', '/data', '/data/repos'], '/data/repos2', home, false)).toBe('/data');
  expect(candidateBrowseRoot('work/../writing', home, false)).toBe(home + '/writing');
  expect(candidateBrowseRoot('~/../example', home, false)).toBe('/home/example');
  expect(candidateBrowseRoot('~/draft', '', false)).toBe('');
  expect(candidateBrowseRoot('/data/..', home, false)).toBe('');
  const winHome = 'C:\\Users\\orbit';
  expect(candidateBrowseRoot('~\\notes/../draft', winHome, true)).toBe(winHome + '\\draft');
  expect(candidateBrowseRoot('D:/data\\repos//./demo', winHome, true)).toBe('D:\\data\\repos\\demo');
  expect(candidateBrowseRoot('D:\\data\\..', winHome, true)).toBe('');
  expect(candidateBrowseRoot('D:relative', winHome, true)).toBe('');
  expect(candidateBrowseRoot('\\\\aux-node\\share\\demo', '', true)).toBe('\\\\aux-node\\share\\demo');
  expect(browseRoots(['D:/Data', 'd:\\data\\', winHome, '~'], winHome, true)).toEqual(['D:\\Data', winHome]);
  expect(activeBrowseRoot(['D:\\data', 'D:\\data\\repos'], 'd:\\Data\\Repos\\demo', winHome, true)).toBe('D:\\data\\repos');
});

test('longest segment root wins, switching clears the selection and only server parents can be entered', async () => {
  dirs.mockResolvedValueOnce(list('/data/repos/demo')).mockResolvedValueOnce(list('/data', 'mac-node', [entry]))
    .mockResolvedValueOnce(list(home));
  await render(['~', home, '/data', '/data/repos', '/data/']);
  expect([...host.querySelectorAll('.cdx-root')].map((e) => e.textContent)).toEqual(['~', '/data', '/data/repos']);
  expect(get('.cdx-root[aria-pressed=true]').textContent).toBe('/data/repos');
  await click('.cdx-root:nth-child(2)');
  expect(get('.cdx-up-btn').disabled).toBe(true);
  await key(window, 'Backspace');
  expect(dirs).toHaveBeenCalledTimes(2);
  await click('.cdx-row-main');
  expect(get('.cdx-foot-path').textContent).toBe(entry.path);
  get('.cdx-list').scrollTop = 90;
  await click('.cdx-root');
  expect(get('.cdx-list').scrollTop).toBe(0);
  expect(get('.cdx-foot-path').textContent).toBe('~');
  expect(dirs.mock.calls).toEqual([['mac-node', undefined], ['mac-node', '/data'], ['mac-node', '~']]);
  await click('[data-cdx-confirm]');
  expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ absPath: home }));
});

test.each(['mouse', 'keyboard'])('directory selection has the same result using %s', async (method) => {
  dirs.mockResolvedValueOnce(list('/data', 'mac-node', [entry]));
  await render(['/data']);
  expect(get('.cdx-roots')).toBeNull();
  if (method === 'mouse') await click('.cdx-row-main');
  else await key(window, 'ArrowDown');
  await click('[data-cdx-confirm]');
  expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ absPath: entry.path, isGit: true }));
});

test.each(['Enter', 'confirm', 'initial'])('a denied %s path grants exactly that directory, then awaits confirmation', async (via) => {
  const raw = '/data/repos//other/../demo';
  const canonical = '/data/repos/demo';
  const allowedRoots = via === 'Enter' ? ['~', canonical] : ['/other', '/data2', canonical];
  if (via !== 'initial') dirs.mockResolvedValueOnce(list(home));
  dirs.mockRejectedValueOnce(denied).mockResolvedValueOnce(list(canonical));
  machines.mockResolvedValue([machine('mac-node', via === 'Enter' ? [] : ['/other/', '/data2', '/other'])]);
  const result = [machine('mac-node', allowedRoots)];
  patch.mockResolvedValue({ machines: result });
  await render([], via === 'initial' ? raw : undefined);
  if (via !== 'initial') {
    await type(raw);
    if (via === 'Enter') {
      await key(input(), 'Enter', true);
      expect(dirs).toHaveBeenCalledTimes(1);
      await key(input(), 'Enter');
    } else await click('[data-cdx-confirm]');
  }
  expect(input().value).toBe(raw);
  expect(get('.cdx-grant button').textContent).toBe('允许访问 /data/repos/demo 并继续');
  expect(patch).not.toHaveBeenCalled();
  await click('.cdx-grant button');
  expect(machines).toHaveBeenCalledTimes(1);
  expect(patch.mock.calls).toEqual([['mac-node', { allowedRoots }]]);
  expect(dirs.mock.calls.filter(([, path]) => path)).toEqual([['mac-node', raw], ['mac-node', raw]]);
  expect(dirs.mock.invocationCallOrder.at(-2)).toBeLessThan(patch.mock.invocationCallOrder[0]);
  expect(patch.mock.invocationCallOrder[0]).toBeLessThan(dirs.mock.invocationCallOrder.at(-1));
  expect(confirm).not.toHaveBeenCalled();
  expect(client.getQueryData(['machines'])).toEqual(result);
  expect(client.getQueryData(['bootstrap'])).toEqual({ workspaceName: 'Test', machines: result });
  expect(get('.cdx-foot-path').textContent).toBe(canonical);
  await click('[data-cdx-confirm]');
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ absPath: canonical }));
});

test('PATCH errors preserve input, Umbra locks writes and a local limit cannot trigger repeated grants', async () => {
  dirs.mockResolvedValueOnce(list('/data')).mockRejectedValue(denied);
  machines.mockResolvedValue([machine('mac-node', ['/data'])]);
  patch.mockRejectedValueOnce(new Error('save failed')).mockResolvedValue({ machines: [machine('mac-node', ['/data', home + '/docs'])] });
  await render(['/data']);
  await type('docs');
  await key(input(), 'Enter');
  await act(async () => store.setState({ previewPhase: 'umbra' }));
  expect(get('.cdx-grant button').disabled).toBe(true);
  await act(async () => store.setState({ previewPhase: null }));
  await click('.cdx-grant button');
  expect(input().value).toBe('docs');
  expect(get('.cdx-err').textContent).toContain('save failed');
  await click('.cdx-grant button');
  expect(patch).toHaveBeenLastCalledWith('mac-node', { allowedRoots: ['/data', home + '/docs'] });
  expect(get('.cdx-grant button')).toBeNull();
  expect(get('.cdx-grant a').getAttribute('href')).toBe('#/settings?machine=mac-node');
  await key(input(), 'Enter');
  expect(dirs).toHaveBeenCalledTimes(3);
  expect(confirm).not.toHaveBeenCalled();
});

test.each(['ERR_DIR_NOT_FOUND', 'ERR_NOT_A_DIRECTORY', 'ERR_PERMISSION_DENIED', 'ERR_MACHINE_OFFLINE'])('%s does not offer a grant', async (code) => {
  dirs.mockResolvedValueOnce(list(home)).mockRejectedValue(new ApiError(400, code, 'failed'));
  await render();
  await type('/data');
  await key(input(), 'Enter');
  expect(get('.cdx-err')).not.toBeNull();
  expect(get('.cdx-grant')).toBeNull();
});

test.each(['switch', 'edit', 'close'])('late PATCH has no cache, selection or retry effects after %s', async (action) => {
  const late = Promise.withResolvers();
  dirs.mockRejectedValueOnce(denied).mockResolvedValue(list('/data', 'aux-node'));
  machines.mockResolvedValue([machine('mac-node', [])]);
  patch.mockReturnValue(late.promise);
  await render([], '/work');
  const boot = client.getQueryData(['bootstrap']);
  await click('.cdx-grant button');
  expect(get('.cdx-grant button').disabled).toBe(true);
  if (action === 'switch') await click('.dir-mach-tab:nth-child(2)');
  if (action === 'edit') await type('/changed');
  if (action === 'close') await click('[aria-label="关闭"]');
  await act(async () => late.resolve({ machines: [machine('mac-node', ['~', '/work'])] }));
  expect(dirs.mock.calls.filter(([id]) => id === 'mac-node')).toHaveLength(1);
  expect(client.getQueryData(['bootstrap'])).toBe(boot);
  expect(client.getQueryData(['machines'])).toBeUndefined();
  expect(confirm).not.toHaveBeenCalled();
  if (action === 'switch') expect(get('.cdx-foot-path').textContent).toBe('/data');
  if (action === 'edit') expect(input().value).toBe('/changed');
});

test('changing machines before the fresh configuration arrives prevents PATCH', async () => {
  const late = Promise.withResolvers();
  dirs.mockRejectedValueOnce(denied).mockResolvedValue(list('/data', 'aux-node'));
  machines.mockReturnValue(late.promise);
  await render([], '/work');
  await click('.cdx-grant button');
  await click('.dir-mach-tab:nth-child(2)');
  await act(async () => late.resolve([machine('mac-node', [])]));
  expect(patch).not.toHaveBeenCalled();
  expect(get('.cdx-foot-path').textContent).toBe('/data');
});

test('editing before validation finishes cancels stale confirmation', async () => {
  const late = Promise.withResolvers();
  dirs.mockResolvedValueOnce(list(home)).mockReturnValue(late.promise);
  await render();
  await type('old');
  await click('[data-cdx-confirm]');
  await type('new');
  await act(async () => late.resolve(list(home + '/old')));
  expect(confirm).not.toHaveBeenCalled();
  expect(input().value).toBe('new');
});

test('rest starting during the configuration read blocks the write without losing the target', async () => {
  const late = Promise.withResolvers();
  dirs.mockRejectedValueOnce(denied);
  machines.mockReturnValue(late.promise);
  await render([], '/work');
  await click('.cdx-grant button');
  await act(async () => store.setState({ previewPhase: 'umbra' }));
  await act(async () => late.resolve([machine('mac-node', [])]));
  expect(patch).not.toHaveBeenCalled();
  expect(input().value).toBe('/work');
  expect(get('.cdx-grant button').disabled).toBe(true);
});

test.each(['switch', 'edit', 'close'])('late authorization retry cannot override a subsequent %s', async (action) => {
  const late = Promise.withResolvers();
  dirs.mockRejectedValueOnce(denied).mockReturnValueOnce(late.promise).mockResolvedValue(list('/data', 'aux-node'));
  machines.mockResolvedValue([machine('mac-node', [])]);
  patch.mockResolvedValue({ machines: [machine('mac-node', ['~', '/work'])] });
  await render([], '/work');
  await click('.cdx-grant button');
  expect(dirs).toHaveBeenCalledTimes(2);
  if (action === 'switch') await click('.dir-mach-tab:nth-child(2)');
  if (action === 'edit') await type('/other');
  if (action === 'close') await click('[aria-label="关闭"]');
  await act(async () => late.resolve(list('/work')));
  expect(confirm).not.toHaveBeenCalled();
  expect(get('.cdx-grant')).toBeNull();
  if (action === 'switch') expect(get('.cdx-foot-path').textContent).toBe('/data');
  if (action === 'edit') expect(input().value).toBe('/other');
  if (action === 'close') expect(get('section')).toBeNull();
});

test.each(['~/unknown', 'relative', '/data/..'])('an unresolved or overbroad initial path %s requires editing', async (path) => {
  dirs.mockRejectedValueOnce(denied);
  await render(['/data'], path);
  expect(input().value).toBe(path);
  expect(get('.cdx-grant button')).toBeNull();
  expect(get('.cdx-grant').textContent).toContain('绝对路径');
  expect(patch).not.toHaveBeenCalled();
  expect(dirs).toHaveBeenCalledTimes(1);
});

test('confirmation that started before curfew cannot create a project after the cutoff', async () => {
  const late = Promise.withResolvers();
  dirs.mockResolvedValueOnce(list(home)).mockReturnValueOnce(late.promise);
  await render();
  await type('docs');
  await click('[data-cdx-confirm]');
  await act(async () => store.setState({ previewPhase: 'umbra' }));
  await act(async () => late.resolve(list(home + '/docs')));
  expect(confirm).not.toHaveBeenCalled();
  expect(get('[data-cdx-confirm]').disabled).toBe(true);
  expect(get('.cdx-foot-path').textContent).toBe('~/docs');
});

test('Windows home, drive and UNC paths share the same root selection and authorization flow', async () => {
  const winHome = 'C:\\Users\\orbit';
  const share = '\\\\aux-node\\share';
  const roots = ['~', 'D:\\projects', share];
  const raw = 'E:\\new//writing\\.\\first\\..\\demo';
  const candidate = 'E:\\new\\writing\\demo';
  const listing = (path) => ({ ...list(path), homePath: winHome });
  dirs.mockResolvedValueOnce(listing(winHome + '\\Documents'))
    .mockResolvedValueOnce(listing(share + '\\notes'))
    .mockRejectedValueOnce(denied)
    .mockResolvedValueOnce(listing(candidate));
  machines.mockResolvedValue([{ ...machine('mac-node', [...roots, 'd:/PROJECTS/']), os: 'windows' }]);
  patch.mockResolvedValue({ machines: [{ ...machine('mac-node', [...roots, candidate]), os: 'windows' }] });
  await render(roots, undefined, 'windows');
  expect(get('.cdx-foot-path').textContent).toBe('~/Documents');
  expect(get('.cdx-root[aria-pressed=true]').textContent).toBe('~');
  await click('.cdx-root:nth-child(3)');
  expect(get('.cdx-root[aria-pressed=true]').textContent).toBe(share);
  expect([...host.querySelectorAll('.cdx-crumb')].map((e) => e.textContent)).toEqual(['//aux-node/share', 'notes']);
  await type(raw);
  await key(input(), 'Enter');
  expect(get('.cdx-grant button').textContent).toContain(candidate);
  await click('.cdx-grant button');
  expect(patch).toHaveBeenCalledWith('mac-node', { allowedRoots: [...roots, candidate] });
  expect(dirs).toHaveBeenLastCalledWith('mac-node', raw);
  expect([...host.querySelectorAll('.cdx-crumb')].map((e) => e.textContent)).toEqual(['E:/', 'new', 'writing', 'demo']);
  expect(confirm).not.toHaveBeenCalled();
});
