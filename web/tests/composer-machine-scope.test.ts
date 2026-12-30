// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';
import type {
  AgentProbe,
  AttemptView,
  BootstrapResponse,
  MachineView,
  TaskSummary,
  TaskTimelineResponse,
} from '../src/generated/protocol';
import { api } from '../src/lib/api';
import { attemptStateLabel } from '../src/lib/format';
import { WorkspaceReady } from '../src/hooks/queries';
import { Composer } from '../src/session/Composer';
import { Turn } from '../src/session/Turn';
import {
  CUSTOM_MODEL_OPTION_VALUE,
  SETUP_ADAPTER_PREFIX,
  buildMachineModelOptions,
  getModelUnavailableReason,
  isModelUnavailable,
  isModelUnavailableError,
  resolveMachineAdapterScope,
  resolveSessionModelSelection,
  settingsAgentDeepLink,
} from '../src/session/composerMachineScope';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { PipelinesPage } from '../src/pages/PipelinesPage';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';

(globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type ProbeWithUnavailable = AgentProbe & { unavailableModels?: Record<string, string> };

const liveApi = { ...api };

function makeMachineA(): MachineView {
  const claudeProbe: ProbeWithUnavailable = {
    adapter: 'claude',
    state: 'ready',
    enabled: true,
    defaultModel: 'claude-sonnet-4-5',
    models: ['claude-sonnet-4-5', 'claude-opus-5-6[1m]'],
    efforts: ['medium', 'high'],
    unavailableModels: {
      'claude-opus-5-6[1m]': '当前账号无权使用',
    },
  };
  return {
    machineId: 'machine-a',
    displayName: 'Machine A',
    transportMode: 'local_ws',
    status: 'online',
    capabilities: ['code'],
    adapters: ['claude', 'codex', 'opencode'],
    resources: {},
    agents: [
      claudeProbe,
      { adapter: 'codex', state: 'needs_login', enabled: true },
      { adapter: 'opencode', state: 'ready', enabled: false },
      { adapter: 'pi', state: 'missing_bridge', enabled: true },
      { adapter: 'agy', state: 'error', enabled: true },
    ],
    updatedAt: 1000,
  };
}

function makeMachineB(): MachineView {
  return {
    machineId: 'machine-b',
    displayName: 'Machine B',
    transportMode: 'lan_ws',
    status: 'online',
    capabilities: ['code'],
    adapters: ['pi', 'agy'],
    resources: {},
    agents: [
      { adapter: 'pi', state: 'ready', enabled: true, defaultModel: 'MiniMax-M2.7', models: ['MiniMax-M2.7'] },
      { adapter: 'agy', state: 'ready', enabled: true, defaultModel: 'gemini-4-neon', models: ['gemini-4-neon'] },
    ],
    updatedAt: 1000,
  };
}

function setControlValue(el: HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement, value: string) {
  const proto = Object.getPrototypeOf(el);
  const desc = Object.getOwnPropertyDescriptor(proto, 'value');
  desc?.set?.call(el, value);
  el.dispatchEvent(new Event(el instanceof HTMLSelectElement ? 'change' : 'input', { bubbles: true }));
}

describe('composerMachineScope pure helpers', () => {
  test('scopes adapters strictly to bound machine, filters disabled probes, and links pending probes to Settings', () => {
    const scope = resolveMachineAdapterScope([makeMachineA(), makeMachineB()], 'machine-a', 'claude');
    expect(scope.readyAdapters).toEqual(['claude']);
    expect(scope.options.map((o) => [o.adapter, o.ready, o.state, o.statusHint, o.settingsUrl])).toEqual([
      ['claude', true, 'ready', undefined, undefined],
      ['agy', false, 'error', '状态异常 · 去设置', '#/settings?section=agents&machine=machine-a&adapter=agy'],
      ['codex', false, 'needs_login', '待登录 · 去设置', '#/settings?section=agents&machine=machine-a&adapter=codex'],
      ['pi', false, 'missing_bridge', '缺少桥接 · 去设置', '#/settings?section=agents&machine=machine-a&adapter=pi'],
    ]);
    expect(scope.options.some((o) => o.adapter === 'opencode')).toBe(false);
  });

  test('never borrows adapters from other machines when bound machine is missing', () => {
    const scope = resolveMachineAdapterScope([makeMachineB()], 'missing-machine', 'claude');
    expect(scope.readyAdapters).toEqual([]);
    expect(scope.options).toEqual([]);
  });

  test('respects legacy machine.adapters when agents probes are absent, without resurrecting disabled probes', () => {
    const legacyMachine: MachineView = {
      machineId: 'legacy-m',
      displayName: 'Legacy',
      transportMode: 'local_ws',
      status: 'online',
      capabilities: ['code'],
      adapters: ['codex', 'claude'],
      agents: [{ adapter: 'claude', state: 'ready', enabled: false }],
      resources: {},
      updatedAt: 1000,
    };
    const scope = resolveMachineAdapterScope([legacyMachine], 'legacy-m');
    expect(scope.readyAdapters).toEqual(['codex']);
    expect(scope.options.map((o) => o.adapter)).toEqual(['codex']);
  });

  test('builds model options with optional unavailableModels disabled and keeps active/custom models visible', () => {
    const probe = makeMachineA().agents![0];
    expect(isModelUnavailable(probe, 'claude-opus-5-6[1m]')).toBe(true);
    expect(getModelUnavailableReason(probe, 'claude-opus-5-6[1m]')).toBe('当前账号无权使用');
    expect(isModelUnavailable(probe, 'claude-sonnet-4-5')).toBe(false);

    const opts = buildMachineModelOptions(probe, 'claude', 'MiniMax-M2.7');
    expect(opts).toEqual([
      { id: 'MiniMax-M2.7', label: 'MiniMax-M2.7', disabled: false, unavailableReason: undefined, isCustom: true },
      { id: 'claude-sonnet-4-5', label: 'claude-sonnet-4-5', disabled: false, unavailableReason: undefined, isCustom: false },
      {
        id: 'claude-opus-5-6[1m]',
        label: 'claude-opus-5-6[1m] (当前账号无权使用)',
        disabled: true,
        unavailableReason: '当前账号无权使用',
        isCustom: false,
      },
    ]);

    // Currently selected unavailable model omitted from probe.models stays present & disabled so user can switch away.
    const removedProbe: ProbeWithUnavailable = {
      adapter: 'claude',
      state: 'ready',
      enabled: true,
      defaultModel: 'claude-sonnet-4-5',
      models: ['claude-sonnet-4-5'],
      unavailableModels: { 'claude-opus-5-6[1m]': '计划不包含该模型' },
    };
    const removedOpts = buildMachineModelOptions(removedProbe, 'claude', 'claude-opus-5-6[1m]');
    expect(removedOpts[0]).toMatchObject({
      id: 'claude-opus-5-6[1m]',
      disabled: true,
      unavailableReason: '计划不包含该模型',
    });
  });

  test.each([
    ['CONFIG_APPLY_FAILED', 'failed to set model claude-opus-5-6[1m]', true],
    ['CONFIG_APPLY_FAILED', '模型不可用', true],
    ['UNUSABLE_MODEL', 'blocked', true],
    ['AGENT_ERROR', 'model claude-opus-5-6[1m] is not available for your account', true],
    ['AGENT_ERROR', 'invalid model: foo', true],
    ['AGENT_ERROR', 'error: model_not_found', true],
    ['CONFIG_APPLY_FAILED', 'invalid thought_level effort', false],
    ['AGENT_ERROR', 'context deadline exceeded', false],
    [undefined, undefined, false],
  ])('isModelUnavailableError(%s, %s) -> %s', (code, detail, expected) => {
    expect(isModelUnavailableError(code, detail)).toBe(expected);
  });

  test('resolveSessionModelSelection resets out of persisted model and builds Settings deep links', () => {
    const probe = makeMachineA().agents![0];
    expect(resolveSessionModelSelection('', 'claude-opus-5-6[1m]', probe)).toBe('claude-sonnet-4-5');
    expect(resolveSessionModelSelection('MiniMax-M2.7', 'claude-opus-5-6[1m]', probe)).toBe('MiniMax-M2.7');
    expect(settingsAgentDeepLink('machine-a', 'codex')).toBe('#/settings?section=agents&machine=machine-a&adapter=codex');
    expect(settingsAgentDeepLink('machine-a')).toBe('#/settings?section=agents&machine=machine-a');
  });
});

describe('Composer, NewThreadPage, Turn, and Pipelines UI behaviors', () => {
  let host: HTMLDivElement;
  let root: ReturnType<typeof createRoot>;
  let qc: QueryClient;
  let fetchSpy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    localStorage.clear();
    window.location.hash = '#/';
    fetchSpy = vi.fn(async (url: unknown) => {
      throw new Error(`unexpected live fetch: ${String(url)}`);
    });
    vi.stubGlobal('fetch', fetchSpy);
    host = document.createElement('div');
    document.body.appendChild(host);
    root = createRoot(host);
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    useWorkbenchStore.setState({ toast: null, curfewActive: false, previewPhase: null });
  });

  afterEach(async () => {
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
    expect(fetchSpy).not.toHaveBeenCalled();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    Object.assign(api, liveApi);
    delete (api as unknown as Record<string, unknown>).setBusPreset;
  });

  test('Composer enforces machine scope, deep-links pending adapters, blocks unavailable custom entry, and supports desktop + mobile custom models', async () => {
    vi.spyOn(api, 'listMachines').mockResolvedValue([makeMachineA(), makeMachineB()]);
    const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
      task: { taskId: 'tsk_scope' } as TaskSummary,
      dispatched: true,
    });
    const task: TaskSummary = {
      taskId: 'tsk_scope',
      projectId: 'orbit',
      title: 'Scope test',
      goal: 'check scope',
      requiredCapability: 'code',
      preferredAdapter: 'claude',
      state: 'in_review',
      openAnnotationCount: 0,
      queuedInputCount: 0,
      deliveryCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 1000,
      updatedAt: 2000,
    };

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(Composer, {
            task,
            editing: null,
            onEditDone: () => {},
            runtimeConfig: { model: 'claude-opus-5-6[1m]' },
            machines: [makeMachineA(), makeMachineB()],
            machineId: 'machine-a',
          }),
        ),
      );
    });

    // 1. Agent select strictly shows Machine A enabled adapters: ready claude + pending setup links, zero opencode (disabled).
    const agentSelect = host.querySelector<HTMLSelectElement>('select[aria-label="Agent"]')!;
    const agentOptionValues = [...agentSelect.options].map((o) => o.value);
    expect(agentOptionValues).toContain('claude');
    expect(agentOptionValues).toContain(`${SETUP_ADAPTER_PREFIX}codex`);
    expect(agentOptionValues).not.toContain('opencode');
    expect(agentOptionValues).not.toContain('pi');

    // Selecting pending codex navigates to machine+adapter Settings deep link without altering active adapter.
    await act(async () => setControlValue(agentSelect, `${SETUP_ADAPTER_PREFIX}codex`));
    expect(window.location.hash).toBe('#/settings?section=agents&machine=machine-a&adapter=codex');
    expect(agentSelect.value).toBe('claude');

    // 2. Model select disables unavailableModels option while keeping active unavailable model displayed.
    const modelSelect = host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!;
    const badOpt = [...modelSelect.options].find((o) => o.value === 'claude-opus-5-6[1m]')!;
    expect(badOpt.disabled).toBe(true);
    expect(badOpt.textContent).toContain('当前账号无权使用');

    // Switch away to safe default model first, then verify typing the unavailable model via custom input is rejected.
    await act(async () => setControlValue(modelSelect, 'claude-sonnet-4-5'));
    expect(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!.value).toBe('claude-sonnet-4-5');

    await act(async () => setControlValue(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!, CUSTOM_MODEL_OPTION_VALUE));
    let customInput = host.querySelector<HTMLInputElement>('input[aria-label="自定义模型 ID"]')!;
    await act(async () => {
      setControlValue(customInput, 'claude-opus-5-6[1m]');
      customInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    expect(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!.value).toBe('claude-sonnet-4-5');
    expect(useWorkbenchStore.getState().toast?.tone).toBe('err');

    // 3. Desktop custom model input: Escape cancels; Enter commits unlisted MiniMax-M2.7 and keeps it in select options.
    await act(async () => setControlValue(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!, CUSTOM_MODEL_OPTION_VALUE));
    customInput = host.querySelector<HTMLInputElement>('input[aria-label="自定义模型 ID"]')!;
    await act(async () => {
      setControlValue(customInput, 'ShouldNotApply');
      customInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    });
    expect(host.querySelector('input[aria-label="自定义模型 ID"]')).toBeNull();
    expect(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!.value).toBe('claude-sonnet-4-5');

    await act(async () => setControlValue(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!, CUSTOM_MODEL_OPTION_VALUE));
    customInput = host.querySelector<HTMLInputElement>('input[aria-label="自定义模型 ID"]')!;
    await act(async () => {
      setControlValue(customInput, 'MiniMax-M2.7');
      customInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    const updatedSelect = host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!;
    expect(updatedSelect.value).toBe('MiniMax-M2.7');
    expect([...updatedSelect.options].map((o) => o.value)).toContain('MiniMax-M2.7');

    // Submitting sends the custom model in config.model.
    const ta = host.querySelector<HTMLTextAreaElement>('textarea')!;
    await act(async () => setControlValue(ta, 'hello minimax'));
    await act(async () => host.querySelector<HTMLButtonElement>('.send-icon-btn')!.click());
    expect(followupSpy).toHaveBeenCalledWith(
      'tsk_scope',
      expect.objectContaining({ message: 'hello minimax', config: expect.objectContaining({ model: 'MiniMax-M2.7' }) }),
    );

    // 4. Mobile sheet also supports custom model entry.
    await act(async () => host.querySelector<HTMLButtonElement>('.composer-mobile-tune')!.click());
    const mobileSelect = document.body.querySelector<HTMLSelectElement>('.mobile-sheet select[aria-label="模型"]')!;
    await act(async () => setControlValue(mobileSelect, CUSTOM_MODEL_OPTION_VALUE));
    const mobileInput = document.body.querySelector<HTMLInputElement>('.mobile-sheet input[aria-label="自定义模型 ID"]')!;
    expect(mobileInput).not.toBeNull();
    await act(async () => {
      setControlValue(mobileInput, 'MiniMax-M2.8');
      mobileInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    expect(document.body.querySelector<HTMLSelectElement>('.mobile-sheet select[aria-label="模型"]')!.value).toBe('MiniMax-M2.8');
  });

  test('NewThreadPage links 去接入 Agent to Settings Agents, rejects unavailable custom models, and persists valid custom models without live network calls', async () => {
    const noReadyMachine: MachineView = {
      ...makeMachineA(),
      agents: [{ adapter: 'codex', state: 'needs_login', enabled: true }],
      adapters: [],
    };
    const listMachinesSpy = vi.spyOn(api, 'listMachines').mockResolvedValue([noReadyMachine]);
    const createSpy = vi.spyOn(api, 'createTask').mockResolvedValue({
      task: { taskId: 'tsk_new_1', projectId: '_scratch' } as TaskSummary,
      dispatched: true,
    });
    const emptyBoot: BootstrapResponse = {
      setup: { currentMachineId: 'machine-a' },
      projects: [],
      machines: [noReadyMachine],
      activeTasks: [],
      inbox: [],
    } as unknown as BootstrapResponse;

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(WorkspaceReady.Provider, { value: true }, h(NewThreadPage, { boot: emptyBoot, mode: 'chat' })),
        ),
      );
    });
    const goBtn = host.querySelector<HTMLButtonElement>('.nt-no-agent-link')!;
    expect(goBtn.textContent).toBe('去接入 Agent');
    await act(async () => goBtn.click());
    expect(window.location.hash).toBe('#/settings?section=agents&machine=machine-a');

    // Ready machine: typing an unavailable model in custom input is rejected; unlisted MiniMax-M2.7 sticks and submits.
    const readyMachine = makeMachineA();
    listMachinesSpy.mockResolvedValue([readyMachine]);
    const readyBoot: BootstrapResponse = {
      ...emptyBoot,
      machines: [readyMachine],
    };
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(WorkspaceReady.Provider, { value: true }, h(NewThreadPage, { boot: readyBoot, mode: 'chat' })),
        ),
      );
    });

    await act(async () => setControlValue(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!, CUSTOM_MODEL_OPTION_VALUE));
    let customInput = host.querySelector<HTMLInputElement>('input[aria-label="自定义模型 ID"]')!;
    await act(async () => {
      setControlValue(customInput, 'claude-opus-5-6[1m]');
      customInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    expect(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!.value).toBe('');
    expect(useWorkbenchStore.getState().toast?.tone).toBe('err');

    await act(async () => setControlValue(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!, CUSTOM_MODEL_OPTION_VALUE));
    customInput = host.querySelector<HTMLInputElement>('input[aria-label="自定义模型 ID"]')!;
    await act(async () => {
      setControlValue(customInput, 'MiniMax-M2.7');
      customInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    expect(host.querySelector<HTMLSelectElement>('select[aria-label="模型"]')!.value).toBe('MiniMax-M2.7');
    await act(async () => setControlValue(host.querySelector<HTMLTextAreaElement>('textarea')!, 'Test MiniMax'));
    await act(async () => host.querySelector<HTMLButtonElement>('.send-icon-btn')!.click());
    expect(createSpy).toHaveBeenCalledWith(
      '_scratch',
      expect.objectContaining({
        goal: 'Test MiniMax',
        config: expect.objectContaining({ model: 'MiniMax-M2.7' }),
      }),
    );
  });

  test('Turn RetryNotice replaces same-model retry loop with 换模型 escape hatch on model error and dedupes adjacent done-line state', async () => {
    const failedAttempt: AttemptView = {
      attemptId: 'att_fail_1',
      taskId: 'tsk_fail',
      projectId: 'orbit',
      attemptNo: 1,
      machineId: 'machine-a',
      adapter: 'claude',
      triggerKind: 'followup',
      promptText: 'Run tests with model',
      state: 'failed',
      errorCode: 'CONFIG_APPLY_FAILED',
      errorDetail: 'model claude-opus-5-6[1m] is not available for your account',
      startedAt: 1_700_000_000_000,
      finishedAt: 1_700_000_060_000,
      tokenUsage: { input: 1200, output: 80 },
    };
    const tl: TaskTimelineResponse = {
      task: {
        taskId: 'tsk_fail',
        projectId: 'orbit',
        title: 'Fail test',
        goal: 'Run tests with model',
        requiredCapability: 'code',
        preferredAdapter: 'claude',
        state: 'failed',
        openAnnotationCount: 0,
        queuedInputCount: 0,
        deliveryCount: 0,
        workerCount: 0,
        version: 1,
        readyVersion: 1,
        createdBy: 'human',
        createdAt: 1_700_000_000_000,
        updatedAt: 1_700_000_060_000,
      },
      attempts: [failedAttempt],
      runtimeConfig: { model: 'claude-opus-5-6[1m]' },
      deliveries: [],
      annotations: [],
      approvals: [],
      pendingInputs: [],
      events: [],
      replyEventIds: {},
      boardMembers: [],
      sources: [],
    };
    const machines = [makeMachineA()];

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(
            'div',
            { className: 'sess-body' },
            h(Turn, {
              attempt: failedAttempt,
              index: 0,
              isLast: true,
              tl,
              machines,
              rawEnabled: false,
            }),
            h(Composer, {
              task: tl.task,
              editing: null,
              onEditDone: () => {},
              runtimeConfig: tl.runtimeConfig,
              machines,
              machineId: 'machine-a',
            }),
          ),
        ),
      );
    });

    // RetryNotice explains unavailable model and exposes ONLY 换模型 (no same-model retryTask loop or truncated resend).
    expect(host.querySelector('.nt-b')!.textContent).toContain('当前账号或端点不支持该模型');
    const buttons = [...host.querySelectorAll<HTMLButtonElement>('.nt-a button')];
    expect(buttons.map((b) => b.textContent?.trim())).toEqual(['换模型']);

    // Adjacent done-line omits duplicated failed state label while keeping finished time & token usage.
    const failedLabel = attemptStateLabel('failed');
    expect(host.querySelector('.nt-h .lbl')!.textContent).toBe(failedLabel);
    const doneLine = host.querySelector('.done-line')!;
    expect(doneLine.textContent).not.toContain(failedLabel);
    expect(doneLine.querySelector('[data-token-usage]')?.textContent).toContain('in 1.2k');

    // Clicking 换模型 focuses Composer model select so the user can pick another model and resend from Composer.
    await act(async () => buttons[0].click());
    expect(document.activeElement).toBe(host.querySelector('select[aria-label="模型"]'));

    // Historical non-last failed turn without RetryNotice retains failed state label in done-line.
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(Turn, {
            attempt: failedAttempt,
            index: 0,
            isLast: false,
            tl,
            machines,
            rawEnabled: false,
          }),
        ),
      );
    });
    expect(host.querySelector('.nt')).toBeNull();
    expect(host.querySelector('.done-line')!.textContent).toContain(failedLabel);
  });

  test('Pipelines Backplane hides normal 无围栏 noise, softens alert heading, and renders readable sender + StatusMark in MessagePeek', async () => {
    const mock = createPreviewApi();
    Object.assign(api, mock);
    const boot = await mock.bootstrap();
    qc.setQueryData(['bootstrap'], boot);
    mock.setBusPreset('normal');

    const renderBackplane = async () => {
      await act(async () => {
        root.render(
          h(
            QueryClientProvider,
            { client: qc },
            h(WorkspaceReady.Provider, { value: true }, h(PipelinesPage, { boot, view: 'backplane' })),
          ),
        );
      });
      await act(async () => new Promise((r) => setTimeout(r, 20)));
    };

    await renderBackplane();
    const pulse = host.querySelector('.pipe-pulse')!;
    expect(pulse.textContent).not.toContain('无围栏');
    expect(pulse.textContent).not.toContain('围栏未知');
    expect(host.textContent).toContain('投递异常与阻断');
    expect(host.textContent).not.toContain('防环告警与死信');

    // Expand mailbox & peek messages: verify readable sender + StatusMark for unread and blank mark for read.
    vi.spyOn(api, 'peekBusMessages').mockResolvedValueOnce({
      remainingUnread: 1,
      messages: [
        {
          msgSeq: 1,
          msgId: 'msg-u1',
          fromMailboxId: 'task:cache',
          body: '未读消息正文',
          noWake: false,
          state: 'unread',
          createdAt: Date.now() - 1000,
        },
        {
          msgSeq: 2,
          msgId: 'msg-r1',
          fromMailboxId: 'user',
          body: '已读消息正文',
          noWake: true,
          state: 'read',
          createdAt: Date.now() - 500,
        },
      ],
    });
    const mailboxToggle = host.querySelector<HTMLButtonElement>('#panel-backplane [aria-label="个人 ADE 视觉与无感漫游"]')!;
    await act(async () => mailboxToggle.click());
    const peekBtn = [...host.querySelectorAll<HTMLButtonElement>('#panel-backplane button')].find((b) =>
      b.textContent?.includes('查看未读直达'),
    )!;
    await act(async () => peekBtn.click());
    await act(async () => new Promise((r) => setTimeout(r, 20)));

    const articles = [...host.querySelectorAll('.pipe-peek article')];
    expect(articles).toHaveLength(2);
    expect(articles[0].textContent).not.toContain('task:cache');
    expect(articles[0].textContent).not.toContain('unread');
    expect(articles[0].querySelector('[data-status-mark="ready"]')).not.toBeNull();
    expect(articles[1].textContent).toContain('用户');
    expect(articles[1].textContent).not.toContain('read');
    expect(articles[1].querySelector('[data-status-mark]')).toBeNull();

    // Fenced preset renders concise restricted fence hint.
    mock.setBusPreset('fenced');
    await act(async () => {
      await qc.invalidateQueries();
    });
    await act(async () => new Promise((r) => setTimeout(r, 20)));
    expect(host.querySelector('.pipe-pulse')!.textContent).toContain('只读围栏');
  });
});
