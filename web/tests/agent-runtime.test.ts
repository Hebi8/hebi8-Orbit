// @vitest-environment happy-dom
import assert from 'node:assert/strict';
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, expect, test, vi } from 'vitest';
import type { AgentAuthSessionView, AgentProbe, MachineView } from '../src/generated/protocol';
import { AgentAuthCard, agentDisplayName, isApiKeyMethod, loginCommandFor, useAgentAuthFlow } from '../src/components/AgentAuthCard';
import { SettingsAgentsSection } from '../src/pages/settings/SettingsAgentsSection';
import { ApiError, api, type AgentAuthSessionExt, type AgentProbeExt } from '../src/lib/api';
import {
  ADAPTER_LABELS,
  classifyPermissionMode,
  collectDiscoveredModels,
  defaultModeFor,
  effortLabel,
  isReadableAgentEnvKey,
  isReadableAgentEnvValue,
  isSingleTrackAdapter,
  probeEfforts,
  validateAgentEnvKey,
} from '../src/lib/agentCaps';
import { summarizeAgentAttention } from '../src/pages/settings/settingsHelpers';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import { clickEl, findButton, flush, forbidLiveFetch, setInputValue } from './support/machinesSection.mjs';
import {
  loadComposerPrefs,
  pickRememberedAdapter,
  pickRememberedRuntime,
  updateComposerPrefs,
} from '../src/lib/composerPrefs';
import { resolveAgentQuota } from '../src/lib/quota';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  isSafeAuthAuthorizationUrl,
  mergeAgentAuthSession,
  shouldAutoStartAuthAfterInstall,
} from '../src/lib/v41';

beforeEach(() => {
  localStorage.clear();
});

test('agent_auth isolates per (machineId, adapter, sessionId), enforces monotonic version, and validates URLs', () => {
  assert.equal(agentAuthSessionKey('mac-node', 'claude', 'auth_1'), 'mac-node::claude::auth_1');

  assert.equal(isSafeAuthAuthorizationUrl('https://console.anthropic.com/oauth/authorize?code=1'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://127.0.0.1:43123/callback'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://localhost:8765/auth'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://[::1]:8765/auth'), true);

  assert.equal(isSafeAuthAuthorizationUrl('http://example.com/oauth'), false);
  assert.equal(isSafeAuthAuthorizationUrl('javascript:alert(1)'), false);
  assert.equal(isSafeAuthAuthorizationUrl('data:text/html,<script>alert(1)</script>'), false);
  assert.equal(isSafeAuthAuthorizationUrl('https://user:pass@example.com/oauth'), false);
  assert.equal(isSafeAuthAuthorizationUrl(''), false);

  const s1: AgentAuthSessionView = {
    sessionId: 'auth_1',
    machineId: 'mac-node',
    adapter: 'codex',
    status: 'auth_methods',
    version: 1,
    updatedAt: 1000,
  };
  const s2: AgentAuthSessionView = {
    ...s1,
    status: 'authorization',
    version: 2,
    authorizationUrl: 'https://auth.openai.com/device',
    userCode: 'ABCD-1234',
    updatedAt: 2000,
  };
  const staleV1: AgentAuthSessionView = { ...s1, status: 'starting', version: 1, updatedAt: 2500 };
  const otherClientSess: AgentAuthSessionView = { ...s1, sessionId: 'auth_other_client', status: 'error', version: 99, updatedAt: 3000 };

  assert.equal(mergeAgentAuthSession(null, s1), s1);
  assert.equal(mergeAgentAuthSession(s1, s2), s2);
  assert.equal(mergeAgentAuthSession(s2, staleV1), s2);
  assert.equal(mergeAgentAuthSession(s2, { ...s2 }), s2);
  assert.equal(mergeAgentAuthSession(s2, otherClientSess), s2);

  const baseGuard = {
    mounted: true,
    installOpSeq: 1,
    currentOpSeq: 1,
    installMachineId: 'mac-node',
    currentMachineId: 'mac-node',
    installAdapter: 'claude' as const,
    currentAdapter: 'claude' as const,
    probeState: 'needs_login' as const,
  };
  assert.equal(shouldAutoStartAuthAfterInstall(baseGuard), true);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, mounted: false }), false);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, currentOpSeq: 2 }), false);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, currentMachineId: 'other-node' }), false);

  for (const s of ['starting', 'auth_methods', 'authorization', 'input_required'] as const) {
    assert.equal(isAgentAuthTerminal(s), false);
  }
  for (const s of ['authenticated', 'cancelled', 'error'] as const) {
    assert.equal(isAgentAuthTerminal(s), true);
  }
});

test('Claude clamps shared+model 7d to tightest limit while Codex independent groups stay isolated', () => {
  const reset5h = Date.UTC(2026, 10, 28, 5, 0, 0);
  const resetShared7d = Date.UTC(2026, 10, 30, 0, 0, 0);
  const resetSonnet7d = Date.UTC(2026, 11, 2, 0, 0, 0);

  const makeMachine = (shared7dRem: number, sonnet7dRem: number): MachineView => ({
    machineId: 'hub-node',
    displayName: 'Hub',
    transportMode: 'local_ws',
    status: 'online',
    capabilities: ['primary-dev'],
    adapters: ['claude', 'codex'],
    resources: {},
    agents: [
      {
        adapter: 'claude',
        enabled: true,
        state: 'ready',
        source: 'path',
        quota: {
          adapter: 'claude',
          available: true,
          fetchedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
          windows: [
            { window: '5h', label: '5h', usedPercent: 20, remainingPercent: 80, resetsAt: reset5h },
            { window: '7d', label: '7d', usedPercent: 100 - shared7dRem, remainingPercent: shared7dRem, resetsAt: resetShared7d },
            {
              window: '7d',
              label: '7d Sonnet',
              group: 'Sonnet',
              modelHints: ['sonnet'],
              usedPercent: 100 - sonnet7dRem,
              remainingPercent: sonnet7dRem,
              resetsAt: resetSonnet7d,
            },
          ],
        },
      },
      {
        adapter: 'codex',
        enabled: true,
        state: 'ready',
        source: 'path',
        quota: {
          adapter: 'codex',
          available: true,
          fetchedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
          windows: [
            { window: '5h', label: '5h', usedPercent: 100, remainingPercent: 0, resetsAt: reset5h },
            { window: '7d', label: '7d', usedPercent: 100, remainingPercent: 0, resetsAt: resetShared7d },
            {
              window: '5h',
              label: 'Codex Spark 5h',
              group: 'Codex Spark',
              modelHints: ['gpt-5.3-codex-spark'],
              usedPercent: 15,
              remainingPercent: 85,
              resetsAt: reset5h,
            },
            {
              window: '7d',
              label: 'Codex Spark 7d',
              group: 'Codex Spark',
              modelHints: ['gpt-5.3-codex-spark'],
              usedPercent: 10,
              remainingPercent: 90,
              resetsAt: resetSonnet7d,
            },
          ],
        },
      },
    ],
    updatedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
  });

  const exhaustedShared = resolveAgentQuota({
    machines: [makeMachine(0, 75)],
    machineId: 'hub-node',
    adapter: 'claude',
    model: 'claude-sonnet-4-5',
  });
  assert.equal(exhaustedShared.available, true);
  assert.equal(exhaustedShared.primaryRemainingPercent, 0);
  assert.equal(exhaustedShared.win5h?.remainingPercent, 80);
  assert.equal(exhaustedShared.win7d?.remainingPercent, 0);
  assert.equal(exhaustedShared.win7d?.resetsAt, resetShared7d);

  const tighterSonnet = resolveAgentQuota({
    machines: [makeMachine(60, 12)],
    machineId: 'hub-node',
    adapter: 'claude',
    model: 'claude-sonnet-4-5',
  });
  assert.equal(tighterSonnet.primaryRemainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.remainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.resetsAt, resetSonnet7d);

  const codexSpark = resolveAgentQuota({
    machines: [makeMachine(0, 75)],
    machineId: 'hub-node',
    adapter: 'codex',
    model: 'gpt-5.3-codex-spark',
  });
  assert.equal(codexSpark.available, true);
  assert.equal(codexSpark.group, 'Codex Spark');
  assert.equal(codexSpark.primaryRemainingPercent, 85);
  assert.equal(codexSpark.win5h?.remainingPercent, 85);
  assert.equal(codexSpark.win7d?.remainingPercent, 90);
});

test('Codex advertises Persistent without changing its wire ID or adding it to other probes', () => {
  const efforts = probeEfforts({ efforts: ['medium', 'high', 'persistent'] } as AgentProbe);
  expect(efforts.map(effortLabel)).toEqual(['Medium', 'High', 'Persistent']);
  expect(effortLabel('persistent')).toBe('Persistent');
  expect(efforts.at(-1)).toBe('persistent');
  expect(probeEfforts({ efforts: ['medium'] } as AgentProbe)).toEqual(['medium']);
});

test('composerPrefs persists lastAdapter and per-adapter model/effort/mode across reloads', () => {
  let prefs = loadComposerPrefs();
  expect(prefs).toEqual({ byAdapter: {} });

  prefs = updateComposerPrefs(prefs, 'codex', { model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  prefs = updateComposerPrefs(prefs, 'agy', { model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  const reloaded = loadComposerPrefs();
  expect(reloaded.lastAdapter).toBe('agy');
  expect(reloaded.byAdapter.codex).toEqual({ model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  expect(reloaded.byAdapter.agy).toEqual({ model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], '', 'codex')).toBe('agy');
  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], 'codex', 'agy')).toBe('codex');
  expect(pickRememberedAdapter(reloaded, ['codex', 'claude'], '', 'claude')).toBe('claude');

  const codexProbe: AgentProbe = {
    adapter: 'codex',
    state: 'ready',
    enabled: true,
    models: ['gpt-6.3-astra', 'gpt-6.0-mini'],
    defaultModel: 'gpt-6.0-mini',
    efforts: ['low', 'high'],
    modes: [{ id: 'auto', name: 'Auto' }, { id: 'full', name: 'Full' }],
    defaultMode: 'auto',
  };
  expect(pickRememberedRuntime(reloaded, 'codex', codexProbe)).toEqual({
    model: 'gpt-6.3-astra',
    effort: 'high',
    mode: 'full',
  });

  const narrowProbe: AgentProbe = { ...codexProbe, models: ['gpt-6.0-mini'], efforts: ['low'] };
  expect(pickRememberedRuntime(reloaded, 'codex', narrowProbe)).toEqual({
    model: '',
    effort: '',
    mode: 'full',
  });
});

test('opencode and pi labels, login commands, permission mode classification, and env key validation work cleanly', () => {
  expect(ADAPTER_LABELS.opencode).toBe('OpenCode');
  expect(ADAPTER_LABELS.pi).toBe('Pi');
  expect(agentDisplayName('opencode')).toBe('OpenCode');
  expect(agentDisplayName('pi')).toBe('Pi');
  expect(loginCommandFor('agy')).toBe('agy acp --login');
  expect(loginCommandFor('opencode')).toBe('opencode auth login');
  expect(loginCommandFor('pi')).toBe('pi-acp --terminal-login');
  expect(isSingleTrackAdapter('agy')).toBe(true);
  expect(isSingleTrackAdapter('opencode')).toBe(true);
  expect(isSingleTrackAdapter('claude')).toBe(false);
  expect(isSingleTrackAdapter('codex')).toBe(false);
  expect(isSingleTrackAdapter('pi')).toBe(false);

  expect(classifyPermissionMode('policy')).toBe('ask');
  expect(classifyPermissionMode('readonly')).toBe('plan');
  expect(classifyPermissionMode('build')).toBe('auto');
  expect(classifyPermissionMode('yolo')).toBe('yolo');

  const opencodeProbe: AgentProbe = {
    adapter: 'opencode',
    state: 'ready',
    enabled: true,
    modes: [{ id: 'plan', name: 'Plan' }, { id: 'build', name: 'Build' }],
  };
  const piProbe: AgentProbe = {
    adapter: 'pi',
    state: 'ready',
    enabled: true,
    modes: [{ id: 'readonly', name: 'Read-only' }, { id: 'policy', name: 'Policy' }, { id: 'yolo', name: 'YOLO' }],
  };
  expect(defaultModeFor(opencodeProbe, 'opencode', true)).toBe('build');
  expect(defaultModeFor(opencodeProbe, 'opencode', false)).toBe('');
  expect(defaultModeFor(piProbe, 'pi', true)).toBe('policy');
  expect(defaultModeFor(piProbe, 'pi', false)).toBe('');

  for (const okKey of ['OLLAMA_HOST', 'ANTHROPIC_BASE_URL', '_CUSTOM_KEY_1', 'a']) {
    expect(validateAgentEnvKey(okKey)).toBeNull();
  }
  for (const badKey of [
    '',
    '123_BAD',
    'FOO-BAR',
    'A'.repeat(129),
    'PATH',
    'path',
    'ORBIT_TOKEN',
    'orbit_mcp_profile',
    'LD_PRELOAD',
    'LD_LIBRARY_PATH',
    'DYLD_INSERT_LIBRARIES',
    'dyld_library_path',
    'NODE_OPTIONS',
    'BASH_ENV',
    'ENV',
    'ZDOTDIR',
  ]) {
    expect(validateAgentEnvKey(badKey)).not.toBeNull();
  }

  expect(isReadableAgentEnvKey('OLLAMA_HOST')).toBe(true);
  expect(isReadableAgentEnvKey('ANTHROPIC_BASE_URL')).toBe(true);
  expect(isReadableAgentEnvKey('ANTHROPIC_API_KEY')).toBe(false);
  expect(isReadableAgentEnvKey('AUTH_ENDPOINT')).toBe(false);
  expect(isReadableAgentEnvValue('OLLAMA_HOST', 'http://127.0.0.1:11434')).toBe(true);
  expect(isReadableAgentEnvValue('OLLAMA_HOST', '127.0.0.1:11434')).toBe(true);
  expect(isReadableAgentEnvValue('ANTHROPIC_BASE_URL', 'https://api.anthropic.com')).toBe(true);
  expect(isReadableAgentEnvValue('ANTHROPIC_BASE_URL', 'https://api.example.com?token=abc')).toBe(false);
  expect(isReadableAgentEnvValue('ANTHROPIC_BASE_URL', 'https://user:pass@example.com')).toBe(false);
  expect(isReadableAgentEnvValue('OPENAI_API_KEY', 'https://api.example.com')).toBe(false);
});

test('AgentAuthCard renders OAuth URL + device code simultaneously with multi-field form and keeps ready-state re-login open', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  window.localStorage.clear();
  useWorkbenchStore.setState({ agentAuthSessionsById: {}, wsStatus: 'live' });

  try {
    const readyProbe: AgentProbe = {
      adapter: 'pi',
      state: 'ready',
      enabled: true,
      bridgeVersion: '0.3.6',
      mainCliVersion: '1.12.0',
      canInstall: true,
      managedInstalled: true,
    };
    const machine: MachineView = {
      machineId: 'hub-node',
      displayName: 'Hub Node',
      role: 'full',
      os: 'linux',
      transportMode: 'local_ws',
      status: 'online',
      capabilities: ['code'],
      runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
      adapters: ['pi'],
      agents: [readyProbe],
      resources: {},
      updatedAt: Date.now(),
    };

    const formSession: AgentAuthSessionView = {
      sessionId: 'auth_form_1',
      machineId: 'hub-node',
      adapter: 'pi',
      status: 'input_required',
      version: 2,
      selectedMethodId: 'oauth',
      authorizationUrl: 'https://accounts.google.com/o/oauth2/v2/auth?client_id=test',
      userCode: 'ORBIT-9021',
      expiresInSeconds: 300,
      message: '完成浏览器授权后填写回调与账号信息',
      form: {
        title: '回调确认',
        fields: [
          { id: 'code', type: 'text', label: '授权码', required: true },
          { id: 'secretToken', type: 'secret', label: '附加密钥', required: true },
          {
            id: 'account',
            type: 'select',
            label: '账号槽位',
            required: true,
            defaultValue: 'studio',
            options: [
              { value: 'personal', label: '个人' },
              { value: 'studio', label: '工作室' },
            ],
          },
        ],
      },
      updatedAt: Date.now(),
    };

    const authedSession: AgentAuthSessionView = {
      ...formSession,
      status: 'authenticated',
      version: 3,
      authorizationUrl: undefined,
      userCode: undefined,
      form: null,
      message: '已完成登录，Agent 已就绪',
      updatedAt: Date.now(),
    };

    const submitSpy = vi.spyOn(api, 'submitAgentAuthInput').mockResolvedValue({ session: authedSession });
    const startSpy = vi.spyOn(api, 'startAgentAuth').mockResolvedValue({ session: formSession });
    const cancelSpy = vi.spyOn(api, 'cancelAgentAuth').mockResolvedValue({
      ...formSession,
      status: 'cancelled',
      version: 4,
    });
    vi.spyOn(api, 'listMachines').mockResolvedValue([machine]);
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: {} });

    // 1. Direct AgentAuthCard coexistence: authorizationUrl + copy link + userCode + form (`text`/`secret`/`select`).
    const onRefreshDone = vi.fn();
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: readyProbe,
          session: formSession,
          legacyFallback: false,
          starting: false,
          onStart: async () => {},
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(15);
    });

    const authLink = container.querySelector<HTMLAnchorElement>('a.btn');
    expect(authLink).not.toBeNull();
    expect(authLink?.href).toBe('https://accounts.google.com/o/oauth2/v2/auth?client_id=test');
    expect(authLink?.textContent).toContain('在浏览器打开授权');
    expect(container.querySelector('button[aria-label="复制授权链接"]')).not.toBeNull();
    expect(container.textContent).toContain('ORBIT-9021');

    const codeIn = container.querySelector<HTMLInputElement>('input[aria-label="授权码"]')!;
    const secretIn = container.querySelector<HTMLInputElement>('input[aria-label="附加密钥"]')!;
    const selectEl = container.querySelector<HTMLSelectElement>('select[aria-label="账号槽位"]')!;
    expect(codeIn.type).toBe('text');
    expect(secretIn.type).toBe('password');
    expect(selectEl.value).toBe('studio');

    const submitBtn = findButton(container, '提交', true) as HTMLButtonElement;
    expect(submitBtn.disabled).toBe(true);
    await setInputValue(codeIn, 'cb-code-77');
    await setInputValue(secretIn, 'ephemeral-auth-secret');
    expect(submitBtn.disabled).toBe(false);

    await clickEl(submitBtn, 15);
    expect(submitSpy).toHaveBeenCalledWith('hub-node', 'pi', 'auth_form_1', {
      content: {
        code: 'cb-code-77',
        secretToken: 'ephemeral-auth-secret',
        account: 'studio',
      },
    });
    expect(onRefreshDone).toHaveBeenCalledTimes(1);
    expect(secretIn.value).toBe('');
    expect(JSON.stringify(window.localStorage)).not.toContain('ephemeral-auth-secret');
    expect(JSON.stringify(window.localStorage)).not.toContain('cb-code-77');

    // 1b. Non-terminal `starting` status preserving authorizationUrl/userCode still renders OAuth block.
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: readyProbe,
          session: { ...formSession, status: 'starting', version: 4, form: null },
          legacyFallback: false,
          starting: false,
          onStart: async () => {},
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(15);
    });
    expect(container.querySelector('a.btn')?.textContent).toContain('在浏览器打开授权');
    expect(container.textContent).toContain('ORBIT-9021');

    // 2. Ready-state re-login inside SettingsAgentsSection stays open (never prematurely auto-closes).
    useWorkbenchStore.setState({ agentAuthSessionsById: {} });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsAgentsSection, {
            machines: [machine],
            initialAgentDefaults: {},
            scope: 'hub-node',
            onScopeChange: () => {},
            onOpenPair: () => {},
            onRefreshAgents: () => {},
          }),
        ),
      );
      await flush(20);
    });

    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 15);
    const reloginBtn = findButton(container, '重新登录 / 切换凭据', true);
    expect(reloginBtn).toBeDefined();
    await clickEl(reloginBtn!, 20);
    expect(startSpy).toHaveBeenCalledWith('hub-node', 'pi', {});
    expect(container.querySelector('.ag-auth-card')).not.toBeNull();
    expect(container.querySelector('a.btn')?.textContent).toContain('在浏览器打开授权');
    expect(container.querySelector('input[aria-label="授权码"]')).not.toBeNull();

    // Explicit cancel cleanly terminates the owned non-terminal session.
    await clickEl(findButton(container, '取消登录', true)!, 15);
    expect(cancelSpy).toHaveBeenCalledWith('hub-node', 'pi', 'auth_form_1');
    expect(container.querySelector('.ag-auth-card')).toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('AgentAuthCard handles auth_terminal_required guidance, live-WS polling with in-flight mutex, and 12s starting escape hatch', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  useWorkbenchStore.setState({ agentAuthSessionsById: {}, wsStatus: 'live' });

  const machine: MachineView = {
    machineId: 'hub-node',
    displayName: 'Hub Node',
    role: 'full',
    os: 'linux',
    transportMode: 'local_ws',
    status: 'online',
    capabilities: ['code'],
    runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
    adapters: ['opencode', 'claude'],
    resources: {},
    updatedAt: Date.now(),
  };
  const ocProbe: AgentProbe = { adapter: 'opencode', state: 'needs_login', enabled: true };
  const claudeProbe: AgentProbe = { adapter: 'claude', state: 'needs_login', enabled: true };

  try {
    // 1. auth_terminal_required renders non-error guidance (no .is-bad) and triggers recheck via testMachineAgent.
    const testSpy = vi.spyOn(api, 'testMachineAgent').mockResolvedValue({
      machineId: 'hub-node',
      adapter: 'opencode',
      probe: { ...ocProbe, state: 'ready', lastTest: { ok: true, testedAt: Date.now() } },
      agents: [],
    });
    const onRefreshDone = vi.fn();
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: ocProbe,
          session: {
            sessionId: 'auth_oc_1',
            machineId: 'hub-node',
            adapter: 'opencode',
            status: 'error',
            errorCode: 'auth_terminal_required',
            error: 'OpenCode 交互式登录需在目标设备终端运行 opencode auth login',
            version: 2,
            updatedAt: Date.now(),
          },
          legacyFallback: false,
          starting: false,
          onStart: async () => {},
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(15);
    });
    const card = container.querySelector('.ag-auth-card');
    expect(card).not.toBeNull();
    expect(card?.classList.contains('is-bad')).toBe(false);
    expect(container.textContent).toContain('ANTHROPIC_API_KEY');
    expect(container.textContent).toContain('OLLAMA_HOST');
    await clickEl(findButton(container, '重新检测', true)!, 15);
    expect(testSpy).toHaveBeenCalledWith('hub-node', 'opencode');
    expect(onRefreshDone).toHaveBeenCalledTimes(1);

    // 2. Live-WS polling (2s starting with in-flight mutex, 4s authorization), Claude ANTHROPIC_API_KEY hint, and 12s escape hatch.
    vi.useFakeTimers();
    let resolvePoll!: (v: { session: AgentAuthSessionView }) => void;
    const statusSpy = vi.spyOn(api, 'getAgentAuthStatus').mockImplementation(
      () =>
        new Promise((resolve) => {
          resolvePoll = resolve;
        }),
    );
    const onStartSpy = vi.fn(async () => {});
    const startingSess: AgentAuthSessionView = {
      sessionId: 'auth_slow_1',
      machineId: 'hub-node',
      adapter: 'claude',
      status: 'starting',
      version: 1,
      updatedAt: Date.now(),
    };

    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: claudeProbe,
          session: startingSess,
          legacyFallback: false,
          starting: false,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
    });
    // Must not poll synchronously at 0ms; Claude footer mentions ANTHROPIC_API_KEY.
    expect(statusSpy).not.toHaveBeenCalled();
    expect(container.textContent).toContain('ANTHROPIC_API_KEY');
    expect(container.textContent).toContain('正在获取登录授权信息');

    // First poll fires at 2000ms; second tick at 4000ms is skipped while first request is still in flight.
    await act(async () => {
      vi.advanceTimersByTime(2000);
    });
    expect(statusSpy).toHaveBeenCalledTimes(1);
    await act(async () => {
      vi.advanceTimersByTime(2000);
    });
    expect(statusSpy).toHaveBeenCalledTimes(1);

    // Resolve in-flight request and let subsequent polls resolve; advance to 12_000ms total -> slow starting escape hatch appears.
    statusSpy.mockResolvedValue({ session: startingSess });
    await act(async () => {
      resolvePoll({ session: startingSess });
      await Promise.resolve();
      await Promise.resolve();
      vi.advanceTimersByTime(8000);
      await Promise.resolve();
    });
    expect(container.textContent).toContain('复制终端备用命令');
    const retryBtn = findButton(container, '重试', true)!;
    expect(retryBtn).toBeDefined();
    await act(async () => {
      retryBtn.click();
    });
    expect(onStartSpy).toHaveBeenCalledTimes(1);

    // Transitioning to authorization clears escape hatch and polls at 4000ms under live WS.
    statusSpy.mockClear();
    statusSpy.mockResolvedValue({
      session: {
        ...startingSess,
        status: 'authorization',
        version: 2,
        authorizationUrl: 'https://claude.ai/oauth/authorize?code=true&client_id=demo',
      },
    });
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: claudeProbe,
          session: {
            ...startingSess,
            status: 'authorization',
            version: 2,
            authorizationUrl: 'https://claude.ai/oauth/authorize?code=true&client_id=demo',
          },
          legacyFallback: false,
          starting: false,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
    });
    expect(container.textContent).not.toContain('复制终端备用命令');
    await act(async () => {
      vi.advanceTimersByTime(3999);
    });
    expect(statusSpy).not.toHaveBeenCalled();
    await act(async () => {
      vi.advanceTimersByTime(1);
    });
    expect(statusSpy).toHaveBeenCalledTimes(1);

    // 3. Initial hung startAgentAuth (`starting=true`, `session=null`) > 12s MUST allow clicking Retry!
    onStartSpy.mockClear();
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: claudeProbe,
          session: null,
          legacyFallback: false,
          starting: true,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
    });
    await act(async () => {
      vi.advanceTimersByTime(12_000);
    });
    const hungRetryBtn = findButton(container, '重试', true) as HTMLButtonElement;
    expect(hungRetryBtn).toBeDefined();
    expect(hungRetryBtn.disabled).toBe(false);
    await act(async () => {
      hungRetryBtn.click();
    });
    expect(onStartSpy).toHaveBeenCalledTimes(1);
    expect(container.textContent).not.toContain('复制终端备用命令');

    // 4. Switching sessionId resets in-flight `submitting` and typed `codeInput` so the new session is never stuck or leaked.
    vi.useRealTimers();
    let resolveSubmitC!: (v: { session: AgentAuthSessionView }) => void;
    vi.spyOn(api, 'submitAgentAuthInput').mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveSubmitC = resolve;
        }),
    );
    const sessC: AgentAuthSessionView = {
      sessionId: 'auth_sess_c',
      machineId: 'hub-node',
      adapter: 'claude',
      status: 'authorization',
      version: 2,
      authorizationUrl: 'https://claude.ai/oauth/authorize?code=true&client_id=demo',
      acceptsCode: true,
      updatedAt: Date.now(),
    };
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: claudeProbe,
          session: sessC,
          legacyFallback: false,
          starting: false,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(10);
    });
    const codeInputC = container.querySelector<HTMLInputElement>('input.ag-auth-input')!;
    await setInputValue(codeInputC, 'code-from-sess-c');
    await clickEl(findButton(container, '提交授权码', true)!, 5);
    expect((findButton(container, '取消', true) as HTMLButtonElement).disabled).toBe(true);

    // Retry replaces session C with fresh session D while C's submit is still pending.
    const sessD: AgentAuthSessionView = {
      ...sessC,
      sessionId: 'auth_sess_d',
    };
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: claudeProbe,
          session: sessD,
          legacyFallback: false,
          starting: false,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(10);
    });
    const codeInputD = container.querySelector<HTMLInputElement>('input.ag-auth-input')!;
    expect(codeInputD.value).toBe('');
    expect((findButton(container, '取消', true) as HTMLButtonElement).disabled).toBe(false);
    resolveSubmitC({ session: { ...sessC, status: 'authenticated', version: 3 } });

    // 5. Pi auth_terminal_required env hint mentions MINIMAX_CN_API_KEY and MINIMAX_API_KEY.
    const piProbe: AgentProbe = { adapter: 'pi', state: 'needs_login', enabled: true };
    await act(async () => {
      root.render(
        createElement(AgentAuthCard, {
          machine,
          probe: piProbe,
          session: {
            sessionId: 'auth_pi_term_1',
            machineId: 'hub-node',
            adapter: 'pi',
            status: 'error',
            errorCode: 'auth_terminal_required',
            error: 'Pi 交互式终端登录需在目标设备终端完成',
            version: 2,
            updatedAt: Date.now(),
          },
          legacyFallback: false,
          starting: false,
          onStart: onStartSpy,
          onCancel: async () => {},
          onRefreshDone,
        }),
      );
      await flush(10);
    });
    expect(container.textContent).toContain('MINIMAX_CN_API_KEY');
    expect(container.textContent).toContain('MINIMAX_API_KEY');

    // 6. Legacy v1-only runner returning 501 ERR_CAPABILITY_UNSUPPORTED for Pi triggers legacy fallback card.
    vi.spyOn(api, 'startAgentAuth').mockRejectedValueOnce(
      new ApiError(501, 'ERR_CAPABILITY_UNSUPPORTED', 'runner version does not support multi-provider agent authentication'),
    );
    function PiLegacyHarness() {
      const flow = useAgentAuthFlow({
        isGlobal: false,
        machine,
        adapter: 'pi',
        probe: piProbe,
        supportsInAppAuth: true,
        onRefreshDone,
      });
      return createElement(
        'div',
        null,
        createElement('button', { type: 'button', onClick: () => void flow.startAuthFlow() }, '触发登录'),
        flow.authOpen
          ? createElement(AgentAuthCard, {
              machine,
              probe: piProbe,
              session: flow.authSession,
              legacyFallback: flow.authLegacyFallback,
              starting: flow.authStarting,
              onStart: flow.startAuthFlow,
              onCancel: flow.cancelAuthFlow,
              onRefreshDone,
            })
          : null,
      );
    }
    await act(async () => {
      root.render(createElement(PiLegacyHarness));
      await flush(10);
    });
    await clickEl(findButton(container, '触发登录', true)!, 20);
    expect(container.textContent).toContain('当前机器上的 Runner 版本较旧，暂不支持网页端直接登录');
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('Batch A: auth session survives unmount & restores on return, renders CLI outputTail fallbacks, fixes API key heuristics & callback hints', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  useWorkbenchStore.setState({ agentAuthSessionsById: {}, wsStatus: 'live' });

  const codexProbe: AgentProbeExt = { adapter: 'codex', state: 'needs_login', enabled: true };
  const claudeProbe: AgentProbeExt = { adapter: 'claude', state: 'needs_login', enabled: true };
  const agyProbe: AgentProbeExt = { adapter: 'agy', state: 'needs_login', enabled: true };
  const machine: MachineView = {
    machineId: 'hub-node',
    displayName: 'Hub Node',
    role: 'full',
    os: 'linux',
    transportMode: 'local_ws',
    status: 'online',
    capabilities: ['code'],
    runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
    adapters: ['codex', 'claude', 'agy'],
    agents: [codexProbe, claudeProbe, agyProbe],
    resources: {},
    updatedAt: Date.now(),
  };

  try {
    // 1. isApiKeyMethod only returns true for explicit API key methods; unknown input_required defaults to code/URL.
    expect(
      isApiKeyMethod({
        sessionId: 's1',
        machineId: 'hub-node',
        adapter: 'codex',
        status: 'input_required',
        version: 1,
        updatedAt: Date.now(),
      }),
    ).toBe(false);
    expect(
      isApiKeyMethod({
        sessionId: 's2',
        machineId: 'hub-node',
        adapter: 'codex',
        status: 'input_required',
        selectedMethodId: 'custom_oauth',
        authMethods: [{ id: 'custom_oauth', name: 'OAuth Flow', kind: 'oauth' }],
        version: 1,
        updatedAt: Date.now(),
      }),
    ).toBe(false);
    expect(
      isApiKeyMethod({
        sessionId: 's3',
        machineId: 'hub-node',
        adapter: 'codex',
        status: 'input_required',
        selectedMethodId: 'openai_api_key',
        authMethods: [{ id: 'openai_api_key', name: 'OpenAI API Key', kind: 'api_key' }],
        version: 1,
        updatedAt: Date.now(),
      }),
    ).toBe(true);

    // 2. Unmounting SettingsAgentsSection (switching tabs or closing Settings) MUST NOT call cancelAgentAuth,
    // and remounting automatically restores the active session from store; switching method or clicking 取消 cancels it.
    const activeCodexSess: AgentAuthSessionExt = {
      sessionId: 'auth_codex_persist',
      machineId: 'hub-node',
      adapter: 'codex',
      status: 'authorization',
      selectedMethodId: 'codex_device_auth',
      authorizationUrl: 'https://auth.openai.com/codex/device',
      outputTail: 'Open https://auth.openai.com/codex/device\nEnter code: WXYZ-9876',
      version: 2,
      updatedAt: Date.now(),
    };
    const methodListSess: AgentAuthSessionView = {
      sessionId: 'auth_codex_methods_2',
      machineId: 'hub-node',
      adapter: 'codex',
      status: 'auth_methods',
      authMethods: [
        { id: 'codex_device_auth', name: 'Device Auth', kind: 'oauth' },
        { id: 'api_key', name: 'API Key', kind: 'api_key' },
      ],
      version: 1,
      updatedAt: Date.now() + 10,
    };

    const startSpy = vi
      .spyOn(api, 'startAgentAuth')
      .mockResolvedValueOnce({ session: activeCodexSess })
      .mockResolvedValueOnce({ session: methodListSess });
    const cancelSpy = vi.spyOn(api, 'cancelAgentAuth').mockResolvedValue({
      session: { ...activeCodexSess, status: 'cancelled', version: 3 },
    });
    vi.spyOn(api, 'listMachines').mockResolvedValue([machine]);
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: {} });

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const renderSection = (initialAdapter: 'codex' | 'claude' = 'codex') =>
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(SettingsAgentsSection, {
          machines: [machine],
          initialAgentDefaults: {},
          scope: 'hub-node',
          initialAdapter,
          onScopeChange: () => {},
          onOpenPair: () => {},
          onRefreshAgents: () => {},
        }),
      );

    await act(async () => {
      root.render(renderSection('codex'));
      await flush(20);
    });
    await clickEl(findButton(container, '登录', true)!, 20);
    expect(startSpy).toHaveBeenCalledTimes(1);
    // Missing userCode in authorization renders CLI outputTail fallback block!
    const tailEl = container.querySelector('[data-auth-output-tail="true"]');
    expect(tailEl?.textContent).toContain('WXYZ-9876');

    // Switch adapter tab to claude (unmounts codex AgentDetailPane) -> MUST NOT cancel backend session!
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 15);
    expect(cancelSpy).not.toHaveBeenCalled();

    // Unmount entire SettingsAgentsSection (simulating closing Settings modal) -> STILL MUST NOT cancel!
    await act(async () => {
      root.render(createElement('div'));
      await flush(15);
    });
    expect(cancelSpy).not.toHaveBeenCalled();

    // Re-mount on codex -> automatically restores the active auth card from store without calling startAgentAuth again!
    await act(async () => {
      root.render(renderSection('codex'));
      await flush(20);
    });
    expect(startSpy).toHaveBeenCalledTimes(1);
    expect(container.querySelector('.ag-auth-card')).not.toBeNull();
    expect(container.querySelector('[data-auth-output-tail="true"]')?.textContent).toContain('WXYZ-9876');

    // Clicking 「切换其他登录方式」 cancels previous session and re-fetches method list.
    await clickEl(findButton(container, '切换其他登录方式', true)!, 20);
    expect(cancelSpy).toHaveBeenCalledWith('hub-node', 'codex', 'auth_codex_persist');
    expect(startSpy).toHaveBeenCalledTimes(2);
    expect(container.textContent).toContain('Device Auth');

    // Explicit 「取消」 cancels active session and clears store so remount stays closed.
    await clickEl(findButton(container, '取消', true)!, 20);
    expect(cancelSpy).toHaveBeenCalledWith('hub-node', 'codex', 'auth_codex_methods_2');
    await act(async () => {
      root.render(createElement('div'));
      await flush(10);
    });
    await act(async () => {
      root.render(renderSection('codex'));
      await flush(15);
    });
    expect(container.querySelector('.ag-auth-card')).toBeNull();

    // 3. Honest API Key button copy ('保存凭据') for plain & structured forms, mid-start external ready non-cancel, agy/claude hints & error outputTail.
    const renderCard = async (probe: AgentProbe, session: AgentAuthSessionExt) => {
      await act(async () => {
        root.render(
          createElement(AgentAuthCard, {
            machine,
            probe,
            session,
            legacyFallback: false,
            starting: false,
            onStart: async () => {},
            onCancel: async () => {},
            onRefreshDone: () => {},
          }),
        );
        await flush(10);
      });
    };

    await renderCard(codexProbe, {
      sessionId: 'auth_apikey_1',
      machineId: 'hub-node',
      adapter: 'codex',
      status: 'input_required',
      selectedMethodId: 'api_key',
      authMethods: [{ id: 'api_key', name: 'API Key', kind: 'api_key' }],
      version: 2,
      updatedAt: Date.now(),
    });
    expect(findButton(container, '保存凭据', true)).toBeDefined();
    expect(findButton(container, '验证并登录', true)).toBeUndefined();

    await renderCard(codexProbe, {
      sessionId: 'auth_apikey_form',
      machineId: 'hub-node',
      adapter: 'codex',
      status: 'input_required',
      selectedMethodId: 'apikey',
      form: { fields: [{ id: 'apiKey', type: 'secret', label: 'API Key', required: true }] },
      version: 2,
      updatedAt: Date.now(),
    });
    expect(findButton(container, '保存凭据', true)).toBeDefined();
    expect(findButton(container, '提交', true)).toBeUndefined();

    cancelSpy.mockClear();
    let resolveInFlightStart!: (v: { session: AgentAuthSessionView }) => void;
    startSpy.mockImplementationOnce(() => new Promise((resolve) => { resolveInFlightStart = resolve; }));
    const readyMachine: MachineView = { ...machine, agents: [{ ...codexProbe, state: 'ready' }, claudeProbe, agyProbe] };
    await act(async () => { root.render(renderSection('codex')); await flush(10); });
    await clickEl(findButton(container, '登录', true)!, 10);
    await act(async () => {
      root.render(createElement(QueryClientProvider, { client: qc }, createElement(SettingsAgentsSection, {
        machines: [readyMachine], initialAgentDefaults: {}, scope: 'hub-node', initialAdapter: 'codex',
        onScopeChange: () => {}, onOpenPair: () => {}, onRefreshAgents: () => {},
      })));
      await flush(10);
    });
    await act(async () => { resolveInFlightStart({ session: { ...activeCodexSess, sessionId: 'auth_late_no_cancel' } }); await flush(10); });
    expect(cancelSpy).not.toHaveBeenCalled();

    await renderCard(agyProbe, { sessionId: 'auth_agy_cb', machineId: 'hub-node', adapter: 'agy', status: 'input_required', version: 2, updatedAt: Date.now() });
    expect(container.textContent).toContain('Google 授权');
    expect(container.querySelector<HTMLInputElement>('input.ag-auth-input')?.type).toBe('text');

    await renderCard(claudeProbe, {
      sessionId: 'auth_claude_err',
      machineId: 'hub-node',
      adapter: 'claude',
      status: 'error',
      error: 'OAuth handshake failed',
      outputTail: 'Error: ECONNREFUSED 127.0.0.1:54321 callback listener',
      version: 3,
      updatedAt: Date.now(),
    });
    expect(container.querySelector('[data-auth-output-tail="true"]')?.textContent).toContain('ECONNREFUSED');

    await renderCard(claudeProbe, {
      sessionId: 'auth_claude_cb',
      machineId: 'hub-node',
      adapter: 'claude',
      status: 'authorization',
      authorizationUrl: 'https://claude.ai/oauth/authorize?code=true',
      acceptsCode: true,
      version: 2,
      updatedAt: Date.now(),
    });
    expect(container.textContent).toContain('localhost');
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});

test('Batch B & C: Pi authProviders removal, 1-token livePrompt + persistent lastTest, model isolation, diagnostics, draft cache, and readable URL unset', async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const origFetch = globalThis.fetch;
  const fetchSpy = forbidLiveFetch();
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  window.localStorage.clear();

  try {
    const longError = `${'MiniMax overseas endpoint rejected key (HTTP 401): '.repeat(5)}\nSwitch to minimax-cn.`;
    const piProbe: AgentProbeExt = {
      adapter: 'pi',
      state: 'ready',
      enabled: true,
      mainCli: '/usr/local/bin/pi',
      mainCliVersion: '1.12.0',
      bridgeBin: '/opt/pi-acp',
      bridgeVersion: '0.3.6',
      defaultModel: 'minimax-cn/MiniMax-M1',
      models: ['minimax-cn/MiniMax-M1', 'minimax/MiniMax-M1-Intl'],
      unavailableModels: { 'minimax/MiniMax-M1-Intl': '海外站凭据已失效' },
      envKeys: ['MINIMAX_BASE_URL'],
      readableEnv: { MINIMAX_BASE_URL: 'https://api.minimaxi.com/v1' },
      authProviders: [
        { providerId: 'minimax', name: 'MiniMax Overseas', kind: 'api_key', removable: true },
        { providerId: 'minimax-cn', name: 'MiniMax CN', kind: 'environment', label: 'MINIMAX_CN_API_KEY', removable: false },
        { providerId: 'anthropic', name: 'Anthropic', kind: 'oauth', removable: true },
        { providerId: 'local-omlx', name: 'oMLX', kind: 'config', removable: false },
      ],
      lastTest: { ok: false, at: Date.now() - 60_000, live: true, model: 'minimax/MiniMax-M1-Intl', error: longError },
    };
    const codexMissingNpm: AgentProbeExt = {
      adapter: 'codex',
      state: 'missing_bridge',
      hintCode: 'missing_npm',
      canInstall: true,
      enabled: true,
    };
    const claudeErrorProbe: AgentProbeExt = {
      adapter: 'claude',
      state: 'error',
      detail: 'API key rejected by upstream',
      enabled: true,
    };
    const opencodeNoPrefill: AgentProbeExt = {
      adapter: 'opencode',
      state: 'not_installed',
      hintCode: 'missing_main_cli',
      canInstall: true,
      enabled: true,
    };

    const hubNode: MachineView = {
      machineId: 'hub-node',
      displayName: 'Hub Node',
      role: 'full',
      os: 'linux',
      transportMode: 'local_ws',
      status: 'online',
      capabilities: ['code'],
      runnerCapabilities: ['agents.v1', 'agent_auth.v1'],
      adapters: ['pi'],
      agents: [piProbe, codexMissingNpm, claudeErrorProbe, opencodeNoPrefill],
      resources: {},
      updatedAt: Date.now(),
    };
    const workerNode: MachineView = {
      machineId: 'worker-node',
      displayName: 'Worker Node',
      role: 'worker',
      os: 'linux',
      transportMode: 'remote_ws',
      status: 'online',
      capabilities: ['code'],
      runnerCapabilities: ['agents.v1'],
      adapters: ['pi'],
      agents: [
        {
          adapter: 'pi',
          state: 'ready',
          enabled: true,
          models: ['remote-only/model-x'],
          defaultModel: 'remote-only/model-x',
        },
      ],
      resources: {},
      updatedAt: Date.now(),
    };

    // 1. Per-machine model isolation excludes other machines & unavailableModels; _global aggregates.
    expect(collectDiscoveredModels([hubNode, workerNode], 'pi', '', hubNode)).toEqual(['minimax-cn/MiniMax-M1']);
    expect(collectDiscoveredModels([hubNode, workerNode], 'pi', '')).toEqual([
      'minimax-cn/MiniMax-M1',
      'remote-only/model-x',
    ]);

    // 2. Attention summary counts enabled needs_login / error on online exec machines only.
    expect(summarizeAgentAttention([hubNode, workerNode])).toEqual({ count: 1, needsLoginCount: 0, errorCount: 1 });

    vi.spyOn(api, 'listMachines').mockResolvedValue([hubNode, workerNode]);
    vi.spyOn(api, 'getGlobalAgentDefaults').mockResolvedValue({ agentDefaults: {} });
    const logoutSpy = vi.spyOn(api, 'logoutMachineAgent').mockResolvedValue({ cleared: ['minimax'], probe: piProbe });
    const liveTestSpy = vi
      .spyOn(api, 'testMachineAgent')
      .mockResolvedValueOnce({
        machineId: 'hub-node',
        adapter: 'pi',
        agents: hubNode.agents!,
        probe: { ...piProbe, lastTest: { ok: true, at: Date.now(), latencyMs: 90 } } as AgentProbeExt,
      })
      .mockResolvedValue({
        machineId: 'hub-node',
        adapter: 'pi',
        agents: hubNode.agents!,
        probe: {
          ...piProbe,
          lastTest: { ok: true, at: Date.now() + 10, latencyMs: 512, live: true, model: 'minimax-cn/MiniMax-M1' },
        } as AgentProbeExt,
      });
    const installFailSpy = vi.spyOn(api, 'installMachineAgent').mockRejectedValueOnce(new Error('network timeout'));
    const updateSpy = vi.spyOn(api, 'updateMachineAgent').mockResolvedValue({
      machineId: 'hub-node',
      adapter: 'pi',
      agents: hubNode.agents!,
      probe: piProbe,
    });
    const onRefreshAgents = vi.fn();

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsAgentsSection, {
            machines: [hubNode, workerNode],
            initialAgentDefaults: {},
            scope: 'hub-node',
            initialAdapter: 'pi',
            onScopeChange: () => {},
            onOpenPair: () => {},
            onRefreshAgents,
          }),
        ),
      );
      await flush(20);
    });

    // 3. authProviders aligns with real Pi backend kinds (api_key/oauth/environment/config) & removes removable provider.
    expect(container.querySelector('[data-auth-provider="minimax"]')?.textContent).toContain('凭据库 (API Key)');
    expect(container.querySelector('[data-auth-provider="anthropic"]')?.textContent).toContain('凭据库 (OAuth)');
    expect(container.querySelector('[data-auth-provider="minimax-cn"]')?.textContent).toContain('环境变量');
    expect(container.querySelector('[data-auth-provider="local-omlx"]')?.textContent).toContain('配置文件');
    expect(container.querySelector('button[aria-label="移除凭据 minimax-cn"]')).toBeNull();
    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="移除凭据 minimax"]')!, 15);
    expect(logoutSpy).toHaveBeenCalledWith('hub-node', 'pi', 'minimax');
    expect(onRefreshAgents).toHaveBeenCalled();

    // 4. Persistent lastTest expands long error; legacy handshake response without live:true must NOT toast '实测推理通过'.
    expect(container.querySelector('[data-agent-last-test="true"]')?.textContent).toContain('实测推理未通过');
    await clickEl(findButton(container, '展开完整错误', true)!, 10);
    expect(container.querySelector('[data-last-test-error="true"]')?.textContent).toContain('Switch to minimax-cn.');

    await clickEl(findButton(container, '实测可用性', true)!, 15);
    expect(useWorkbenchStore.getState().toast?.text).toContain('握手连通通过');
    expect(useWorkbenchStore.getState().toast?.text).not.toContain('实测推理通过');
    expect(container.querySelector('[data-agent-last-test="true"]')?.textContent).toContain('握手连通通过');

    await clickEl(findButton(container, '实测可用性', true)!, 15);
    expect(liveTestSpy).toHaveBeenLastCalledWith('hub-node', 'pi', {
      livePrompt: true,
      model: 'minimax-cn/MiniMax-M1',
    });
    expect(useWorkbenchStore.getState().toast?.text).toContain('实测推理通过');
    expect(container.querySelector('[data-agent-last-test="true"]')?.textContent).toContain('实测推理通过');

    // 5. Dirty-aware Save + cross-tab draft cache + clearing readable URL puts key into unsetEnv.
    const saveBtnClean = findButton(container, '保存', true) as HTMLButtonElement;
    expect(saveBtnClean.classList.contains('pri')).toBe(false);
    expect(saveBtnClean.disabled).toBe(true);

    const modelInput = container.querySelector<HTMLInputElement>('input[aria-label="Pi 默认模型"]')!;
    const datalistOpts = [...container.querySelectorAll('datalist option')].map((o) => o.getAttribute('value'));
    expect(datalistOpts).toEqual(['minimax-cn/MiniMax-M1']);
    expect(datalistOpts).not.toContain('remote-only/model-x');
    expect(datalistOpts).not.toContain('minimax/MiniMax-M1-Intl');

    await setInputValue(modelInput, 'minimax-cn/MiniMax-M2');
    expect((findButton(container, '保存', true) as HTMLButtonElement).classList.contains('pri')).toBe(true);
    expect(container.querySelector('[data-unsaved-hint="true"]')?.textContent).toContain('默认模型');
    // Editing back to original value clears dirty state.
    await setInputValue(modelInput, 'minimax-cn/MiniMax-M1');
    expect((findButton(container, '保存', true) as HTMLButtonElement).disabled).toBe(true);
    await setInputValue(modelInput, 'minimax-cn/MiniMax-M2');

    // Switch to claude (error state retains 重新登录 / 切换凭据) & codex (missing_npm disables 一键安装) & opencode (install fail refreshes + empty AgentPrefillMenu hidden).
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="claude"]')!, 15);
    expect(findButton(container, '重新登录 / 切换凭据', true)).toBeDefined();

    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="codex"]')!, 15);
    const missingNpmBtn = findButton(container, '一键安装', true) as HTMLButtonElement;
    expect(missingNpmBtn.disabled).toBe(true);
    expect(container.textContent).toContain('Node.js / npm');

    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="opencode"]')!, 15);
    expect(findButton(container, '从其他配置预填')).toBeUndefined();
    const refreshBeforeFail = onRefreshAgents.mock.calls.length;
    await clickEl(findButton(container, '一键安装', true)!, 15);
    expect(installFailSpy).toHaveBeenCalledWith('hub-node', 'opencode');
    expect(onRefreshAgents.mock.calls.length).toBeGreaterThan(refreshBeforeFail);

    // Switch back to pi -> cached unsaved model draft is preserved!
    await clickEl(container.querySelector<HTMLButtonElement>('[role="tab"][data-adapter="pi"]')!, 15);
    expect(container.querySelector<HTMLInputElement>('input[aria-label="Pi 默认模型"]')!.value).toBe('minimax-cn/MiniMax-M2');

    // Clearing readable URL env var puts it into unsetEnv on Save.
    await clickEl(container.querySelector<HTMLButtonElement>('button[aria-label="更新环境变量 MINIMAX_BASE_URL"]')!, 10);
    const baseUrlIn = container.querySelector<HTMLInputElement>('input[aria-label="更新环境变量 MINIMAX_BASE_URL 的值"]')!;
    await setInputValue(baseUrlIn, '');
    await clickEl(findButton(container, '保存', true)!, 15);
    expect(updateSpy).toHaveBeenLastCalledWith('hub-node', 'pi', {
      defaultModel: 'minimax-cn/MiniMax-M2',
      unsetEnv: ['MINIMAX_BASE_URL'],
    });

    // 6. Worker scope tucks env inheritance note into <OrbitUiInfo> (?) trigger (no inline .ag-field-note prose).
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsAgentsSection, {
            machines: [hubNode, workerNode],
            initialAgentDefaults: {
              pi: { adapter: 'pi', envKeys: ['SECRET_KEY'] },
            },
            scope: 'worker-node',
            initialAdapter: 'pi',
            onScopeChange: () => {},
            onOpenPair: () => {},
            onRefreshAgents,
          }),
        ),
      );
      await flush(15);
    });
    expect(container.querySelector('button[aria-label="查看「仅执行机器环境变量规则」详情"]')).not.toBeNull();
    expect(container.querySelector('.ag-field-note')).toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  }
});
