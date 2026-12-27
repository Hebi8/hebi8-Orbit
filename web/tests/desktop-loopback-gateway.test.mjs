// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { apiCredentials, api, detectAndRememberDesktopShell } from '../src/lib/api';
import { resolveClientLocalMachineId } from '../src/lib/ide';
import { applyArmEvent } from '../src/lib/realtimeInvalidations';
import { ErrorLine } from '../src/pages/pipelines/shared';
import { SettingsMachinesSection } from '../src/pages/settings/SettingsMachinesSection';
import { workspaceKey } from '../src/preview/mode';
import { seenTaskStorageKey, SEEN_TASK_KEY_PREFIX } from '../src/lib/seenStorage';

function setHubOriginMeta(content) {
  document.head
    .querySelectorAll('meta[name="orbit-hub-origin"], meta[name="orbit-desktop-loopback"], meta[name="orbit-local-machine-id"]')
    .forEach((el) => el.remove());
  if (content !== null) {
    const meta = document.createElement('meta');
    meta.name = 'orbit-hub-origin';
    meta.content = content;
    document.head.appendChild(meta);
  }
}

function setLocalMachineMeta(content) {
  document.head
    .querySelectorAll('meta[name="orbit-local-machine-id"]')
    .forEach((el) => el.remove());
  if (content !== null) {
    const meta = document.createElement('meta');
    meta.name = 'orbit-local-machine-id';
    meta.content = content;
    document.head.appendChild(meta);
  }
}

describe('desktop loopback gateway frontend contracts', () => {
  beforeEach(() => {
    setHubOriginMeta(null);
  });

  afterEach(() => {
    setHubOriginMeta(null);
    vi.restoreAllMocks();
  });

  it('declares orbit-loopback-compat marker in web/index.html', () => {
    const html = readFileSync(resolve(process.cwd(), 'index.html'), 'utf8');
    expect(html).toMatch(/<meta\s+name="orbit-loopback-compat"\s+content="1"\s*\/?>/i);
  });

  it('uses credentials: omit on direct Hub and same-origin on desktop loopback gateway', async () => {
    expect(apiCredentials()).toBe('omit');

    setHubOriginMeta('https://yc-hk01.example.ts.net');
    expect(apiCredentials()).toBe('same-origin');

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    await api.getNetworkSettings();
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [, init] = fetchSpy.mock.calls[0];
    expect(init?.credentials).toBe('same-origin');
  });

  it('uses meta[name="orbit-hub-origin"] hostname instead of 127.0.0.1 gateway in resolveClientLocalMachineId', () => {
    const machines = [{ machineId: 'hub-local', transportMode: 'local_ws' }];

    setHubOriginMeta('https://yc-hk01.example.ts.net');
    expect(resolveClientLocalMachineId({ machines, hubCurrentMachineId: 'hub-local' })).toBe('');

    setHubOriginMeta('http://127.0.0.1:8080');
    expect(resolveClientLocalMachineId({ machines, hubCurrentMachineId: 'hub-local' })).toBe('hub-local');
  });

  it('prefers storedLocalId, then meta[name="orbit-local-machine-id"] even on remote Tailscale origins', () => {
    const machines = [
      { machineId: 'hub-local', transportMode: 'local_ws' },
      { machineId: 'mac-node', transportMode: 'remote_ws' },
    ];

    setHubOriginMeta('https://orbit.example.ts.net');
    setLocalMachineMeta('mac-node');

    expect(resolveClientLocalMachineId({ machines, hubCurrentMachineId: 'hub-local' })).toBe('mac-node');
    expect(
      resolveClientLocalMachineId({ machines, storedLocalId: 'explicit-local', hubCurrentMachineId: 'hub-local' }),
    ).toBe('explicit-local');

    setLocalMachineMeta(null);
    expect(resolveClientLocalMachineId({ machines, hubCurrentMachineId: 'hub-local' })).toBe('');
  });

  it('scopes workspaceKey and seenStorage keys losslessly by hub origin on desktop loopback gateway', () => {
    expect(workspaceKey('orbit.draft.new')).toBe('orbit.draft.new');
    expect(seenTaskStorageKey('t-1')).toBe(`${SEEN_TASK_KEY_PREFIX}t-1`);

    setHubOriginMeta('https://hub-a.example.ts.net');
    const aDraft = workspaceKey('orbit.draft.new');
    const aSeen = seenTaskStorageKey('t-1');

    setHubOriginMeta('https://hub.a.example.ts.net');
    const dotDraft = workspaceKey('orbit.draft.new');
    const dotSeen = seenTaskStorageKey('t-1');

    setHubOriginMeta('https://hub-b.example.ts.net');
    const bDraft = workspaceKey('orbit.draft.new');
    const bSeen = seenTaskStorageKey('t-1');

    // Lossless encoding must distinguish '-' from '.' in origin hostnames.
    expect(aDraft).not.toBe(dotDraft);
    expect(aSeen).not.toBe(dotSeen);
    expect(aDraft).not.toBe(bDraft);
    expect(aDraft).not.toBe('orbit.draft.new');
    expect(aSeen).not.toBe(bSeen);
    expect(aSeen).not.toBe(`${SEEN_TASK_KEY_PREFIX}t-1`);
  });

  it('opens /arm approval URLs from getHubOrigin (canonicalizing 127.0.0.1 -> localhost), dispatches applyArmEvent, and renders ErrorLine phase hints', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const host = document.createElement('div');
    document.body.appendChild(host);
    const root = createRoot(host);
    const openedHrefs = [];
    const anchorClickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function () {
      openedHrefs.push(this.href);
    });
    const machine = {
      machineId: 'worker-1',
      displayName: 'Worker 1',
      role: 'worker',
      transportMode: 'remote_ws',
      hasCredentials: true,
      status: 'online',
      capabilities: ['code'],
      resources: {},
      agents: [],
      updatedAt: Date.now(),
    };
    const armStatusSpy = vi.spyOn(api, 'getArmStatus').mockResolvedValue({
      passkeyEnrolled: true,
      armedMachines: [],
      pendingRequests: [
        {
          requestId: 'req-42',
          machineId: 'worker-1',
          expiresAt: Date.now() + 300_000,
        },
      ],
    });
    const machinesSpy = vi.spyOn(api, 'listMachines').mockResolvedValue([machine]);
    const listMcpsSpy = vi.spyOn(api, 'getMachineMCPCatalog').mockResolvedValue({
      machineId: 'worker-1',
      servers: [],
    });
    const bpSpy = vi.spyOn(api, 'getBusBackplane').mockResolvedValue({
      sampledAt: Date.now(),
      busStatus: { enabled: false, healthy: false, managed: false },
      presence: { status: 'online', updatedAt: Date.now() },
      counts: { armed: 0, openHopAlerts: 0 },
      wakeTickets: [],
      mailboxes: [],
      subscriptions: [],
      schedules: [],
      recentFeedItems: [],
      wakeGates: [],
      reviewGates: [],
      barriers: [],
      wakeupEdges: [],
      recentAlerts: [],
      runnerSpools: [],
      unavailable: [],
    });

    try {
      // Desktop loopback page on 127.0.0.1:54321 with hub-origin meta on 127.0.0.1:4310
      // must open http://localhost:4310/arm/req-42 (never window.location.origin port 54321).
      window.happyDOM.setURL('http://127.0.0.1:54321/?orbitDesktop=1#/settings');
      detectAndRememberDesktopShell();
      setHubOriginMeta('http://127.0.0.1:4310');

      const renderSection = async () => {
        await act(async () =>
          root.render(
            h(
              QueryClientProvider,
              { client: qc },
              h(SettingsMachinesSection, {
                machines: [machine],
                actualHubMachineId: 'hub-1',
                effectiveLocalId: 'hub-1',
                expandedMachine: 'worker-1',
                onToggleMachine: () => {},
                onClearExpanded: () => {},
                onOpenPair: () => {},
                onRefreshAll: () => {},
              }),
            ),
          ),
        );
        await act(async () => {});
      };

      await renderSection();
      const approveBtn = [...host.querySelectorAll('button')].find((b) =>
        b.textContent?.includes('Passkey 批准'),
      );
      expect(approveBtn).toBeTruthy();
      await act(async () => approveBtn.click());
      expect(openedHrefs).toEqual(['http://localhost:4310/arm/req-42']);

      // Remote Tailscale Hub origin uses the HTTPS hub origin directly.
      setHubOriginMeta('https://hub.example.ts.net');
      await renderSection();
      const approveBtnRemote = [...host.querySelectorAll('button')].find((b) =>
        b.textContent?.includes('Passkey 批准'),
      );
      await act(async () => approveBtnRemote.click());
      expect(openedHrefs).toEqual([
        'http://localhost:4310/arm/req-42',
        'https://hub.example.ts.net/arm/req-42',
      ]);

      // applyArmEvent invalidates ['machines'] and broadcasts orbit:arm-updated only for arm.* events.
      const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
      const armEvents = [];
      const onArm = (e) => armEvents.push(e.detail);
      window.addEventListener('orbit:arm-updated', onArm);
      try {
        expect(applyArmEvent(qc, { kind: 'task.updated' })).toBe(false);
        expect(invalidateSpy).not.toHaveBeenCalled();
        expect(armEvents).toHaveLength(0);

        const armEv = { kind: 'arm.approved', payload: { machineId: 'worker-1' } };
        expect(applyArmEvent(qc, armEv)).toBe(true);
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['machines'] });
        expect(armEvents).toEqual([armEv]);
      } finally {
        window.removeEventListener('orbit:arm-updated', onArm);
      }

      // ErrorLine shows receipt phase hints when error is empty and alert when error is present.
      await act(async () => root.render(h(ErrorLine, { error: '', phase: 'sending' })));
      expect(host.querySelector('[role="alert"]')).toBeNull();
      expect(host.textContent?.trim().length).toBeGreaterThan(0);

      await act(async () => root.render(h(ErrorLine, { error: 'request failed', phase: 'sending' })));
      expect(host.querySelector('[role="alert"]')?.textContent).toBe('request failed');
    } finally {
      await act(async () => root.unmount());
      qc.clear();
      host.remove();
      sessionStorage.clear();
      anchorClickSpy.mockRestore();
      armStatusSpy.mockRestore();
      machinesSpy.mockRestore();
      listMcpsSpy.mockRestore();
      bpSpy.mockRestore();
    }
  });
});
