import {
  SessionAdapterValues,
  type AgentAuthSessionResponse,
  type AgentAuthSessionView,
  type AgentProbe,
  type BootstrapResponse,
  type CreateProjectLocationRequest,
  type DirEntryView,
  type FleetUpdateStatusResponse,
  type GlobalAgentDefaultView,
  type GlobalAgentDefaultsResponse,
  type InstallMachineAgentRequest,
  type ListDirsResponse,
  type MachineAgentActionResponse,
  type MachineView,
  type NetworkSettingsView,
  type ProjectPartKind,
  type ProjectPartView,
  type ProjectView,
  type SessionAdapter,
  type StartAgentAuthRequest,
  type SubmitAgentAuthInputRequest,
  type UpdateMachineAgentRequest,
} from '../generated/protocol';

import {
  ApiError,
  assertWorkWrite,
  type AgentAuthProviderStatus,
  type AgentProbeExt,
  type LogoutMachineAgentResponse,
  type TestMachineAgentOptions,
} from '../lib/api';
import { isReadableAgentEnvValue, isSingleTrackAdapter, validateAgentEnvKey } from '../lib/agentCaps';
import { GLOBAL_AGENT_SCOPE } from '../pages/settings/settingsHelpers';
import { absoluteBrowsePath, activeBrowseRoot, browseRoots } from '../lib/browseRoots';
import { previewBus } from './bus';

const home = '/home/orbit';
const tree: Record<string, string[]> = {
  '/': ['home', 'data', 'shared'],
  '/data': ['repos', 'samples'],
  '/data/repos': ['demo', 'archive'],
  '/data/repos/demo': ['docs', 'src'],
  '/shared': ['writing'],
  '/shared/writing': ['drafts', 'notes'],
  '/home': ['orbit'],
  [home]: ['Documents', 'Projects', 'Studio'],
  [home + '/Documents']: ['Field Notes', 'Readings'],
  [home + '/Projects']: ['Orbit', 'TidalAtlas', 'WeatherStation'],
  [home + '/Projects/Orbit']: ['docs', 'web', 'desktop'],
  [home + '/Studio']: ['Color', 'Photography'],
};

export function listDirs(machine: MachineView, value?: string): ListDirsResponse {
  if (machine.status !== 'online') throw new ApiError(503, 'ERR_MACHINE_OFFLINE', 'Machine offline');
  const { machineId } = machine;
  // This restricted worker has a local AllowedBrowseRoots override.
  const allowed = machineId === 'worker-node' ? ['/data'] : machine.allowedRoots;
  const roots = browseRoots(allowed, home, false);
  const within = (path: string) => !!activeBrowseRoot(roots, path, home, false);
  const path = absoluteBrowsePath(value || (within(home) ? '~' : roots[0]), home, false);
  if (!within(path)) throw new ApiError(403, 'ERR_PATH_OUTSIDE_ROOT', 'Outside allowed roots');
  const parent = path.slice(0, path.lastIndexOf('/')) || '/';
  const parentPath = path !== parent && within(parent) ? parent : undefined;
  if (!tree[path] && !tree[parent]?.includes(path.split('/').pop()!)) {
    throw new ApiError(404, 'ERR_DIR_NOT_FOUND', 'Directory not found');
  }
  const entries = (tree[path] ?? []).map((name): DirEntryView => {
    const isGitRepo = path === home + '/Projects' || path === '/data/repos';
    return { name, path: (path === '/' ? '' : path) + '/' + name, isGitRepo, branch: isGitRepo ? 'main' : undefined };
  });
  return { path, machineId, homePath: home, parentPath, entries };
}

function agents(now: number): AgentProbe[] {
  const managedBin = `${home}/.local/share/hebi8-orbit/acp-adapters/node_modules/.bin`;
  const quotaFor = (adapter: AgentProbe['adapter']) => ({
    adapter,
    available: true,
    fetchedAt: now,
    windows: [
      { window: '5h', usedPercent: 14, remainingPercent: 86, resetsAt: now + 7_200_000 },
      { window: '7d', usedPercent: 29, remainingPercent: 71, resetsAt: now + 259_200_000 },
    ],
  });
  const commonCommands = [
    { name: 'compact', description: '压缩当前上下文' },
    { name: 'review', description: '审阅当前改动' },
  ];
  return [
    {
      adapter: 'agy',
      state: 'ready',
      enabled: true,
      mainCli: `${home}/.local/bin/agy`,
      mainCliVersion: '1.2.0',
      bridgeBin: `${home}/.local/bin/agy`,
      bridgeVersion: '1.2.0',
      canInstall: false,
      managedInstalled: false,
      models: ['gemini-4-carbon', 'gemini-4-neon'],
      defaultModel: 'gemini-4-carbon',
      defaultEffort: 'high',
      efforts: ['low', 'medium', 'high'],
      defaultMode: 'auto',
      modes: [{ id: 'ask', name: 'Ask' }, { id: 'auto', name: 'Auto' }, { id: 'plan', name: 'Plan' }, { id: 'yolo', name: 'YOLO' }],
      commands: commonCommands,
      quota: quotaFor('agy'),
    },
    {
      adapter: 'codex',
      state: 'ready',
      enabled: true,
      mainCli: '/usr/local/bin/codex',
      mainCliVersion: '0.118.0',
      bridgeBin: `${managedBin}/codex-acp`,
      bridgeVersion: '2.16.0',
      canInstall: true,
      managedInstalled: true,
      models: ['gpt-5.5', 'gpt-5.4', 'gpt-6.3-astra'],
      defaultModel: 'gpt-5.5',
      defaultEffort: 'high',
      efforts: ['low', 'medium', 'high', 'persistent'],
      defaultMode: 'auto',
      modes: [{ id: 'ask', name: 'Ask' }, { id: 'auto', name: 'Auto' }, { id: 'plan', name: 'Plan' }, { id: 'yolo', name: 'YOLO' }],
      commands: commonCommands,
      quota: quotaFor('codex'),
    },
    {
      adapter: 'claude',
      state: 'ready',
      enabled: true,
      mainCli: '/usr/local/bin/claude',
      mainCliVersion: '2.1.40',
      bridgeBin: `${managedBin}/claude-agent-acp`,
      bridgeVersion: '0.112.0',
      envKeys: ['ANTHROPIC_BASE_URL'],
      canInstall: true,
      managedInstalled: true,
      models: ['sonnet', 'opus'],
      defaultModel: 'sonnet',
      defaultEffort: 'high',
      efforts: ['low', 'medium', 'high'],
      defaultMode: 'auto',
      modes: [{ id: 'ask', name: 'Ask' }, { id: 'auto', name: 'Auto' }, { id: 'plan', name: 'Plan' }, { id: 'yolo', name: 'YOLO' }],
      commands: commonCommands,
      quota: quotaFor('claude'),
    },
    {
      adapter: 'opencode',
      state: 'ready',
      enabled: true,
      mainCli: `${managedBin}/opencode`,
      mainCliVersion: '1.19.6',
      bridgeBin: `${managedBin}/opencode`,
      bridgeVersion: '1.19.6',
      envKeys: ['OLLAMA_HOST'],
      canInstall: true,
      managedInstalled: true,
      models: ['ollama/qwen3-coder', 'anthropic/claude-sonnet'],
      defaultModel: 'ollama/qwen3-coder',
      defaultEffort: 'medium',
      efforts: ['low', 'medium', 'high'],
      defaultMode: 'build',
      modes: [{ id: 'build', name: 'Build' }, { id: 'plan', name: 'Plan' }],
      commands: commonCommands,
    },
    {
      adapter: 'pi',
      state: 'ready',
      enabled: true,
      mainCli: '/usr/local/bin/pi',
      mainCliVersion: '1.12.0',
      bridgeBin: `${managedBin}/pi-acp`,
      bridgeVersion: '0.3.6',
      canInstall: true,
      managedInstalled: true,
      models: ['ollama/qwen3-coder', 'anthropic/claude-sonnet'],
      defaultModel: 'ollama/qwen3-coder',
      defaultEffort: 'high',
      efforts: ['low', 'medium', 'high'],
      defaultMode: 'policy',
      modes: [{ id: 'policy', name: 'Policy' }, { id: 'readonly', name: 'Read-only' }, { id: 'yolo', name: 'YOLO' }],
      commands: commonCommands,
      lastTest: { ok: true, at: now - 180_000, latencyMs: 320, live: true, model: 'ollama/qwen3-coder' },
      authProviders: [
        { providerId: 'minimax-cn', name: 'MiniMax CN', kind: 'api_key', label: '国内订阅站', removable: true },
        { providerId: 'ollama', name: 'Ollama', kind: 'environment', label: 'OLLAMA_HOST', removable: false },
      ],
    } as AgentProbeExt,
  ];
}

export function previewWorkspace(now: number, pureHub = false) {
  function machine(machineId: string, opts: Partial<MachineView>): MachineView {
    const probes = agents(now);
    return {
      machineId, displayName: machineId, role: 'full', status: 'online', transportMode: 'remote_ws',
      os: 'linux', capabilities: ['code'], resources: {}, adapters: ['agy', 'codex', 'claude', 'opencode', 'pi'], agents: probes,
      agentQuotas: probes.flatMap((a) => (a.quota ? [a.quota] : [])), allowedRoots: [home], runnerVersion: '0.3.6',
      source: 'paired', lastSeenAt: now, updatedAt: now, ...opts,
    };
  }
  const machines = [
    machine('hub-node', {
      transportMode: pureHub ? 'remote_ws' : 'local_ws', latencyMs: 2, source: 'yaml', allowedRoots: ['~', '/data'],
      runnerCapabilities: ['agents.v1', 'fs.v1', 'fs.plain.v1', 'quotas.v1', 'agent_auth.v1', 'lease.v2', 'inject.v1', 'mcp_catalog_v1'],
      availableMcps: ['chrome-devtools', 'postgres-ro'],
      spool: { machineId: 'hub-node', connected: true, sampledAt: now, outboxPending: 0, busSpoolPending: 0, uncertainApprovalCount: 0 },
    }),
    machine('mac-node', {
      os: 'darwin', sshAlias: 'mac-node', latencyMs: 24, allowedRoots: [],
      runnerCapabilities: ['agents.v1', 'fs.v1', 'fs.plain.v1', 'quotas.v1', 'agent_auth.v1', 'lease.v2', 'inject.v1', 'mcp_catalog_v1'],
      spool: { machineId: 'mac-node', connected: true, sampledAt: now, outboxPending: 3, busSpoolPending: 2, uncertainApprovalCount: 0 },
    }),
    machine('aux-node', {
      status: 'offline', source: 'yaml', lastSeenAt: now - 7_200_000,
      spool: { machineId: 'aux-node', connected: false, sampledAt: now - 7_200_000, outboxPending: 1, uncertainApprovalCount: 1 },
    }),
    machine('worker-node', {
      role: 'worker', latencyMs: 38, allowedRoots: ['/data'],
      runnerCapabilities: ['agents.v1', 'fs.v1'],
      agents: SessionAdapterValues.map((adapter): AgentProbe => ({
        adapter,
        state: 'not_installed',
        enabled: true,
        source: 'none',
        canInstall: adapter !== 'agy',
        managedInstalled: false,
      })),
      adapters: [],
      agentQuotas: [],
    }),
    machine('deploy-vps', { role: 'worker', transportMode: 'ssh_outbound', sshAlias: 'deploy-vps',
      source: 'yaml', status: 'offline', agents: [], adapters: [], agentQuotas: [], lastSeenAt: now - 900_000 }),
  ];

  let id = 0;
  function location(part: ProjectPartView, input: CreateProjectLocationRequest) {
    return {
      locationId: `loc-${++id}`, partId: part.partId, machineId: input.machineId, absPath: input.absPath,
      isDefault: input.isDefault ?? !part.locations.length, createdAt: now, updatedAt: now,
      isolation: input.isolation ?? (part.kind === 'git' ? 'worktree' : 'in_place'),
    };
  }

  function part(projectId: string, name: string, kind: ProjectPartKind, path?: string, machineId = 'mac-node') {
    const part: ProjectPartView = { projectId, partId: `part-${++id}`, kind, name, sortOrder: id, locations: [] };
    if (path) part.locations.push(location(part, { machineId, absPath: path }));
    return part;
  }

  function project(projectId: string, displayName: string, parts: ProjectPartView[]): ProjectView {
    const root = parts[0]?.locations[0];
    return {
      projectId, displayName, parts, defaultBranch: 'main', repoIdentity: projectId, source: 'ui',
      defaultCapability: 'code', defaultAdapter: 'agy', mirrorBarePath: '', ideScheme: 'cursor',
      activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: now,
      anchors: root ? { code: { machine: root.machineId, repoPath: root.absPath } } : {},
    };
  }
  const core = part('orbit', 'Orbit', 'git', home + '/Projects/Orbit');
  core.locations.push(location(core, { machineId: 'hub-node', absPath: home + '/Projects/Orbit' }));
  const projects = [
    project('orbit', 'hebi8-Orbit', [core, part('orbit', 'Style studies', 'folder', home + '/Studio/Color')]),
    project('atlas', 'Tidal Atlas', [part('atlas', 'Atlas', 'git', home + '/Projects/TidalAtlas', 'hub-node')]),
    project('notes', 'Field Notes', [part('notes', 'Field Notes', 'folder', home + '/Documents/Field Notes', 'hub-node')]),
    project('weather', 'Weather Station', [part('weather', 'Weather Station', 'git', home + '/Projects/WeatherStation', 'hub-node')]),
    project('readings', 'Reading Archive', [part('readings', 'Readings', 'folder', home + '/Documents/Readings', 'hub-node')]),
    project('_pa', 'Hebi8', []), project('_scratch', '自由对话', []),
  ];
  const controller = pureHub ? 'pure-hub-node' : 'hub-node';
  const hubOrigin = 'https://orbit.example.ts.net';
  const network: NetworkSettingsView = {
    hubHost: {
      machineId: controller, displayName: pureHub ? 'Lunar Hub' : 'hub-node', hostname: controller,
      mode: pureHub ? 'pure_hub' : 'hub_runner', os: 'linux', arch: 'arm64', hubVersion: '0.3.6',
      hubOrigin, canSelfUpdate: true,
    },
    workspaceName: 'Lunar Studio', discoveryId: 'orbit-demo', hubOrigin,
    dutyPriority: pureHub ? ['aux-node', 'hub-node', 'mac-node'] : ['hub-node', 'mac-node', 'aux-node'], activeDutyMachineId: 'hub-node',
    externalGatewayCount: 0, externalGatewayEnabled: false, tailscaleAvailable: false, tailscaleShared: false,
  };
  const boot: BootstrapResponse = {
    projects, machines, busEnabled: true, workspaceName: network.workspaceName, snapshotSeq: 200, activeTasks: [], openInboxItems: [],
    setup: { ...network, needsOnboarding: false, readyAgents: 10, onlineMachines: 3, currentMachineId: 'hub-node' },
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      customVocabulary: 'hebi8-Orbit, Hebi8, Ryugi, Spine',
      polishEnabled: false,
      ttsEnabled: true,
      ttsEndpointUrl: 'http://127.0.0.1:8766',
      ttsModel: 'Irodori-TTS-v4.1-Small-MF-fp16',
      ttsVoice: 'assistant-ja',
      ttsSpokenLang: 'ja-JP',
    },
    paThreads: [], paState: { paId: 'hebi8', focusPointers: [], lastReadEventSeq: 0, updatedAt: now },
  };
  const fleet: FleetUpdateStatusResponse = {
    hubVersion: '0.3.6', hubOs: 'linux', hubArch: 'arm64', latest: null, fleetJob: null,
    config: { autoCheck: false, checkIntervalMinutes: 60, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: machines.map((m) => ({
      machineId: m.machineId, displayName: m.displayName, kind: m.machineId === controller ? 'hub' : 'runner',
      currentVersion: '0.3.6', os: m.os!, arch: 'arm64', online: m.status === 'online', updateAvailable: false,
      appBundle: m.machineId === 'mac-node',
      canSelfUpdate: m.status === 'online' && (m.os === 'linux' || m.machineId === 'mac-node'),
      state: 'idle', updatedAt: now, isPrimaryHub: m.machineId === controller,
    })),
  };
  if (pureHub) fleet.nodes.unshift({
    machineId: controller, displayName: network.hubHost!.displayName, kind: 'hub', isPrimaryHub: true,
    currentVersion: fleet.hubVersion, os: fleet.hubOs, arch: fleet.hubArch, online: true,
    updateAvailable: false, canSelfUpdate: true, state: 'idle', updatedAt: now,
  });
  return { boot, network, fleet, project, part, location, bus: previewBus(boot, now) };
}

export function applyPreviewAgentInstall(
  machine: MachineView,
  adapter: string,
  req: InstallMachineAgentRequest = {},
) {
  const agents = machine.agents ?? [];
  const probe = agents.find((a) => a.adapter === adapter);
  if (!probe) throw new ApiError(404, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
  if (!probe.canInstall) throw new ApiError(400, 'ERR_INSTALL_UNSUPPORTED', 'adapter does not support managed install');
  probe.managedInstalled = true;
  probe.state = probe.enabled ? 'ready' : 'disabled';
  if (req.upgrade && probe.bridgeVersion) {
    const parts = probe.bridgeVersion.split('.');
    const patch = Number(parts[2]);
    if (parts.length === 3 && Number.isFinite(patch)) {
      probe.bridgeVersion = `${parts[0]}.${parts[1]}.${patch + 1}`;
      if (isSingleTrackAdapter(probe.adapter)) probe.mainCliVersion = probe.bridgeVersion;
    }
  }
  return structuredClone({ machineId: machine.machineId, adapter: probe.adapter, agents, probe });
}

interface StoredPreviewAgentCfg {
  enabled?: boolean;
  bin?: string;
  mainCliBin?: string;
  defaultModel?: string;
  defaultEffort?: string;
  systemPrompt?: string;
  maxLiveWorkers?: number;
  env: Record<string, string>;
  updatedAt: number;
}

function isValidSessionAdapter(adapter: string): adapter is SessionAdapter {
  return (SessionAdapterValues as readonly string[]).includes(adapter);
}

function isRestrictedPreviewMachine(m: Pick<MachineView, 'role' | 'transportMode'>): boolean {
  return m.role === 'worker' || m.transportMode === 'ssh_outbound';
}

function extractPreviewReadableEnv(env: Record<string, string>): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(env)) {
    if (isReadableAgentEnvValue(k, v)) out[k] = v.trim();
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function sortedEnvKeys(env: Record<string, string>): string[] | undefined {
  const keys = Object.keys(env).sort();
  return keys.length > 0 ? keys : undefined;
}

export function createPreviewAgentState(boot: BootstrapResponse, now: number) {
  const globalCfg: Record<string, StoredPreviewAgentCfg> = {
    agy: {
      defaultModel: 'gemini-4-carbon',
      defaultEffort: 'high',
      systemPrompt: 'Keep responses concise and prioritize local-first verification.',
      maxLiveWorkers: 3,
      env: {},
      updatedAt: now,
    },
    claude: {
      defaultModel: 'sonnet',
      defaultEffort: 'high',
      env: {
        ANTHROPIC_BASE_URL: 'https://api.anthropic.com',
        ANTHROPIC_API_KEY: 'preview-placeholder-anthropic',
      },
      updatedAt: now,
    },
    codex: { defaultModel: 'gpt-5.5', defaultEffort: 'high', maxLiveWorkers: 2, env: {}, updatedAt: now },
    opencode: {
      defaultModel: 'ollama/qwen3-coder',
      defaultEffort: 'medium',
      systemPrompt: 'Prefer minimal diffs with focused unit tests.',
      env: { OLLAMA_HOST: 'http://127.0.0.1:11434' },
      updatedAt: now,
    },
    pi: {
      defaultModel: 'ollama/qwen3-coder',
      defaultEffort: 'high',
      env: { OLLAMA_HOST: 'http://127.0.0.1:11434', PI_PROVIDER_API_KEY: 'preview-placeholder-pi' },
      updatedAt: now,
    },
  };

  const localCfgByMachine = new Map<string, Record<string, StoredPreviewAgentCfg>>([
    ['hub-node', { codex: { defaultModel: 'gpt-6.3-astra', env: {}, updatedAt: now } }],
    ['mac-node', { agy: { defaultModel: 'gemini-4-neon', env: {}, updatedAt: now } }],
  ]);

  const macPi = boot.machines.find((m) => m.machineId === 'mac-node')?.agents?.find((a) => a.adapter === 'pi');
  if (macPi) macPi.state = 'needs_login';

  const baseProbeDefaults = new Map<string, Map<string, { defaultModel?: string; defaultEffort?: string; bin?: string; mainCli?: string }>>();
  for (const m of boot.machines) {
    const mMap = new Map<string, { defaultModel?: string; defaultEffort?: string; bin?: string; mainCli?: string }>();
    for (const p of m.agents ?? []) {
      mMap.set(p.adapter, { defaultModel: p.defaultModel, defaultEffort: p.defaultEffort, bin: p.bridgeBin, mainCli: p.mainCli });
    }
    baseProbeDefaults.set(m.machineId, mMap);
  }

  const buildGlobalDefaultsView = (): Record<string, GlobalAgentDefaultView> => {
    const out: Record<string, GlobalAgentDefaultView> = {};
    for (const adp of SessionAdapterValues) {
      const cfg = globalCfg[adp];
      out[adp] = {
        adapter: adp,
        defaultModel: cfg?.defaultModel || undefined,
        defaultEffort: cfg?.defaultEffort || undefined,
        systemPrompt: cfg?.systemPrompt || undefined,
        maxLiveWorkers: cfg?.maxLiveWorkers && cfg.maxLiveWorkers > 0 ? cfg.maxLiveWorkers : undefined,
        envKeys: cfg ? sortedEnvKeys(cfg.env) : undefined,
        readableEnv: cfg ? extractPreviewReadableEnv(cfg.env) : undefined,
        updatedAt: cfg?.updatedAt,
      };
    }
    return out;
  };

  const ensureExecProbes = (m: MachineView) => {
    if (m.transportMode === 'ssh_outbound') return;
    const list = m.agents ? [...m.agents] : [];
    for (const adp of SessionAdapterValues) {
      if (!list.some((p) => p.adapter === adp)) {
        list.push({
          adapter: adp,
          state: 'not_installed',
          enabled: true,
          source: 'none',
          canInstall: adp !== 'agy',
          managedInstalled: false,
        });
      }
    }
    m.agents = list;
  };

  const syncMachine = (m: MachineView) => {
    ensureExecProbes(m);
    const restricted = isRestrictedPreviewMachine(m);
    const localMap = localCfgByMachine.get(m.machineId) ?? {};
    const baseMap = baseProbeDefaults.get(m.machineId);
    for (const probe of m.agents ?? []) {
      const g = globalCfg[probe.adapter];
      const l = localMap[probe.adapter];
      const base = baseMap?.get(probe.adapter);
      const locked = new Set(probe.lockedFields ?? []);

      if (l?.enabled !== undefined) {
        probe.enabled = l.enabled;
        if (!l.enabled) probe.state = 'disabled';
        else if (probe.state === 'disabled') probe.state = base?.bin || base?.mainCli ? 'ready' : 'not_installed';
      }

      if (isSingleTrackAdapter(probe.adapter)) {
        const effBin = l?.mainCliBin || l?.bin || base?.mainCli || base?.bin;
        probe.mainCli = effBin;
        probe.bridgeBin = effBin;
      } else {
        probe.bridgeBin = l?.bin || base?.bin;
        probe.mainCli = l?.mainCliBin || base?.mainCli;
      }

      probe.defaultModel = l?.defaultModel || g?.defaultModel || base?.defaultModel;
      probe.defaultEffort = l?.defaultEffort || g?.defaultEffort || base?.defaultEffort;
      probe.systemPrompt = l?.systemPrompt || g?.systemPrompt || undefined;
      probe.maxLiveWorkers = (l?.maxLiveWorkers && l.maxLiveWorkers > 0 ? l.maxLiveWorkers : g?.maxLiveWorkers) || undefined;

      const effEnv: Record<string, string> = {};
      const inheritedEnvKeys: string[] = [];
      for (const [k, v] of Object.entries(g?.env ?? {})) {
        if (!restricted || isReadableAgentEnvValue(k, v)) {
          effEnv[k] = v;
          if (!l?.env || !Object.prototype.hasOwnProperty.call(l.env, k)) inheritedEnvKeys.push(k);
        }
      }
      for (const [k, v] of Object.entries(l?.env ?? {})) effEnv[k] = v;
      inheritedEnvKeys.sort();
      probe.envKeys = sortedEnvKeys(effEnv);
      probe.readableEnv = extractPreviewReadableEnv(effEnv);
      probe.inheritedEnvKeys = inheritedEnvKeys.length > 0 ? inheritedEnvKeys : undefined;

      const inheritedFields: string[] = [];
      if (!l?.defaultEffort && g?.defaultEffort) inheritedFields.push('defaultEffort');
      if (!l?.defaultModel && g?.defaultModel) inheritedFields.push('defaultModel');
      if (!locked.has('maxLiveWorkers') && !(l?.maxLiveWorkers && l.maxLiveWorkers > 0) && g?.maxLiveWorkers && g.maxLiveWorkers > 0) {
        inheritedFields.push('maxLiveWorkers');
      }
      if (!l?.systemPrompt && g?.systemPrompt) inheritedFields.push('systemPrompt');
      probe.inheritedFields = inheritedFields.length > 0 ? inheritedFields : undefined;

      const overriddenFields: string[] = [];
      if (l?.bin && !locked.has('bin')) overriddenFields.push('bin');
      if (l?.defaultEffort) overriddenFields.push('defaultEffort');
      if (l?.defaultModel) overriddenFields.push('defaultModel');
      if (l?.mainCliBin && !locked.has('mainCliBin')) overriddenFields.push('mainCliBin');
      if (l?.maxLiveWorkers && l.maxLiveWorkers > 0 && !locked.has('maxLiveWorkers')) overriddenFields.push('maxLiveWorkers');
      if (l?.systemPrompt) overriddenFields.push('systemPrompt');
      probe.overriddenFields = overriddenFields.length > 0 ? overriddenFields : undefined;
    }
  };

  const syncAll = () => {
    boot.agentDefaults = buildGlobalDefaultsView();
    for (const m of boot.machines) syncMachine(m);
  };
  syncAll();

  const resolveEffectiveSourceEnv = (sourceId: string, adapter: SessionAdapter): Record<string, string> => {
    if (sourceId === GLOBAL_AGENT_SCOPE) return { ...(globalCfg[adapter]?.env ?? {}) };
    const srcMachine = boot.machines.find((m) => m.machineId === sourceId);
    if (!srcMachine) throw new ApiError(400, 'ERR_INVALID_INPUT', `copyEnvFrom machine ${sourceId} not found`);
    const restricted = isRestrictedPreviewMachine(srcMachine);
    const out: Record<string, string> = {};
    for (const [k, v] of Object.entries(globalCfg[adapter]?.env ?? {})) {
      if (!restricted || isReadableAgentEnvValue(k, v)) out[k] = v;
    }
    for (const [k, v] of Object.entries(localCfgByMachine.get(sourceId)?.[adapter]?.env ?? {})) out[k] = v;
    return out;
  };

  const applyEnvPatch = (targetEnv: Record<string, string>, adapter: SessionAdapter, input: UpdateMachineAgentRequest) => {
    const copyFrom = (input.copyEnvFrom ?? '').trim();
    const copyKeys = input.copyEnvKeys ?? [];
    if (!copyFrom && copyKeys.length > 0) throw new ApiError(400, 'ERR_INVALID_INPUT', 'copyEnvFrom is required when copyEnvKeys is set');
    if (copyFrom && copyKeys.length > 0) {
      const srcEnv = resolveEffectiveSourceEnv(copyFrom, adapter);
      for (const rawKey of copyKeys) {
        const err = validateAgentEnvKey(rawKey);
        if (err) throw new ApiError(400, 'ERR_INVALID_ENV_KEY', err);
        const k = rawKey.trim();
        if (Object.prototype.hasOwnProperty.call(srcEnv, k)) targetEnv[k] = srcEnv[k];
      }
    }
    for (const rawKey of input.unsetEnv ?? []) {
      const err = validateAgentEnvKey(rawKey);
      if (err) throw new ApiError(400, 'ERR_INVALID_ENV_KEY', err);
      delete targetEnv[rawKey.trim()];
    }
    for (const [rawKey, val] of Object.entries(input.setEnv ?? {})) {
      const err = validateAgentEnvKey(rawKey);
      if (err) throw new ApiError(400, 'ERR_INVALID_ENV_KEY', err);
      targetEnv[rawKey.trim()] = val;
    }
  };

  let authSeq = 0;
  const authSessions = new Map<string, AgentAuthSessionView>();
  const authKey = (machineId: string, adapter: string, sessionId: string) => `${machineId}::${adapter}::${sessionId}`;

  const applyMethodSelection = (sess: AgentAuthSessionView, methodId: string): AgentAuthSessionView => {
    const nextVer = sess.version + 1;
    const stamp = Date.now();
    if (methodId === 'apikey') {
      return {
        ...sess,
        status: 'input_required',
        version: nextVer,
        selectedMethodId: 'apikey',
        authorizationUrl: undefined,
        userCode: undefined,
        message: '填写 Provider 凭据完成登录',
        form: {
          title: 'Provider API Key',
          description: '凭据仅保存在目标设备的隔离配置中，不会回显明文。',
          fields: [
            {
              id: 'provider',
              type: 'select',
              label: 'Provider',
              required: true,
              defaultValue: 'anthropic',
              options: [
                { value: 'anthropic', label: 'Anthropic' },
                { value: 'openai', label: 'OpenAI' },
                { value: 'ollama', label: 'Ollama Cloud / Local' },
              ],
            },
            { id: 'apiKey', type: 'secret', label: 'API Key', required: true, description: '输入对应服务的 API Key' },
          ],
        },
        updatedAt: stamp,
      };
    }
    return {
      ...sess,
      status: 'input_required',
      version: nextVer,
      selectedMethodId: 'oauth',
      authorizationUrl: 'https://accounts.google.com/o/oauth2/v2/auth?client_id=orbit-preview',
      userCode: 'ORBIT-4829',
      expiresInSeconds: 600,
      message: '在浏览器完成授权后，粘贴回调码并选择账号配置',
      form: {
        title: '完成 OAuth 授权确认',
        fields: [
          { id: 'code', type: 'text', label: '授权码或回调 URL', required: true, description: '浏览器授权完成后粘贴返回的 code 或完整回调地址' },
          {
            id: 'account',
            type: 'select',
            label: '账号配置',
            required: true,
            defaultValue: 'personal',
            options: [
              { value: 'personal', label: '个人账号' },
              { value: 'studio', label: '工作室配置' },
            ],
          },
        ],
      },
      updatedAt: stamp,
    };
  };

  return {
    async getGlobalAgentDefaults(): Promise<GlobalAgentDefaultsResponse> {
      return structuredClone({ agentDefaults: boot.agentDefaults ?? buildGlobalDefaultsView() });
    },

    async updateGlobalAgentDefault(adapter: string, input: UpdateMachineAgentRequest): Promise<GlobalAgentDefaultsResponse> {
      assertWorkWrite();
      if (!isValidSessionAdapter(adapter)) throw new ApiError(400, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
      if (input.enabled !== undefined && input.enabled !== null) {
        throw new ApiError(400, 'ERR_INVALID_INPUT', 'enabled cannot be set on global defaults');
      }
      const cfg: StoredPreviewAgentCfg = globalCfg[adapter] ?? { env: {}, updatedAt: Date.now() };
      if (input.defaultModel !== undefined) cfg.defaultModel = (input.defaultModel ?? '').trim() || undefined;
      if (input.defaultEffort !== undefined) cfg.defaultEffort = (input.defaultEffort ?? '').trim() || undefined;
      if (input.systemPrompt !== undefined) cfg.systemPrompt = (input.systemPrompt ?? '').trim() || undefined;
      if (input.maxLiveWorkers !== undefined) {
        cfg.maxLiveWorkers = input.maxLiveWorkers && input.maxLiveWorkers > 0 ? input.maxLiveWorkers : undefined;
      }
      applyEnvPatch(cfg.env, adapter, input);
      cfg.updatedAt = Date.now();
      globalCfg[adapter] = cfg;
      syncAll();
      return structuredClone({ agentDefaults: boot.agentDefaults! });
    },

    async updateMachineAgent(machineId: string, adapter: string, input: UpdateMachineAgentRequest): Promise<MachineAgentActionResponse> {
      assertWorkWrite();
      if (!isValidSessionAdapter(adapter)) throw new ApiError(400, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
      const machine = boot.machines.find((m) => m.machineId === machineId);
      if (!machine) throw new ApiError(404, 'ERR_MACHINE_NOT_FOUND', 'machine not found');
      const localMap = localCfgByMachine.get(machineId) ?? {};
      const cfg: StoredPreviewAgentCfg = localMap[adapter] ?? { env: {}, updatedAt: Date.now() };

      if (input.enabled !== undefined && input.enabled !== null) cfg.enabled = input.enabled;
      if (input.defaultModel !== undefined) cfg.defaultModel = (input.defaultModel ?? '').trim() || undefined;
      if (input.defaultEffort !== undefined) cfg.defaultEffort = (input.defaultEffort ?? '').trim() || undefined;
      if (input.systemPrompt !== undefined) cfg.systemPrompt = (input.systemPrompt ?? '').trim() || undefined;
      if (input.maxLiveWorkers !== undefined) {
        cfg.maxLiveWorkers = input.maxLiveWorkers && input.maxLiveWorkers > 0 ? input.maxLiveWorkers : undefined;
      }
      if (isSingleTrackAdapter(adapter)) {
        const nextBin = input.mainCliBin !== undefined ? input.mainCliBin : input.bin;
        if (nextBin !== undefined) {
          const trimmed = (nextBin ?? '').trim() || undefined;
          cfg.bin = trimmed;
          cfg.mainCliBin = trimmed;
        }
      } else {
        if (input.bin !== undefined) cfg.bin = (input.bin ?? '').trim() || undefined;
        if (input.mainCliBin !== undefined) cfg.mainCliBin = (input.mainCliBin ?? '').trim() || undefined;
      }
      applyEnvPatch(cfg.env, adapter, input);
      cfg.updatedAt = Date.now();
      localMap[adapter] = cfg;
      localCfgByMachine.set(machineId, localMap);
      syncMachine(machine);
      const agents = machine.agents ?? [];
      const probe = agents.find((a) => a.adapter === adapter) ?? null;
      return structuredClone({ machineId, adapter, agents, probe });
    },

    async startAgentAuth(machineId: string, adapter: string, req: StartAgentAuthRequest = {}): Promise<AgentAuthSessionResponse> {
      assertWorkWrite();
      if (!isValidSessionAdapter(adapter)) throw new ApiError(400, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
      const sessionId = `preview_auth_${++authSeq}`;
      let sess: AgentAuthSessionView = {
        sessionId,
        machineId,
        adapter,
        status: 'auth_methods',
        version: 1,
        message: '选择登录方式',
        authMethods: [
          { id: 'oauth', name: '浏览器 OAuth + 回调确认', description: '同时提供授权链接、设备码与结构化表单' },
          { id: 'apikey', name: 'Provider API Key', description: '选择服务商并输入 API Key' },
        ],
        updatedAt: Date.now(),
      };
      if (req.methodId) sess = applyMethodSelection(sess, req.methodId);
      authSessions.set(authKey(machineId, adapter, sessionId), sess);
      return structuredClone({ session: sess });
    },

    async getAgentAuthStatus(machineId: string, adapter: string, sessionId: string): Promise<AgentAuthSessionResponse> {
      const sess = authSessions.get(authKey(machineId, adapter, sessionId));
      if (!sess) throw new ApiError(404, 'ERR_AUTH_SESSION_NOT_FOUND', 'auth session not found');
      return structuredClone({ session: sess });
    },

    async submitAgentAuthInput(
      machineId: string,
      adapter: string,
      sessionId: string,
      req: SubmitAgentAuthInputRequest,
    ): Promise<AgentAuthSessionResponse> {
      assertWorkWrite();
      const key = authKey(machineId, adapter, sessionId);
      const prev = authSessions.get(key);
      if (!prev) throw new ApiError(404, 'ERR_AUTH_SESSION_NOT_FOUND', 'auth session not found');
      const next: AgentAuthSessionView =
        req.methodId && prev.status === 'auth_methods'
          ? applyMethodSelection(prev, req.methodId)
          : {
              ...prev,
              status: 'authenticated',
              version: prev.version + 1,
              authorizationUrl: undefined,
              userCode: undefined,
              form: null,
              message: '已完成登录，Agent 已就绪',
              updatedAt: Date.now(),
            };
      if (next.status === 'authenticated') {
        const probe = boot.machines.find((m) => m.machineId === machineId)?.agents?.find((a) => a.adapter === adapter);
        if (probe) probe.state = 'ready';
      }
      authSessions.set(key, next);
      return structuredClone({ session: next });
    },

    async cancelAgentAuth(machineId: string, adapter: string, sessionId: string): Promise<AgentAuthSessionResponse> {
      const key = authKey(machineId, adapter, sessionId);
      const prev = authSessions.get(key);
      if (!prev) throw new ApiError(404, 'ERR_AUTH_SESSION_NOT_FOUND', 'auth session not found');
      const next: AgentAuthSessionView = {
        ...prev,
        status: 'cancelled',
        version: prev.version + 1,
        message: '已取消登录',
        updatedAt: Date.now(),
      };
      authSessions.set(key, next);
      return structuredClone({ session: next });
    },

    async testMachineAgent(
      machineId: string,
      adapter: string,
      opts?: TestMachineAgentOptions,
    ): Promise<MachineAgentActionResponse> {
      const machine = boot.machines.find((m) => m.machineId === machineId);
      if (!machine) throw new ApiError(404, 'ERR_MACHINE_NOT_FOUND', 'machine not found');
      const agents = machine.agents ?? [];
      const probe = agents.find((a) => a.adapter === adapter) as AgentProbeExt | undefined;
      if (probe) {
        const ok = probe.state === 'ready';
        probe.lastTest = {
          ok,
          at: Date.now(),
          latencyMs: opts?.livePrompt ? 640 : 120,
          ...(opts?.livePrompt ? { live: true } : {}),
          ...(opts?.model?.trim() ? { model: opts.model.trim() } : probe.defaultModel ? { model: probe.defaultModel } : {}),
          ...(!ok ? { error: probe.detail || '尚未完成登录认证' } : {}),
        };
      }
      return structuredClone({ machineId, adapter: probe?.adapter, agents, probe: probe ?? null });
    },

    async logoutMachineAgent(
      machineId: string,
      adapter: string,
      providerId?: string,
    ): Promise<LogoutMachineAgentResponse> {
      assertWorkWrite();
      if (!isValidSessionAdapter(adapter)) throw new ApiError(400, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
      const machine = boot.machines.find((m) => m.machineId === machineId);
      if (!machine) throw new ApiError(404, 'ERR_MACHINE_NOT_FOUND', 'machine not found');
      const probe = machine.agents?.find((a) => a.adapter === adapter) as AgentProbeExt | undefined;
      if (!probe) return { cleared: [], probe: null };
      const target = (providerId ?? '').trim();
      const prev: AgentAuthProviderStatus[] = probe.authProviders ?? [];
      const cleared: string[] = [];
      probe.authProviders = prev.filter((p) => {
        const match = target ? p.providerId === target : Boolean(p.removable);
        if (match && p.removable !== false) {
          cleared.push(p.providerId);
          return false;
        }
        return true;
      });
      return structuredClone({ cleared, probe });
    },
  };
}
