import type {
  DesktopUpdateStatus,
  FleetUpdateJobStatus,
  FleetUpdateStatusResponse,
  MachineView,
  NodeUpdateState,
  NodeUpdateStatus,
  ReleaseInfo,
} from '../../generated/protocol';
import type { SessionRolloverConfig } from '../../lib/api';

export type SettingsSectionId = 'general' | 'network' | 'machines' | 'session' | 'updates';

export interface SettingsSectionMeta {
  id: SettingsSectionId;
  label: string;
  shortLabel: string;
  description: string;
}

export const SETTINGS_SECTIONS: readonly SettingsSectionMeta[] = [
  { id: 'general', label: '常规与外观', shortLabel: '常规', description: '工作区名称、外观主题与登录状态' },
  { id: 'network', label: '网络与主控', shortLabel: '网络', description: '主控顺位、外部接入、发现网络与客户端设备' },
  { id: 'machines', label: '机器与 Agent', shortLabel: '机器', description: '执行主机、Agent 配置与目录白名单' },
  { id: 'session', label: '会话与连续性', shortLabel: '会话', description: '自动节点切换与推理过程展示' },
  { id: 'updates', label: '版本与更新', shortLabel: '更新', description: '全网设备版本、桌面端更新与本机核心' },
];

export function resolveInitialSettingsSection(
  initialMachineId?: string,
  machines?: readonly Pick<MachineView, 'machineId'>[],
): SettingsSectionId {
  const id = initialMachineId?.trim() || '';
  if (!id) return 'general';
  if (machines && !machines.some((m) => m.machineId === id)) {
    return 'general';
  }
  return 'machines';
}

export function resolveExpandedMachineOnInit(
  machines: readonly Pick<MachineView, 'machineId' | 'status'>[],
  initialMachineId?: string,
): string {
  if (initialMachineId && machines.some((m) => m.machineId === initialMachineId)) {
    return initialMachineId;
  }
  const first = machines.find((m) => m.status === 'online') ?? machines[0];
  return first?.machineId ?? '';
}

export interface MachineDeepLinkResult {
  shouldActivateMachinesSection: boolean;
  nextExpandedMachine: string | null;
  nextConsumedId: string | null;
  shouldClearUrlParam: boolean;
}

/**
 * Computes whether a newly arrived `initialMachineId` prop should switch Settings to the
 * `machines` section and expand the target machine card.
 * - Only activates `machines` when the target machine exists and has not been consumed yet.
 * - Immediately marks missing/deleted machine IDs as consumed and requests clearing `?machine=`
 *   so subsequent `boot.machines` updates never bounce the user back to `machines`.
 */
export function resolveMachineDeepLinkTransition(params: {
  initialMachineId?: string;
  consumedInitialId: string | null;
  machines: readonly Pick<MachineView, 'machineId'>[];
}): MachineDeepLinkResult {
  const id = params.initialMachineId?.trim() || '';
  if (!id) {
    return {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: null,
      shouldClearUrlParam: false,
    };
  }
  if (params.consumedInitialId === id) {
    return {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: id,
      shouldClearUrlParam: false,
    };
  }
  const exists = params.machines.some((m) => m.machineId === id);
  if (!exists) {
    return {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: id,
      shouldClearUrlParam: true,
    };
  }
  return {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: id,
    nextConsumedId: id,
    shouldClearUrlParam: false,
  };
}

// ---------- Fleet & Desktop Updates helpers ----------

const SEMVER_RE = /^v?(\d+)\.(\d+)\.(\d+)(?:[-+]([0-9A-Za-z.-]+))?$/;
const SHA256_RE = /^[0-9a-fA-F]{64}$/;

/** Mirrors `internal/updater/updater.go:CompareVersion`. */
export function hasKnownSemverVersion(v?: string | null): boolean {
  return SEMVER_RE.test((v ?? '').trim());
}

export function compareSemver(a?: string | null, b?: string | null): number {
  const x = (a ?? '').trim().match(SEMVER_RE);
  const y = (b ?? '').trim().match(SEMVER_RE);
  if (!x || !y) return 0;
  for (let i = 1; i <= 3; i += 1) {
    const m = Number.parseInt(x[i], 10);
    const n = Number.parseInt(y[i], 10);
    if (m < n) return -1;
    if (m > n) return 1;
  }
  const px = x[4] ?? '';
  const py = y[4] ?? '';
  if (px === py) return 0;
  if (!px) return 1;
  if (!py) return -1;
  return px < py ? -1 : 1;
}

export function formatVersionTag(v?: string | null): string {
  const trimmed = (v ?? '').trim();
  if (!trimmed) return '未知';
  if (/^v\d/i.test(trimmed)) return trimmed;
  if (SEMVER_RE.test(trimmed)) return `v${trimmed}`;
  return trimmed;
}

export function isUpdateStateActive(state?: NodeUpdateState | null): boolean {
  return (
    state === 'checking' ||
    state === 'downloading' ||
    state === 'verifying' ||
    state === 'installing' ||
    state === 'restarting'
  );
}

export function formatUpdateStateLabel(state: NodeUpdateState): string {
  switch (state) {
    case 'checking':
      return '检查中…';
    case 'downloading':
      return '下载中…';
    case 'verifying':
      return '校验中…';
    case 'installing':
      return '安装中…';
    case 'restarting':
      return '重启中…';
    case 'succeeded':
      return '已更新';
    case 'partial':
      return '部分完成';
    case 'failed':
      return '更新失败';
    case 'up_to_date':
      return '已是最新';
    case 'unsupported':
      return '不支持自动更新';
    default:
      return '待更新';
  }
}

export function isAppBundleManagedNode(node: Pick<NodeUpdateStatus, 'appBundle'>): boolean {
  return node.appBundle === true;
}

export interface MatchedDesktopAsset {
  version: string;
  assetName: string;
  assetUrl: string;
  sha256: string;
  size: number;
}

/**
 * Matches the desktop release asset expected by `desktop/updater.go`:
 * - darwin/arm64 -> `h8o-client-${ver}-darwin-arm64.zip`
 * - linux/amd64  -> `h8o-client-${ver}-linux-amd64.tar.gz`
 * - windows/amd64 -> `h8o-client-${ver}-windows-amd64.zip`
 */
export function matchDesktopReleaseAsset(
  latest: ReleaseInfo | null | undefined,
  desktop: Pick<DesktopUpdateStatus, 'os' | 'arch'> | null | undefined,
): MatchedDesktopAsset | null {
  if (!latest || latest.error || !desktop) return null;
  const os = (desktop.os ?? '').trim().toLowerCase();
  const arch = (desktop.arch ?? '').trim().toLowerCase();
  let ext = '';
  if (os === 'darwin' && arch === 'arm64') ext = '.zip';
  else if (os === 'linux' && arch === 'amd64') ext = '.tar.gz';
  else if (os === 'windows' && arch === 'amd64') ext = '.zip';
  else return null;

  const versions = Array.from(
    new Set([latest.tag?.trim(), latest.version?.trim()].filter((v): v is string => Boolean(v))),
  );
  const assets = latest.assets ?? [];

  for (const ver of versions) {
    const expectedName = `h8o-client-${ver}-${os}-${arch}${ext}`;
    const found = assets.find((a) => a.name === expectedName);
    if (found && found.url && found.sha256 && SHA256_RE.test(found.sha256.trim())) {
      return {
        version: ver,
        assetName: found.name,
        assetUrl: found.url,
        sha256: found.sha256.trim(),
        size: found.size,
      };
    }
  }
  return null;
}

export function sortFleetUpdateNodes(nodes: readonly NodeUpdateStatus[]): NodeUpdateStatus[] {
  return [...nodes].sort((a, b) => {
    if (a.isPrimaryHub !== b.isPrimaryHub) return a.isPrimaryHub ? -1 : 1;
    if (a.online !== b.online) return a.online ? -1 : 1;
    if (a.updateAvailable !== b.updateAvailable) return a.updateAvailable ? -1 : 1;
    return (a.displayName || a.machineId).localeCompare(b.displayName || b.machineId);
  });
}

/**
 * Resolves the target version shown next to `currentVersion` for a fleet node.
 * - Active in-progress updates display the job's `node.targetVersion` (falling back to `latestTag`).
 * - Idle / newly outdated nodes display `latestTag` so displayed target strictly matches what the
 *   update button submits (never stale `targetVersion` left over from a previous upgrade).
 */
export function resolveNodeDisplayTargetVersion(
  node: Pick<NodeUpdateStatus, 'state' | 'targetVersion' | 'updateAvailable'>,
  latestTag: string,
): string {
  if (isUpdateStateActive(node.state)) {
    return (node.targetVersion || latestTag || '').trim();
  }
  if (node.updateAvailable) {
    return latestTag.trim();
  }
  return '';
}

export interface DesktopUpdatePendingState {
  inFlight: boolean;
  awaitingTransition: boolean;
  baselineUpdatedAt: number;
}

/**
 * Determines whether a pending desktop update polling guard can be released safely.
 * Never clears while the POST request itself is still `inFlight` or when observing a stale
 * pre-submit terminal status (`updatedAt <= baselineUpdatedAt`).
 */
export function shouldClearDesktopPending(
  pending: DesktopUpdatePendingState | null,
  desktop: Pick<DesktopUpdateStatus, 'state' | 'updatedAt'> | null | undefined,
  summary: Pick<FleetUpdatesSummary, 'hasCheckedRelease' | 'desktopUpdateAvailable'>,
): boolean {
  if (!pending || pending.inFlight || !pending.awaitingTransition) return false;
  if (!desktop) return false;
  if (isUpdateStateActive(desktop.state)) return true;
  const isNewer = typeof desktop.updatedAt === 'number' && desktop.updatedAt > pending.baselineUpdatedAt;
  if (
    isNewer &&
    (desktop.state === 'succeeded' ||
      desktop.state === 'failed' ||
      desktop.state === 'up_to_date' ||
      desktop.state === 'unsupported')
  ) {
    return true;
  }
  if (desktop.state === 'idle' && summary.hasCheckedRelease && !summary.desktopUpdateAvailable) {
    return true;
  }
  return false;
}

export interface FleetUpdatesSummary {
  latestTag: string;
  hasCheckedRelease: boolean;
  hasReleaseError: boolean;
  fleetJobActive: boolean;
  desktopActive: boolean;
  localDesktopId?: string;
  desktopCoveredByRunner: boolean;
  localBundleRunnerActive: boolean;
  anyActive: boolean;
  updatableFleetNodes: NodeUpdateStatus[];
  updatableNonPrimaryCount: number;
  updatablePrimaryHub: boolean;
  bundleManagedUpdatableCount: number;
  outdatedOfflineCount: number;
  outdatedUnsupportedCount: number;
  unknownVersionCount: number;
  totalOutdatedCount: number;
  desktopUpdateAvailable: boolean;
  desktopMatchedAsset: MatchedDesktopAsset | null;
  desktopCanApply: boolean;
  totalAvailableCount: number;
  hasAnyUpdate: boolean;
  canApplyAllFleet: boolean;
}

export function checkedReleaseTag(latest?: ReleaseInfo | null): string {
  return latest && !latest.error ? (latest.tag || latest.version || '').trim() : '';
}

export function summarizeFleetUpdates(
  fleet?: FleetUpdateStatusResponse | null,
  desktop?: DesktopUpdateStatus | null,
  options?: { desktopPending?: boolean; localDesktopId?: string },
): FleetUpdatesSummary {
  const latest = fleet?.latest ?? null;
  const hasReleaseError = Boolean(latest?.error);
  const latestTag = checkedReleaseTag(latest);
  const hasCheckedRelease = Boolean(latestTag);
  const nodes = fleet?.nodes ?? [];

  const fleetJobActive = isUpdateStateActive(fleet?.fleetJob?.state);
  const desktopActive = Boolean(options?.desktopPending) || isUpdateStateActive(desktop?.state);
  const anyNodeActive = nodes.some((n) => isUpdateStateActive(n.state));
  const anyActive = fleetJobActive || desktopActive || anyNodeActive;

  const updatableFleetNodes = hasCheckedRelease
    ? nodes.filter((n) => n.online && n.updateAvailable && n.canSelfUpdate)
    : [];
  const updatableNonPrimaryCount = updatableFleetNodes.filter((n) => !n.isPrimaryHub).length;
  const updatablePrimaryHub = updatableFleetNodes.some((n) => n.isPrimaryHub);

  // An explicit empty native ID denotes a viewer, even if an old browser pairing is cached.
  const localDesktopId = desktop?.os === 'darwin' ? desktop.localRunnerId ?? options?.localDesktopId : undefined;
  const localRunner = localDesktopId
    ? nodes.find((n) => !n.isPrimaryHub && n.machineId === localDesktopId && isAppBundleManagedNode(n))
    : undefined;
  const desktopCoveredByRunner = !!localRunner && updatableFleetNodes.includes(localRunner);
  const localBundleRunnerActive = !!localRunner && (isUpdateStateActive(localRunner.state) ||
    (fleetJobActive && desktopCoveredByRunner && isNodeTargetedByFleetJob(localRunner, fleet?.fleetJob)));

  const bundleManagedUpdatableCount = hasCheckedRelease
    ? nodes.filter((n) => n.isPrimaryHub && n.updateAvailable && !n.canSelfUpdate && isAppBundleManagedNode(n)).length
    : 0;
  const outdatedOfflineCount = hasCheckedRelease
    ? nodes.filter((n) => n.updateAvailable && !n.online).length
    : 0;
  const outdatedUnsupportedCount = hasCheckedRelease
    ? nodes.filter((n) => n.updateAvailable && n.online && !n.canSelfUpdate && !(n.isPrimaryHub && isAppBundleManagedNode(n))).length
    : 0;

  const desktopUpdateAvailable = Boolean(
    desktop && hasCheckedRelease && compareSemver(desktop.currentVersion, latestTag) < 0,
  );
  const desktopMatchedAsset = matchDesktopReleaseAsset(latest, desktop);
  const desktopCanApply = Boolean(
    desktop &&
      desktop.canSelfUpdate &&
      desktopUpdateAvailable &&
      desktopMatchedAsset &&
      !desktopActive && !localBundleRunnerActive,
  );

  const unknownNodeCount = hasCheckedRelease
    ? nodes.filter((n) => !n.updateAvailable && !hasKnownSemverVersion(n.currentVersion)).length
    : 0;
  const desktopVersionUnknown = Boolean(
    desktop && hasCheckedRelease && !desktopUpdateAvailable && !hasKnownSemverVersion(desktop.currentVersion),
  );
  const unknownVersionCount = unknownNodeCount + (desktopVersionUnknown ? 1 : 0);

  const totalActionableDesktop = !desktopCoveredByRunner && desktopUpdateAvailable && desktop?.canSelfUpdate && desktopMatchedAsset ? 1 : 0;
  const totalAvailableCount = updatableFleetNodes.length + totalActionableDesktop;
  const outdatedFleetCount = hasCheckedRelease ? nodes.filter((n) => n.updateAvailable).length : 0;
  const totalOutdatedCount = outdatedFleetCount + (desktopUpdateAvailable && !desktopCoveredByRunner ? 1 : 0);

  return {
    latestTag,
    hasCheckedRelease,
    hasReleaseError,
    fleetJobActive,
    desktopActive,
    localDesktopId,
    desktopCoveredByRunner,
    localBundleRunnerActive,
    anyActive,
    updatableFleetNodes,
    updatableNonPrimaryCount,
    updatablePrimaryHub,
    bundleManagedUpdatableCount,
    outdatedOfflineCount,
    outdatedUnsupportedCount,
    unknownVersionCount,
    totalOutdatedCount,
    desktopUpdateAvailable,
    desktopMatchedAsset,
    desktopCanApply,
    totalAvailableCount,
    hasAnyUpdate: totalAvailableCount > 0 || bundleManagedUpdatableCount > 0,
    canApplyAllFleet: Boolean(
      !anyActive && hasCheckedRelease && (updatableFleetNodes.length > 0 || desktopCanApply),
    ),
  };
}

export type FleetSummaryMessage = {
  tone: 'default' | 'muted' | 'faint' | 'warn';
  text: string;
};

/**
 * Produces an accurate, non-misleading summary line for the Updates header card.
 * Never reports "all up to date" when release has not been checked or when any `.app`-managed,
 * offline, unsupported, or unknown-version device cannot be verified against `latestTag`.
 */
export function describeFleetUpdateSummary(
  summary: FleetUpdatesSummary,
  releaseError?: string | null,
  showDesktopRow = false,
): FleetSummaryMessage {
  if (summary.hasReleaseError) {
    return { tone: 'warn', text: releaseError || '获取最新版本失败' };
  }
  if (summary.anyActive) {
    if (summary.desktopActive && !summary.fleetJobActive) return { tone: 'muted', text: '正在更新本机桌面端' };
    return { tone: 'muted', text: '正在执行更新（先更新非主控节点 → 最后更新主控 Hub）' };
  }
  if (!summary.hasCheckedRelease) {
    return { tone: 'faint', text: '点击右上角「检查更新」拉取最新 GitHub Release' };
  }

  const ver = formatVersionTag(summary.latestTag);
  const extras: string[] = [];
  if (summary.bundleManagedUpdatableCount > 0 && !showDesktopRow) {
    extras.push(`${summary.bundleManagedUpdatableCount} 台由各自的 Mac 桌面端更新`);
  }
  if (summary.outdatedOfflineCount > 0) {
    extras.push(`${summary.outdatedOfflineCount} 台离线待更新`);
  }
  if (summary.outdatedUnsupportedCount > 0) {
    extras.push(`${summary.outdatedUnsupportedCount} 台不支持自动更新`);
  }
  if (summary.unknownVersionCount > 0) {
    extras.push(`${summary.unknownVersionCount} 台版本未知`);
  }

  if (summary.totalAvailableCount > 0) {
    const extraText = extras.length > 0 ? `（另 ${extras.join('，')}）` : '';
    return {
      tone: 'default',
      text: `全网共 ${summary.totalAvailableCount} 台设备可一键更新至 ${ver}${extraText}`,
    };
  }

  if (summary.totalOutdatedCount > 0) {
    const reasons: string[] = [];
    if (summary.bundleManagedUpdatableCount > 0) {
      reasons.push(`${summary.bundleManagedUpdatableCount} 台由各自的 Mac 桌面端更新`);
    }
    if (summary.desktopUpdateAvailable && !summary.desktopCanApply) {
      reasons.push('本机桌面端暂无可用安装包');
    }
    if (summary.outdatedOfflineCount > 0) {
      reasons.push(`${summary.outdatedOfflineCount} 台离线待更新`);
    }
    if (summary.outdatedUnsupportedCount > 0) {
      reasons.push(`${summary.outdatedUnsupportedCount} 台不支持自动更新`);
    }
    if (summary.unknownVersionCount > 0) {
      reasons.push(`${summary.unknownVersionCount} 台版本未知`);
    }
    return {
      tone: 'muted',
      text: `有新版本 ${ver}：${reasons.join(' · ') || `${summary.totalOutdatedCount} 台设备待更新`}`,
    };
  }

  if (summary.unknownVersionCount > 0) {
    return {
      tone: 'muted',
      text: `暂无可一键更新的设备（${summary.unknownVersionCount} 台版本未知）`,
    };
  }

  return { tone: 'muted', text: '全网设备均已是最新版本' };
}

export type UpdateRowDisplay =
  | { kind: 'active'; label: string }
  | { kind: 'actionable'; label: string; failed: boolean }
  | { kind: 'queued'; label: string }
  | { kind: 'failed'; label: string }
  | { kind: 'succeeded'; label: string }
  | { kind: 'up_to_date'; label: string }
  | { kind: 'muted'; label: string; title?: string };

export function resolveDesktopRowDisplay(
  desktop: DesktopUpdateStatus | null | undefined,
  summary: FleetUpdatesSummary,
  options?: { loading?: boolean; pending?: boolean },
): UpdateRowDisplay {
  if (!desktop) {
    return { kind: 'muted', label: options?.loading ? '读取中…' : '状态未知' };
  }
  if (isUpdateStateActive(desktop.state)) {
    return { kind: 'active', label: formatUpdateStateLabel(desktop.state) };
  }
  if (options?.pending) {
    return { kind: 'active', label: '准备中…' };
  }
  if (summary.localBundleRunnerActive) {
    return { kind: 'active', label: '随本机节点更新中…' };
  }
  if (!summary.hasCheckedRelease) {
    if (desktop.state === 'failed') return { kind: 'failed', label: '更新失败' };
    return { kind: 'muted', label: '未检查版本' };
  }
  if (summary.desktopCanApply) {
    return {
      kind: 'actionable',
      label: desktop.state === 'failed' ? '重试桌面端' : '更新桌面端',
      failed: desktop.state === 'failed',
    };
  }
  if (desktop.state === 'failed') {
    return { kind: 'failed', label: '更新失败' };
  }
  if (summary.desktopUpdateAvailable) {
    if (!desktop.canSelfUpdate) {
      return { kind: 'muted', label: '待更新 · 不支持自更新' };
    }
    return { kind: 'muted', label: '暂无对应安装包' };
  }
  if (!hasKnownSemverVersion(desktop.currentVersion)) {
    return { kind: 'muted', label: desktop.currentVersion?.trim() ? '非发布版本' : '版本未知' };
  }
  if (desktop.state === 'succeeded') {
    return { kind: 'succeeded', label: '已更新' };
  }
  return { kind: 'up_to_date', label: '已是最新' };
}

function isNodeTargetedByFleetJob(
  node: Pick<NodeUpdateStatus, 'machineId' | 'isPrimaryHub'>,
  fleetJob?: FleetUpdateJobStatus | null,
): boolean {
  if (!fleetJob) return false;
  if (fleetJob.machineIds?.length) return fleetJob.machineIds.includes(node.machineId);
  if (fleetJob.target === 'all') return true;
  if (fleetJob.target === 'hub') return node.isPrimaryHub;
  if (fleetJob.target === 'machine') {
    return Boolean(fleetJob.machineId && fleetJob.machineId === node.machineId);
  }
  return false;
}

export function resolveNodeRowDisplay(
  node: NodeUpdateStatus,
  summary: FleetUpdatesSummary,
  fleetJob?: FleetUpdateJobStatus | null,
  localDesktopId = summary.localDesktopId,
): UpdateRowDisplay {
  if (isUpdateStateActive(node.state)) {
    return { kind: 'active', label: formatUpdateStateLabel(node.state) };
  }
  if (!node.online) {
    if (summary.hasCheckedRelease && node.updateAvailable) {
      return { kind: 'muted', label: '离线 · 待更新' };
    }
    return { kind: 'muted', label: '离线' };
  }
  const hasKnownVersion = hasKnownSemverVersion(node.currentVersion);
  const unknownVersionLabel = node.currentVersion?.trim() ? '非发布版本' : '版本未知';

  if (node.isPrimaryHub && !node.canSelfUpdate && isAppBundleManagedNode(node)) {
    if (!summary.hasCheckedRelease) {
      return { kind: 'muted', label: '未检查版本' };
    }
    if (node.updateAvailable) {
      return { kind: 'muted', label: node.machineId === localDesktopId ? '随本机桌面端更新' : '由该 Mac 桌面端自更新' };
    }
    if (!hasKnownVersion) {
      return { kind: 'muted', label: unknownVersionLabel };
    }
    return { kind: 'up_to_date', label: '已是最新' };
  }
  if (!node.canSelfUpdate) {
    if (summary.hasCheckedRelease && node.updateAvailable) {
      return { kind: 'muted', label: '待更新 · 不支持自更新' };
    }
    if (!hasKnownVersion) {
      return { kind: 'muted', label: unknownVersionLabel };
    }
    if (!summary.hasCheckedRelease) {
      return { kind: 'muted', label: '不支持自更新' };
    }
    return { kind: 'up_to_date', label: '已是最新' };
  }
  if (!summary.hasCheckedRelease) {
    if (node.state === 'failed') return { kind: 'failed', label: '更新失败' };
    return { kind: 'muted', label: '未检查版本' };
  }
  if (node.updateAvailable) {
    if (summary.desktopActive && !node.isPrimaryHub && node.machineId === localDesktopId && isAppBundleManagedNode(node)) {
      return { kind: 'active', label: '随桌面端更新中…' };
    }
    if (summary.fleetJobActive) {
      if (node.state === 'failed') return { kind: 'failed', label: '更新失败' };
      if (isNodeTargetedByFleetJob(node, fleetJob)) {
        const label =
          fleetJob?.target === 'all' && node.isPrimaryHub ? '等待节点完成后更新' : '等待调度';
        return { kind: 'queued', label };
      }
      return { kind: 'muted', label: '待更新' };
    }
    return {
      kind: 'actionable',
      label: node.state === 'failed' ? '重试' : '更新',
      failed: node.state === 'failed',
    };
  }
  if (node.state === 'failed') {
    return { kind: 'failed', label: '更新失败' };
  }
  if (!hasKnownVersion) {
    return { kind: 'muted', label: unknownVersionLabel };
  }
  if (node.state === 'succeeded') {
    return { kind: 'succeeded', label: '已更新' };
  }
  return { kind: 'up_to_date', label: '已是最新' };
}

export function formatReleaseDate(iso?: string | null): string {
  const raw = (iso ?? '').trim();
  if (!raw) return '';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  return `${y}-${m}-${day}`;
}

export function isSafeReleaseUrl(raw?: string | null): boolean {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) return false;
  try {
    const u = new URL(trimmed);
    return u.protocol === 'https:' && !u.username && !u.password;
  } catch {
    return false;
  }
}

export const UPDATE_CHECK_INTERVAL_OPTIONS: readonly { minutes: number; label: string }[] = [
  { minutes: 15, label: '每 15 分钟' },
  { minutes: 30, label: '每 30 分钟' },
  { minutes: 60, label: '每 1 小时' },
  { minutes: 360, label: '每 6 小时' },
];

// ---------- Session Rollover Settings helpers ----------

export const DEFAULT_ROLLOVER_CONFIG: SessionRolloverConfig = {
  enabled: true,
  minTokens: 300_000,
  maxTokens: 350_000,
  windowRatio: 0.4,
  maxWindowRatio: 0.75,
  minDeltaTokens: 80_000,
};

export interface RolloverFormDraft {
  enabled: boolean;
  minTokensK: string;
  maxTokensK: string;
  windowRatioPct: string;
  maxWindowRatioPct: string;
  minDeltaTokensK: string;
}

/** Lossless decimal string for token counts displayed in K (up to 3 decimals = exact integer tokens). */
function formatExactTokensKInput(tokens: number): string {
  if (!Number.isFinite(tokens)) return '';
  return String(Number((tokens / 1000).toFixed(3)));
}

/** Lossless decimal string for ratios displayed in % without IEEE-754 float noise. */
function formatExactPercentInput(ratio: number): string {
  if (!Number.isFinite(ratio)) return '';
  return String(Number((ratio * 100).toPrecision(12)));
}

function formatAbbrevNumber(n: number, maxDecimals = 1): string {
  return String(Number(n.toFixed(maxDecimals)));
}

/** Read-only compact hint label (e.g. `300K`). Never used to serialize editable draft state. */
export function formatTokensK(tokens: number): string {
  if (!Number.isFinite(tokens) || tokens <= 0) return '0K';
  return `${formatAbbrevNumber(tokens / 1000, 1)}K`;
}

/** Read-only compact hint label (e.g. `40%`). Never used to serialize editable draft state. */
export function formatRatioPct(ratio: number): string {
  if (!Number.isFinite(ratio) || ratio <= 0) return '0%';
  return `${formatAbbrevNumber(ratio * 100, 1)}%`;
}

export function rolloverConfigToDraft(cfg: SessionRolloverConfig): RolloverFormDraft {
  return {
    enabled: Boolean(cfg.enabled),
    minTokensK: formatExactTokensKInput(cfg.minTokens),
    maxTokensK: formatExactTokensKInput(cfg.maxTokens),
    windowRatioPct: formatExactPercentInput(cfg.windowRatio),
    maxWindowRatioPct: formatExactPercentInput(cfg.maxWindowRatio),
    minDeltaTokensK: formatExactTokensKInput(cfg.minDeltaTokens),
  };
}

export type RolloverParseResult =
  | { ok: true; value: SessionRolloverConfig }
  | { ok: false; error: string };

function parsePositiveField(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const n = Number(trimmed);
  if (!Number.isFinite(n)) return null;
  return n;
}

export function parseAndValidateRolloverDraft(draft: RolloverFormDraft): RolloverParseResult {
  const minK = parsePositiveField(draft.minTokensK);
  const maxK = parsePositiveField(draft.maxTokensK);
  const minRatioPct = parsePositiveField(draft.windowRatioPct);
  const maxRatioPct = parsePositiveField(draft.maxWindowRatioPct);
  const deltaK = parsePositiveField(draft.minDeltaTokensK);

  if (minK === null || minK < 0 || minK > 5000) {
    return { ok: false, error: '最小切换阈值需在 0K – 5000K 之间' };
  }
  if (maxK === null || maxK < 0 || maxK > 5000) {
    return { ok: false, error: '强制切换上限需在 0K – 5000K 之间' };
  }
  if (maxK < minK) {
    return { ok: false, error: '强制切换上限不能小于最小切换阈值' };
  }
  if (minRatioPct === null || minRatioPct < 5 || minRatioPct > 95) {
    return { ok: false, error: '最小窗口占比需在 5% – 95% 之间' };
  }
  if (maxRatioPct === null || maxRatioPct < 5 || maxRatioPct > 98) {
    return { ok: false, error: '强制窗口占比需在 5% – 98% 之间' };
  }
  if (maxRatioPct < minRatioPct) {
    return { ok: false, error: '强制窗口占比不能小于最小窗口占比' };
  }
  if (deltaK === null || deltaK < 0 || deltaK > 5000) {
    return { ok: false, error: '最小增量间隔需在 0K – 5000K 之间' };
  }

  return {
    ok: true,
    value: {
      enabled: Boolean(draft.enabled),
      minTokens: Math.round(minK * 1000),
      maxTokens: Math.round(maxK * 1000),
      windowRatio: Number((minRatioPct / 100).toPrecision(12)),
      maxWindowRatio: Number((maxRatioPct / 100).toPrecision(12)),
      minDeltaTokens: Math.round(deltaK * 1000),
    },
  };
}

export function isRolloverConfigEqual(a: SessionRolloverConfig, b: SessionRolloverConfig): boolean {
  return (
    a.enabled === b.enabled &&
    a.minTokens === b.minTokens &&
    a.maxTokens === b.maxTokens &&
    Math.abs(a.windowRatio - b.windowRatio) < 1e-9 &&
    Math.abs(a.maxWindowRatio - b.maxWindowRatio) < 1e-9 &&
    a.minDeltaTokens === b.minDeltaTokens
  );
}

export function isRolloverDefault(cfg: SessionRolloverConfig): boolean {
  return isRolloverConfigEqual(cfg, DEFAULT_ROLLOVER_CONFIG);
}
