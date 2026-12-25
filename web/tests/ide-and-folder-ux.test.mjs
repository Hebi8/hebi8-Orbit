// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { App } from '../src/App';
import { FolderChangesCard } from '../src/components/FolderChangesCard';
import { IdeOpenButton } from '../src/components/IdeOpenButton';
import { MdLinkProvider } from '../src/components/Md';
import { useBootstrap } from '../src/hooks/queries';
import { api, detectAndRememberDesktopShell, setStoredClientToken } from '../src/lib/api';
import { openInIDE } from '../src/lib/ideLaunch';
import { resetPreferredIDESyncStateForTest, selectAndPersistPreferredIDE } from '../src/lib/idePreference';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { resolveDevHubProxyTargets } from '../vite.config';

const liveApi = { ...api };
let host;
let root;
let qc;

const click = async (el) => {
  expect(el).toBeTruthy();
  await act(async () => el.click());
  await act(async () => {});
};

const render = async (node) => {
  await act(async () => root.render(h(QueryClientProvider, { client: qc }, node)));
  await act(async () => {});
};

beforeEach(() => {
  localStorage.clear();
  resetPreferredIDESyncStateForTest();
  window.happyDOM.setURL('https://orbit.example.ts.net/#/session/tsk_1');
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  store.setState({
    preferredIDE: 'vscode',
    localMachineId: '',
    localMachineIdSource: '',
    folderChangesCollapsed: {},
    sshAliasRev: 0,
    toast: null,
  });
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  document.head.querySelectorAll('meta[name="orbit-local-machine-id"], meta[name="orbit-hub-origin"]').forEach((el) => el.remove());
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  Object.assign(api, liveApi);
  localStorage.clear();
  sessionStorage.clear();
  resetPreferredIDESyncStateForTest();
});

test('IdeOpenButton pins active editor to top, persists preferredIde to Hub, and claims local machine in one click', async () => {
  const machines = [
    {
      machineId: 'mac-node',
      displayName: 'Mac Node',
      transportMode: 'local_ws',
      tailscaleHost: 'mac-node.example.ts.net',
      status: 'online',
      capabilities: ['primary-dev'],
      resources: {},
      updatedAt: 1000,
    },
  ];
  const project = {
    projectId: 'proj-1',
    displayName: 'Orbit',
    repoIdentity: 'git:orbit',
    defaultBranch: 'master',
    mirrorBarePath: '',
    defaultCapability: 'primary-dev',
    defaultAdapter: 'agy',
    ideScheme: 'vscode',
    anchors: { 'primary-dev': { machine: 'mac-node', repoPath: '/Users/orbit/repo' } },
    activeTaskCount: 1,
    blockedTaskCount: 0,
    archived: false,
    updatedAt: 1000,
  };
  qc.setQueryData(['bootstrap'], {
    workspaceName: 'Home LAN',
    setup: {
      needsOnboarding: false,
      readyAgents: 1,
      onlineMachines: 1,
      tailscaleAvailable: true,
      tailscaleShared: true,
      preferredIde: 'vscode',
    },
    projects: [project],
    machines,
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { status: 'idle' },
    snapshotSeq: 1,
  });

  api.getMachineSSHCandidates = vi.fn(async () => ({
    localConfigAvailable: false,
    candidates: [],
    allHosts: [],
  }));
  const updateNetSpy = vi.fn(async (req) => ({
    workspaceName: 'Home LAN',
    externalGatewayEnabled: false,
    externalGatewayCount: 0,
    hubOrigin: 'https://orbit.example.ts.net',
    tailscaleAvailable: true,
    tailscaleShared: true,
    preferredIde: req.preferredIde ?? undefined,
  }));
  api.updateNetworkSettings = updateNetSpy;

  await render(h(IdeOpenButton, { project, machines }));

  // Default button is VS Code and currently resolves to SSH on a remote Tailscale browser origin.
  const mainBtn = host.querySelector('.ide-main');
  expect(mainBtn?.textContent).toContain('VS Code');
  expect(mainBtn?.getAttribute('title')).toContain('ssh ');

  // Open dropdown -> VS Code is first, and SSH section offers one-click local claim.
  await click(host.querySelector('.ide-drop-btn'));
  const radioLabels = [...document.body.querySelectorAll('[role="menuitemradio"] span')].map((el) => el.textContent);
  expect(radioLabels).toEqual(['VS Code', 'Cursor', 'Antigravity', 'Zed']);

  // Pick Zed -> updates local store, patches bootstrap cache, calls PATCH /api/network/settings, and reorders menu.
  const zedBtn = [...document.body.querySelectorAll('[role="menuitemradio"]')].find((el) => el.textContent?.includes('Zed'));
  await click(zedBtn);
  expect(store.getState().preferredIDE).toBe('zed');
  expect(qc.getQueryData(['bootstrap'])?.setup?.preferredIde).toBe('zed');
  expect(updateNetSpy).toHaveBeenCalledWith({ preferredIde: 'zed' });

  // Reopen menu -> Zed is now pinned to index 0, rest keep base order.
  await click(host.querySelector('.ide-drop-btn'));
  const reorderedLabels = [...document.body.querySelectorAll('[role="menuitemradio"] span')].map((el) => el.textContent);
  expect(reorderedLabels).toEqual(['Zed', 'VS Code', 'Cursor', 'Antigravity']);

  // Click one-click claim action -> stores localMachineId, closes menu, shows toast, switches button to local mode.
  const claimBtn = document.body.querySelector('.ide-claim-local');
  expect(claimBtn?.textContent).toBe('设为当前本机（直接本地打开）');
  await click(claimBtn);
  expect(store.getState().localMachineId).toBe('mac-node');
  expect(document.body.querySelector('.ide-menu')).toBeNull();
  expect(store.getState().toast?.text).toBe('已设为当前本机，后续直接本地打开');
  expect(host.querySelector('.ide-main')?.getAttribute('title')).not.toContain('ssh ');

  // Switching IDE still succeeds locally even when Hub write rejects (offline/read-only).
  api.updateNetworkSettings = vi.fn(async () => {
    throw new Error('offline');
  });
  await click(host.querySelector('.ide-drop-btn'));
  expect(document.body.querySelector('.ide-claim-local')).toBeNull();
  const cursorBtn = [...document.body.querySelectorAll('[role="menuitemradio"]')].find((el) => el.textContent?.includes('Cursor'));
  await click(cursorBtn);
  expect(store.getState().preferredIDE).toBe('cursor');
  expect(qc.getQueryData(['bootstrap'])?.setup?.preferredIde).toBe('cursor');
});

test('openInIDE forwards targetMachine to desktop bridge', async () => {
  const openSpy = vi.fn(async () => ({ ok: true, launched: 'cli' }));
  api.openDesktopInIDE = openSpy;
  vi.stubGlobal('mygo', { call: vi.fn(async () => ({ ok: true, launched: 'cli' })) });

  openInIDE({
    uri: 'vscode://vscode-remote/ssh-remote+mac-node/Users/orbit/repo/a.ts:9',
    scheme: 'vscode',
    mode: 'ssh',
    targetMachine: 'mac-node',
    sshHost: 'mac-node',
    remoteAuthority: 'ssh-remote+mac-node',
    targetLabel: '工作目录',
    resolvedPath: '/Users/orbit/repo/a.ts',
    workspaceRoot: '/Users/orbit/repo',
    line: 9,
  });

  expect(openSpy).toHaveBeenCalledTimes(1);
  expect(openSpy).toHaveBeenCalledWith(
    expect.objectContaining({
      scheme: 'vscode',
      mode: 'ssh',
      targetMachine: 'mac-node',
      filePath: '/Users/orbit/repo/a.ts',
      workspaceRoot: '/Users/orbit/repo',
      line: 9,
    }),
  );
  vi.unstubAllGlobals();
});

test('FolderChangesCard caps list height with internal scroll and remembers collapse preference per taskId across turns', async () => {
  const css = readFileSync(resolve(process.cwd(), 'src/index.css'), 'utf8');
  expect(css).toMatch(/\.fc-list\s*\{[^}]*max-height:\s*176px;[^}]*overflow-y:\s*auto;[^}]*overscroll-behavior:\s*contain;/);

  const changes = {
    totalAdds: 12,
    totalDels: 3,
    files: Array.from({ length: 10 }, (_, i) => ({
      path: `src/file-${i + 1}.ts`,
      kind: 'mod',
      insertions: 1,
      deletions: 0,
    })),
  };

  await render(
    h(
      MdLinkProvider,
      { machineId: 'mac-node', worktreePath: '/Users/orbit/repo', machines: [] },
      h(
        'div',
        null,
        h(FolderChangesCard, { taskId: 'tsk_alpha', attemptId: 'att_1', changes }),
        h(FolderChangesCard, { taskId: 'tsk_beta', attemptId: 'att_b1', changes }),
      ),
    ),
  );

  // Both tasks default to expanded.
  expect(host.querySelectorAll('.fc-list')).toHaveLength(2);

  // Collapse tsk_alpha -> stored in Zustand + localStorage, tsk_beta stays expanded.
  const headers = host.querySelectorAll('.fc-hd');
  await click(headers[0]);
  expect(store.getState().folderChangesCollapsed.tsk_alpha).toBe(true);
  expect(store.getState().folderChangesCollapsed.tsk_beta).toBeUndefined();
  expect(JSON.parse(localStorage.getItem('orbit.folderChangesCollapsed') || '{}')).toEqual({ tsk_alpha: true });
  expect(host.querySelectorAll('.fc-list')).toHaveLength(1);

  // New turn produced in tsk_alpha starts collapsed automatically.
  await render(
    h(
      MdLinkProvider,
      { machineId: 'mac-node', worktreePath: '/Users/orbit/repo', machines: [] },
      h(
        'div',
        null,
        h(FolderChangesCard, { taskId: 'tsk_alpha', attemptId: 'att_1', changes }),
        h(FolderChangesCard, { taskId: 'tsk_alpha', attemptId: 'att_2', changes }),
        h(FolderChangesCard, { taskId: 'tsk_beta', attemptId: 'att_b1', changes }),
      ),
    ),
  );
  const nextHeaders = host.querySelectorAll('.fc-hd');
  expect(nextHeaders[0].getAttribute('aria-expanded')).toBe('false');
  expect(nextHeaders[1].getAttribute('aria-expanded')).toBe('false');
  expect(nextHeaders[2].getAttribute('aria-expanded')).toBe('true');

  // Re-expanding att_2 restores expanded state for the whole tsk_alpha session.
  await click(nextHeaders[1]);
  expect(store.getState().folderChangesCollapsed.tsk_alpha).toBeUndefined();
  expect(host.querySelectorAll('.fc-list')).toHaveLength(3);

  // Pruning caps persisted taskIds at 200 most recent entries.
  for (let i = 0; i < 205; i++) {
    store.getState().setFolderChangesCollapsed(`tsk_cap_${i}`, true);
  }
  const keys = Object.keys(store.getState().folderChangesCollapsed);
  expect(keys).toHaveLength(200);
  expect(keys.includes('tsk_cap_0')).toBe(false);
  expect(keys.includes('tsk_cap_204')).toBe(true);
});

test('resolveDevHubProxyTargets honors ORBIT_HUB_URL, parses hub.yaml listenAddr, and falls back to 4310', () => {
  const fakeHome = mkdtempSync(join(tmpdir(), 'orbit-vite-home-'));
  try {
    // 1. No env and no hub.yaml -> default 4310.
    expect(resolveDevHubProxyTargets({ env: {}, homeDir: fakeHome })).toEqual({
      httpTarget: 'http://127.0.0.1:4310',
      wsTarget: 'ws://127.0.0.1:4310',
    });

    // 2. Reads ~/.config/hebi8-orbit/hub.yaml listenAddr variants (always HTTP unless explicit https://).
    const cfgDir = join(fakeHome, '.config', 'hebi8-orbit');
    mkdirSync(cfgDir, { recursive: true });
    for (const [yamlText, wantHttp, wantWs] of [
      ['listenAddr: 127.0.0.1:4311\n', 'http://127.0.0.1:4311', 'ws://127.0.0.1:4311'],
      ['listenAddr: 127.0.0.2:4311\n', 'http://127.0.0.2:4311', 'ws://127.0.0.2:4311'],
      ['# listenAddr: 127.0.0.1:9999\nlistenAddr: ":4312"\n', 'http://127.0.0.1:4312', 'ws://127.0.0.1:4312'],
      ["listenAddr: '0.0.0.0:4313' # wildcard bind\n", 'http://127.0.0.1:4313', 'ws://127.0.0.1:4313'],
      ['listenAddr: "[::1]:4314"\n', 'http://[::1]:4314', 'ws://[::1]:4314'],
      ['listenAddr: 192.0.2.10:4315\n', 'http://192.0.2.10:4315', 'ws://192.0.2.10:4315'],
    ]) {
      writeFileSync(join(cfgDir, 'hub.yaml'), yamlText, 'utf8');
      expect(resolveDevHubProxyTargets({ env: {}, homeDir: fakeHome })).toEqual({
        httpTarget: wantHttp,
        wsTarget: wantWs,
      });
    }

    // 3. Explicit ORBIT_HUB_URL overrides hub.yaml, maps https -> wss, and keeps 127.0.0.0/8 on http/ws.
    expect(
      resolveDevHubProxyTargets({
        env: { ORBIT_HUB_URL: 'https://orbit.example.ts.net/' },
        homeDir: fakeHome,
      }),
    ).toEqual({
      httpTarget: 'https://orbit.example.ts.net',
      wsTarget: 'wss://orbit.example.ts.net',
    });
    expect(
      resolveDevHubProxyTargets({
        env: { ORBIT_HUB_URL: '127.0.0.2:4311' },
        homeDir: fakeHome,
      }),
    ).toEqual({
      httpTarget: 'http://127.0.0.2:4311',
      wsTarget: 'ws://127.0.0.2:4311',
    });
  } finally {
    rmSync(fakeHome, { recursive: true, force: true });
  }
});

test('in-flight stale bootstrap response does not clobber a freshly selected preferredIDE', async () => {
  let resolveBoot;
  api.bootstrap = vi.fn(
    () =>
      new Promise((res) => {
        resolveBoot = res;
      }),
  );
  api.updateNetworkSettings = vi.fn(async (req) => ({
    workspaceName: 'Home LAN',
    externalGatewayEnabled: false,
    externalGatewayCount: 0,
    hubOrigin: 'https://orbit.example.ts.net',
    tailscaleAvailable: false,
    tailscaleShared: false,
    preferredIde: req.preferredIde ?? undefined,
  }));

  function Probe() {
    const q = useBootstrap(true);
    return h('div', { 'data-pref': q.data?.setup?.preferredIde ?? '' });
  }

  await render(h(Probe));
  expect(api.bootstrap).toHaveBeenCalledTimes(1);

  // User picks Zed while the initial bootstrap request is still in flight.
  await act(async () => {
    await selectAndPersistPreferredIDE(qc, 'zed');
  });
  expect(store.getState().preferredIDE).toBe('zed');

  // Now the older bootstrap resolves with stale 'cursor'; it must NOT regress 'zed'.
  await act(async () => {
    resolveBoot({
      workspaceName: 'Home LAN',
      setup: {
        needsOnboarding: false,
        readyAgents: 1,
        onlineMachines: 1,
        tailscaleAvailable: false,
        tailscaleShared: false,
        preferredIde: 'cursor',
      },
      projects: [],
      machines: [],
      openInboxItems: [],
      activeTasks: [],
      paThreads: [],
      paState: { status: 'idle' },
      snapshotSeq: 2,
    });
  });

  await vi.waitFor(() => {
    expect(qc.getQueryState(['bootstrap'])?.status).toBe('success');
    expect(host.querySelector('[data-pref]')?.getAttribute('data-pref')).toBe('zed');
  });
  expect(store.getState().preferredIDE).toBe('zed');
});

test('rapid IDE switches serialize PATCH writes so Hub and reload always retain the final choice', async () => {
  let hubPreferredIde = 'vscode';
  const sentOrder = [];
  let inFlight = 0;
  let maxInFlight = 0;
  let releaseFirst;

  api.updateNetworkSettings = vi.fn((req) => {
    sentOrder.push(req.preferredIde);
    inFlight += 1;
    maxInFlight = Math.max(maxInFlight, inFlight);
    const run = async () => {
      if (sentOrder.length === 1) {
        await new Promise((r) => {
          releaseFirst = r;
        });
      }
      hubPreferredIde = req.preferredIde;
      inFlight -= 1;
      return {
        workspaceName: 'Home LAN',
        externalGatewayEnabled: false,
        externalGatewayCount: 0,
        hubOrigin: 'https://orbit.example.ts.net',
        tailscaleAvailable: false,
        tailscaleShared: false,
        preferredIde: hubPreferredIde,
      };
    };
    return run();
  });

  // Switch rapidly: cursor -> antigravity -> zed while cursor PATCH is still blocked in flight.
  const p1 = selectAndPersistPreferredIDE(qc, 'cursor');
  const p2 = selectAndPersistPreferredIDE(qc, 'antigravity');
  const p3 = selectAndPersistPreferredIDE(qc, 'zed');

  // Only the first PATCH is in flight; subsequent switches wait and coalesce to 'zed'.
  expect(sentOrder).toEqual(['cursor']);
  expect(maxInFlight).toBe(1);
  expect(store.getState().preferredIDE).toBe('zed');

  releaseFirst();
  await Promise.all([p1, p2, p3]);

  expect(maxInFlight).toBe(1);
  expect(sentOrder).toEqual(['cursor', 'zed']);
  expect(hubPreferredIde).toBe('zed');

  // Simulated reload: fresh bootstrap reflects Hub's final 'zed' state.
  api.bootstrap = vi.fn(async () => ({
    workspaceName: 'Home LAN',
    setup: {
      needsOnboarding: false,
      readyAgents: 1,
      onlineMachines: 1,
      tailscaleAvailable: false,
      tailscaleShared: false,
      preferredIde: hubPreferredIde,
    },
    projects: [],
    machines: [],
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { status: 'idle' },
    snapshotSeq: 5,
  }));
  const reloaded = await api.bootstrap();
  expect(reloaded.setup?.preferredIde).toBe('zed');
  expect(store.getState().preferredIDE).toBe('zed');
});

test('mounted App preserves explicit one-click local claim against bootstrap currentMachineId and blocks remote viewer-only misattribution', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ ok: true }), { status: 200 })));
  vi.stubGlobal('WebSocket', class {
    static OPEN = 1;
    close() {}
  });
  api.createWSTicket = vi.fn(async () => ({ ticket: 'tok' }));
  api.listProjectTasks = vi.fn(async () => []);
  api.getProjectSuggestions = vi.fn(async () => ({ projectId: 'proj-1', suggestions: [] }));
  api.getMachineSSHCandidates = vi.fn(async () => ({
    localConfigAvailable: false,
    candidates: [],
    allHosts: [],
  }));
  api.getBusBackplane = vi.fn(async () => ({
    sampledAt: 1000,
    busStatus: { enabled: false, healthy: false, managed: false },
    presence: { status: 'online', updatedAt: 1000 },
    counts: { armed: 0, openHopAlerts: 0 },
    wakeTickets: [],
    mailboxes: [],
    subscriptions: [],
    schedules: [],
    recentFeedItems: [],
    wakeGates: [],
    reviewGates: [],
    barriers: [],
    wakeupEdges: [],
    recentAlerts: [],
    runnerSpools: [],
    unavailable: [],
  }));

  const machines = [
    {
      machineId: 'machine-a',
      displayName: 'Machine A',
      transportMode: 'local_ws',
      tailscaleHost: 'machine-a.example.ts.net',
      status: 'online',
      capabilities: ['primary-dev'],
      resources: {},
      updatedAt: 1000,
    },
    {
      machineId: 'machine-b',
      displayName: 'Machine B',
      transportMode: 'remote_ws',
      tailscaleHost: 'machine-b.example.ts.net',
      status: 'online',
      capabilities: ['primary-dev'],
      resources: {},
      updatedAt: 1000,
    },
  ];
  const project = {
    projectId: 'proj-1',
    displayName: 'Orbit',
    repoIdentity: 'git:orbit',
    defaultBranch: 'master',
    mirrorBarePath: '',
    defaultCapability: 'primary-dev',
    defaultAdapter: 'agy',
    ideScheme: 'vscode',
    anchors: { 'primary-dev': { machine: 'machine-b', repoPath: '/Users/orbit/repo' } },
    activeTaskCount: 0,
    blockedTaskCount: 0,
    archived: false,
    updatedAt: 1000,
  };
  const bootPayload = {
    workspaceName: 'Home LAN',
    setup: {
      needsOnboarding: false,
      readyAgents: 1,
      onlineMachines: 2,
      currentMachineId: 'machine-a',
      tailscaleAvailable: true,
      tailscaleShared: true,
      preferredIde: 'vscode',
    },
    projects: [project],
    machines,
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { status: 'idle' },
    snapshotSeq: 10,
  };
  api.bootstrap = vi.fn(async () => bootPayload);

  // Part A: Explicit one-click claim in mounted App MUST NOT be overwritten by bootstrap currentMachineId ('machine-a').
  setStoredClientToken('ock_browser_token');
  window.happyDOM.setURL('https://orbit.example.ts.net/#/p/proj-1');
  await render(h(App));

  await vi.waitFor(() => {
    expect(store.getState().localMachineId).toBe('machine-a');
    expect(host.querySelector('.ide-main')?.getAttribute('title')).toContain('ssh ');
  });

  await click(host.querySelector('.ide-drop-btn'));
  await click(document.body.querySelector('.ide-claim-local'));

  expect(store.getState().localMachineId).toBe('machine-b');
  expect(store.getState().localMachineIdSource).toBe('explicit');
  expect(store.getState().toast?.text).toBe('已设为当前本机，后续直接本地打开');

  // Force a fresh bootstrap refetch returning 'machine-a' again; explicit claim 'machine-b' MUST hold.
  await act(async () => {
    await qc.refetchQueries({ queryKey: ['bootstrap'] });
  });
  expect(store.getState().localMachineId).toBe('machine-b');
  expect(store.getState().localMachineIdSource).toBe('explicit');
  expect(host.querySelector('.ide-main')?.getAttribute('title')).not.toContain('ssh ');

  // Part B: Remote desktop viewer-only gateway (orbit-hub-origin remote, NO orbit-local-machine-id)
  // MUST NOT trust server-inferred machineId from handoff or bootstrap.
  await act(async () => root.unmount());
  qc.clear();
  localStorage.clear();
  sessionStorage.clear();
  store.setState({ localMachineId: '', localMachineIdSource: '', toast: null });
  root = createRoot(host);

  const originMeta = document.createElement('meta');
  originMeta.name = 'orbit-hub-origin';
  originMeta.content = 'https://machine-a.example.ts.net';
  document.head.appendChild(originMeta);

  window.happyDOM.setURL('http://127.0.0.1:54321/?orbitDesktop=1&desktopHelper=4321#/p/proj-1');
  detectAndRememberDesktopShell();
  api.requestDesktopAuthHandoff = vi.fn(async () => ({ code: 'ahc_viewer' }));
  api.claimAuthHandoff = vi.fn(async () => ({ clientToken: 'ock_viewer', machineId: 'machine-a' }));
  api.bootstrap = vi.fn(async () => ({
    ...bootPayload,
    projects: [{ ...project, anchors: { 'primary-dev': { machine: 'machine-a', repoPath: '/home/orbit/repo' } } }],
  }));

  await render(h(App));
  await vi.waitFor(() => {
    expect(host.querySelector('.ide-main')).toBeTruthy();
  });

  expect(store.getState().localMachineId).toBe('');
  expect(host.querySelector('.ide-main')?.getAttribute('title')).toContain('ssh ');

  // Part C: Re-paired local Runner B ('machine-b') connected to remote Hub A ('machine-a'):
  // Even when a legacy credential returns currentMachineId='machine-a' from handoff/bootstrap,
  // desktop-injected orbit-local-machine-id ('machine-b') MUST take precedence so remote projects on
  // 'machine-a' stay SSH while local projects on 'machine-b' open locally.
  await act(async () => root.unmount());
  qc.clear();
  localStorage.clear();
  sessionStorage.clear();
  store.setState({ localMachineId: '', localMachineIdSource: '', toast: null });
  root = createRoot(host);

  const localMeta = document.createElement('meta');
  localMeta.name = 'orbit-local-machine-id';
  localMeta.content = 'machine-b';
  document.head.appendChild(localMeta);

  window.happyDOM.setURL('http://127.0.0.1:54321/?orbitDesktop=1&desktopHelper=4321#/p/proj-1');
  detectAndRememberDesktopShell();
  api.requestDesktopAuthHandoff = vi.fn(async () => ({ code: 'ahc_repaired' }));
  api.claimAuthHandoff = vi.fn(async () => ({ clientToken: 'ock_legacy_a', machineId: 'machine-a' }));
  api.bootstrap = vi.fn(async () => ({
    ...bootPayload,
    // Project anchored on remote Hub 'machine-a' MUST stay SSH, never misclassified as local!
    projects: [{ ...project, anchors: { 'primary-dev': { machine: 'machine-a', repoPath: '/home/orbit/repo' } } }],
  }));

  await render(h(App));
  await vi.waitFor(() => {
    expect(host.querySelector('.ide-main')).toBeTruthy();
  });

  expect(store.getState().localMachineId).toBe('machine-b');
  expect(host.querySelector('.ide-main')?.getAttribute('title')).toContain('ssh ');
});
