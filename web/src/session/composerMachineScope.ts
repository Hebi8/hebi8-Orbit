import {
  SessionAdapterValues,
  type AgentProbe,
  type AgentState,
  type MachineView,
  type SessionAdapter,
} from '../generated/protocol';
import {
  defaultModeFor,
  isFullBypassMode,
  probeModels,
} from '../lib/agentCaps';
import { paths } from '../lib/router';

export const CUSTOM_MODEL_OPTION_VALUE = '__custom_model__';
export const SETUP_ADAPTER_PREFIX = '__setup__:';

export interface ComposerAdapterOption {
  adapter: SessionAdapter;
  ready: boolean;
  state: AgentState;
  statusHint?: string;
  settingsUrl?: string;
  probe?: AgentProbe;
}

export interface MachineAdapterScope {
  /** Ready and enabled adapters on the scoped machine (eligible for sending). */
  readyAdapters: SessionAdapter[];
  /** Selector entries: ready adapters first, followed by enabled non-ready adapters that need setup. */
  options: ComposerAdapterOption[];
}

export interface ComposerModelOption {
  id: string;
  label: string;
  disabled: boolean;
  unavailableReason?: string;
  isCustom?: boolean;
}

const ATTENTION_STATES = new Set<AgentState>(['needs_login', 'missing_bridge', 'error']);

function isSessionAdapter(value: string | undefined | null): value is SessionAdapter {
  return Boolean(value && (SessionAdapterValues as readonly string[]).includes(value));
}

/** Builds a Settings -> Agents deep link, optionally targeting a specific machine and adapter. */
export function settingsAgentDeepLink(machineId?: string, adapter?: string): string {
  const mid = machineId?.trim();
  const adp = adapter?.trim();
  if (!adp) return paths.settingsAgents(mid || undefined);
  if (!mid) return `#/settings?section=agents&adapter=${encodeURIComponent(adp)}`;
  return `#/settings?section=agents&machine=${encodeURIComponent(mid)}&adapter=${encodeURIComponent(adp)}`;
}

/** Short Chinese action hint for enabled but non-ready adapters on the active machine. */
export function pendingAdapterStatusHint(state: AgentState): string {
  switch (state) {
    case 'needs_login':
      return '待登录 · 去设置';
    case 'missing_bridge':
      return '缺少桥接 · 去设置';
    case 'error':
      return '状态异常 · 去设置';
    default:
      return '去设置';
  }
}

/**
 * Safely reads optional `AgentProbe.unavailableModels` so TypeScript builds both before and
 * after backend protocol regeneration adds the field.
 */
export function getProbeUnavailableModels(
  probe: AgentProbe | undefined,
): Readonly<Record<string, string>> {
  const map = (probe as { unavailableModels?: Record<string, string> } | undefined)?.unavailableModels;
  return map && typeof map === 'object' ? map : {};
}

export function isModelUnavailable(probe: AgentProbe | undefined, modelId: string): boolean {
  const trimmed = modelId.trim();
  if (!trimmed) return false;
  const map = getProbeUnavailableModels(probe);
  return Object.prototype.hasOwnProperty.call(map, trimmed);
}

export function getModelUnavailableReason(probe: AgentProbe | undefined, modelId: string): string | undefined {
  if (!isModelUnavailable(probe, modelId)) return undefined;
  const raw = getProbeUnavailableModels(probe)[modelId.trim()];
  return typeof raw === 'string' && raw.trim() ? raw.trim() : '当前账号不可用';
}

function shortenUnavailableReason(reason: string): string {
  const clean = reason.replace(/\s+/g, ' ').trim();
  if (clean.length <= 24) return clean;
  return `${clean.slice(0, 23)}…`;
}

/**
 * Resolves the machine-scoped adapter candidates for Composer and NewThreadPage.
 *
 * When `machineId` is bound:
 * - Strictly inspects ONLY that machine (never leaks adapters from other machines).
 * - Filters out `enabled === false` (and `state === 'disabled'`) probes.
 * - Includes enabled `needs_login` / `missing_bridge` / `error` probes in `options` (not `readyAdapters`)
 *   with a Settings deep link so users can jump straight to fix them.
 */
export function resolveMachineAdapterScope(
  machines: readonly MachineView[] | undefined,
  machineId?: string,
  currentAdapter?: SessionAdapter | '',
  opts?: { fallbackToDefault?: boolean },
): MachineAdapterScope {
  const list = machines ?? [];
  const boundId = machineId?.trim();

  if (boundId) {
    if (list.length === 0) {
      if (isSessionAdapter(currentAdapter)) {
        return {
          readyAdapters: [currentAdapter],
          options: [{ adapter: currentAdapter, ready: true, state: 'ready' }],
        };
      }
      return { readyAdapters: [], options: [] };
    }

    const bound = list.find((m) => m.machineId === boundId);
    if (!bound || bound.transportMode === 'ssh_outbound') {
      return { readyAdapters: [], options: [] };
    }

    const probeByAdapter = new Map<SessionAdapter, AgentProbe>();
    for (const ag of bound.agents ?? []) {
      if (isSessionAdapter(ag.adapter)) {
        probeByAdapter.set(ag.adapter, ag);
      }
    }
    const legacySet = new Set<SessionAdapter>((bound.adapters ?? []).filter(isSessionAdapter));

    const readyOptions: ComposerAdapterOption[] = [];
    const pendingOptions: ComposerAdapterOption[] = [];

    for (const adapter of SessionAdapterValues) {
      const probe = probeByAdapter.get(adapter);
      if (probe) {
        if (probe.enabled === false || probe.state === 'disabled') continue;
        if (probe.state === 'ready') {
          readyOptions.push({ adapter, ready: true, state: 'ready', probe });
        } else if (ATTENTION_STATES.has(probe.state)) {
          pendingOptions.push({
            adapter,
            ready: false,
            state: probe.state,
            statusHint: pendingAdapterStatusHint(probe.state),
            settingsUrl: settingsAgentDeepLink(bound.machineId, adapter),
            probe,
          });
        }
      } else if (legacySet.has(adapter)) {
        readyOptions.push({ adapter, ready: true, state: 'ready' });
      }
    }

    return {
      readyAdapters: readyOptions.map((o) => o.adapter),
      options: [...readyOptions, ...pendingOptions],
    };
  }

  // Unbound fallback (no machineId specified): aggregate enabled ready adapters across execution machines.
  const seen = new Set<SessionAdapter>();
  const readyOptions: ComposerAdapterOption[] = [];
  for (const mach of list) {
    if (mach.transportMode === 'ssh_outbound') continue;
    const probeByAdapter = new Map<SessionAdapter, AgentProbe>();
    for (const ag of mach.agents ?? []) {
      if (isSessionAdapter(ag.adapter)) {
        probeByAdapter.set(ag.adapter, ag);
      }
    }
    const legacySet = new Set<SessionAdapter>((mach.adapters ?? []).filter(isSessionAdapter));
    for (const adapter of SessionAdapterValues) {
      if (seen.has(adapter)) continue;
      const probe = probeByAdapter.get(adapter);
      if (probe) {
        if (probe.enabled !== false && probe.state === 'ready') {
          seen.add(adapter);
          readyOptions.push({ adapter, ready: true, state: 'ready', probe });
        }
      } else if (legacySet.has(adapter)) {
        seen.add(adapter);
        readyOptions.push({ adapter, ready: true, state: 'ready' });
      }
    }
  }

  if (isSessionAdapter(currentAdapter) && !seen.has(currentAdapter)) {
    seen.add(currentAdapter);
    readyOptions.unshift({ adapter: currentAdapter, ready: true, state: 'ready' });
  }
  if (readyOptions.length === 0 && opts?.fallbackToDefault) {
    readyOptions.push({ adapter: 'agy', ready: true, state: 'ready' });
  }

  return {
    readyAdapters: readyOptions.map((o) => o.adapter),
    options: readyOptions,
  };
}

/**
 * Builds model selector options strictly from the active machine probe (plus the current model).
 * Marks models listed in `probe.unavailableModels` as disabled with a short reason while retaining
 * the currently selected model in the list so the user can see and switch away from it.
 */
export function buildMachineModelOptions(
  probe: AgentProbe | undefined,
  adapter: string,
  effectiveModel: string,
  fallbackChoices?: readonly string[],
): ComposerModelOption[] {
  const probeList = probe?.models && probe.models.length > 0 ? probe.models : [];
  const baseList =
    probeList.length > 0
      ? probeModels(probe, adapter, effectiveModel)
      : fallbackChoices && fallbackChoices.length > 0
        ? [
            ...(effectiveModel.trim() && !fallbackChoices.includes(effectiveModel.trim())
              ? [effectiveModel.trim()]
              : []),
            ...fallbackChoices,
          ]
        : probeModels(probe, adapter, effectiveModel);

  const probeSet = new Set(probeList.map((m) => m.trim()).filter(Boolean));
  const seen = new Set<string>();
  const out: ComposerModelOption[] = [];

  for (const raw of baseList) {
    const id = raw.trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    const unavailableReason = getModelUnavailableReason(probe, id);
    const disabled = Boolean(unavailableReason);
    const label = unavailableReason ? `${id} (${shortenUnavailableReason(unavailableReason)})` : id;
    const isCustom = probeList.length > 0 && !probeSet.has(id);
    out.push({ id, label, disabled, unavailableReason, isCustom });
  }
  return out;
}

/** Resolves a model selection change in an active session, allowing a reset to probe default out of a persisted model. */
export function resolveSessionModelSelection(
  nextModel: string,
  persistedModel: string,
  activeProbe: AgentProbe | undefined,
): string {
  const trimmed = nextModel.trim();
  if (trimmed) return trimmed;
  const probeDef = activeProbe?.defaultModel?.trim() ?? '';
  if (persistedModel && probeDef && persistedModel !== probeDef && !isModelUnavailable(activeProbe, probeDef)) {
    return probeDef;
  }
  return '';
}

export interface SessionRuntimeState {
  persistedModel: string;
  persistedEffort: string;
  persistedMode: string;
  effectiveModel: string;
  effectiveEffort: string;
  effectiveMode: string;
  hasAdapterChange: boolean;
  hasModelChange: boolean;
  hasEffortChange: boolean;
  hasModeChange: boolean;
}

/** Computes persisted vs effective runtime fields and dirty flags for SessionComposer. */
export function resolveSessionRuntimeState(params: {
  taskAdapter: SessionAdapter;
  effectiveAdapter: SessionAdapter;
  runtimeConfig?: Record<string, string>;
  activeProbe?: AgentProbe;
  isPA: boolean;
  adapterOverride: string;
  modelOverride: string;
  effortOverride: string;
  modeOverride: string;
}): SessionRuntimeState {
  const {
    taskAdapter,
    effectiveAdapter,
    runtimeConfig,
    activeProbe,
    isPA,
    adapterOverride,
    modelOverride,
    effortOverride,
    modeOverride,
  } = params;
  const persistedSameAdapter = effectiveAdapter === taskAdapter;
  const persistedModel = persistedSameAdapter ? (runtimeConfig?.model ?? '') : '';
  const persistedEffort = persistedSameAdapter
    ? (runtimeConfig?.thought_level || runtimeConfig?.effort || runtimeConfig?.reasoning_effort || '')
    : '';
  const persistedMode =
    persistedSameAdapter && !(effectiveAdapter !== 'agy' && isFullBypassMode(runtimeConfig?.mode))
      ? (runtimeConfig?.mode ?? '')
      : '';
  const effectiveModel = modelOverride || persistedModel || activeProbe?.defaultModel || '';
  const effectiveEffort = effortOverride || persistedEffort || activeProbe?.defaultEffort || '';
  const effectiveMode =
    modeOverride || persistedMode || defaultModeFor(activeProbe, effectiveAdapter, isPA);

  return {
    persistedModel,
    persistedEffort,
    persistedMode,
    effectiveModel,
    effectiveEffort,
    effectiveMode,
    hasAdapterChange: Boolean(adapterOverride && adapterOverride !== taskAdapter),
    hasModelChange: Boolean(modelOverride && modelOverride !== persistedModel),
    hasEffortChange: Boolean(effortOverride && effortOverride !== persistedEffort),
    hasModeChange: Boolean(modeOverride && modeOverride !== persistedMode),
  };
}

/** Builds the sparse followup runtime payload (adapter / config / explicitFullPermission). */
export function buildSessionRuntimePayload(params: {
  hasAdapterChange: boolean;
  hasModelChange: boolean;
  hasEffortChange: boolean;
  hasModeChange: boolean;
  adapterOverride: string;
  modelOverride: string;
  effortOverride: string;
  modeOverride: string;
}): {
  adapter?: SessionAdapter;
  config?: Record<string, string>;
  explicitFullPermission?: boolean;
} {
  const cfg: Record<string, string> = {};
  if (params.hasModelChange) cfg.model = params.modelOverride;
  if (params.hasEffortChange) cfg.thought_level = params.effortOverride;
  if (params.hasModeChange) cfg.mode = params.modeOverride;
  const explicitFullPermission =
    params.hasModeChange && isFullBypassMode(params.modeOverride) ? true : undefined;
  return {
    adapter: params.hasAdapterChange ? (params.adapterOverride as SessionAdapter) : undefined,
    config: Object.keys(cfg).length > 0 ? cfg : undefined,
    explicitFullPermission,
  };
}

/** Identifies failed attempts caused by an unavailable, invalid, or unapplicable model configuration. */
export function isModelUnavailableError(
  errorCode?: string | null,
  errorDetail?: string | null,
): boolean {
  const code = (errorCode ?? '').trim();
  const detail = (errorDetail ?? '').trim();
  if (!code && !detail) return false;
  const combined = `${code}\n${detail}`.toLowerCase();
  if (
    combined.includes('unusable_model') ||
    combined.includes('model_not_found') ||
    combined.includes('not available for your account') ||
    combined.includes('invalid model') ||
    combined.includes('invalid_model') ||
    combined.includes('unsupported model') ||
    combined.includes('model is not supported') ||
    combined.includes('unknown model')
  ) {
    return true;
  }
  const isConfigApplyFailed =
    code.toUpperCase() === 'CONFIG_APPLY_FAILED' || combined.includes('config_apply_failed');
  return isConfigApplyFailed && (/\bmodel\b/.test(combined) || combined.includes('模型'));
}

/**
 * Picks a safe available fallback model on the current machine probe that differs from the failing model.
 * Prefers `probe.defaultModel` first, then the first available model in `probe.models`.
 */
export function pickSafeFallbackModel(
  probe: AgentProbe | undefined,
  currentModel?: string | null,
): string | undefined {
  if (!probe) return undefined;
  const probeDef = probe.defaultModel?.trim() ?? '';
  const failing = (currentModel ?? '').trim() || probeDef;
  const candidates: string[] = [];
  if (probeDef) candidates.push(probeDef);
  for (const raw of probe.models ?? []) {
    const id = raw.trim();
    if (id && !candidates.includes(id)) candidates.push(id);
  }
  for (const cand of candidates) {
    if (cand === failing) continue;
    if (isModelUnavailable(probe, cand)) continue;
    return cand;
  }
  return undefined;
}

/**
 * Focuses the nearest Composer model selector (desktop select or active custom input),
 * falling back to dispatching `orbit:composer-focus-model` for mobile sheet / decoupled mounts.
 */
export function focusComposerModelSelector(anchorEl: HTMLElement | null, taskId: string): boolean {
  const scope = anchorEl?.closest('.sess-body, .sess, .main') ?? document;
  const isMobile =
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(max-width: 767px)').matches;
  if (!isMobile) {
    const sel = '.composer select[aria-label="模型"], .composer input[aria-label="自定义模型 ID"]';
    const target =
      scope.querySelector<HTMLSelectElement | HTMLInputElement>(sel) ??
      document.querySelector<HTMLSelectElement | HTMLInputElement>(sel);
    if (target && !target.disabled) {
      target.scrollIntoView?.({ block: 'nearest' });
      target.focus();
      if (target instanceof HTMLSelectElement) {
        try {
          (target as HTMLSelectElement & { showPicker?: () => void }).showPicker?.();
        } catch {
          // showPicker may be unsupported in headless or non-Chromium engines
        }
      }
      return true;
    }
  }
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent('orbit:composer-focus-model', { detail: { taskId } }));
  }
  return false;
}
