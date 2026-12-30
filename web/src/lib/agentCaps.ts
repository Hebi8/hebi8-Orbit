import {
  SessionAdapterValues,
  type AgentModeOption,
  type AgentProbe,
  type GlobalAgentDefaultView,
  type MachineView,
  type SessionAdapter,
} from '../generated/protocol.ts';

export const ADAPTER_LABELS: Record<string, string> = {
  claude: 'Claude Code',
  codex: 'Codex',
  agy: 'Antigravity',
  opencode: 'OpenCode',
  pi: 'Pi',
};

const SAFE_AUTO_MODE_CANDIDATES = ['auto', 'agent', 'acceptEdits', 'accept-edits', 'workspace-write', 'build', 'policy'] as const;

const AGENT_ENV_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/;
const RESERVED_AGENT_ENV_KEYS = new Set([
  'PATH',
  'LD_PRELOAD',
  'LD_LIBRARY_PATH',
  'NODE_OPTIONS',
  'BASH_ENV',
  'ENV',
  'ZDOTDIR',
]);
const READABLE_AGENT_ENV_SUFFIXES = ['_BASE_URL', '_URL', '_HOST', '_ENDPOINT'] as const;
const SENSITIVE_AGENT_ENV_SUBSTRINGS = [
  'KEY',
  'TOKEN',
  'SECRET',
  'PASSWORD',
  'PASSWD',
  'AUTH',
  'CREDENTIAL',
  'HEADER',
  'COOKIE',
] as const;

/** Reports whether an ACP adapter uses a single executable (no separate bridge binary). */
export function isSingleTrackAdapter(adapter: string): boolean {
  return adapter === 'agy' || adapter === 'opencode';
}

/** Validates a single-agent env key (returns Chinese error message or null when valid). */
export function validateAgentEnvKey(rawKey: string): string | null {
  const key = rawKey.trim();
  if (!key) return '请输入变量名';
  if (!AGENT_ENV_KEY_RE.test(key)) {
    return '变量名须匹配 ^[A-Za-z_][A-Za-z0-9_]{0,127}$';
  }
  const upper = key.toUpperCase();
  if (RESERVED_AGENT_ENV_KEYS.has(upper) || upper.startsWith('ORBIT_') || upper.startsWith('DYLD_')) {
    return `变量 ${key} 为系统保留键，禁止覆盖`;
  }
  return null;
}

/** Reports whether an env key names a non-sensitive endpoint/URL field eligible for readable display. */
export function isReadableAgentEnvKey(rawKey: string): boolean {
  const key = rawKey.trim();
  if (!key || validateAgentEnvKey(key) !== null) return false;
  const upper = key.toUpperCase();
  if (!READABLE_AGENT_ENV_SUFFIXES.some((s) => upper.endsWith(s))) return false;
  return !SENSITIVE_AGENT_ENV_SUBSTRINGS.some((s) => upper.includes(s));
}

function isValidPortStr(port: string): boolean {
  if (!/^\d{1,5}$/.test(port)) return false;
  const n = Number(port);
  return Number.isInteger(n) && n >= 1 && n <= 65535;
}

/** Mirrors internal/protocol/agent_env.go:IsReadableAgentEnvValue for offline preview & UI hints. */
export function isReadableAgentEnvValue(rawKey: string, rawVal: string): boolean {
  if (!isReadableAgentEnvKey(rawKey)) return false;
  const val = rawVal.trim();
  if (!val || val.length > 512) return false;
  if (/[\x00-\x20\x7f\s]/.test(val)) return false;
  if (val.includes('://')) {
    if (/[?#]/.test(val)) return false;
    try {
      const u = new URL(val);
      if ((u.protocol !== 'http:' && u.protocol !== 'https:') || !u.hostname) return false;
      if (u.username || u.password || u.search || u.hash) return false;
      if (u.port && !isValidPortStr(u.port)) return false;
      return true;
    } catch {
      return false;
    }
  }
  if (/[/?#@]/.test(val)) return false;
  const bracketed = val.match(/^\[([0-9A-Fa-f:.]+)\]:(\d{1,5})$/);
  if (bracketed) return isValidPortStr(bracketed[2]);
  const idx = val.lastIndexOf(':');
  if (idx <= 0 || idx !== val.indexOf(':')) return false;
  const host = val.slice(0, idx);
  const port = val.slice(idx + 1);
  if (!isValidPortStr(port)) return false;
  return /^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$/.test(host) && !host.includes('..');
}

export type PermissionIconKind = 'auto' | 'ask' | 'plan' | 'yolo';

export function isFullBypassMode(modeId: string | undefined | null): boolean {
  switch ((modeId ?? '').trim().toLowerCase()) {
    case 'full':
    case 'bypass':
    case 'bypasspermissions':
    case 'agent-full-access':
    case 'yolo':
      return true;
    default:
      return false;
  }
}

/** Classifies an ACP permission mode ID into one of the 4 low-stimulus geometric icon families. */
export function classifyPermissionMode(modeId: string | undefined | null): PermissionIconKind {
  const id = (modeId ?? '').trim().toLowerCase();
  if (!id) return 'auto';
  if (isFullBypassMode(id)) return 'yolo';
  if (/(plan|read[-_]?only|architect|explore)/.test(id)) return 'plan';
  if (/(ask|confirm|prompt|suggest|untrusted|default|policy)/.test(id)) return 'ask';
  return 'auto';
}

/**
 * Full-bypass permission overrides are strictly one-shot per user submission:
 * reset to '' after sending so the next plain follow-up never silently re-sends explicitFullPermission.
 * Non-bypass modes (e.g. auto, plan) are preserved for smooth UX.
 */
export function nextModeOverrideAfterSend(currentMode: string, adapter?: SessionAdapter | string): string {
  if (adapter === 'agy' && currentMode.trim().toLowerCase() === 'yolo') return 'yolo';
  return isFullBypassMode(currentMode) ? '' : currentMode;
}

/**
 * Resolves a permission-mode choice inside an active session.
 * Clicking `默认 (Default)` passes `''`; when a persisted mode (especially `agy` YOLO)
 * is stored on the task, emit an explicit safe default mode so `effectiveMode` and the
 * outgoing followup payload actually exit YOLO instead of falling back to `runtimeConfig.mode`.
 */
export function resolveModeSelection(
  nextMode: string,
  persistedMode: string | undefined,
  activeProbe: AgentProbe | undefined,
  adapter?: SessionAdapter | string,
): string {
  if (nextMode !== '') return nextMode;
  const persisted = (persistedMode ?? '').trim();
  if (!persisted) return '';
  const probeDef = activeProbe?.defaultMode?.trim() ?? '';
  const safeDef = probeDef && !isFullBypassMode(probeDef) ? probeDef : 'default';
  if (isFullBypassMode(persisted) || (adapter === 'agy' && persisted.toLowerCase() === 'yolo')) {
    return safeDef;
  }
  if (probeDef && !isFullBypassMode(probeDef) && probeDef !== persisted) {
    return probeDef;
  }
  return '';
}

export function sessionAdapters(m: MachineView) {
  return SessionAdapterValues.filter((id) => {
    const probe = m.agents?.find((p) => p.adapter === id);
    return probe ? probe.enabled && probe.state === 'ready' : m.adapters?.includes(id);
  });
}

export function findAgentProbe(
  machines: readonly MachineView[] | undefined,
  preferredMachineId: string | undefined,
  adapter: SessionAdapter | string,
): AgentProbe | undefined {
  if (!machines || !adapter) return undefined;
  if (preferredMachineId) {
    const mach = machines.find((m) => m.machineId === preferredMachineId);
    // When a specific execution machine is selected, NEVER borrow capabilities from another machine
    // (even if the selected machine is not present in the list).
    return mach?.agents?.find((a) => a.adapter === adapter);
  }
  for (const mach of machines) {
    if (mach.status !== 'online') continue;
    const p = mach.agents?.find((a) => a.adapter === adapter && a.state === 'ready' && a.enabled);
    if (p) return p;
  }
  for (const mach of machines) {
    const p = mach.agents?.find((a) => a.adapter === adapter);
    if (p) return p;
  }
  return undefined;
}

export function probeModels(probe: AgentProbe | undefined, _adapter: string, current?: string): string[] {
  // Never fabricate hardcoded fake model IDs when a real probe exists (or is missing); let UI follow Agent default.
  const base = probe?.models && probe.models.length > 0 ? probe.models : [];
  const out = [...base];
  if (current && !out.includes(current)) {
    out.unshift(current);
  }
  return out;
}

export function probeEfforts(probe: AgentProbe | undefined, current?: string): string[] {
  const base = probe?.efforts && probe.efforts.length > 0 ? probe.efforts : [];
  const out = [...base];
  if (current && !out.includes(current)) {
    out.unshift(current);
  }
  return out;
}

export function probeModes(probe: AgentProbe | undefined, _adapter: string, current?: string): AgentModeOption[] {
  const base = probe?.modes && probe.modes.length > 0 ? probe.modes : [];
  const out = [...base];
  if (current && !out.some((o) => o.id === current)) {
    out.unshift({ id: current, name: current });
  }
  return out;
}

/**
 * Returns an automatic permission mode override ONLY for PA (preferAuto=true), strictly bounded
 * to safe non-bypass modes. For non-PA tracks (preferAuto=false), returns '' so the UI displays
 * the Agent's default without writing probe.defaultMode into config.mode (never auto-authorizing full/bypass).
 */
export function defaultModeFor(probe: AgentProbe | undefined, adapter: string, preferAuto: boolean): string {
  if (!preferAuto) return '';
  const modes = probeModes(probe, adapter);
  for (const candidate of SAFE_AUTO_MODE_CANDIDATES) {
    const hit = modes.find((m) => m.id.toLowerCase() === candidate.toLowerCase());
    if (hit && !isFullBypassMode(hit.id)) return hit.id;
  }
  return '';
}

export function defaultModeDisplayLabel(probe: AgentProbe | undefined, modes: readonly AgentModeOption[]): string {
  const defId = probe?.defaultMode?.trim();
  if (!defId) return '跟随 Agent 默认值';
  const opt = modes.find((m) => m.id === defId);
  return `默认 (${opt ? modeLabel(opt) : defId})`;
}

export function effortLabel(v: string): string {
  switch (v.toLowerCase()) {
    case 'default':
      return '默认';
    case 'low':
      return 'Low';
    case 'medium':
      return 'Medium';
    case 'high':
      return 'High';
    case 'xhigh':
      return 'XHigh';
    case 'persistent':
      return 'Persistent';
    case 'max':
      return 'Max';
    case 'ultra':
      return 'Ultra';
    default:
      return v;
  }
}

export function modeLabel(opt: AgentModeOption): string {
  return opt.name?.trim() || opt.id;
}

export const FALLBACK_EFFORT_OPTIONS = ['low', 'medium', 'high', 'xhigh'] as const;

export function formatAgentVersionLine(probe: Pick<AgentProbe, 'adapter' | 'mainCliVersion' | 'bridgeVersion'>): string {
  const clean = (v?: string) => (v ?? '').trim().replace(/^v/i, '');
  const singleTrack = isSingleTrackAdapter(probe.adapter);
  const mainVer = clean(probe.mainCliVersion);
  const bridgeVer = clean(probe.bridgeVersion);
  if (!singleTrack && mainVer && bridgeVer && mainVer !== bridgeVer) {
    return `CLI v${mainVer} · Bridge v${bridgeVer}`;
  }
  const ver = bridgeVer || mainVer;
  return ver ? `v${ver}` : '';
}

type AgentProbeWithUnavailable = AgentProbe & {
  unavailableModels?: Record<string, string>;
};

export function collectDiscoveredModels(
  machines: readonly MachineView[],
  adapter: SessionAdapter,
  current?: string,
  machine?: MachineView,
): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (m?: string) => {
    const trimmed = (m ?? '').trim();
    if (!trimmed || seen.has(trimmed)) return;
    seen.add(trimmed);
    out.push(trimmed);
  };
  const addFromProbe = (probe?: AgentProbeWithUnavailable) => {
    if (!probe) return;
    const unavailable = probe.unavailableModels ?? {};
    for (const model of probe.models ?? []) {
      const trimmed = model.trim();
      if (!trimmed || Object.prototype.hasOwnProperty.call(unavailable, trimmed)) continue;
      add(trimmed);
    }
    const def = (probe.defaultModel ?? '').trim();
    if (def && !Object.prototype.hasOwnProperty.call(unavailable, def)) {
      add(def);
    }
  };
  add(current);
  if (machine) {
    addFromProbe(machine.agents?.find((a) => a.adapter === adapter) as AgentProbeWithUnavailable | undefined);
    return out;
  }
  for (const mach of machines) {
    addFromProbe(mach.agents?.find((a) => a.adapter === adapter) as AgentProbeWithUnavailable | undefined);
  }
  return out;
}

export function collectDiscoveredEfforts(
  machines: readonly MachineView[],
  adapter: SessionAdapter,
  machine?: MachineView,
  current?: string,
): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (eff?: string) => {
    const trimmed = (eff ?? '').trim();
    if (!trimmed || seen.has(trimmed)) return;
    seen.add(trimmed);
    out.push(trimmed);
  };
  if (machine) {
    for (const eff of machine.agents?.find((a) => a.adapter === adapter)?.efforts ?? []) add(eff);
  }
  if (out.length === 0) {
    for (const mach of machines) {
      for (const eff of mach.agents?.find((a) => a.adapter === adapter)?.efforts ?? []) add(eff);
    }
  }
  if (out.length === 0) {
    for (const eff of FALLBACK_EFFORT_OPTIONS) add(eff);
  }
  add(current);
  return out;
}

export function synthesizeFallbackProbe(
  adapter: SessionAdapter,
  globalDefault?: GlobalAgentDefaultView,
  isWorker?: boolean,
): AgentProbe {
  const inheritedFields: string[] = [];
  if (globalDefault?.defaultEffort) inheritedFields.push('defaultEffort');
  if (globalDefault?.defaultModel) inheritedFields.push('defaultModel');
  if (globalDefault?.maxLiveWorkers && globalDefault.maxLiveWorkers > 0) inheritedFields.push('maxLiveWorkers');
  if (globalDefault?.systemPrompt) inheritedFields.push('systemPrompt');

  const readableEnv = globalDefault?.readableEnv ? { ...globalDefault.readableEnv } : undefined;
  const inheritedEnvKeys = isWorker
    ? Object.keys(readableEnv ?? {}).sort()
    : [...(globalDefault?.envKeys ?? [])].sort();

  return {
    adapter,
    state: 'not_installed',
    enabled: true,
    canInstall: adapter !== 'agy',
    managedInstalled: false,
    defaultModel: globalDefault?.defaultModel,
    defaultEffort: globalDefault?.defaultEffort,
    systemPrompt: globalDefault?.systemPrompt,
    maxLiveWorkers: globalDefault?.maxLiveWorkers,
    envKeys: inheritedEnvKeys.length > 0 ? inheritedEnvKeys : undefined,
    readableEnv: readableEnv && Object.keys(readableEnv).length > 0 ? readableEnv : undefined,
    inheritedFields: inheritedFields.length > 0 ? inheritedFields : undefined,
    inheritedEnvKeys: inheritedEnvKeys.length > 0 ? inheritedEnvKeys : undefined,
  };
}
