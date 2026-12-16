// @vitest-environment happy-dom
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import {
  api, detectAndRememberDesktopShell, getDesktopHelperPort, hasDesktopBridge, isDesktopShell,
} from '../src/lib/api';

let call;
beforeEach(() => {
  window.happyDOM.setURL('https://orbit.example.ts.net/#/settings?section=updates');
  call = vi.fn(async () => ({}));
  vi.stubGlobal('mygo', { call });
  vi.stubGlobal('fetch', vi.fn());
});
afterEach(() => {
  sessionStorage.clear();
  vi.unstubAllGlobals();
});

test('native desktop survives HTTPS navigation with no helper port and calls the bound Go methods', async () => {
  expect(location.protocol).toBe('https:');
  expect(detectAndRememberDesktopShell()).toBe(true);
  expect(getDesktopHelperPort()).toBeNull();
  sessionStorage.clear();
  expect(isDesktopShell()).toBe(true);
  expect(hasDesktopBridge()).toBe(true);
  const update = { version: 'v0.4.0', assetName: 'client.zip', assetUrl: 'https://example.com/client.zip', sha256: 'a'.repeat(64) };
  call.mockResolvedValueOnce({ state: 'idle' }).mockResolvedValueOnce({ state: 'downloading' })
    .mockResolvedValueOnce({ runnerRunning: true });
  expect(await api.getDesktopUpdateStatus()).toEqual({ state: 'idle' });
  expect(await api.applyDesktopUpdate(update)).toEqual({ state: 'downloading' });
  expect(await api.getDesktopLocalCoreStatus()).toMatchObject({ running: true, runnerRunning: true });
  await api.startDesktopLocalCore();
  await api.stopDesktopLocalCore();
  await api.installDesktopCLI();
  await api.getMachineSSHCandidates({
    machineId: 'mac-node', displayAlias: 'Mac', tailscaleHost: 'orbit.example.ts.net', sshAlias: 'mac',
  });
  await api.requestDesktopAuthHandoff();
  await api.revealDesktopDownload('/Users/orbit/Downloads/file.md');
  expect(call.mock.calls).toEqual([
    ['OrbitDesktop.GetUpdateStatus'],
    ['OrbitDesktop.ApplyUpdate', update],
    ['OrbitDesktop.GetLocalCore'],
    ['OrbitDesktop.ManageLocalCore', 'start'],
    ['OrbitDesktop.ManageLocalCore', 'stop'],
    ['OrbitDesktop.InstallCLI'],
    ['OrbitDesktop.GetSSHCandidates', 'orbit.example.ts.net', { machineId: 'mac-node', name: 'Mac', sshAlias: 'mac' }],
    ['OrbitDesktop.RequestAuthHandoff'],
    ['OrbitDesktop.RevealDownload', '/Users/orbit/Downloads/file.md'],
  ]);
  expect(fetch).not.toHaveBeenCalled();
});

test('native origin errors never retry through the stored HTTP port or Hub', async () => {
  window.history.replaceState(null, '', '/?orbitDesktop=1&desktopHelper=4321#/');
  detectAndRememberDesktopShell();
  expect(getDesktopHelperPort()).toBe(4321);
  call.mockRejectedValue(new Error('forbidden origin'));
  await expect(api.getDesktopUpdateStatus()).rejects.toThrow('forbidden origin');
  await expect(api.getMachineSSHCandidates({ machineId: 'mac-node' })).rejects.toThrow('forbidden origin');
  expect(fetch).not.toHaveBeenCalled();
});

test('only legacy shells use the HTTP helper', async () => {
  vi.stubGlobal('mygo', undefined);
  expect(hasDesktopBridge()).toBe(false);
  window.history.replaceState(null, '', '/?orbitDesktop=1&desktopHelper=4321#/');
  detectAndRememberDesktopShell();
  expect(hasDesktopBridge()).toBe(true);
  fetch.mockImplementation(async () => new Response('{}'));
  await api.getDesktopUpdateStatus();
  await api.stopDesktopLocalCore();
  expect(fetch.mock.calls.map(([url, opts]) => [url, opts.method, opts.headers['X-Orbit-Request']])).toEqual([
    ['http://127.0.0.1:4321/api/local-update/status', 'GET', '1'],
    ['http://127.0.0.1:4321/api/local-core/stop', 'POST', '1'],
  ]);
});

test('preview never invokes mygo or loopback even inside the shell', async () => {
  window.history.replaceState(null, '', '/?preview=1&orbitDesktop=1&desktopHelper=4321#/');
  vi.resetModules();
  const preview = await import('../src/lib/api');
  preview.detectAndRememberDesktopShell();
  expect(preview.hasDesktopBridge()).toBe(false);
  await expect(preview.api.getDesktopUpdateStatus()).rejects.toThrow();
  expect(call).not.toHaveBeenCalled();
  expect(fetch).not.toHaveBeenCalled();
});
