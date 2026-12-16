import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  DesktopUpdateStatus,
  FleetUpdateJobStatus,
  FleetUpdateStatusResponse,
  NodeUpdateStatus,
  ReleaseInfo,
} from '../src/generated/protocol.ts';
import {
  DEFAULT_ROLLOVER_CONFIG,
  SETTINGS_SECTIONS,
  compareSemver,
  describeFleetUpdateSummary,
  formatRatioPct,
  formatReleaseDate,
  formatTokensK,
  formatVersionTag,
  isAppBundleManagedNode,
  isRolloverConfigEqual,
  isRolloverDefault,
  isSafeReleaseUrl,
  matchDesktopReleaseAsset,
  parseAndValidateRolloverDraft,
  resolveDesktopRowDisplay,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
  resolveNodeDisplayTargetVersion,
  resolveNodeRowDisplay,
  rolloverConfigToDraft,
  shouldClearDesktopPending,
  sortFleetUpdateNodes,
  summarizeFleetUpdates,
} from '../src/pages/settings/settingsHelpers.ts';

const VALID_SHA = 'a'.repeat(64);

function makeRelease(overrides: Partial<ReleaseInfo> = {}): ReleaseInfo {
  return {
    tag: 'v0.4.0',
    version: '0.4.0',
    publishedAt: '2026-11-28T12:00:00Z',
    htmlUrl: 'https://github.com/Hebi8/hebi8-Orbit/releases/tag/v0.4.0',
    notes: '### Highlights\n- Fleet self-update\n- Linear Session Rollover',
    assets: [
      {
        name: 'h8o-client-v0.4.0-darwin-arm64.zip',
        url: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-darwin-arm64.zip',
        size: 12_345_678,
        sha256: VALID_SHA,
      },
      {
        name: 'h8o-client-v0.4.0-linux-amd64.tar.gz',
        url: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz',
        size: 9_000_000,
        sha256: VALID_SHA,
      },
      {
        name: 'h8o-client-v0.4.0-windows-amd64.zip',
        url: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-windows-amd64.zip',
        size: 9_500_000,
        sha256: VALID_SHA,
      },
    ],
    checksumsUrl: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt',
    checkedAt: 1_795_896_000_000,
    ...overrides,
  };
}

function makeNode(overrides: Partial<NodeUpdateStatus> & { machineId: string }): NodeUpdateStatus {
  return {
    displayName: overrides.machineId,
    kind: 'runner',
    currentVersion: 'v0.3.1',
    os: 'linux',
    arch: 'amd64',
    online: true,
    updateAvailable: true,
    canSelfUpdate: true,
    state: 'idle',
    updatedAt: 1_795_896_000_000,
    isPrimaryHub: false,
    ...overrides,
  };
}

function makeDesktop(overrides: Partial<DesktopUpdateStatus> = {}): DesktopUpdateStatus {
  return {
    currentVersion: 'v0.3.1',
    os: 'darwin',
    arch: 'arm64',
    bundlePath: '/Applications/hebi8-Orbit.app',
    localRunnerId: null,
    canSelfUpdate: true,
    state: 'idle',
    updatedAt: 1_795_896_000_000,
    ...overrides,
  };
}

test('Settings sections define all 5 sections in order and handle initialMachineId deep-link & deleted machines cleanly (P1 #4)', () => {
  assert.deepEqual(
    SETTINGS_SECTIONS.map((s) => s.id),
    ['general', 'network', 'machines', 'session', 'updates'],
  );

  const machines = [
    { machineId: 'aux-node', status: 'offline' as const },
    { machineId: 'hub-node', status: 'online' as const },
    { machineId: 'mac-node', status: 'online' as const },
  ];

  assert.equal(resolveInitialSettingsSection(undefined, machines), 'general');
  assert.equal(resolveInitialSettingsSection('   ', machines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', machines), 'machines');
  // Deleted / missing target machine must NOT force initial section to `machines`.
  assert.equal(resolveInitialSettingsSection('deleted-node', machines), 'general');

  assert.equal(resolveExpandedMachineOnInit(machines, 'mac-node'), 'mac-node');
  assert.equal(resolveExpandedMachineOnInit(machines, 'missing'), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit(machines, undefined), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit([{ machineId: 'only', status: 'offline' }], undefined), 'only');
  assert.equal(resolveExpandedMachineOnInit([], undefined), '');

  // Deep-link transition consumes once and never fights manual section changes afterward.
  const first = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: null,
    machines,
  });
  assert.deepEqual(first, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });

  const alreadyConsumed = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: 'mac-node',
    machines,
  });
  assert.deepEqual(alreadyConsumed, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });

  // Deleted / non-existent machine never activates `machines`, marks consumed, and clears `?machine=`.
  const missing = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: null,
    machines,
  });
  assert.deepEqual(missing, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: true,
  });

  // Subsequent machine list refresh with same deleted ID stays a no-op (never bounces user back).
  const missingRefresh = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: missing.nextConsumedId,
    machines: [...machines, { machineId: 'new-node', status: 'online' as const }],
  });
  assert.deepEqual(missingRefresh, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: false,
  });

  // Clearing URL param resets consumed state so clicking the same machine again from popover re-triggers.
  const cleared = resolveMachineDeepLinkTransition({
    initialMachineId: undefined,
    consumedInitialId: 'mac-node',
    machines,
  });
  assert.deepEqual(cleared, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: null,
    shouldClearUrlParam: false,
  });

  const reclickedSameMachine = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: cleared.nextConsumedId,
    machines,
  });
  assert.deepEqual(reclickedSameMachine, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });
});

test('Version comparison, desktop release asset matching, and fleet updates summary', () => {
  assert.equal(compareSemver('v0.3.1', 'v0.4.0'), -1);
  assert.equal(compareSemver('0.4.0', 'v0.4.0'), 0);
  assert.equal(compareSemver('v0.4.0-rc.1', 'v0.4.0'), -1);
  assert.equal(compareSemver('v0.4.0', 'v0.4.0-rc.1'), 1);
  assert.equal(compareSemver('dev', 'v0.4.0'), 0);

  assert.equal(formatVersionTag('0.3.1'), 'v0.3.1');
  assert.equal(formatVersionTag('v0.3.1'), 'v0.3.1');
  assert.equal(formatVersionTag('dev'), 'dev');
  assert.equal(formatVersionTag(''), '未知');

  const release = makeRelease();
  const darwinMatch = matchDesktopReleaseAsset(release, { os: 'darwin', arch: 'arm64' });
  assert.deepEqual(darwinMatch, {
    version: 'v0.4.0',
    assetName: 'h8o-client-v0.4.0-darwin-arm64.zip',
    assetUrl: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-darwin-arm64.zip',
    sha256: VALID_SHA,
    size: 12_345_678,
  });

  const linuxMatch = matchDesktopReleaseAsset(release, { os: 'linux', arch: 'amd64' });
  assert.equal(linuxMatch?.assetName, 'h8o-client-v0.4.0-linux-amd64.tar.gz');

  const winMatch = matchDesktopReleaseAsset(release, { os: 'windows', arch: 'amd64' });
  assert.equal(winMatch?.assetName, 'h8o-client-v0.4.0-windows-amd64.zip');

  // Rejects unsupported arch or invalid checksum.
  assert.equal(matchDesktopReleaseAsset(release, { os: 'darwin', arch: 'amd64' }), null);
  assert.equal(
    matchDesktopReleaseAsset(
      makeRelease({
        assets: [
          {
            name: 'h8o-client-v0.4.0-darwin-arm64.zip',
            url: 'https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-darwin-arm64.zip',
            size: 100,
            sha256: 'short',
          },
        ],
      }),
      { os: 'darwin', arch: 'arm64' },
    ),
    null,
  );
  assert.equal(matchDesktopReleaseAsset(makeRelease({ error: 'rate limit' }), { os: 'darwin', arch: 'arm64' }), null);

  const hubNode = makeNode({ machineId: 'hub-node', kind: 'hub', isPrimaryHub: true });
  const linuxRunner = makeNode({ machineId: 'aux-node', os: 'linux', arch: 'amd64' });
  const macBundleNode = makeNode({
    machineId: 'mac-node', os: 'darwin', arch: 'arm64', appBundle: true,
  });
  const offlineNode = makeNode({ machineId: 'deploy-vps', online: false, canSelfUpdate: false });

  assert.equal(isAppBundleManagedNode(macBundleNode), true);
  assert.equal(isAppBundleManagedNode(offlineNode), false);
  assert.equal(isAppBundleManagedNode(linuxRunner), false);

  const sorted = sortFleetUpdateNodes([offlineNode, macBundleNode, linuxRunner, hubNode]);
  assert.equal(sorted[0].machineId, 'hub-node');
  assert.equal(sorted[sorted.length - 1].machineId, 'deploy-vps');

  const fleet: FleetUpdateStatusResponse = {
    hubVersion: 'v0.3.1',
    hubOs: 'linux',
    hubArch: 'amd64',
    latest: release,
    config: { autoCheck: true, checkIntervalMinutes: 30, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: [hubNode, linuxRunner, macBundleNode, offlineNode],
    fleetJob: null,
  };
  const desktop = makeDesktop();

  const summary = summarizeFleetUpdates(fleet, desktop);
  assert.equal(summary.latestTag, 'v0.4.0');
  assert.equal(summary.hasCheckedRelease, true);
  assert.equal(summary.updatableNonPrimaryCount, 2);
  assert.equal(summary.updatablePrimaryHub, true);
  assert.equal(summary.bundleManagedUpdatableCount, 0);
  assert.equal(summary.outdatedOfflineCount, 1);
  assert.equal(summary.totalOutdatedCount, 5);
  assert.equal(summary.desktopUpdateAvailable, true);
  assert.equal(summary.desktopCanApply, true);
  assert.equal(summary.totalAvailableCount, 4); // Hub, Linux, remote Mac and desktop
  assert.equal(summary.hasAnyUpdate, true);
  assert.equal(summary.canApplyAllFleet, true);

  assert.equal(formatReleaseDate('2026-11-28T12:00:00Z'), '2026-11-28');
  assert.equal(isSafeReleaseUrl('https://github.com/Hebi8/hebi8-Orbit/releases/tag/v0.4.0'), true);
  assert.equal(isSafeReleaseUrl('javascript:alert(1)'), false);
  assert.equal(isSafeReleaseUrl('http://github.com/Hebi8/hebi8-Orbit'), false);
});

test('Updates UI never shows misleading 已是最新 on unchecked, queued, .app-managed, or offline outdated nodes (P1 #6) and avoids stale targetVersion (P1 #7)', () => {
  const release = makeRelease({ tag: 'v0.4.0', version: '0.4.0' });

  // 1) Before any release check (`latest: null`): never show 已是最新 on nodes or desktop.
  const uncheckedFleet: FleetUpdateStatusResponse = {
    hubVersion: 'v0.3.1',
    hubOs: 'linux',
    hubArch: 'amd64',
    latest: null,
    config: { autoCheck: true, checkIntervalMinutes: 30, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: [makeNode({ machineId: 'hub-node', kind: 'hub', isPrimaryHub: true, updateAvailable: false, state: 'up_to_date' })],
    fleetJob: null,
  };
  const uncheckedSummary = summarizeFleetUpdates(uncheckedFleet, makeDesktop());
  assert.equal(uncheckedSummary.hasCheckedRelease, false);
  assert.equal(resolveNodeRowDisplay(uncheckedFleet.nodes[0], uncheckedSummary, null).label, '未检查版本');
  assert.equal(resolveDesktopRowDisplay(makeDesktop(), uncheckedSummary).label, '未检查版本');
  assert.doesNotMatch(describeFleetUpdateSummary(uncheckedSummary, null, false).text, /已是最新/);

  // 2) Only outdated `.app`-managed and offline nodes: summary must NOT claim all up to date.
  const macBundleOutdated = makeNode({
    machineId: 'mac-node', isPrimaryHub: true, kind: 'hub', appBundle: true,
    os: 'darwin',
    arch: 'arm64',
    currentVersion: 'v0.3.1',
    updateAvailable: true,
    canSelfUpdate: false,
    state: 'unsupported',
  });
  const failedCheck = summarizeFleetUpdates(
    { ...uncheckedFleet, latest: makeRelease({ error: 'github releases: 403 Forbidden' }) },
    makeDesktop(),
  );
  for (const [summary, node] of [
    [uncheckedSummary, { ...macBundleOutdated, updateAvailable: false }],
    [failedCheck, macBundleOutdated],
  ] as const) {
    for (const desktopId of [macBundleOutdated.machineId, 'aux-node']) {
      assert.deepEqual(resolveNodeRowDisplay(node, summary, null, desktopId), {
        kind: 'muted', label: '未检查版本',
      });
    }
  }
  const offlineOutdated = makeNode({
    machineId: 'deploy-vps',
    online: false,
    currentVersion: 'v0.3.1',
    updateAvailable: true,
    canSelfUpdate: false,
    state: 'unsupported',
  });
  const browserOnlyFleet: FleetUpdateStatusResponse = {
    hubVersion: 'v0.4.0',
    hubOs: 'linux',
    hubArch: 'amd64',
    latest: release,
    config: { autoCheck: true, checkIntervalMinutes: 30, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: [
      macBundleOutdated,
      offlineOutdated,
    ],
    fleetJob: null,
  };
  const browserOnlySummary = summarizeFleetUpdates(browserOnlyFleet, null);
  assert.equal(browserOnlySummary.totalAvailableCount, 0);
  assert.equal(browserOnlySummary.totalOutdatedCount, 2);
  assert.equal(browserOnlySummary.hasAnyUpdate, true);
  const msg = describeFleetUpdateSummary(browserOnlySummary, null, false).text;
  assert.doesNotMatch(msg, /已是最新/);
  assert.match(msg, /由各自的 Mac 桌面端更新/);
  assert.match(msg, /离线待更新/);
  assert.equal(resolveNodeRowDisplay(macBundleOutdated, browserOnlySummary, null).label, '由该 Mac 桌面端自更新');
  assert.equal(resolveNodeRowDisplay(macBundleOutdated, browserOnlySummary, null, macBundleOutdated.machineId).label, '随本机桌面端更新');
  assert.equal(resolveNodeRowDisplay(macBundleOutdated, browserOnlySummary, null, 'aux-node').label, '由该 Mac 桌面端自更新');
  assert.equal(browserOnlySummary.canApplyAllFleet, false);
  assert.equal(summarizeFleetUpdates(browserOnlyFleet, makeDesktop()).canApplyAllFleet, true);
  assert.equal(summarizeFleetUpdates(browserOnlyFleet, makeDesktop({ state: 'installing' })).canApplyAllFleet, false);
  assert.equal(resolveNodeRowDisplay(offlineOutdated, browserOnlySummary, null).label, '离线 · 待更新');

  // 3) Active fleet job running: queued outdated Runner shows 等待调度 (never 已是最新).
  const activeJob: FleetUpdateJobStatus = {
    id: 'upd_1',
    target: 'all',
    version: 'v0.4.0',
    state: 'downloading',
    startedAt: 1000,
    updatedAt: 2000,
  };
  const queuedRunner = makeNode({
    machineId: 'aux-node',
    currentVersion: 'v0.3.1',
    updateAvailable: true,
    canSelfUpdate: true,
    state: 'idle',
  });
  const queuedHub = makeNode({
    machineId: 'hub-node',
    kind: 'hub',
    isPrimaryHub: true,
    currentVersion: 'v0.3.1',
    updateAvailable: true,
    canSelfUpdate: true,
    state: 'idle',
  });
  const activeFleet: FleetUpdateStatusResponse = {
    ...browserOnlyFleet,
    nodes: [queuedHub, queuedRunner],
    fleetJob: activeJob,
  };
  const activeSummary = summarizeFleetUpdates(activeFleet, null);
  assert.equal(activeSummary.fleetJobActive, true);
  assert.equal(activeSummary.canApplyAllFleet, false);
  assert.deepEqual(resolveNodeRowDisplay(queuedRunner, activeSummary, activeJob), {
    kind: 'queued',
    label: '等待调度',
  });
  assert.deepEqual(resolveNodeRowDisplay(queuedHub, activeSummary, activeJob), {
    kind: 'queued',
    label: '等待节点完成后更新',
  });

  // 4) Desktop pending retry race: stale pre-submit `failed` must never clear polling during inFlight or before newer updatedAt.
  const failedBeforeRetry = makeDesktop({ state: 'failed', updatedAt: 1000 });
  const desktopPendingSummary = summarizeFleetUpdates(browserOnlyFleet, failedBeforeRetry, { desktopPending: true });
  assert.equal(desktopPendingSummary.desktopActive, true);
  assert.deepEqual(
    resolveDesktopRowDisplay(failedBeforeRetry, desktopPendingSummary, { pending: true }),
    { kind: 'active', label: '准备中…' },
  );
  assert.equal(
    shouldClearDesktopPending(
      { inFlight: true, awaitingTransition: false, baselineUpdatedAt: 1000 },
      failedBeforeRetry,
      desktopPendingSummary,
    ),
    false,
  );
  assert.equal(
    shouldClearDesktopPending(
      { inFlight: false, awaitingTransition: true, baselineUpdatedAt: 1000 },
      failedBeforeRetry,
      desktopPendingSummary,
    ),
    false,
  );
  assert.equal(
    shouldClearDesktopPending(
      { inFlight: false, awaitingTransition: true, baselineUpdatedAt: 1000 },
      makeDesktop({ state: 'failed', updatedAt: 2000 }),
      desktopPendingSummary,
    ),
    true,
  );
  assert.equal(
    shouldClearDesktopPending(
      { inFlight: false, awaitingTransition: true, baselineUpdatedAt: 1000 },
      makeDesktop({ state: 'downloading', updatedAt: 2000 }),
      desktopPendingSummary,
    ),
    true,
  );

  // 5) Unknown currentVersion on `.app`-managed Runner must NEVER display 已是最新 or claim fleet is all up to date.
  const unknownAppRunner = makeNode({
    machineId: 'mac-unknown',
    os: 'darwin',
    arch: 'arm64',
    currentVersion: '',
    updateAvailable: false,
    canSelfUpdate: false,
    state: 'unsupported',
  });
  const devAppRunner = makeNode({
    machineId: 'mac-dev',
    os: 'darwin',
    arch: 'arm64',
    currentVersion: 'dev',
    updateAvailable: false,
    canSelfUpdate: false,
    state: 'unsupported',
  });
  const unknownFleet: FleetUpdateStatusResponse = {
    hubVersion: 'v0.4.0',
    hubOs: 'linux',
    hubArch: 'amd64',
    latest: release,
    config: { autoCheck: true, checkIntervalMinutes: 30, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: [
      makeNode({ machineId: 'hub-node', kind: 'hub', isPrimaryHub: true, currentVersion: 'v0.4.0', updateAvailable: false, state: 'up_to_date' }),
      unknownAppRunner,
      devAppRunner,
    ],
    fleetJob: null,
  };
  const unknownSummary = summarizeFleetUpdates(unknownFleet, null);
  assert.equal(unknownSummary.unknownVersionCount, 2);
  assert.deepEqual(resolveNodeRowDisplay(unknownAppRunner, unknownSummary, null), {
    kind: 'muted',
    label: '版本未知',
  });
  assert.deepEqual(resolveNodeRowDisplay(devAppRunner, unknownSummary, null), {
    kind: 'muted',
    label: '非发布版本',
  });
  const unknownSummaryMsg = describeFleetUpdateSummary(unknownSummary, null, false).text;
  assert.doesNotMatch(unknownSummaryMsg, /已是最新/);
  assert.match(unknownSummaryMsg, /2 台版本未知/);

  // 6) Single-target fleet job scope: only targeted node shows 等待调度; untargeted outdated runners show 待更新.
  const hubOnlyJob: FleetUpdateJobStatus = {
    id: 'upd_hub',
    target: 'hub',
    version: 'v0.4.0',
    state: 'downloading',
    startedAt: 1000,
    updatedAt: 2000,
  };
  const hubOnlySummary = summarizeFleetUpdates({ ...activeFleet, fleetJob: hubOnlyJob }, null);
  assert.deepEqual(resolveNodeRowDisplay(queuedHub, hubOnlySummary, hubOnlyJob), {
    kind: 'queued',
    label: '等待调度',
  });
  assert.deepEqual(resolveNodeRowDisplay(queuedRunner, hubOnlySummary, hubOnlyJob), {
    kind: 'muted',
    label: '待更新',
  });

  const singleMachineJob = {
    id: 'upd_m',
    target: 'machine' as const,
    machineId: 'aux-node',
    version: 'v0.4.0',
    state: 'checking' as const,
    startedAt: 1000,
    updatedAt: 2000,
  };
  const otherRunner = makeNode({
    machineId: 'aux-node-2',
    currentVersion: 'v0.3.1',
    updateAvailable: true,
    canSelfUpdate: true,
    state: 'idle',
  });
  const singleMachineSummary = summarizeFleetUpdates(
    { ...activeFleet, nodes: [queuedHub, queuedRunner, otherRunner], fleetJob: singleMachineJob },
    null,
  );
  assert.deepEqual(resolveNodeRowDisplay(queuedRunner, singleMachineSummary, singleMachineJob), {
    kind: 'queued',
    label: '等待调度',
  });
  assert.deepEqual(resolveNodeRowDisplay(otherRunner, singleMachineSummary, singleMachineJob), {
    kind: 'muted',
    label: '待更新',
  });
  assert.deepEqual(resolveNodeRowDisplay(queuedHub, singleMachineSummary, singleMachineJob), {
    kind: 'muted',
    label: '待更新',
  });

  // 7) P1 #7: Previously upgraded Runner carries stale targetVersion=v0.3.2 when latest advances to v0.4.0.
  const previouslyUpgraded = makeNode({
    machineId: 'aux-node',
    currentVersion: 'v0.3.2',
    targetVersion: 'v0.3.2',
    updateAvailable: true,
    state: 'succeeded',
  });
  assert.equal(resolveNodeDisplayTargetVersion(previouslyUpgraded, 'v0.4.0'), 'v0.4.0');

  // While actively updating, display the in-progress job's targetVersion.
  const activelyUpdating = makeNode({
    machineId: 'aux-node',
    currentVersion: 'v0.3.2',
    targetVersion: 'v0.3.9',
    updateAvailable: true,
    state: 'downloading',
  });
  assert.equal(resolveNodeDisplayTargetVersion(activelyUpdating, 'v0.4.0'), 'v0.3.9');

  // Up-to-date node shows no target arrow even if stale targetVersion exists.
  const upToDateWithStaleTarget = makeNode({
    machineId: 'aux-node',
    currentVersion: 'v0.4.0',
    targetVersion: 'v0.4.0',
    updateAvailable: false,
    state: 'succeeded',
  });
  assert.equal(resolveNodeDisplayTargetVersion(upToDateWithStaleTarget, 'v0.4.0'), '');
});

test('Session Rollover defaults, lossless precision round-trip (P1 #2), formatting, and validation bounds', () => {
  assert.deepEqual(DEFAULT_ROLLOVER_CONFIG, {
    enabled: true,
    minTokens: 300_000,
    maxTokens: 350_000,
    windowRatio: 0.4,
    maxWindowRatio: 0.75,
    minDeltaTokens: 80_000,
  });

  assert.equal(formatTokensK(300_000), '300K');
  assert.equal(formatTokensK(350_000), '350K');
  assert.equal(formatTokensK(80_000), '80K');
  assert.equal(formatRatioPct(0.4), '40%');
  assert.equal(formatRatioPct(0.75), '75%');

  const draft = rolloverConfigToDraft(DEFAULT_ROLLOVER_CONFIG);
  assert.deepEqual(draft, {
    enabled: true,
    minTokensK: '300',
    maxTokensK: '350',
    windowRatioPct: '40',
    maxWindowRatioPct: '75',
    minDeltaTokensK: '80',
  });

  const parsed = parseAndValidateRolloverDraft(draft);
  assert.equal(parsed.ok, true);
  if (parsed.ok) {
    assert.equal(isRolloverConfigEqual(parsed.value, DEFAULT_ROLLOVER_CONFIG), true);
    assert.equal(isRolloverDefault(parsed.value), true);
  }

  // P1 #2: High-precision non-round server values round-trip with ZERO drift and ZERO false dirty state.
  const highPrecisionServer = {
    enabled: false,
    minTokens: 300_049,
    maxTokens: 451_237,
    windowRatio: 0.4012,
    maxWindowRatio: 0.75345,
    minDeltaTokens: 81_234,
  };
  const exactDraft = rolloverConfigToDraft(highPrecisionServer);
  assert.deepEqual(exactDraft, {
    enabled: false,
    minTokensK: '300.049',
    maxTokensK: '451.237',
    windowRatioPct: '40.12',
    maxWindowRatioPct: '75.345',
    minDeltaTokensK: '81.234',
  });

  const exactRoundTrip = parseAndValidateRolloverDraft(exactDraft);
  assert.equal(exactRoundTrip.ok, true);
  if (exactRoundTrip.ok) {
    assert.deepEqual(exactRoundTrip.value, highPrecisionServer);
    assert.equal(isRolloverConfigEqual(exactRoundTrip.value, highPrecisionServer), true);
  }

  // Toggling only `enabled` preserves every threshold bit-for-bit.
  const toggledOnly = parseAndValidateRolloverDraft({ ...exactDraft, enabled: true });
  assert.equal(toggledOnly.ok, true);
  if (toggledOnly.ok) {
    assert.deepEqual(toggledOnly.value, { ...highPrecisionServer, enabled: true });
  }

  // P1 #12: Validation boundaries strictly match backend ValidateSessionRolloverConfig:
  // minTokens/maxTokens/minDeltaTokens in [0, 5000K], windowRatio in [5%, 95%], maxWindowRatio in [windowRatio, 98%].
  const lowerBound = parseAndValidateRolloverDraft({
    enabled: true,
    minTokensK: '0',
    maxTokensK: '0',
    windowRatioPct: '5',
    maxWindowRatioPct: '5',
    minDeltaTokensK: '0',
  });
  assert.equal(lowerBound.ok, true);
  if (lowerBound.ok) {
    assert.deepEqual(lowerBound.value, {
      enabled: true,
      minTokens: 0,
      maxTokens: 0,
      windowRatio: 0.05,
      maxWindowRatio: 0.05,
      minDeltaTokens: 0,
    });
  }
  const upperBound = parseAndValidateRolloverDraft({
    enabled: true,
    minTokensK: '5000',
    maxTokensK: '5000',
    windowRatioPct: '95',
    maxWindowRatioPct: '98',
    minDeltaTokensK: '5000',
  });
  assert.equal(upperBound.ok, true);
  if (upperBound.ok) {
    assert.deepEqual(upperBound.value, {
      enabled: true,
      minTokens: 5_000_000,
      maxTokens: 5_000_000,
      windowRatio: 0.95,
      maxWindowRatio: 0.98,
      minDeltaTokens: 5_000_000,
    });
  }

  // Validation error cases
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxTokensK: '250' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxWindowRatioPct: '30' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minTokensK: '-1' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxTokensK: '5001' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, windowRatioPct: '4' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, windowRatioPct: '96', maxWindowRatioPct: '98' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxWindowRatioPct: '99' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minDeltaTokensK: '-1' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minDeltaTokensK: '5001' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minTokensK: '' }).ok, false);
});

test('only an eligible local app Runner covers the desktop in a fleet update', () => {
  const local = makeNode({ machineId: 'mac-node', os: 'darwin', arch: 'arm64', appBundle: true });
  const desktop = makeDesktop();
  const fleet: FleetUpdateStatusResponse = {
    hubVersion: 'v0.4.0', hubOs: 'linux', hubArch: 'amd64', latest: makeRelease(),
    config: { autoCheck: true, checkIntervalMinutes: 30, repo: 'Hebi8/hebi8-Orbit', channel: 'stable' },
    nodes: [local], fleetJob: null,
  };
  const options = { localDesktopId: local.machineId };
  const shared = summarizeFleetUpdates(fleet, desktop, options);
  assert.equal(shared.desktopCoveredByRunner, true);
  assert.equal(shared.totalAvailableCount, 1);
  assert.equal(shared.totalOutdatedCount, 1);
  assert.equal(shared.canApplyAllFleet, true);
  assert.equal(shared.desktopCanApply, true);
  assert.equal(resolveDesktopRowDisplay(desktop, shared).label, '更新桌面端');
  assert.equal(resolveNodeRowDisplay(local, shared, null, local.machineId).label, '更新');
  const browser = summarizeFleetUpdates(fleet);
  assert.equal(browser.totalAvailableCount, 1);
  assert.equal(browser.canApplyAllFleet, true);
  assert.equal(resolveNodeRowDisplay({ ...local, state: 'failed' }, browser).label, '重试');
  for (const other of [
    makeDesktop({ localRunnerId: '' }), makeDesktop({ localRunnerId: 'other-mac' }),
    makeDesktop({ os: 'linux', arch: 'amd64' }), makeDesktop({ os: 'windows', arch: 'amd64' }),
  ]) {
    const separate = summarizeFleetUpdates(fleet, other, options);
    assert.equal(separate.desktopCoveredByRunner, false);
    assert.equal(separate.totalAvailableCount, 2);
  }
  for (const changed of [
    { appBundle: false }, { online: false }, { updateAvailable: false }, { canSelfUpdate: false },
    { isPrimaryHub: true, canSelfUpdate: false },
  ]) {
    const separate = summarizeFleetUpdates({ ...fleet, nodes: [{ ...local, ...changed }] }, desktop, options);
    assert.equal(separate.desktopCoveredByRunner, false);
    assert.equal(separate.desktopCanApply, true);
  }
  const unsupported = { ...local, arch: 'amd64', canSelfUpdate: false };
  assert.equal(resolveNodeRowDisplay(unsupported, shared, null, local.machineId).label, '待更新 · 不支持自更新');
  for (const state of ['downloading', 'verifying', 'installing', 'restarting'] as const) {
    const runnerBusy = summarizeFleetUpdates({ ...fleet, nodes: [{ ...local, state, online: state !== 'restarting' }] }, desktop, options);
    assert.equal(runnerBusy.desktopCanApply, false);
    assert.equal(resolveDesktopRowDisplay(desktop, runnerBusy).kind, 'active');
    const desktopBusy = summarizeFleetUpdates(fleet, makeDesktop({ state }), options);
    assert.equal(resolveNodeRowDisplay(local, desktopBusy, null, local.machineId).kind, 'active');
    assert.equal(resolveNodeRowDisplay(local, desktopBusy, null, 'other-mac').kind, 'actionable');
  }
});
