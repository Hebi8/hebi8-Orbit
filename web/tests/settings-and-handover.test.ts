// @vitest-environment happy-dom
import assert from 'node:assert/strict';
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { StrictMode, createElement } from 'react';
import { expect, test, vi } from 'vitest';
import type { AgentProbe, BootstrapResponse, GlobalAgentDefaultView, MachineView } from '../src/generated/protocol';
import { App } from '../src/App';
import { AgentList } from '../src/components/AgentList';
import { MachinesPopover } from '../src/components/MachinesPopover';
import { api, canOpenHostSetup, isDesktopShell, isIosShell, openExternalBrowserUrl, setStoredClientToken } from '../src/lib/api';
import { parseHash, paths, replaceHash } from '../src/lib/router';
import { OnboardingPage } from '../src/pages/OnboardingPage';
import { SettingsPage } from '../src/pages/SettingsPage';
import { SettingsAgentsSection } from '../src/pages/settings/SettingsAgentsSection';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import {
  clickEl,
  findButton,
  flush,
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
  GLOBAL_AGENT_SCOPE,
  SETTINGS_SECTIONS,
  resolveAgentScopeOnInit,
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

test('settings sections, initial expansion, and machine/agent deep-link transitions stay consistent', () => {
  assert.deepEqual(
    SETTINGS_SECTIONS.map((s) => s.id),
    ['general', 'companion', 'audio', 'network', 'agents', 'machines', 'updates'],
  );

  assert.equal(resolveInitialSettingsSection(undefined, settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('   ', settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', settingsMachines), 'machines');
  assert.equal(resolveInitialSettingsSection('deleted-node', settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', settingsMachines, 'agents'), 'agents');

  const execList = [
    { machineId: 'hub-node', transportMode: 'local_ws' as const },
    { machineId: 'mac-node', transportMode: 'remote_ws' as const },
    { machineId: 'deploy-vps', transportMode: 'ssh_outbound' as const },
  ];
  assert.equal(resolveAgentScopeOnInit(execList, undefined), 'hub-node');
  assert.equal(resolveAgentScopeOnInit(execList, undefined, 'mac-node'), 'mac-node');
  assert.equal(resolveAgentScopeOnInit([{ machineId: 'mac-node', transportMode: 'remote_ws' as const }], undefined), GLOBAL_AGENT_SCOPE);
  assert.equal(resolveAgentScopeOnInit(execList, '_global'), GLOBAL_AGENT_SCOPE);
  assert.equal(resolveAgentScopeOnInit(execList, 'mac-node'), 'mac-node');
  assert.equal(resolveAgentScopeOnInit(execList, 'deploy-vps'), GLOBAL_AGENT_SCOPE);
  assert.equal(resolveAgentScopeOnInit(execList, 'missing'), GLOBAL_AGENT_SCOPE);

  assert.deepEqual(parseHash(paths.settingsAgents('mac-node')), {
    name: 'settings',
    section: 'agents',
    machineId: 'mac-node',
    check: false,
  });
  assert.deepEqual(parseHash(paths.settingsAgents('mac-node', 'pi')), {
    name: 'settings',
    section: 'agents',
    machineId: 'mac-node',
    adapter: 'pi',
    check: false,
  });
  assert.deepEqual(parseHash(paths.settingsAgents('_global')), {
    name: 'settings',
    section: 'agents',
    machineId: '_global',
    check: false,
  });
  assert.deepEqual(parseHash(paths.settings('mac-node')), {
    name: 'settings',
    section: undefined,
    machineId: 'mac-node',
    check: false,
  });

  // Explicit section='agents' must NEVER bounce to `machines` and clears consumed ID so
  // Browser Back to `#/settings?machine=mac-node` re-activates `machines` and expands `mac-node`.
  const leftForAgents = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: 'mac-node',
    machines: settingsMachines,
    section: 'agents',
  });
  assert.deepEqual(leftForAgents, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: null,
    shouldClearUrlParam: false,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'mac-node',
      consumedInitialId: leftForAgents.nextConsumedId,
      machines: settingsMachines,
    }),
    {
      shouldActivateMachinesSection: true,
      nextExpandedMachine: 'mac-node',
      nextConsumedId: 'mac-node',
      shouldClearUrlParam: false,
    },
  );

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

test('slim AgentList handles install/version/deep-link while SettingsAgentsSection owns paths, upgrade, and masked env editing', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  window.localStorage.clear();
  window.location.hash = '#/onboarding';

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
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: {} });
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
    const onNavigateDetail = vi.fn();
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(AgentList, { machine, onNavigateDetail }),
        ),
      );
      await flush(20);
    });

    const rows = [...container.querySelectorAll('.ag-row')];
    const rowByName = (label: string) => rows.find((r) => r.querySelector('.ag-name')?.textContent?.trim() === label)!;

    // 1. Slim AgentList has zero duplicated accordion forms, installs cleanly, shows single/dual-track summaries, and deep-links.
    expect(container.querySelector('.ag-expand')).toBeNull();
    expect(container.querySelector('.ag-adv')).toBeNull();
    expect(findButton(rowByName('Antigravity'), '一键安装', true)).toBeUndefined();
    await clickEl(findButton(rowByName('Claude Code'), '一键安装', true)!, 15);
    expect(installSpy).toHaveBeenCalledWith('hub-node', 'claude');

    expect(rowByName('OpenCode').textContent).toContain('v1.19.6 · 1 个模型');
    expect(rowByName('OpenCode').textContent).not.toContain('Bridge v');
    expect(rowByName('Pi').textContent).toContain('CLI v1.12.0 · Bridge v0.3.6 · 2 个模型');

    await clickEl(rowByName('Pi').querySelector<HTMLButtonElement>('button[aria-label="Pi 详细配置"]')!, 15);
    expect(onNavigateDetail).toHaveBeenCalledTimes(1);
    expect(window.location.hash).toBe('#/settings?section=agents&machine=hub-node&adapter=pi');

    // 2. SettingsAgentsSection owns dual-track Pi locked paths, on-demand upgrade, and single-track OpenCode masked env editing.
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsAgentsSection, {
            machines: [machine],
            initialAgentDefaults: {},
            scope: 'hub-node',
            initialAdapter: 'pi',
            onScopeChange: () => {},
            onOpenPair: () => {},
            onRefreshAgents: () => {},
          }),
        ),
      );
      await flush(20);
    });

    const piMainInput = container.querySelector<HTMLInputElement>('input[aria-label="Pi CLI 路径"]')!;
    const piBridgeInput = container.querySelector<HTMLInputElement>('input[aria-label="Pi 协议桥接路径"]')!;
    expect(piMainInput.disabled).toBe(true);
    expect(piBridgeInput.disabled).toBe(false);

    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="更多操作"]')!, 10);
    await clickEl(findButton(container, '更新组件', true)!, 15);
    expect(installSpy).toHaveBeenLastCalledWith('hub-node', 'pi', { upgrade: true });

    await setInputValue(piBridgeInput, '/opt/custom/pi-acp');
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'pi', { bin: '/opt/custom/pi-acp' });

    // 3. Single-track OpenCode: reserved env key guard, incremental delta, and prototype-safe key (__proto__).
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="opencode"]')!, 15);
    expect(container.querySelector('input[aria-label="OpenCode 可执行路径"]')).not.toBeNull();
    expect(container.querySelector('input[aria-label="OpenCode CLI 路径"]')).toBeNull();

    const newKeyInput = container.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量名"]')!;
    const newValInput = container.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量值"]')!;
    const addBtn = findButton(container, '添加', true)!;
    await setInputValue(newKeyInput, 'PATH');
    await setInputValue(newValInput, '/evil/bin');
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('保留键');
    expect((addBtn as HTMLButtonElement).disabled).toBe(true);

    await setInputValue(newKeyInput, '');
    await setInputValue(newValInput, '');
    await clickEl(container.querySelector('button[aria-label="移除环境变量 REMOVE_ME"]')!, 10);
    await setInputValue(newKeyInput, '__proto__');
    await setInputValue(newValInput, 'proto-safe-val');
    await clickEl(addBtn, 10);
    await clickEl(findButton(container, '保存', true)!, 15);
    const lastPayload = updateSpy.mock.calls.at(-1)?.[2] as { setEnv?: Record<string, string>; unsetEnv?: string[] };
    expect(Object.keys(lastPayload.setEnv ?? {})).toEqual(['__proto__']);
    expect(lastPayload.unsetEnv).toEqual(['REMOVE_ME']);
    expect(JSON.stringify(window.localStorage)).not.toContain('proto-safe-val');

    // Preview API supports installMachineAgent({ upgrade: true }), logoutMachineAgent, testMachineAgent(livePrompt), and _global inheritance.
    const preview = createPreviewApi(Date.now(), false);
    const upgraded = await preview.installMachineAgent!('hub-node', 'pi', { upgrade: true });
    expect(upgraded.probe?.bridgeVersion).toBe('0.3.7');
    const liveRes = await preview.testMachineAgent!('hub-node', 'pi', { livePrompt: true, model: 'ollama/qwen3-coder' });
    expect((liveRes.probe?.lastTest as { live?: boolean; model?: string } | null)?.live).toBe(true);
    const logoutRes = await preview.logoutMachineAgent!('hub-node', 'pi', 'minimax-cn');
    expect(logoutRes.cleared).toEqual(['minimax-cn']);
    const updated = await preview.updateMachineAgent!('hub-node', 'opencode', {
      setEnv: { Z_KEY: 'v1', A_KEY: 'v2' },
    });
    expect(updated.probe?.envKeys).toEqual(['A_KEY', 'OLLAMA_HOST', 'Z_KEY']);
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('SettingsPage 5-section nav, SettingsMachinesSection Agent jump link, and SettingsAgentsSection dual-axis prefill work end-to-end', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  window.localStorage.clear();
  window.location.hash = '#/settings?machine=mac-node';

  try {
    const globalDefaults: Record<string, GlobalAgentDefaultView> = {
      agy: {
        adapter: 'agy',
        defaultModel: 'gemini-4-carbon',
        defaultEffort: 'high',
        systemPrompt: 'Keep concise.',
        maxLiveWorkers: 3,
      },
      claude: {
        adapter: 'claude',
        defaultModel: 'sonnet',
        defaultEffort: 'high',
        envKeys: ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL'],
        readableEnv: { ANTHROPIC_BASE_URL: 'https://api.anthropic.com' },
      },
      codex: { adapter: 'codex', defaultModel: 'gpt-5.5', defaultEffort: 'high' },
      opencode: {
        adapter: 'opencode',
        defaultModel: 'ollama/qwen3-coder',
        defaultEffort: 'medium',
        systemPrompt: 'Global OpenCode prompt',
        envKeys: ['OLLAMA_HOST'],
        readableEnv: { OLLAMA_HOST: 'http://127.0.0.1:11434' },
      },
      pi: { adapter: 'pi', defaultModel: 'ollama/qwen3-coder', defaultEffort: 'high' },
    };

    const hubNode: MachineView = makeMachine({
      machineId: 'hub-node',
      displayName: 'Hub Node',
      os: 'linux',
      role: 'full',
      transportMode: 'local_ws',
      latencyMs: 2,
      runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
      agents: [
        {
          adapter: 'agy',
          state: 'ready',
          enabled: true,
          defaultModel: 'gemini-4-carbon',
          models: ['gemini-4-carbon', 'gemini-4-neon'],
          efforts: ['low', 'medium', 'high'],
          inheritedFields: ['defaultModel', 'defaultEffort', 'systemPrompt', 'maxLiveWorkers'],
        },
        {
          adapter: 'claude',
          state: 'ready',
          enabled: true,
          defaultModel: 'sonnet',
          envKeys: ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL'],
          readableEnv: { ANTHROPIC_BASE_URL: 'https://api.anthropic.com' },
          inheritedFields: ['defaultModel', 'defaultEffort'],
          inheritedEnvKeys: ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL'],
        },
        {
          adapter: 'opencode',
          state: 'ready',
          enabled: true,
          mainCli: '/opt/linux/bin/opencode',
          bridgeBin: '/opt/linux/bin/opencode',
          bridgeVersion: '1.19.6',
          defaultModel: 'ollama/qwen3-coder-30b',
          defaultEffort: 'high',
          systemPrompt: 'Hub OpenCode prompt',
          maxLiveWorkers: 3,
          envKeys: ['OLLAMA_HOST', 'OPENROUTER_API_KEY'],
          readableEnv: { OLLAMA_HOST: 'http://127.0.0.1:11434' },
          overriddenFields: ['bin', 'defaultModel', 'defaultEffort', 'systemPrompt', 'maxLiveWorkers'],
          models: ['ollama/qwen3-coder', 'ollama/qwen3-coder-30b'],
          efforts: ['low', 'medium', 'high'],
        },
        {
          adapter: 'pi',
          state: 'ready',
          enabled: true,
          bridgeVersion: '0.3.6',
          mainCliVersion: '1.12.0',
          defaultModel: 'ollama/qwen3-coder',
          models: ['ollama/qwen3-coder'],
          efforts: ['low', 'medium', 'high'],
        },
      ],
    });

    const macNode: MachineView = makeMachine({
      machineId: 'mac-node',
      displayName: 'Mac Node',
      os: 'darwin',
      role: 'full',
      transportMode: 'remote_ws',
      latencyMs: 18,
      runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
      agents: [
        {
          adapter: 'agy',
          state: 'ready',
          enabled: true,
          defaultModel: 'gemini-4-neon',
          overriddenFields: ['defaultModel'],
          inheritedFields: ['defaultEffort', 'systemPrompt', 'maxLiveWorkers'],
          defaultEffort: 'high',
          systemPrompt: 'Keep concise.',
          maxLiveWorkers: 3,
        },
        {
          adapter: 'claude',
          state: 'ready',
          enabled: true,
          defaultModel: 'sonnet',
          envKeys: ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL'],
          readableEnv: { ANTHROPIC_BASE_URL: 'https://api.anthropic.com' },
          inheritedFields: ['defaultModel', 'defaultEffort'],
          inheritedEnvKeys: ['ANTHROPIC_API_KEY', 'ANTHROPIC_BASE_URL'],
        },
        {
          adapter: 'opencode',
          state: 'ready',
          enabled: true,
          mainCli: '/opt/homebrew/bin/opencode',
          bridgeBin: '/opt/homebrew/bin/opencode',
          bridgeVersion: '1.19.6',
          defaultModel: 'ollama/qwen3-coder',
          defaultEffort: 'medium',
          systemPrompt: 'Global OpenCode prompt',
          envKeys: ['OLLAMA_HOST'],
          readableEnv: { OLLAMA_HOST: 'http://127.0.0.1:11434' },
          inheritedFields: ['defaultModel', 'defaultEffort', 'systemPrompt'],
          inheritedEnvKeys: ['OLLAMA_HOST'],
        },
        {
          adapter: 'pi',
          state: 'needs_login',
          enabled: true,
          canInstall: true,
          managedInstalled: true,
        },
      ],
    });

    vi.spyOn(api, 'listMachines').mockResolvedValue([hubNode, macNode]);
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: globalDefaults });
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });
    vi.spyOn(api, 'getMachineMCPCatalog').mockResolvedValue({ machineId: 'mac-node', configPath: '', servers: [] });
    vi.spyOn(api, 'getNetworkSettings').mockResolvedValue({
      workspaceName: 'Test Workspace',
      tailscaleAvailable: false,
      tailscaleShared: false,
    });
    vi.spyOn(api, 'getVoiceSettings').mockResolvedValue({ provider: 'native', hubNativeAvailable: true, hasApiKey: false });
    vi.spyOn(api, 'getCompanionSettings').mockResolvedValue({ displayName: 'Hebi8' });
    vi.spyOn(api, 'listClients').mockResolvedValue([]);
    vi.spyOn(api, 'getFleetUpdateStatus').mockResolvedValue({
      hubVersion: '0.3.6',
      hubOs: 'linux',
      hubArch: 'arm64',
      latest: null,
      config: { autoCheck: false, checkIntervalMinutes: 60, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
      nodes: [],
      fleetJob: null,
    });
    const updateGlobalSpy = vi.spyOn(api, 'updateGlobalAgentDefault').mockResolvedValue({ agentDefaults: globalDefaults });
    const updateMachineSpy = vi.spyOn(api, 'updateMachineAgent').mockResolvedValue({
      machineId: 'mac-node',
      adapter: 'opencode',
      probe: macNode.agents![1],
      agents: macNode.agents!,
    });

    const boot: BootstrapResponse = {
      workspaceName: 'Test Workspace',
      projects: [],
      machines: [hubNode, macNode],
      agentDefaults: globalDefaults,
      openInboxItems: [],
      activeTasks: [],
      paThreads: [],
      paState: { paId: 'hebi8', focusPointers: [], lastReadEventSeq: 0, updatedAt: Date.now() },
      snapshotSeq: 1,
    };

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    // 1. Backward-compatible `#/settings?machine=mac-node` opens `machines` (`机器与目录`) with compact Agent link.
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsPage, { boot, initialMachineId: 'mac-node' }),
        ),
      );
      await flush(30);
    });

    const navLabels = [...container.querySelectorAll('.set-nav-item .set-nav-lbl')].map((el) => el.textContent?.trim());
    expect(navLabels).toEqual(['常规与外观', '主线助手', '音频与语音', '网络与主控', 'Agent', '机器与目录', '版本与更新']);
    expect(container.querySelector('.set-hd h2')?.textContent).toBe('机器与目录');
    expect(container.textContent).toContain('常规机器');
    expect(container.textContent).toContain('仅执行机器');
    expect(container.textContent).not.toContain('完整设备');
    expect(container.textContent).not.toContain('受限节点');
    expect(container.querySelector('.ag-row')).toBeNull();
    expect(findButton(container, 'Agent 接入引导', true)).toBeUndefined();
    expect(container.querySelector('[data-agent-attention-dot="true"]')).not.toBeNull();
    const manageAgentsBtn = findButton(container, '管理 Agent →', true);
    expect(manageAgentsBtn).toBeDefined();
    await clickEl(manageAgentsBtn!, 15);
    expect(window.location.hash).toBe('#/settings?section=agents&machine=mac-node&adapter=pi');

    // 2. Deep-link `#/settings?section=agents&machine=mac-node` opens Agent workbench on `mac-node` and lands on first attention adapter (`pi`).
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsPage, { boot, section: 'agents', initialMachineId: 'mac-node' }),
        ),
      );
      await flush(30);
    });

    expect(container.querySelector('.ag-scope-pill[data-scope="mac-node"]')?.getAttribute('aria-selected')).toBe('true');
    // A1 visual contract: single-axis 760px .set-wrap (no .is-agents jump), no .ag-rail second sidebar,
    // no traffic-light latency pills, flat horizontal Agent tablist with StatusMark (needs_login -> needs-you), and native .seg effort selector.
    expect(container.querySelector('.set-wrap.is-agents')).toBeNull();
    expect(container.querySelector('.set-pane.is-agents')).toBeNull();
    expect(container.querySelector('.ag-rail')).toBeNull();
    expect(container.querySelector('.ag-scope-lat')).toBeNull();
    expect(container.querySelector('.ag-effort-seg')).toBeNull();
    expect(container.querySelector('[role="tablist"][aria-label="Agent"]')).not.toBeNull();
    expect(container.querySelector('[role="tab"][data-adapter="agy"] [data-status-mark="ready"]')).not.toBeNull();
    expect(container.querySelector('[role="tab"][data-adapter="pi"] [data-status-mark="needs-you"]')).not.toBeNull();
    expect(container.querySelector('[role="tab"][data-adapter="pi"]')?.getAttribute('aria-selected')).toBe('true');

    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="agy"]')!, 15);
    expect(container.querySelector('.seg.set-seg[role="radiogroup"][aria-label="Antigravity 默认思考档位"]')).not.toBeNull();

    // 2a. Prefill full undo (`撤销预填`): prefill mac-node agy from 通用默认 (`gemini-4-carbon`),
    // then undo -> model MUST revert to `gemini-4-neon` and Save sends zero PATCH!
    const agyModelIn = container.querySelector<HTMLInputElement>('input[aria-label="Antigravity 默认模型"]')!;
    expect(agyModelIn.value).toBe('gemini-4-neon');
    await clickEl(findButton(container, '从其他配置预填')!, 15);
    const globalPrefillItem = [...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) =>
      el.textContent?.includes('通用默认'),
    )!;
    await clickEl(globalPrefillItem, 15);
    expect(agyModelIn.value).toBe('gemini-4-carbon');
    await clickEl(findButton(container, '撤销预填', true)!, 15);
    expect(agyModelIn.value).toBe('gemini-4-neon');
    const callsAfterUndo = updateMachineSpy.mock.calls.length;
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateMachineSpy.mock.calls.length).toBe(callsAfterUndo);

    // 2b. Reset local override `恢复默认` on mac-node agy defaultModel sends empty string.
    const resetModelBtn = container.querySelector<HTMLButtonElement>('button[aria-label="恢复默认模型为通用默认"]');
    expect(resetModelBtn).not.toBeNull();
    await clickEl(resetModelBtn!, 10);
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateMachineSpy).toHaveBeenLastCalledWith('mac-node', 'agy', { defaultModel: '' });

    // 2c. Existing same-name inherited secret key (`ANTHROPIC_API_KEY` on Claude Code):
    // unchecking copySecrets MUST render an empty manual password input; re-checking MUST wipe it
    // and submit copyEnvFrom/copyEnvKeys without leaking the typed manual value into setEnv!
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 15);
    await clickEl(findButton(container, '从其他配置预填')!, 15);
    const hubClaudeItem = [...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) =>
      el.textContent?.includes('Hub Node'),
    )!;
    await clickEl(hubClaudeItem, 15);
    const claudeCopyChk = container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!;
    expect(claudeCopyChk.checked).toBe(true);
    await clickEl(claudeCopyChk, 10);
    const existingManualIn = container.querySelector<HTMLInputElement>('input[aria-label="手动填写环境变量 ANTHROPIC_API_KEY 的值"]')!;
    expect(existingManualIn).not.toBeNull();
    expect(existingManualIn.type).toBe('password');
    expect(existingManualIn.value).toBe('');
    await setInputValue(existingManualIn, 'stale-typed-claude-secret');
    // Re-check copySecrets -> MUST clear stale typed value and send copyEnvFrom + copyEnvKeys ONLY!
    await clickEl(claudeCopyChk, 10);
    expect(claudeCopyChk.checked).toBe(true);
    await clickEl(findButton(container, '保存', true)!, 15);
    const recheckedPayload = updateMachineSpy.mock.calls.at(-1)?.[2];
    expect(recheckedPayload?.copyEnvFrom).toBe('hub-node');
    expect(recheckedPayload?.copyEnvKeys).toEqual(['ANTHROPIC_API_KEY']);
    expect(recheckedPayload?.setEnv?.ANTHROPIC_API_KEY).toBeUndefined();
    expect(JSON.stringify(recheckedPayload)).not.toContain('stale-typed-claude-secret');

    // 2b. Prefill -> click inline "本机覆盖" on secret -> click "取消": MUST restore server-side copyEnvFrom/copyEnvKeys!
    await clickEl(findButton(container, '从其他配置预填')!, 15);
    const hubClaudeItemCancel = [...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) =>
      el.textContent?.includes('Hub Node'),
    )!;
    await clickEl(hubClaudeItemCancel, 15);
    const overrideBtn = container.querySelector<HTMLButtonElement>(
      'button[aria-label="本机覆盖环境变量 ANTHROPIC_API_KEY"], button[aria-label="更新环境变量 ANTHROPIC_API_KEY"]',
    )!;
    expect(overrideBtn).not.toBeNull();
    await clickEl(overrideBtn, 10);
    expect(container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!.checked).toBe(false);
    await clickEl(findButton(container, '取消', true)!, 10);
    expect(container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!.checked).toBe(true);
    await clickEl(findButton(container, '保存', true)!, 15);
    const cancelledOverridePayload = updateMachineSpy.mock.calls.at(-1)?.[2];
    expect(cancelledOverridePayload?.copyEnvFrom).toBe('hub-node');
    expect(cancelledOverridePayload?.copyEnvKeys).toEqual(['ANTHROPIC_API_KEY']);
    expect(cancelledOverridePayload?.setEnv?.ANTHROPIC_API_KEY).toBeUndefined();

    // 3. Flat horizontal tab invariant: select `OpenCode`, switch `mac-node` -> `_global` -> `hub-node` -> `mac-node`,
    // selected adapter MUST stay `opencode` with zero accordion chevrons.
    const opencodeTab = container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="opencode"]')!;
    await clickEl(opencodeTab, 15);
    expect(opencodeTab.getAttribute('aria-selected')).toBe('true');
    expect(container.querySelector('.ag-expand')).toBeNull();

    // Type an ephemeral secret before switching scope -> MUST wipe on switch and never touch localStorage.
    const keyInputBeforeSwitch = container.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量名"]')!;
    const valInputBeforeSwitch = container.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量值"]')!;
    await setInputValue(keyInputBeforeSwitch, 'TEMP_SECRET_KEY');
    await setInputValue(valInputBeforeSwitch, 'ephemeral-top-secret');

    await clickEl(container.querySelector<HTMLButtonElement>('.ag-scope-pill[data-scope="_global"]')!, 15);
    expect(container.querySelector('[role="tab"][data-adapter="opencode"]')?.getAttribute('aria-selected')).toBe('true');
    expect(container.textContent).toContain('http://127.0.0.1:11434');
    expect(JSON.stringify(window.localStorage)).not.toContain('ephemeral-top-secret');

    // Save global default prompt + effort -> calls updateGlobalAgentDefault.
    const globalPrompt = container.querySelector<HTMLTextAreaElement>('textarea[aria-label="OpenCode Agent 附加提示词"]')!;
    await setInputValue(globalPrompt, 'Updated global standard prompt');
    await clickEl(findButton(container, 'High', true)!, 10);
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateGlobalSpy).toHaveBeenLastCalledWith('opencode', {
      defaultEffort: 'high',
      systemPrompt: 'Updated global standard prompt',
    });

    // Switch back to `mac-node` -> ephemeral secret is wiped and `opencode` stays selected.
    await clickEl(container.querySelector<HTMLButtonElement>('.ag-scope-pill[data-scope="mac-node"]')!, 15);
    expect(container.querySelector('[role="tab"][data-adapter="opencode"]')?.getAttribute('aria-selected')).toBe('true');
    expect(container.querySelector<HTMLInputElement>('input[aria-label="OpenCode 新增环境变量值"]')!.value).toBe('');

    // 4. Cross-machine prefill (`hub-node` linux -> `mac-node` darwin):
    // readable URL prefilled, cross-OS bin skipped, secret copied via `copyEnvFrom` + `copyEnvKeys` with zero plaintext!
    await clickEl(findButton(container, '从其他配置预填')!, 15);
    const hubPrefillItem = [...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) =>
      el.textContent?.includes('Hub Node'),
    )!;
    expect(hubPrefillItem).toBeDefined();
    expect(hubPrefillItem.textContent).toContain('跨系统跳过路径');
    await clickEl(hubPrefillItem, 15);

    expect(container.textContent).toContain('跨系统已跳过可执行路径');
    expect(container.textContent).toContain('同时沿用源配置的 1 项已存密钥（服务端内部复制，零明文回显）');
    const copyChk = container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!;
    expect(copyChk.checked).toBe(true);

    await clickEl(findButton(container, '保存', true)!, 15);
    const prefillPayload = updateMachineSpy.mock.calls.at(-1)?.[2];
    expect(prefillPayload).toEqual({
      defaultModel: 'ollama/qwen3-coder-30b',
      defaultEffort: 'high',
      systemPrompt: 'Hub OpenCode prompt',
      maxLiveWorkers: 3,
      copyEnvFrom: 'hub-node',
      copyEnvKeys: ['OPENROUTER_API_KEY'],
      setEnv: { OLLAMA_HOST: 'http://127.0.0.1:11434' },
    });
    expect(prefillPayload?.bin).toBeUndefined();
    expect(prefillPayload?.mainCliBin).toBeUndefined();
    expect(JSON.stringify(window.localStorage)).not.toContain('OPENROUTER_API_KEY');

    // 5. Prefill again and UNCHECK `copySecrets` -> switches OPENROUTER_API_KEY to empty manual password input and omits copyEnvFrom!
    await clickEl(findButton(container, '从其他配置预填')!, 15);
    const hubPrefillItem2 = [...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) =>
      el.textContent?.includes('Hub Node'),
    )!;
    await clickEl(hubPrefillItem2, 15);
    const copyChk2 = container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!;
    await clickEl(copyChk2, 10);
    expect(copyChk2.checked).toBe(false);
    const manualSecretIn = container.querySelector<HTMLInputElement>('input[aria-label="手动填写环境变量 OPENROUTER_API_KEY 的值"]')!;
    expect(manualSecretIn).not.toBeNull();
    expect(manualSecretIn.type).toBe('password');
    expect(manualSecretIn.value).toBe('');
    await setInputValue(manualSecretIn, 'mac-local-secret');
    await clickEl(findButton(container, '保存', true)!, 15);
    const manualPayload = updateMachineSpy.mock.calls.at(-1)?.[2];
    expect(manualPayload?.copyEnvFrom).toBeUndefined();
    expect(manualPayload?.copyEnvKeys).toBeUndefined();
    expect(manualPayload?.setEnv).toEqual({
      OLLAMA_HOST: 'http://127.0.0.1:11434',
      OPENROUTER_API_KEY: 'mac-local-secret',
    });
    expect(JSON.stringify(window.localStorage)).not.toContain('mac-local-secret');

    // 6. Browser Back from Agent workbench back to `#/settings?machine=mac-node` re-activates
    // `machines` (`机器与目录`) and expands `mac-node` without staying stuck on `Agent`.
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsPage, { boot, section: undefined, initialMachineId: 'mac-node' }),
        ),
      );
      await flush(30);
    });
    expect(container.querySelector('.set-hd h2')?.textContent).toBe('机器与目录');
    const macHeader = [...container.querySelectorAll('.set-mach-hd')].find((el) => el.textContent?.includes('Mac Node'));
    expect(macHeader?.getAttribute('aria-expanded')).toBe('true');

    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('settings floating modal preserves underlying route, supports ⌘,/Esc/backdrop/deep-link, and live-updates companion identity', async () => {
  const origFetch = globalThis.fetch;
  const origWS = globalThis.WebSocket;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });

  const preview = createPreviewApi(Date.now(), false);
  const boot = await preview.bootstrap();
  const targetTask = boot.activeTasks.find((t) => !t.parentTaskId && t.projectId !== '_pa') ?? boot.activeTasks[0];
  expect(targetTask).toBeTruthy();

  try {
    URL.createObjectURL = vi.fn(() => 'blob:avatar-preview-1');
    URL.revokeObjectURL = vi.fn();
    vi.stubGlobal('WebSocket', class { static OPEN = 1; close() {} });
    globalThis.fetch = vi.fn(async () => new Response('{}')) as typeof fetch;

    setStoredClientToken('client-test');
    useWorkbenchStore.setState({
      settingsModal: { open: false },
      companionSettings: null,
      cmdkOpen: false,
      machinesOpen: false,
      review: null,
      toast: null,
    });

    vi.spyOn(api, 'bootstrap').mockImplementation(preview.bootstrap);
    vi.spyOn(api, 'listMachines').mockImplementation(preview.listMachines);
    vi.spyOn(api, 'listProjectTasks').mockImplementation(preview.listProjectTasks);
    vi.spyOn(api, 'listAllTasks').mockImplementation(preview.listAllTasks);
    vi.spyOn(api, 'getTaskTimeline').mockImplementation(preview.getTaskTimeline);
    vi.spyOn(api, 'getAttemptRaw').mockImplementation(preview.getAttemptRaw);
    vi.spyOn(api, 'getHebi8Main').mockImplementation(preview.getHebi8Main);
    vi.spyOn(api, 'getHebi8Inbox').mockImplementation(preview.getHebi8Inbox);
    vi.spyOn(api, 'getBusBackplane').mockImplementation(preview.getBusBackplane);
    vi.spyOn(api, 'getNetworkSettings').mockImplementation(preview.getNetworkSettings);
    vi.spyOn(api, 'getVoiceSettings').mockImplementation(preview.getVoiceSettings);
    vi.spyOn(api, 'getCompanionSettings').mockImplementation(preview.getCompanionSettings);
    const updateCompanionSpy = vi.spyOn(api, 'updateCompanionSettings').mockImplementation(preview.updateCompanionSettings);
    const uploadBlobSpy = vi.spyOn(api, 'uploadBlob').mockImplementation(preview.uploadBlob);
    vi.spyOn(api, 'fetchBlob').mockImplementation(preview.fetchBlob);
    vi.spyOn(api, 'getFleetUpdateStatus').mockImplementation(preview.getFleetUpdateStatus);
    vi.spyOn(api, 'listClients').mockResolvedValue([]);
    vi.spyOn(api, 'createWSTicket').mockResolvedValue({ ticket: 'fixture' });

    window.history.replaceState(null, '', paths.session(targetTask.taskId));
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(App)));
    });
    await vi.waitFor(() => {
      expect(container.querySelector('.stage .tl .turn')).not.toBeNull();
    });
    const stageNodeBefore = container.querySelector('.stage');
    const composerInput = container.querySelector<HTMLTextAreaElement>('.composer textarea');
    expect(composerInput).not.toBeNull();
    await act(async () => {
      composerInput!.focus();
    });
    expect(document.activeElement).toBe(composerInput);

    // 1. Open floating settings modal with ⌘, — underlying SessionPage stays mounted, focus moves into dialog, and background app becomes inert!
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: ',', metaKey: true, bubbles: true }));
    });
    const dialog = container.querySelector<HTMLElement>('[role="dialog"][aria-modal="true"][aria-label="设置"]');
    expect(dialog).not.toBeNull();
    expect(container.querySelector('.stage')).toBe(stageNodeBefore);
    expect(dialog!.contains(document.activeElement)).toBe(true);
    expect(document.activeElement).not.toBe(composerInput);
    expect(container.querySelector('.app')?.hasAttribute('inert')).toBe(true);

    // Tabbing inside Settings modal wraps cleanly within dialog focusables and never leaks back to Composer.
    await act(async () => {
      dialog!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true }));
    });
    expect(dialog!.contains(document.activeElement)).toBe(true);

    const navButtons = [...dialog!.querySelectorAll('.set-nav-item')];
    expect(navButtons.map((b) => b.textContent?.trim())).toEqual([
      '常规与外观',
      '主线助手',
      '音频与语音',
      '网络与主控',
      'Agent',
      '机器与目录',
      '版本与更新',
    ]);

    // 2. Switch to 主线助手 tab, rename companion & upload avatar, verify propagation across Sidebar & MobileTabs & CommandPalette.
    await clickEl(navButtons[1] as HTMLElement, 10);
    const nameInput = dialog!.querySelector<HTMLInputElement>('input[aria-label="主线助手名称"]');
    expect(nameInput).not.toBeNull();
    await setInputValue(nameInput!, 'Astra');
    await clickEl(findButton(dialog as HTMLElement, '保存', true)!, 15);
    expect(updateCompanionSpy).toHaveBeenCalledWith({ displayName: 'Astra' });
    expect(container.querySelector('.side .quick')?.textContent).toContain('Astra');
    expect(container.querySelector('.mtabs')?.textContent).toContain('Astra');

    // Upload avatar image via file input -> calls uploadBlob + updateCompanionSettings({ avatarSha256 }).
    const fileInput = dialog!.querySelector<HTMLInputElement>('input[aria-label="选择主线助手头像图片"]');
    expect(fileInput).not.toBeNull();
    const avatarFile = new File([new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10])], 'avatar.png', { type: 'image/png' });
    Object.defineProperty(fileInput!, 'files', { configurable: true, value: [avatarFile] });
    await act(async () => {
      fileInput!.dispatchEvent(new Event('change', { bubbles: true }));
      await new Promise((r) => setTimeout(r, 25));
    });
    expect(uploadBlobSpy).toHaveBeenCalledTimes(1);
    const uploadedSha = uploadBlobSpy.mock.calls[0][0];
    expect(updateCompanionSpy).toHaveBeenLastCalledWith({ avatarSha256: uploadedSha });
    await vi.waitFor(() => {
      expect(container.querySelector('.side [data-companion-avatar="image"] img')).not.toBeNull();
    });

    // Reset back to defaults.
    await clickEl(findButton(dialog as HTMLElement, '恢复默认图标与名称', false)!, 15);
    expect(updateCompanionSpy).toHaveBeenLastCalledWith({ displayName: '', avatarSha256: '' });
    expect(container.querySelector('.side .quick')?.textContent).toContain('Hebi8');
    expect(container.querySelector('.side [data-companion-avatar="fallback"]')).not.toBeNull();

    // 3. Switch to 音频与语音 tab and confirm voice controls live there.
    await clickEl(navButtons[2] as HTMLElement, 10);
    expect(dialog!.querySelector('[role="group"][aria-label="听写引擎"]')).not.toBeNull();

    // 4. Esc dismisses floating settings modal without unmounting SessionPage, clears inert, and restores focus to Composer.
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    });
    expect(container.querySelector('[role="dialog"][aria-label="设置"]')).toBeNull();
    expect(container.querySelector('.stage')).toBe(stageNodeBefore);
    expect(container.querySelector('.app')?.hasAttribute('inert')).toBe(false);
    expect(document.activeElement).toBe(composerInput);

    // 5. Deep-link `#/settings?section=companion` opens modal over SessionPage and backdrop dismiss cleans up hash without bouncing.
    await act(async () => {
      replaceHash(paths.settingsSection('companion'));
    });
    expect(container.querySelector('[role="dialog"][aria-label="设置"]')).not.toBeNull();
    expect(container.querySelector('input[aria-label="主线助手名称"]')).not.toBeNull();
    expect(container.querySelector('.stage')).toBe(stageNodeBefore);

    const backdrop = container.querySelector<HTMLElement>('[data-settings-backdrop="true"]');
    expect(backdrop).not.toBeNull();
    await act(async () => {
      backdrop!.click();
    });
    expect(container.querySelector('[role="dialog"][aria-label="设置"]')).toBeNull();
    expect(window.location.hash).toBe(paths.session(targetTask.taskId));
    expect(container.querySelector('.stage')).toBe(stageNodeBefore);
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    container.remove();
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
    globalThis.fetch = origFetch;
    globalThis.WebSocket = origWS;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('iOS shell routes external Passkey links via orbitIos postMessage and exposes Hub setup controls in MachinesPopover and OnboardingPage', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  const postMessage = vi.fn();
  const origIosFlag = window.__ORBIT_IOS_SHELL__;
  const origWebkit = window.webkit;

  try {
    window.__ORBIT_IOS_SHELL__ = true;
    window.webkit = { messageHandlers: { orbitIos: { postMessage } } };

    expect(isIosShell()).toBe(true);
    expect(isDesktopShell()).toBe(false);
    expect(canOpenHostSetup()).toBe(true);

    // 1. Direct helper posts { type: 'openExternal', url } on iOS shell instead of popup-blocked <a target="_blank">.
    openExternalBrowserUrl('https://orbit.example.ts.net/arm/req_direct');
    expect(postMessage).toHaveBeenCalledWith({
      type: 'openExternal',
      url: 'https://orbit.example.ts.net/arm/req_direct',
    });

    // 2. SettingsMachinesSection async Passkey enroll routes via orbitIos openExternal message handler.
    postMessage.mockClear();
    const hubMachine = makeMachine({
      machineId: 'hub-node',
      displayName: 'Hub Node',
      role: 'full',
      transportMode: 'local_ws',
      runnerCapabilities: ['agents.v1'],
      agents: [{ adapter: 'agy', state: 'ready', enabled: true }],
    });
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'orbit.example.ts.net' });
    vi.spyOn(api, 'createArmSetupLink').mockResolvedValue({
      setupUrl: 'https://orbit.example.ts.net/arm/setup_ios_1',
      expiresAt: Date.now() + 60_000,
    });
    await renderMachinesSection({
      container,
      root,
      machines: [hubMachine],
      actualHubMachineId: 'hub-node',
      effectiveLocalId: 'hub-node',
    });
    const enrollBtn = findButton(container, '注册 Passkey');
    expect(enrollBtn).toBeDefined();
    expect((enrollBtn as HTMLButtonElement).disabled).toBe(false);
    await clickEl(enrollBtn!, 15);
    expect(postMessage).toHaveBeenCalledWith({
      type: 'openExternal',
      url: 'https://orbit.example.ts.net/arm/setup_ios_1',
    });

    // 3. MachinesPopover exposes 切换网络 (openSetup) on iOS shell while keeping desktop updater off.
    postMessage.mockClear();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(MachinesPopover, {
            machines: [hubMachine],
            defaultWorkspaceName: 'Orbit LAN',
            currentMachineId: 'hub-node',
          }),
        ),
      );
      await flush(15);
    });
    const switchNetBtn = findButton(container, '切换网络');
    expect(switchNetBtn).toBeDefined();
    await clickEl(switchNetBtn!, 10);
    expect(postMessage).toHaveBeenCalledWith({ type: 'openSetup' });

    // 4. OnboardingPage exposes 切换到已有 Hebi8/Orbit 网络 on iOS shell.
    postMessage.mockClear();
    const onbBoot: BootstrapResponse = {
      workspaceName: 'Orbit LAN',
      projects: [],
      machines: [hubMachine],
      openInboxItems: [],
      activeTasks: [],
      paThreads: [],
      paState: { paId: 'hebi8', focusPointers: [], lastReadEventSeq: 0, updatedAt: Date.now() },
      setup: { currentMachineId: 'hub-node', activeDutyMachineId: 'hub-node' },
      snapshotSeq: 1,
    };
    await act(async () => {
      root.render(
        createElement(QueryClientProvider, { client: qc }, createElement(OnboardingPage, { boot: onbBoot })),
      );
      await flush(15);
    });
    const onbSwitchBtn = findButton(container, '切换到已有 Hebi8/Orbit 网络');
    expect(onbSwitchBtn).toBeDefined();
    await clickEl(onbSwitchBtn!, 10);
    expect(postMessage).toHaveBeenCalledWith({ type: 'openSetup' });

    // 5. Plain web browser hides Hub setup buttons and falls back to <a target="_blank"> click.
    delete window.__ORBIT_IOS_SHELL__;
    delete window.webkit;
    expect(canOpenHostSetup()).toBe(false);
    const clickedAnchors: Array<{ href: string; target: string; rel: string }> = [];
    const anchorClickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clickedAnchors.push({ href: this.href, target: this.target, rel: this.rel });
    });
    openExternalBrowserUrl('https://orbit.example.ts.net/arm/req_web');
    expect(clickedAnchors).toEqual([
      { href: 'https://orbit.example.ts.net/arm/req_web', target: '_blank', rel: 'noopener noreferrer' },
    ]);
    anchorClickSpy.mockRestore();

    await act(async () => {
      root.render(
        createElement(QueryClientProvider, { client: qc }, createElement(OnboardingPage, { boot: onbBoot })),
      );
      await flush(10);
    });
    expect(findButton(container, '切换到已有 Hebi8/Orbit 网络')).toBeUndefined();
    expect(container.querySelector('.node-local-pill')).toBeNull();
  } finally {
    if (origIosFlag === undefined) delete window.__ORBIT_IOS_SHELL__;
    else window.__ORBIT_IOS_SHELL__ = origIosFlag;
    if (origWebkit === undefined) delete window.webkit;
    else window.webkit = origWebkit;
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    vi.restoreAllMocks();
  }
});

test('AgentDetailPane cross-tab cache guards abandoned copy secrets, credentialed URLs, prefill undo, and late in-flight saves', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);

  const hubNode = makeMachine({
    machineId: 'hub-node',
    displayName: 'Hub Node',
    role: 'full',
    os: 'linux',
    transportMode: 'local_ws',
    runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
    agents: [
      {
        adapter: 'pi',
        state: 'ready',
        enabled: true,
        defaultModel: 'hub-model',
        envKeys: ['MINIMAX_API_KEY', 'MINIMAX_BASE_URL'],
        readableEnv: { MINIMAX_BASE_URL: 'https://api.minimaxi.com/v1' },
      },
      { adapter: 'claude', state: 'ready', enabled: true },
    ],
  });
  const macNode = makeMachine({
    machineId: 'mac-node',
    displayName: 'Mac Node',
    role: 'full',
    os: 'darwin',
    transportMode: 'remote_ws',
    runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
    agents: [
      {
        adapter: 'pi',
        state: 'ready',
        enabled: true,
        defaultModel: 'mac-server-model',
        envKeys: ['MINIMAX_API_KEY', 'MINIMAX_BASE_URL'],
        readableEnv: { MINIMAX_BASE_URL: 'https://api.minimaxi.com/v1' },
      },
      { adapter: 'claude', state: 'ready', enabled: true },
    ],
  });

  try {
    vi.spyOn(api, 'listMachines').mockResolvedValue([hubNode, macNode]);
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: {} });
    let resolveFirstSave!: (v: Awaited<ReturnType<typeof api.updateMachineAgent>>) => void;
    let resolveInFlightPrefillSave!: (v: Awaited<ReturnType<typeof api.updateMachineAgent>>) => void;
    const updateSpy = vi
      .spyOn(api, 'updateMachineAgent')
      .mockResolvedValueOnce({ machineId: 'mac-node', adapter: 'pi', agents: macNode.agents!, probe: macNode.agents![0] })
      .mockImplementationOnce(() => new Promise((resolve) => { resolveFirstSave = resolve; }))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveInFlightPrefillSave = resolve; }))
      .mockResolvedValueOnce({ machineId: 'mac-node', adapter: 'pi', agents: macNode.agents!, probe: macNode.agents![0] });

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          StrictMode,
          null,
          createElement(
            QueryClientProvider,
            { client: qc },
            createElement(SettingsAgentsSection, {
              machines: [hubNode, macNode],
              initialAgentDefaults: {},
              scope: 'mac-node',
              initialAdapter: 'pi',
              onScopeChange: () => {},
              onOpenPair: () => {},
              onRefreshAgents: () => {},
            }),
          ),
        ),
      );
      await flush(15);
    });

    // 1. Edit model -> prefill from Hub Node -> manually replace MINIMAX_API_KEY + type credentialed URL -> switch tabs and return.
    const modelIn = () => container.querySelector<HTMLInputElement>('input[aria-label="Pi 默认模型"]')!;
    await setInputValue(modelIn(), 'mac-draft-before-prefill');
    await clickEl(findButton(container, '从其他配置预填')!, 10);
    await clickEl([...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) => el.textContent?.includes('Hub Node'))!, 10);
    expect(modelIn().value).toBe('hub-model');

    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="更新环境变量 MINIMAX_API_KEY"]')!, 10);
    await setInputValue(container.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 MINIMAX_API_KEY 的值"]')!, 'my-manual-key');
    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="更新环境变量 MINIMAX_BASE_URL"]')!, 10);
    await setInputValue(container.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 MINIMAX_BASE_URL 的值"]')!, 'https://user:pass@example.com/v1');

    // Switch tab away and back.
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 10);

    // Abandoned copy secret MUST remain 0 (never flip back to 1) & credentialed URL MUST NOT be cached.
    expect(container.querySelector<HTMLInputElement>('.ag-prefill-chk input[type="checkbox"]')!.checked).toBe(false);
    expect(container.textContent).toContain('已沿用 0 / 1');
    expect(container.textContent).not.toContain('user:pass@');

    // Undo prefill after tab switch MUST restore pre-prefill model draft ('mac-draft-before-prefill').
    await clickEl(findButton(container, '撤销预填', true)!, 10);
    expect(modelIn().value).toBe('mac-draft-before-prefill');

    // Re-prefill, override secret, switch tab away & back, save -> payload MUST NOT include copyEnvKeys!
    await clickEl(findButton(container, '从其他配置预填')!, 10);
    await clickEl([...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) => el.textContent?.includes('Hub Node'))!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="更新环境变量 MINIMAX_API_KEY"]')!, 10);
    await setInputValue(container.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 MINIMAX_API_KEY 的值"]')!, 'manual-only');
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 10);
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateSpy.mock.calls[0]?.[2]?.copyEnvKeys).toBeUndefined();

    // 2. Late in-flight save MUST NOT wipe newer edits made after switching away & back.
    await setInputValue(modelIn(), 'draft-v1');
    await clickEl(findButton(container, '保存', true)!, 10); // starts 2nd mock (pending)
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 10);
    await setInputValue(modelIn(), 'draft-v2-newer');
    await act(async () => {
      resolveFirstSave({ machineId: 'mac-node', adapter: 'pi', agents: macNode.agents!, probe: macNode.agents![0] });
      await flush(15);
    });
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 10);
    expect(modelIn().value).toBe('draft-v2-newer');

    // 3. Prefill + Save -> switch away & back with NO new edit before save resolves -> settling clears prefill so next save does NOT resend copyEnvKeys.
    await clickEl(findButton(container, '从其他配置预填')!, 10);
    await clickEl([...container.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) => el.textContent?.includes('Hub Node'))!, 10);
    await clickEl(findButton(container, '保存', true)!, 10); // starts 3rd mock (pending, with copyEnvKeys)
    expect(updateSpy.mock.calls[2]?.[2]?.copyEnvKeys).toEqual(['MINIMAX_API_KEY']);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 10);
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 10);
    await act(async () => {
      resolveInFlightPrefillSave({ machineId: 'mac-node', adapter: 'pi', agents: macNode.agents!, probe: macNode.agents![0] });
      await flush(15);
    });
    expect(findButton(container, '撤销预填', true)).toBeUndefined();
    await setInputValue(modelIn(), 'post-prefill-model-only');
    await clickEl(findButton(container, '保存', true)!, 15); // 4th mock
    expect(updateSpy.mock.calls[3]?.[2]?.copyEnvFrom).toBeUndefined();
    expect(updateSpy.mock.calls[3]?.[2]?.copyEnvKeys).toBeUndefined();
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    vi.restoreAllMocks();
  }
});
