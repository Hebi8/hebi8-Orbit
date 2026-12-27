import type {
  AgentProbe, BootstrapResponse, CreateProjectLocationRequest, DirEntryView, FleetUpdateStatusResponse,
  ListDirsResponse, MachineView, NetworkSettingsView, ProjectPartKind, ProjectPartView, ProjectView,
} from '../generated/protocol';

import { ApiError } from '../lib/api';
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
  return [
    { adapter: 'agy' as const, models: ['gemini-4-carbon', 'gemini-4-neon'] },
    { adapter: 'codex' as const, models: ['gpt-5.5', 'gpt-5.4', 'gpt-6.3-astra'] },
    { adapter: 'claude' as const, models: ['sonnet', 'opus'] },
  ].map(({ adapter, models }) => ({
    adapter, models, state: 'ready', enabled: true, defaultModel: models[0], bridgeVersion: '1.2.0',
    defaultEffort: 'high', efforts: adapter === 'codex' ? ['low', 'medium', 'high', 'persistent'] : ['low', 'medium', 'high'],
    defaultMode: 'auto',
    modes: [{ id: 'ask', name: 'Ask' }, { id: 'auto', name: 'Auto' }, { id: 'plan', name: 'Plan' }, { id: 'yolo', name: 'YOLO' }],
    commands: [{ name: 'compact', description: '压缩当前上下文' }, { name: 'review', description: '审阅当前改动' }],
    quota: { adapter, available: true, fetchedAt: now, windows: [
      { window: '5h', usedPercent: 14, remainingPercent: 86, resetsAt: now + 7_200_000 },
      { window: '7d', usedPercent: 29, remainingPercent: 71, resetsAt: now + 259_200_000 },
    ] },
  }));
}

export function previewWorkspace(now: number, pureHub = false) {
  function machine(machineId: string, opts: Partial<MachineView>): MachineView {
    const probes = agents(now);
    return {
      machineId, displayName: machineId, role: 'full', status: 'online', transportMode: 'remote_ws',
      os: 'linux', capabilities: ['code'], resources: {}, adapters: ['agy', 'codex', 'claude'], agents: probes,
      agentQuotas: probes.map((a) => a.quota!), allowedRoots: [home], runnerVersion: '0.3.6',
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
    setup: { ...network, needsOnboarding: false, readyAgents: 6, onlineMachines: 3, currentMachineId: 'hub-node' },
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
