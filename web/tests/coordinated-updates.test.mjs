// @vitest-environment happy-dom
import { act, createElement as h, StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { App } from '../src/App';
import { api, detectAndRememberDesktopShell, setStoredClientToken } from '../src/lib/api';
import { paths, parseHash, replaceHash } from '../src/lib/router';
import { resolveHubControllerId } from '../src/lib/v41';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const version = 'v0.3.8';
const asset = {
  name: `h8o-client-${version}-darwin-arm64.zip`, size: 1024, sha256: 'a'.repeat(64),
  url: `https://github.com/Hebi8/hebi8-Orbit/releases/download/${version}/h8o-client-${version}-darwin-arm64.zip`,
};
const job = { id: 'current', target: 'all', version, state: 'checking', startedAt: 10, updatedAt: 10 };
const desktop = { os: 'darwin', bundlePath: '/Applications/hebi8-Orbit.app', localRunnerId: '', arch: 'arm64', state: 'idle', currentVersion: '0.3.6', canSelfUpdate: true, updatedAt: 1 };
let qc, host, root, fleet, applyFleet, applyDesktop, check, status, boot;
const finishTargets = () => {
  fleet.hubVersion = version;
  for (const node of fleet.nodes) {
    if (node.online && node.canSelfUpdate) {
      node.currentVersion = version;
      node.updateAvailable = false;
    }
  }
};
const tick = (ms = 20) => act(async () => vi.advanceTimersByTimeAsync(ms));
const navigate = async (path) => {
  await act(async () => replaceHash(path));
  await tick();
};
const click = async (button) => {
  await act(async () => button.click());
  await tick();
};
const open = async (path = paths.settingsSection('updates')) => {
  window.history.replaceState(null, '', path);
  await act(async () => root.render(h(StrictMode, null, h(QueryClientProvider, { client: qc }, h(App)))));
  await tick();
};
const confirm = async () => {
  const button = host.querySelector('button[data-arm-fleet-update]');
  expect(button.disabled).toBe(false);
  await click(button);
  expect(host.querySelector('.upd-confirm-desc').textContent).toContain('自动下载并替换 .app');
  expect(applyFleet).not.toHaveBeenCalled();
  expect(applyDesktop).not.toHaveBeenCalled();
  await click(host.querySelector('.upd-confirm-acts .pri'));
};

beforeEach(async () => {
  vi.useFakeTimers();
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  window.history.replaceState(null, '', '/?orbitDesktop=1&desktopHelper=4321#/');
  detectAndRememberDesktopShell();
  setStoredClientToken('client-test');
  store.setState({ pendingAutoDesktopUpdate: null, desktopUpdatePending: null, toast: null, machinesOpen: false });
  vi.stubGlobal('WebSocket', class { static OPEN = 1; close() {} });
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}')));
  const preview = createPreviewApi(Date.now(), true);
  boot = await preview.bootstrap();
  boot.projects = [];
  boot.activeTasks = [];
  boot.openInboxItems = [];
  boot.setup.currentMachineId = 'mac-node';
  fleet = await preview.getFleetUpdateStatus();
  fleet.latest = { tag: version, version: version.slice(1), assets: [asset] };
  fleet.nodes = fleet.nodes.map((node) => ({ ...node, updateAvailable: node.online }));
  vi.spyOn(api, 'bootstrap').mockResolvedValue(boot);
  vi.spyOn(api, 'listMachines').mockImplementation(preview.listMachines);
  vi.spyOn(api, 'createWSTicket').mockResolvedValue({ ticket: 'fixture' });
  vi.spyOn(api, 'getNetworkSettings').mockImplementation(preview.getNetworkSettings);
  vi.spyOn(api, 'listClients').mockResolvedValue([]);
  vi.spyOn(api, 'getDesktopLocalCoreStatus').mockResolvedValue({ running: false });
  status = vi.spyOn(api, 'getDesktopUpdateStatus').mockResolvedValue(desktop);
  vi.spyOn(api, 'getFleetUpdateStatus').mockImplementation(async () => structuredClone(fleet));
  check = vi.spyOn(api, 'checkFleetUpdate').mockImplementation(async () => structuredClone(fleet));
  applyFleet = vi.spyOn(api, 'applyFleetUpdate').mockImplementation(async () => {
    fleet.fleetJob = job;
    return { job };
  });
  applyDesktop = vi.spyOn(api, 'applyDesktopUpdate').mockResolvedValue({ ...desktop, state: 'downloading', updatedAt: 11 });
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  localStorage.clear();
  sessionStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

test('section routes consume each live check once across StrictMode renders and repeated menu navigation', async () => {
  const path = paths.settingsSection('updates', { check: true });
  expect(path).toBe('#/settings?section=updates&check=1');
  expect(parseHash(path)).toMatchObject({ name: 'settings', section: 'updates', check: true });
  expect(parseHash('#/settings?section=invalid&check=1').section).toBeUndefined();
  await open(path);
  expect(location.hash).toBe(paths.settingsSection('updates'));
  expect(check).toHaveBeenCalledTimes(1);
  expect(status.mock.calls.length).toBeGreaterThan(1);
  await navigate(paths.settingsSection('network'));
  expect(host.querySelector('.hub-host-row').textContent).toContain('纯主控');
  await navigate(path);
  expect(check).toHaveBeenCalledTimes(2);
  expect(location.hash).toBe(paths.settingsSection('updates'));
  expect(host.textContent).not.toContain('随本机桌面端更新');
  expect(host.textContent).toContain('更新桌面端');
});

test('standalone controller is independent of offline duty order and exposes handover on every online full Runner', async () => {
  expect(resolveHubControllerId(boot.machines, boot.setup.hubHost)).toBe('pure-hub-node');
  expect(resolveHubControllerId([{ machineId: 'local', transportMode: 'local_ws' }], boot.setup.hubHost)).toBe('local');
  expect(resolveHubControllerId([])).toBe('');
  await open(paths.settingsSection('network'));
  expect(host.querySelector('.route-banner.is-warn')).toBeNull();
  expect(host.textContent).not.toContain('当前主控身份未确认');
  expect(host.querySelectorAll('.hub-host-row svg.phase-glyph circle')).toHaveLength(2);
  const promote = [...host.querySelectorAll('.duty-row button')].filter((b) => b.textContent === '设为主控');
  expect(promote).toHaveLength(2);
  await click(promote[0]);
  expect(host.querySelector('.handover-route').textContent).toContain('Lunar Hub');
  expect(host.querySelector('.handover-panel').textContent).toContain('原纯主控节点将自动安全退位并停止写入');
  await click(host.querySelector('.host-row'));
  expect(host.querySelector('.ws-pop-sub').textContent).toContain('已连接 · 纯主控 + 3/5');
  expect(host.querySelectorAll('.node-list > .node-row:first-child svg.phase-glyph circle')).toHaveLength(2);
  const link = [...host.querySelectorAll('.ws-pop-foot button')].find((b) => b.textContent.includes('可更新至'));
  expect(link.textContent).toContain(version);
  await click(link);
  expect(location.hash).toBe(paths.settingsSection('updates'));
});

test('desktop-only confirmation bypasses the fleet endpoint', async () => {
  fleet.nodes = fleet.nodes.map((node) => ({ ...node, updateAvailable: false }));
  await open();
  await confirm();
  expect(applyFleet).not.toHaveBeenCalled();
  expect(applyDesktop).toHaveBeenCalledExactlyOnceWith({ version, assetName: asset.name, assetUrl: asset.url, sha256: asset.sha256 });
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
});

test('a cold menu command waits for the authenticated bootstrap before consuming check=1', async () => {
  const pending = Promise.withResolvers();
  localStorage.setItem('orbit.bootSnapshot.v1', JSON.stringify(boot));
  api.bootstrap.mockReturnValue(pending.promise);
  const command = paths.settingsSection('updates', { check: true });
  await open(command);
  expect(location.hash).toBe(command);
  expect(check).not.toHaveBeenCalled();
  pending.resolve(boot);
  await tick();
  expect(location.hash).toBe(paths.settingsSection('updates'));
  expect(check).toHaveBeenCalledTimes(1);
});

test('accepting the fleet POST after leaving settings still arms exactly one desktop submission', async () => {
  const accepted = Promise.withResolvers();
  const installation = Promise.withResolvers();
  applyFleet.mockReturnValue(accepted.promise);
  applyDesktop.mockReturnValue(installation.promise);
  await open();
  await confirm();
  await navigate(paths.home());
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  finishTargets();
  fleet.fleetJob = { ...job, state: 'succeeded' };
  accepted.resolve({ job });
  await tick();
  await tick(3100);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  expect(store.getState().desktopUpdatePending.inFlight).toBe(true);
  await navigate(paths.settingsSection('updates'));
  await tick(3000);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  installation.resolve({ ...desktop, state: 'downloading', updatedAt: 12 });
  await tick();
  expect(store.getState().desktopUpdatePending).toBeNull();
});

test.each(['success', 'restart', 'failed', 'release changed'])('coordinates a desktop update away from Settings after %s', async (outcome) => {
  await open();
  await confirm();
  expect(applyFleet).toHaveBeenCalledExactlyOnceWith({ target: 'all', version });
  expect(applyDesktop).not.toHaveBeenCalled();
  expect(store.getState().pendingAutoDesktopUpdate).toMatchObject({ jobId: job.id, version });
  await navigate(paths.home());
  fleet.fleetJob = { ...job, id: 'previous', state: 'succeeded' };
  await tick(3100);
  expect(applyDesktop).not.toHaveBeenCalled();
  if (outcome === 'restart') {
    fleet.fleetJob = null;
    fleet.latest = null;
    fleet.nodes = fleet.nodes.map((n) => ({ ...n, updateAvailable: false }));
    fleet.hubVersion = 'unknown';
    await tick(3100);
    expect(applyDesktop).not.toHaveBeenCalled();
    finishTargets();
  } else {
    if (outcome === 'success') finishTargets();
    fleet.fleetJob = { ...job, state: outcome === 'failed' ? 'failed' : 'succeeded' };
    if (outcome === 'release changed') fleet.latest.tag = 'v0.5.0';
  }
  await tick(3100);
  await tick();
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  const count = ['success', 'restart'].includes(outcome) ? 1 : 0;
  expect(applyDesktop).toHaveBeenCalledTimes(count);
  await tick(6000);
  expect(applyDesktop).toHaveBeenCalledTimes(count);
});

test.each([
  ['an empty tag and a fetch error', { tag: '', version: '', error: 'github releases: 403 Forbidden', checkedAt: 123 }],
  ['a cached tag and a fetch error', { tag: version, error: 'github releases: 403 Forbidden' }],
  ['a blank release', { tag: ' ', version: '' }],
])('a restarted Hub with %s uses the approved desktop release once', async (_, latest) => {
  await open();
  await confirm();
  await navigate(paths.home());
  finishTargets();
  fleet.fleetJob = null;
  fleet.latest = latest;
  const runner = fleet.nodes.find((node) => node.machineId === 'hub-node');
  runner.currentVersion = 'v0.3.7';
  await tick(3100);
  expect(applyDesktop).not.toHaveBeenCalled();
  runner.currentVersion = version;
  runner.updateAvailable = true; // Stale availability must be recomputed against the approved version.
  await tick(3100);
  await tick(6000);
  expect(applyDesktop).toHaveBeenCalledExactlyOnceWith({ version, assetName: asset.name, assetUrl: asset.url, sha256: asset.sha256 });
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
});

test.each(['old', 'unknown', 'offline', 'missing', 'newly online'])(
  'a restarted Hub with no release metadata waits for Runner versions (%s)', async (scenario) => {
    await open();
    await confirm();
    await navigate(paths.home());
    fleet.fleetJob = null;
    fleet.latest = null;
    finishTargets();
    for (const node of fleet.nodes) node.updateAvailable = false;
    const target = fleet.nodes.find((n) => n.machineId === (scenario === 'newly online' ? 'aux-node' : 'hub-node'));
    target.currentVersion = scenario === 'unknown' ? 'unknown' : '0.3.6';
    target.online = target.canSelfUpdate = scenario !== 'offline';
    if (scenario === 'missing') fleet.nodes = fleet.nodes.filter((n) => n !== target);
    await tick(3100);
    await tick();
    expect(applyDesktop).not.toHaveBeenCalled();
    if (scenario === 'missing') fleet.nodes.push(target);
    target.online = target.canSelfUpdate = true;
    target.currentVersion = version;
    await tick(3100);
    await tick();
    expect(applyDesktop).toHaveBeenCalledTimes(1);
    expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  },
);

const mac = () => fleet.nodes.find((node) => node.machineId === 'mac-node');
const row = (label) => [...host.querySelectorAll('.upd-row')].find((item) => item.querySelector('.upd-dev-name').textContent === label);
const desktopRow = () => row('本机桌面端');
const macRow = () => row('mac-node');
function nativeDesktop(localRunnerId = 'mac-node', state = 'idle') {
  sessionStorage.clear();
  vi.stubGlobal('mygo', { call: vi.fn() });
  status.mockResolvedValue({ ...desktop, localRunnerId, state });
}

test('the native shell offers both independent update actions and counts a shared app once', async () => {
  nativeDesktop();
  for (const node of fleet.nodes) node.updateAvailable = node.machineId === 'mac-node';
  await open();
  expect(host.textContent).toContain('本机核心与 CLI');
  expect(host.textContent).toContain('全网共 1 台设备可一键更新');
  expect(desktopRow().querySelector('button').textContent).toBe('更新桌面端');
  expect(macRow().querySelector('button').textContent).toBe('更新');
  await click(host.querySelector('button[data-arm-fleet-update]'));
  expect(host.querySelector('.upd-confirm-desc').textContent).toContain('本机节点将替换整个 .app');
  expect(host.querySelector('.upd-confirm-desc').textContent).not.toContain('自动下载并替换 .app');
  await click(host.querySelector('.upd-confirm-acts .pri'));
  expect(applyFleet).toHaveBeenCalledExactlyOnceWith({ target: 'all', version });
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  expect(desktopRow().querySelector('button')).toBeNull();
  finishTargets();
  fleet.fleetJob = { ...job, state: 'succeeded' };
  await tick(6100);
  expect(applyDesktop).not.toHaveBeenCalled();
});

test.each(['desktop', 'browser'])('the %s can trigger a single Mac update and retry', async (mode) => {
  if (mode === 'desktop') nativeDesktop();
  else sessionStorage.clear();
  mac().state = 'failed';
  applyFleet.mockImplementation(async ({ target, machineId }) => {
    fleet.fleetJob = { ...job, target, machineId };
    return { job: fleet.fleetJob };
  });
  await open();
  expect(macRow().querySelector('button').textContent).toBe('重试');
  await click(macRow().querySelector('button'));
  expect(applyFleet).toHaveBeenCalledExactlyOnceWith({ target: 'machine', machineId: 'mac-node', version });
  expect(applyDesktop).not.toHaveBeenCalled();
  if (mode === 'desktop') {
    expect(desktopRow().textContent).toContain('随本机节点更新中');
    expect(desktopRow().querySelector('button')).toBeNull();
  } else {
    expect(desktopRow()).toBeUndefined();
    expect(status).not.toHaveBeenCalled();
  }
});

test('desktop retry locks only the co-located app row throughout submission and install', async () => {
  nativeDesktop('mac-node', 'failed');
  const installing = Promise.withResolvers();
  applyDesktop.mockReturnValue(installing.promise);
  await open();
  expect(desktopRow().querySelector('button').textContent).toBe('重试桌面端');
  await click(desktopRow().querySelector('button'));
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(applyFleet).not.toHaveBeenCalled();
  expect(macRow().querySelector('button')).toBeNull();
  expect(macRow().textContent).toContain('随桌面端更新中');
  installing.resolve({ ...desktop, localRunnerId: 'mac-node', state: 'installing' });
  await tick();
  expect(macRow().querySelector('button')).toBeNull();
  expect(row('hub-node').querySelector('button').disabled).toBe(false);
  expect(host.querySelector('button[data-arm-fleet-update]').disabled).toBe(true);
});

test.each(['downloading', 'verifying', 'installing', 'restarting'])('active Mac %s blocks its desktop only', async (state) => {
  nativeDesktop();
  mac().state = state;
  if (state === 'restarting') mac().online = mac().canSelfUpdate = false;
  await open();
  expect(desktopRow().textContent).toContain('随本机节点更新中');
  expect(desktopRow().querySelector('button')).toBeNull();
  expect(host.querySelector('button[data-arm-fleet-update]').disabled).toBe(true);
});

test('viewer-only native desktop queues after the fleet even with a remembered Mac ID', async () => {
  nativeDesktop('');
  await open();
  await confirm();
  expect(store.getState().pendingAutoDesktopUpdate.runnerIds).toContain('mac-node');
  await navigate(paths.home());
  finishTargets();
  fleet.fleetJob = { ...job, state: 'succeeded' };
  await tick(6100);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
});

test.each([true, false])('app-managed primary relies on the desktop with other work=%s', async (otherWork) => {
  nativeDesktop();
  fleet.nodes = fleet.nodes.filter((node) => !node.isPrimaryHub);
  for (const node of fleet.nodes) node.updateAvailable = otherWork && node.online;
  Object.assign(mac(), { kind: 'hub', isPrimaryHub: true, canSelfUpdate: false, updateAvailable: true, state: 'unsupported' });
  boot.setup.hubHost = { ...boot.setup.hubHost, machineId: 'mac-node', mode: 'hub_runner', canSelfUpdate: false, displayName: 'mac-node' };
  await open();
  expect(macRow().textContent).toContain('随本机桌面端更新');
  await confirm();
  if (otherWork) {
    expect(applyFleet).toHaveBeenCalledTimes(1);
    expect(applyDesktop).not.toHaveBeenCalled();
    finishTargets();
    fleet.fleetJob = { ...job, state: 'succeeded' };
    await tick(6100);
  } else {
    expect(applyFleet).not.toHaveBeenCalled();
  }
  expect(applyDesktop).toHaveBeenCalledTimes(1);
});

test('late native profile identity cancels an already covered desktop step after navigation', async () => {
  nativeDesktop('');
  await open();
  await confirm();
  expect(store.getState().pendingAutoDesktopUpdate.runnerIds).toContain('mac-node');
  await navigate(paths.home());
  status.mockResolvedValue({ ...desktop, localRunnerId: 'mac-node' });
  await tick(1200);
  finishTargets();
  fleet.fleetJob = { ...job, state: 'succeeded' };
  await tick(6100);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  expect(applyDesktop).not.toHaveBeenCalled();
});

test('a remote failure leaves the independent desktop step enabled and keeps a scoped retry', async () => {
  await open();
  await confirm();
  finishTargets();
  const worker = fleet.nodes.find((n) => n.machineId === 'worker-node');
  Object.assign(worker, { currentVersion: 'v0.3.6', updateAvailable: true, state: 'failed' });
  fleet.fleetJob = { ...job, state: 'partial', failures: { 'worker-node': 'disk full' }, hubMachineId: 'pure-hub-node' };
  await tick(3100);
  await tick();
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  expect(host.querySelector('.upd-job-strip').textContent).toContain('部分完成');
  expect(host.querySelector('.upd-job-strip').textContent).toContain('disk full');
  await tick(4000);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
});

test('a remote node joining before Hub selection cannot strand the desktop after a partial rollout', async () => {
  await open();
  await confirm();
  finishTargets();
  const added = fleet.nodes.find((node) => node.machineId === 'aux-node');
  Object.assign(added, { online: true, canSelfUpdate: true, currentVersion: 'v0.3.6', updateAvailable: true, state: 'failed' });
  const runnerIds = store.getState().pendingAutoDesktopUpdate.runnerIds;
  expect(runnerIds).not.toContain(added.machineId);
  fleet.fleetJob = { ...job, state: 'partial', hubMachineId: 'pure-hub-node',
    machineIds: [...runnerIds, added.machineId, 'pure-hub-node'], failures: { [added.machineId]: 'reconnect timeout' } };
  await tick(3100);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
});

test('a later job moves the approved rollout into history and releases the desktop lock without installing', async () => {
  await open();
  await confirm();
  finishTargets();
  fleet.history = [{ ...job, state: 'succeeded' }];
  fleet.fleetJob = { ...job, id: 'later', target: 'machine', state: 'succeeded' };
  await tick(3100);
  expect(applyDesktop).not.toHaveBeenCalled();
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
  expect(host.textContent).not.toContain('等待全网更新完成');
});

test('all eligible Runners can disconnect between confirmation and an empty Hub selection', async () => {
  for (const n of fleet.nodes) if (n.isPrimaryHub) {
    n.currentVersion = fleet.hubVersion = version;
    n.updateAvailable = false;
  }
  await open();
  await confirm();
  for (const n of fleet.nodes) if (!n.isPrimaryHub) {
    n.online = n.canSelfUpdate = false;
  }
  fleet.fleetJob = { ...job, state: 'succeeded', machineIds: [] };
  await tick(3100);
  expect(applyDesktop).toHaveBeenCalledTimes(1);
  expect(store.getState().pendingAutoDesktopUpdate).toBeNull();
});

test('retry targets the recorded job once, with a second explicit click, and displays history', async () => {
  fleet.fleetJob = { ...job, state: 'partial', failures: { 'worker-node': 'retry worker only' } };
  fleet.history = [{ ...job, id: 'older', state: 'failed', failures: { 'worker-node': 'reconnect timeout' } }];
  await open();
  expect(host.querySelector('.upd-history').textContent).toContain('reconnect timeout');
  const retry = [...host.querySelectorAll('button')].find((item) => item.textContent === '仅重试失败节点');
  await click(retry);
  expect(applyFleet).not.toHaveBeenCalled();
  expect(retry.textContent).toBe('确认重试');
  await click(retry);
  expect(applyFleet).toHaveBeenCalledExactlyOnceWith({ target: 'failed', retryJobId: job.id, version });
  expect(applyDesktop).not.toHaveBeenCalled();
});

test('the offline preview can replay a partial update without reinstalling unrelated machines', async () => {
  window.history.replaceState(null, '', '/?preview=1&fleet=partial#/settings?section=updates');
  const fixture = createPreviewApi();
  const { latest } = await fixture.checkFleetUpdate();
  const { job: first } = await fixture.applyFleetUpdate({ target: 'all', version: latest.tag });
  expect(first.state).toBe('partial');
  expect(first.hubMachineId).toBe('hub-node');
  expect(Object.keys(first.failures)).toEqual(['worker-node']);
  await expect(fixture.applyFleetUpdate({ target: 'failed', retryJobId: 'previous' })).rejects.toMatchObject({ status: 409 });
  const { job: retry } = await fixture.applyFleetUpdate({ target: 'failed', retryJobId: first.id });
  expect(retry.machineIds).toEqual(['worker-node']);
  expect(retry.hubMachineId).toBeUndefined();
  expect(retry.state).toBe('succeeded');
  expect((await fixture.getFleetUpdateStatus()).history[0]).toEqual(first);
  expect(globalThis.fetch).not.toHaveBeenCalled();
});
