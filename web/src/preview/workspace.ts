import type {
  AgentProbe, BootstrapResponse, CreateProjectLocationRequest, DirEntryView, FleetUpdateStatusResponse,
  InstallMachineAgentRequest, ListDirsResponse, MachineView, NetworkSettingsView, ProjectPartKind,
  ProjectPartView, ProjectView, UpdateMachineAgentRequest,
} from '../generated/protocol';

import { ApiError } from '../lib/api';
import { isSingleTrackAdapter, validateAgentEnvKey } from '../lib/agentCaps';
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
    },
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
      role: 'worker', latencyMs: 38, allowedRoots: ['/data'], agents: [], adapters: [], agentQuotas: [],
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

export function applyPreviewAgentUpdate(
  machine: MachineView,
  adapter: string,
  input: UpdateMachineAgentRequest,
) {
  const agents = machine.agents ?? [];
  const probe = agents.find((a) => a.adapter === adapter);
  if (!probe) throw new ApiError(404, 'ERR_INVALID_ADAPTER', 'unsupported adapter');
  if (input.defaultModel !== undefined) probe.defaultModel = input.defaultModel || undefined;
  if (input.maxLiveWorkers !== undefined) probe.maxLiveWorkers = input.maxLiveWorkers || undefined;
  if (isSingleTrackAdapter(probe.adapter)) {
    const nextBin = input.mainCliBin !== undefined ? input.mainCliBin : input.bin;
    if (nextBin !== undefined) {
      probe.bridgeBin = nextBin || undefined;
      probe.mainCli = nextBin || undefined;
    }
  } else {
    if (input.bin !== undefined) probe.bridgeBin = input.bin || undefined;
    if (input.mainCliBin !== undefined) probe.mainCli = input.mainCliBin || undefined;
  }
  if (input.enabled !== undefined && input.enabled !== null) {
    probe.enabled = input.enabled;
    probe.state = probe.enabled ? 'ready' : 'disabled';
  }
  if (input.unsetEnv?.length || (input.setEnv && Object.keys(input.setEnv).length > 0)) {
    const keys = new Set(probe.envKeys ?? []);
    for (const rawKey of input.unsetEnv ?? []) {
      const err = validateAgentEnvKey(rawKey);
      if (err) throw new ApiError(400, 'ERR_INVALID_ENV_KEY', err);
      keys.delete(rawKey.trim());
    }
    for (const rawKey of Object.keys(input.setEnv ?? {})) {
      const err = validateAgentEnvKey(rawKey);
      if (err) throw new ApiError(400, 'ERR_INVALID_ENV_KEY', err);
      keys.add(rawKey.trim());
    }
    const sorted = [...keys].sort();
    probe.envKeys = sorted.length > 0 ? sorted : undefined;
  }
  return structuredClone({ machineId: machine.machineId, adapter: probe.adapter, agents, probe });
}
