// @vitest-environment happy-dom
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { apiCredentials, api } from '../src/lib/api';
import { resolveClientLocalMachineId } from '../src/lib/ide';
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

  it('wires SettingsMachinesSection /arm origins to getHubOrigin and pipelines row ErrorLine to action.phase', async () => {
    const fs = await import('node:fs');
    const path = await import('node:path');
    const settingsSrc = fs.readFileSync(
      path.resolve('src/pages/settings/SettingsMachinesSection.tsx'),
      'utf8',
    );
    expect(settingsSrc).toContain('getHubOrigin');
    expect(settingsSrc).toContain('canonicalizeLoopbackOrigin(effectiveOrigin)');
    expect(settingsSrc).not.toContain('canonicalizeLoopbackOrigin(window.location.origin)');

    for (const rel of [
      'src/pages/pipelines/Gates.tsx',
      'src/pages/pipelines/Relations.tsx',
      'src/pages/pipelines/Schedules.tsx',
      'src/pages/pipelines/Sources.tsx',
      'src/pages/pipelines/Subscriptions.tsx',
    ]) {
      const src = fs.readFileSync(path.resolve(rel), 'utf8');
      expect(src).not.toContain('<ErrorLine error={action.error} />');
      expect(src).toContain('<ErrorLine error={action.error} phase={action.phase} />');
    }

    const rtSrc = fs.readFileSync(path.resolve('src/lib/realtimeInvalidations.ts'), 'utf8');
    expect(rtSrc).toContain('applyArmEvent');
    expect(rtSrc).toContain("kind.startsWith('arm.')");
  });
});
