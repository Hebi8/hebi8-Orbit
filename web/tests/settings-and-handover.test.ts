// @vitest-environment happy-dom
import assert from 'node:assert/strict';
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient } from '@tanstack/react-query';
import { expect, test, vi } from 'vitest';
import type { AgentProbe, MachineView } from '../src/generated/protocol';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import {
  clickEl,
  findButton,
  forbidLiveFetch,
  renderMachinesSection,
  setInputValue,
} from './support/machinesSection.mjs';
import {
  applyHubMigrationToHandover,
  isSafeMigrationOrigin,
  mapHandoverResultToState,
  reconcileHandoverState,
  resolveActualHubMachine,
  resolveMachineLatency,
} from '../src/lib/v41';
import {
  SETTINGS_SECTIONS,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
} from '../src/pages/settings/settingsHelpers';

const settingsMachines = [
  { machineId: 'aux-node', status: 'offline' as const },
  { machineId: 'hub-node', status: 'online' as const },
  { machineId: 'mac-node', status: 'online' as const },
];

function makeMachine(overrides: Partial<MachineView> = {}): MachineView {
  return {
    machineId: 'node-1',
    displayName: 'Node 1',
    transportMode: 'remote_ws',
    status: 'online',
    capabilities: ['primary-dev'],
    resources: {},
    updatedAt: Date.now(),
    ...overrides,
  };
}

test('settings sections, initial expansion, and machine deep-link transitions stay consistent', () => {
  assert.deepEqual(
    SETTINGS_SECTIONS.map((s) => s.id),
    ['general', 'network', 'machines', 'updates'],
  );

  assert.equal(resolveInitialSettingsSection(undefined, settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('   ', settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', settingsMachines), 'machines');
  assert.equal(resolveInitialSettingsSection('deleted-node', settingsMachines), 'general');

  assert.equal(resolveExpandedMachineOnInit(settingsMachines, 'mac-node'), 'mac-node');
  assert.equal(resolveExpandedMachineOnInit(settingsMachines, 'missing'), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit(settingsMachines, undefined), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit([{ machineId: 'only', status: 'offline' }], undefined), 'only');
  assert.equal(resolveExpandedMachineOnInit([], undefined), '');

  const first = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: null,
    machines: settingsMachines,
  });
  assert.deepEqual(first, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'mac-node',
      consumedInitialId: 'mac-node',
      machines: settingsMachines,
    }),
    {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: 'mac-node',
      shouldClearUrlParam: false,
    },
  );

  const missing = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: null,
    machines: settingsMachines,
  });
  assert.deepEqual(missing, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: true,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'deleted-node',
      consumedInitialId: missing.nextConsumedId,
      machines: [...settingsMachines, { machineId: 'new-node', status: 'online' as const }],
    }),
    {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: 'deleted-node',
      shouldClearUrlParam: false,
    },
  );

  const cleared = resolveMachineDeepLinkTransition({
    initialMachineId: undefined,
    consumedInitialId: 'mac-node',
    machines: settingsMachines,
  });
  assert.deepEqual(cleared, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: null,
    shouldClearUrlParam: false,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'mac-node',
      consumedInitialId: cleared.nextConsumedId,
      machines: settingsMachines,
    }),
    {
      shouldActivateMachinesSection: true,
      nextExpandedMachine: 'mac-node',
      nextConsumedId: 'mac-node',
      shouldClearUrlParam: false,
    },
  );
});

test('machine latency grading maps <60ms green, >=60ms amber, missing online fallback, and offline cleanly', () => {
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 12 })), {
    tone: 'good', label: '12ms', latencyMs: 12, hasLatency: true,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 60 })), {
    tone: 'mid', label: '60ms', latencyMs: 60, hasLatency: true,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 148 })), {
    tone: 'mid', label: '148ms', latencyMs: 148, hasLatency: true,
  });
  const degradedFast = resolveMachineLatency(makeMachine({ status: 'degraded', latencyMs: 25 }));
  assert.equal(degradedFast.tone, 'mid');
  assert.equal(degradedFast.label, '25ms');
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: undefined })), {
    tone: 'good', label: '在线', latencyMs: null, hasLatency: false,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'offline', latencyMs: 9 }), { offlineRelative: false }), {
    tone: 'off', label: '离线', latencyMs: null, hasLatency: false,
  });
});

test('hub handover distinguishes all error kinds, keeps dryRun in confirm, protects WS completed, and resolves actual Hub', () => {
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net'), true);
  assert.equal(isSafeMigrationOrigin('http://127.0.0.1:4310'), true);
  assert.equal(isSafeMigrationOrigin('http://localhost:4310/'), true);
  assert.equal(isSafeMigrationOrigin('http://remote.example.com'), false);
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net/path?x=1'), false);
  assert.equal(isSafeMigrationOrigin('javascript:alert(1)'), false);

  const actualHub = resolveActualHubMachine([
    makeMachine({ machineId: 'mac-node', transportMode: 'remote_ws', role: 'full' }),
    makeMachine({ machineId: 'hub-node', transportMode: 'local_ws', role: 'full' }),
  ]);
  assert.equal(actualHub?.machineId, 'hub-node');
  assert.equal(
    resolveActualHubMachine([
      makeMachine({ machineId: 'mac-node', transportMode: 'remote_ws', role: 'full' }),
      makeMachine({ machineId: 'aux-node', transportMode: 'remote_ws', role: 'full' }),
    ]),
    undefined,
  );

  const base = { fromMachineId: 'hub-node', targetMachineId: 'mac-node' };

  const dryRunOk = mapHandoverResultToState(
    base,
    { ok: true, status: 200, blocked: false, response: { ready: true, targetMachineId: 'mac-node', newHubUrl: 'https://mac-node.orbit.example.ts.net' } },
    { dryRun: true },
  );
  assert.equal(dryRunOk.phase, 'confirm');
  assert.equal(dryRunOk.preflightPassed, true);

  const blocked = mapHandoverResultToState(base, {
    ok: false, status: 409, blocked: true,
    response: { ready: false, targetMachineId: 'mac-node', reason: 'active work', blockers: [{ taskId: 'tsk_1', title: 'Active task', state: 'running' }] },
  });
  assert.equal(blocked.phase, 'blocked');
  assert.equal(blocked.blockers?.length, 1);

  assert.equal(mapHandoverResultToState(base, { ok: false, status: 409, blocked: false, code: 'ERR_HANDOVER_BUSY', message: 'handover in progress' }).phase, 'busy');
  assert.equal(mapHandoverResultToState(base, { ok: false, status: 409, blocked: false, code: 'ERR_HANDOVER_TARGET', message: 'target Runner is offline' }).phase, 'rejected');

  const rolledBack = mapHandoverResultToState(base, {
    ok: false, status: 502, blocked: false, code: 'ERR_HANDOVER_FAILED', message: 'target activate timeout',
  });
  assert.equal(rolledBack.phase, 'rolled_back');
  assert.match(rolledBack.errorDetail ?? '', /ERR_HANDOVER_FAILED: target activate timeout/);

  assert.equal(
    mapHandoverResultToState(base, { ok: false, status: 500, blocked: false, code: 'ERR_HANDOVER_PREFLIGHT', message: 'sqlite busy during preflight' }, { dryRun: true }).phase,
    'rejected',
  );
  assert.equal(mapHandoverResultToState(base, { ok: false, status: 503, blocked: false, message: 'service temporarily unavailable' }).phase, 'unknown');

  const commitPending = mapHandoverResultToState(base, {
    ok: false, status: 503, blocked: false, code: 'ERR_HANDOVER_COMMIT_PENDING', message: 'source fenced pending replay',
  });
  assert.equal(commitPending.phase, 'commit_pending');

  const unknown = mapHandoverResultToState(base, {
    ok: false, status: 0, blocked: false, networkError: true, message: 'Failed to fetch',
  });
  assert.equal(unknown.phase, 'unknown');

  const migrationFrame = {
    handoverId: 'ho_ws_9',
    targetMachineId: 'mac-node',
    newHubUrl: 'https://mac-node.orbit.example.ts.net',
  };
  const convergedFromUnknown = applyHubMigrationToHandover(unknown, migrationFrame);
  assert.equal(convergedFromUnknown?.phase, 'completed');
  assert.equal(convergedFromUnknown?.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(convergedFromUnknown?.handoverId, 'ho_ws_9');
  assert.equal(applyHubMigrationToHandover(commitPending, migrationFrame)?.phase, 'completed');
  assert.equal(applyHubMigrationToHandover(unknown, { ...migrationFrame, targetMachineId: 'other-node' }), unknown);

  const completed = mapHandoverResultToState(base, {
    ok: true, status: 200, blocked: false,
    response: { ready: true, targetMachineId: 'mac-node', handoverId: 'ho_123', newHubUrl: 'https://mac-node.orbit.example.ts.net' },
  });
  assert.equal(completed.phase, 'completed');
  assert.equal(completed.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(completed.handoverId, 'ho_123');
  assert.equal(reconcileHandoverState(completed, unknown), completed);
  assert.equal(reconcileHandoverState(completed, commitPending), completed);
  assert.equal(reconcileHandoverState(completed, rolledBack), completed);
});

test('AgentList supports single/dual-track versions & paths, managed install/upgrade, and one-way masked env editing', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  window.localStorage.clear();

  try {
    const probes: AgentProbe[] = [
      {
        adapter: 'agy',
        state: 'not_installed',
        enabled: true,
        canInstall: false,
        managedInstalled: false,
      },
      {
        adapter: 'claude',
        state: 'missing_bridge',
        enabled: true,
        canInstall: true,
        managedInstalled: false,
      },
      {
        adapter: 'opencode',
        state: 'ready',
        enabled: true,
        mainCli: '/home/orbit/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin/opencode',
        mainCliVersion: '1.19.6',
        bridgeBin: '/home/orbit/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin/opencode',
        bridgeVersion: '1.19.6',
        envKeys: ['KEEP_ME', 'OLLAMA_HOST', 'REMOVE_ME'],
        canInstall: true,
        managedInstalled: true,
        defaultModel: 'ollama/qwen3-coder',
        models: ['ollama/qwen3-coder'],
      },
      {
        adapter: 'pi',
        state: 'ready',
        enabled: true,
        mainCli: '/usr/local/bin/pi',
        mainCliVersion: '1.12.0',
        bridgeBin: '/home/orbit/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin/pi-acp',
        bridgeVersion: '0.3.6',
        canInstall: true,
        managedInstalled: true,
        lockedFields: ['mainCliBin'],
        models: ['ollama/qwen3-coder', 'anthropic/claude-sonnet'],
      },
    ];
    const machine: MachineView = makeMachine({
      machineId: 'hub-node',
      displayName: 'Hub Node',
      role: 'full',
      transportMode: 'local_ws',
      runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
      agents: probes,
    });

    vi.spyOn(api, 'listMachines').mockResolvedValue([machine]);
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });
    const installSpy = vi.spyOn(api, 'installMachineAgent').mockResolvedValue({
      machineId: 'hub-node',
      adapter: 'pi',
      probe: probes[3],
      agents: probes,
    });
    const updateSpy = vi.spyOn(api, 'updateMachineAgent').mockResolvedValue({
      machineId: 'hub-node',
      adapter: 'opencode',
      probe: probes[2],
      agents: probes,
    });

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await renderMachinesSection({
      container,
      root,
      qc,
      machines: [machine],
      actualHubMachineId: 'hub-node',
      expandedMachine: 'hub-node',
      waitMs: 20,
    });

    const rows = [...container.querySelectorAll('.ag-row')];
    const rowByName = (label: string) => rows.find((r) => r.querySelector('.ag-name')?.textContent?.trim() === label)!;

    // 1. One-click install shows ONLY when canInstall && (not_installed | missing_bridge).
    expect(findButton(rowByName('Antigravity'), '一键安装', true)).toBeUndefined();
    const claudeInstallBtn = findButton(rowByName('Claude Code'), '一键安装', true);
    expect(claudeInstallBtn).toBeDefined();
    await clickEl(claudeInstallBtn!, 15);
    expect(installSpy).toHaveBeenCalledWith('hub-node', 'claude');

    // 2. Single-track vs dual-track collapsed version summaries.
    expect(rowByName('OpenCode').textContent).toContain('v1.19.6 · 1 个模型');
    expect(rowByName('OpenCode').textContent).not.toContain('Bridge v');
    expect(rowByName('Pi').textContent).toContain('CLI v1.12.0 · Bridge v0.3.6 · 2 个模型');

    // 3. Dual-track Pi: locked mainCliBin + editable bin + on-demand upgrade ({ upgrade: true }).
    const piRow = rowByName('Pi');
    await clickEl(piRow.querySelector('button[aria-label="展开 Pi 配置"]')!, 15);
    const piMainInput = piRow.querySelector<HTMLInputElement>('input[aria-label="Pi 主 CLI 路径"]')!;
    const piBridgeInput = piRow.querySelector<HTMLInputElement>('input[aria-label="Pi ACP Bridge 路径"]')!;
    expect(piMainInput.disabled).toBe(true);
    expect(piMainInput.placeholder).toBe('/usr/local/bin/pi');
    expect(piBridgeInput.disabled).toBe(false);
    expect(piBridgeInput.placeholder).toBe('/home/orbit/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin/pi-acp');

    const piUpgradeBtn = findButton(piRow, '按需更新', true);
    expect(piUpgradeBtn).toBeDefined();
    await clickEl(piUpgradeBtn!, 15);
    expect(installSpy).toHaveBeenLastCalledWith('hub-node', 'pi', { upgrade: true });

    await setInputValue(piBridgeInput, '/opt/custom/pi-acp');
    await clickEl(findButton(piRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'pi', { bin: '/opt/custom/pi-acp' });

    // 4. Single-track OpenCode: single executable path + one-way masked env editor.
    const ocRow = rowByName('OpenCode');
    await clickEl(ocRow.querySelector('button[aria-label="展开 OpenCode 配置"]')!, 15);
    const ocBinInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="OpenCode 可执行路径"]')!;
    expect(ocBinInput.placeholder).toBe('/home/orbit/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin/opencode');
    expect(ocRow.querySelector('input[aria-label="OpenCode 主 CLI 路径"]')).toBeNull();
    expect(ocRow.textContent).toContain('KEEP_ME');
    expect(ocRow.textContent).toContain('OLLAMA_HOST');
    expect(ocRow.textContent).toContain('REMOVE_ME');
    expect(ocRow.textContent).toContain('••••••••');

    // Saving defaultModel alone MUST NOT send untouched envKeys into setEnv or unsetEnv.
    const ocModelInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="OpenCode 默认模型"]')!;
    await setInputValue(ocModelInput, 'ollama/qwen3-coder-30b');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'opencode', {
      defaultModel: 'ollama/qwen3-coder-30b',
    });

    // Reserved keys (PATH, ORBIT_*) are blocked live and never submitted.
    const newKeyInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量名"]')!;
    const newValInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量值"]')!;
    expect(newValInput.type).toBe('password');
    const addBtn = findButton(ocRow, '添加', true)!;

    await setInputValue(newKeyInput, 'PATH');
    await setInputValue(newValInput, '/evil/bin');
    expect(ocRow.querySelector('[role="alert"]')?.textContent).toContain('保留键');
    expect((addBtn as HTMLButtonElement).disabled).toBe(true);

    const callsBeforeBlockedSave = updateSpy.mock.calls.length;
    await setInputValue(newKeyInput, 'ORBIT_TOKEN');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy.mock.calls.length).toBe(callsBeforeBlockedSave);

    // Incremental env delta: undo KEEP_ME removal, remove REMOVE_ME, update OLLAMA_HOST, add NEW_API_KEY.
    await setInputValue(newKeyInput, '');
    await setInputValue(newValInput, '');

    await clickEl(ocRow.querySelector('button[aria-label="移除环境变量 KEEP_ME"]')!, 10);
    expect(ocRow.textContent).toContain('待移除');
    await clickEl(findButton(ocRow, '撤销', true)!, 10);

    await clickEl(ocRow.querySelector('button[aria-label="移除环境变量 REMOVE_ME"]')!, 10);
    await clickEl(ocRow.querySelector('button[aria-label="更新环境变量 OLLAMA_HOST"]')!, 10);
    const editOllamaInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 OLLAMA_HOST 的值"]')!;
    expect(editOllamaInput.type).toBe('password');
    await setInputValue(editOllamaInput, 'http://127.0.0.1:11434');

    await setInputValue(newKeyInput, 'NEW_API_KEY');
    await setInputValue(newValInput, 'secret-oneway-val');
    await clickEl(addBtn, 10);

    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'opencode', {
      setEnv: {
        NEW_API_KEY: 'secret-oneway-val',
        OLLAMA_HOST: 'http://127.0.0.1:11434',
      },
      unsetEnv: ['REMOVE_ME'],
    });

    // Zero plaintext persisted to localStorage and draft inputs cleared immediately after save.
    expect(JSON.stringify(window.localStorage)).not.toContain('secret-oneway-val');
    expect(JSON.stringify(window.localStorage)).not.toContain('11434');
    expect(ocRow.querySelector('input[aria-label="更新环境变量 OLLAMA_HOST 的值"]')).toBeNull();
    expect(newKeyInput.value).toBe('');
    expect(newValInput.value).toBe('');

    // Regression 1: clicking Save with zero pending changes MUST NOT send a PATCH pinning defaultModel.
    const callsBeforeNoopSave = updateSpy.mock.calls.length;
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy.mock.calls.length).toBe(callsBeforeNoopSave);

    // Regression 2: staging a typo for an existing key via Add, then clicking Update and clearing the
    // inline input MUST remove that key from the single draft source so Save does NOT overwrite it.
    await setInputValue(newKeyInput, 'KEEP_ME');
    await setInputValue(newValInput, 'mistyped-secret');
    await clickEl(addBtn, 10);
    await clickEl(ocRow.querySelector('button[aria-label="更新环境变量 KEEP_ME"]')!, 10);
    const editKeepInput = ocRow.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 KEEP_ME 的值"]')!;
    expect(editKeepInput.value).toBe('mistyped-secret');
    await setInputValue(editKeepInput, '');
    await setInputValue(ocModelInput, 'ollama/qwen3-coder-clean');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'opencode', {
      defaultModel: 'ollama/qwen3-coder-clean',
    });

    // Regression 3: valid prototype-named env key (__proto__) is preserved via Object.fromEntries without
    // losing the key or spuriously writing defaultModel.
    await setInputValue(newKeyInput, '__proto__');
    await setInputValue(newValInput, 'proto-safe-val');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    const lastPayload = updateSpy.mock.calls.at(-1)?.[2] as { setEnv?: Record<string, string>; defaultModel?: string };
    expect(lastPayload.defaultModel).toBeUndefined();
    expect(Object.keys(lastPayload.setEnv ?? {})).toEqual(['__proto__']);
    expect(JSON.stringify(lastPayload)).toBe('{"setEnv":{"__proto__":"proto-safe-val"}}');

    // Regression 4a: un-staged bottom draft for KEEP_ME is cleared when clicking Remove on KEEP_ME above,
    // so Save honors unsetEnv: ['KEEP_ME'] instead of silently writing the stale bottom input.
    await setInputValue(newKeyInput, 'KEEP_ME');
    await setInputValue(newValInput, 'stale-bottom-secret');
    await clickEl(ocRow.querySelector('button[aria-label="移除环境变量 KEEP_ME"]')!, 10);
    expect(newKeyInput.value).toBe('');
    expect(newValInput.value).toBe('');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'opencode', {
      unsetEnv: ['KEEP_ME'],
    });

    // Regression 4b: marking KEEP_ME for removal (or inline edit) first and then typing KEEP_ME in the
    // bottom row without clicking Add blocks Save with an explicit conflict alert instead of clobbering
    // pendingUnsetEnv, whereas clicking Add explicitly stages the override.
    await clickEl(ocRow.querySelector('button[aria-label="移除环境变量 KEEP_ME"]')!, 10);
    await setInputValue(newKeyInput, 'KEEP_ME');
    await setInputValue(newValInput, 'explicit-override');
    const callsBeforeConflict = updateSpy.mock.calls.length;
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy.mock.calls.length).toBe(callsBeforeConflict);
    expect(ocRow.querySelector('[role="alert"]')?.textContent).toContain('已有待保存变更');

    await clickEl(addBtn, 10);
    expect(ocRow.textContent).not.toContain('待移除');
    expect(ocRow.textContent).toContain('待更新');
    await clickEl(findButton(ocRow, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'opencode', {
      setEnv: { KEEP_ME: 'explicit-override' },
    });

    // Preview API also supports installMachineAgent({ upgrade: true }) and sorted masked envKeys.
    const preview = createPreviewApi(Date.now(), false);
    const upgraded = await preview.installMachineAgent!('hub-node', 'pi', { upgrade: true });
    expect(upgraded.probe?.bridgeVersion).toBe('0.3.7');
    const updated = await preview.updateMachineAgent!('hub-node', 'opencode', {
      setEnv: { Z_KEY: 'v1', A_KEY: 'v2' },
      unsetEnv: ['OLLAMA_HOST'],
    });
    expect(updated.probe?.envKeys).toEqual(['A_KEY', 'Z_KEY']);
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});
