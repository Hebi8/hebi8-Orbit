import { useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  ArrowUpRight,
  Check,
  ChevronDown,
  ChevronRight,
  CircleAlert,
  Copy,
  Download,
  RefreshCw,
  Terminal,
} from 'lucide-react';
import { WorkbenchIcon } from '../../components/WorkbenchIcon';
import type {
  BootstrapResponse,
  DesktopUpdateStatus,
  FleetUpdateStatusResponse,
  NodeUpdateStatus,
  UpdateConfig,
} from '../../generated/protocol';
import { DeviceRoleIcon } from '../../components/DeviceRoleIcon';
import { Md } from '../../components/Md';
import { StatusMark } from '../../components/StatusMark';
import { api, errMsg } from '../../lib/api';
import { cleanMachineName, relTime } from '../../lib/format';
import type { LocalCoreHelperStatus } from '../../lib/v41';
import { toast } from '../../store/useWorkbenchStore';
import {
  UPDATE_CHECK_INTERVAL_OPTIONS,
  describeFleetUpdateSummary,
  formatReleaseDate,
  formatUpdateStateLabel,
  formatVersionTag,
  isSafeReleaseUrl,
  isUpdateStateActive,
  resolveDesktopRowDisplay,
  resolveNodeDisplayTargetVersion,
  resolveNodeRowDisplay,
  sortFleetUpdateNodes,
  summarizeFleetUpdates,
  type DesktopUpdatePendingState,
} from './settingsHelpers';

export interface SettingsUpdatesSectionProps {
  boot: BootstrapResponse;
  fleet?: FleetUpdateStatusResponse;
  fleetLoading: boolean;
  fleetError: unknown;
  desktop?: DesktopUpdateStatus;
  desktopLoading: boolean;
  desktopPending: DesktopUpdatePendingState | null;
  onDesktopPendingChange: (pending: DesktopUpdatePendingState | null) => void;
  localCore?: LocalCoreHelperStatus;
  inDesktop: boolean;
  hasDesktopHelper: boolean;
  actualHubMachineId: string;
  effectiveLocalId: string;
  onCopyValue: (val: string, label: string) => void;
}

export function SettingsUpdatesSection({
  boot,
  fleet,
  fleetLoading,
  fleetError,
  desktop,
  desktopLoading,
  desktopPending,
  onDesktopPendingChange,
  localCore,
  inDesktop,
  hasDesktopHelper,
  actualHubMachineId,
  effectiveLocalId,
  onCopyValue,
}: SettingsUpdatesSectionProps) {
  const qc = useQueryClient();

  const [checking, setChecking] = useState(false);
  const [savingConfig, setSavingConfig] = useState(false);
  const [armApplyAll, setArmApplyAll] = useState(false);
  const [applyingKey, setApplyingKey] = useState<string | null>(null);
  const [notesOpen, setNotesOpen] = useState(false);

  const [armStopCore, setArmStopCore] = useState(false);
  const [coreBusy, setCoreBusy] = useState<'stop' | 'start' | null>(null);
  const [cliInstalling, setCliInstalling] = useState(false);

  // Outside click / Escape disarms 2-step fleet-update confirm.
  useEffect(() => {
    if (!armApplyAll) return;
    const onDown = (e: MouseEvent) => {
      const el = e.target as HTMLElement | null;
      if (el?.closest('[data-arm-fleet-update="1"]')) return;
      setArmApplyAll(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setArmApplyAll(false);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [armApplyAll]);

  // Outside click / Escape disarms 2-step local core stop confirmation.
  useEffect(() => {
    if (!armStopCore) return;
    const onDown = (e: MouseEvent) => {
      const el = e.target as HTMLElement | null;
      if (el?.closest('[data-arm-stop-core="1"]')) return;
      setArmStopCore(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setArmStopCore(false);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [armStopCore]);

  const isDesktopPending = desktopPending !== null;
  const summary = useMemo(
    () => summarizeFleetUpdates(fleet, desktop, { desktopPending: isDesktopPending }),
    [fleet, desktop, isDesktopPending],
  );
  const sortedNodes = useMemo(() => sortFleetUpdateNodes(fleet?.nodes ?? []), [fleet?.nodes]);
  const machineById = useMemo(
    () => new Map(boot.machines.map((m) => [m.machineId, m])),
    [boot.machines],
  );

  const latest = fleet?.latest ?? null;
  const config = fleet?.config;
  const fleetJob = fleet?.fleetJob ?? null;
  const publishedDate = formatReleaseDate(latest?.publishedAt);
  const releaseHref = latest && isSafeReleaseUrl(latest.htmlUrl) ? latest.htmlUrl : '';
  const showDesktopRow = inDesktop && hasDesktopHelper;
  const summaryMessage = useMemo(
    () => describeFleetUpdateSummary(summary, latest?.error, showDesktopRow),
    [summary, latest?.error, showDesktopRow],
  );
  const desktopRowDisplay = useMemo(
    () =>
      resolveDesktopRowDisplay(desktop, summary, {
        loading: desktopLoading,
        pending: isDesktopPending,
      }),
    [desktop, summary, desktopLoading, isDesktopPending],
  );

  const intervalOptions = useMemo(() => {
    const cur = config?.checkIntervalMinutes;
    if (!cur || UPDATE_CHECK_INTERVAL_OPTIONS.some((o) => o.minutes === cur)) {
      return UPDATE_CHECK_INTERVAL_OPTIONS;
    }
    return [...UPDATE_CHECK_INTERVAL_OPTIONS, { minutes: cur, label: `每 ${cur} 分钟` }].sort(
      (a, b) => a.minutes - b.minutes,
    );
  }, [config?.checkIntervalMinutes]);

  const handleCheckUpdates = async () => {
    if (checking) return;
    setChecking(true);
    try {
      const next = await api.checkFleetUpdate();
      qc.setQueryData<FleetUpdateStatusResponse>(['fleet-updates'], next);
      if (showDesktopRow) {
        void qc.invalidateQueries({ queryKey: ['desktop-local-update'] });
      }
      if (next.latest?.tag && !next.latest.error) {
        toast(`已检查最新版本：${formatVersionTag(next.latest.tag)}`);
      } else {
        toast('已完成版本检查');
      }
    } catch (e) {
      toast(errMsg(e), 'err');
      void qc.invalidateQueries({ queryKey: ['fleet-updates'] });
    } finally {
      setChecking(false);
    }
  };

  const handleUpdateConfig = async (
    patch: Partial<Pick<UpdateConfig, 'autoCheck' | 'checkIntervalMinutes'>>,
  ) => {
    if (savingConfig) return;
    setSavingConfig(true);
    try {
      const updated = await api.configureFleetUpdate(patch);
      qc.setQueryData<FleetUpdateStatusResponse>(['fleet-updates'], (prev) =>
        prev ? { ...prev, config: updated } : prev,
      );
      toast('已更新自动检查设置');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSavingConfig(false);
    }
  };

  const handleApplyFleetAll = async () => {
    if (!summary.canApplyAllFleet || applyingKey !== null) return;
    setArmApplyAll(false);
    setApplyingKey('all');
    try {
      await api.applyFleetUpdate({ target: 'all', version: summary.latestTag || undefined });
      void qc.invalidateQueries({ queryKey: ['fleet-updates'] });
      toast(`已发起全网更新（${formatVersionTag(summary.latestTag)}）`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setApplyingKey(null);
    }
  };

  const handleApplyNode = async (node: NodeUpdateStatus) => {
    if (applyingKey !== null || summary.fleetJobActive) return;
    setApplyingKey(node.machineId);
    try {
      await api.applyFleetUpdate({
        target: node.isPrimaryHub ? 'hub' : 'machine',
        machineId: node.isPrimaryHub ? undefined : node.machineId,
        version: summary.latestTag || undefined,
      });
      void qc.invalidateQueries({ queryKey: ['fleet-updates'] });
      const label = machineById.get(node.machineId)?.displayAlias || node.displayName || node.machineId;
      toast(`已发起节点更新：${label}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setApplyingKey(null);
    }
  };

  const handleApplyDesktop = async () => {
    if (!summary.desktopCanApply || !summary.desktopMatchedAsset || applyingKey !== null) return;
    const matched = summary.desktopMatchedAsset;
    const baselineUpdatedAt = desktop?.updatedAt ?? 0;
    setApplyingKey('desktop');
    // Keep `inFlight: true` throughout POST so a stale pre-submit `failed` state on retry
    // can never prematurely stop 1s status polling.
    onDesktopPendingChange({
      inFlight: true,
      awaitingTransition: false,
      baselineUpdatedAt,
    });
    void qc.invalidateQueries({ queryKey: ['desktop-local-update'] });
    try {
      const next = await api.applyDesktopUpdate({
        version: matched.version,
        assetUrl: matched.assetUrl,
        sha256: matched.sha256,
        assetName: matched.assetName,
      });
      qc.setQueryData<DesktopUpdateStatus>(['desktop-local-update'], next);
      if (
        isUpdateStateActive(next.state) ||
        next.state === 'succeeded' ||
        next.state === 'failed' ||
        next.state === 'up_to_date' ||
        next.state === 'unsupported'
      ) {
        onDesktopPendingChange(null);
      } else {
        onDesktopPendingChange({
          inFlight: false,
          awaitingTransition: true,
          baselineUpdatedAt: Math.max(baselineUpdatedAt, next.updatedAt ?? 0),
        });
      }
      toast(`正在更新桌面端至 ${formatVersionTag(matched.version)}`);
    } catch (e) {
      onDesktopPendingChange(null);
      toast(errMsg(e), 'err');
      void qc.invalidateQueries({ queryKey: ['desktop-local-update'] });
    } finally {
      setApplyingKey(null);
    }
  };

  const handleLocalCoreToggle = async (action: 'stop' | 'start') => {
    setArmStopCore(false);
    setCoreBusy(action);
    try {
      const next: LocalCoreHelperStatus =
        action === 'stop' ? await api.stopDesktopLocalCore() : await api.startDesktopLocalCore();
      qc.setQueryData<LocalCoreHelperStatus>(['desktop-local-core'], next);
      toast(action === 'stop' ? '已停用本机后台核心' : '已启动本机后台核心');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setCoreBusy(null);
    }
  };

  const handleInstallDesktopCLI = async () => {
    setCliInstalling(true);
    try {
      const next = await api.installDesktopCLI();
      qc.setQueryData<LocalCoreHelperStatus>(['desktop-local-core'], next);
      toast(next.cliPath ? `已安装 h8o 至 ${next.cliPath}` : '已安装 h8o 命令行工具');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setCliInstalling(false);
    }
  };

  const rolloutPlanText = useMemo(() => {
    if (summary.updatableNonPrimaryCount > 0 && summary.updatablePrimaryHub) {
      return `将按顺序执行：先更新 ${summary.updatableNonPrimaryCount} 台非主控节点 → 最后更新主控 Hub（Hub 重启期间连接会短暂中断）。`;
    }
    if (summary.updatableNonPrimaryCount > 0) {
      return `将更新 ${summary.updatableNonPrimaryCount} 台非主控节点（主控 Hub 无需更新）。`;
    }
    if (summary.updatablePrimaryHub) {
      return '将更新主控 Hub（重启期间连接会短暂中断并自动重连）。';
    }
    return '先更新非主控节点 → 最后更新主控 Hub。';
  }, [summary.updatableNonPrimaryCount, summary.updatablePrimaryHub]);

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>版本与更新</h2>
          <div style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
            <button
              type="button"
              className="btn ghost sm"
              disabled={checking || fleetLoading}
              onClick={() => void handleCheckUpdates()}
            >
              <RefreshCw size={12} strokeWidth={1.7} className={checking ? 'spin-ico' : ''} />
              <span>{checking ? '检查中…' : '检查更新'}</span>
            </button>
            <button
              type="button"
              data-arm-fleet-update="1"
              className="btn pri sm"
              disabled={!summary.canApplyAllFleet || applyingKey !== null}
              onClick={() => setArmApplyAll((v) => !v)}
            >
              <Download size={12} strokeWidth={1.8} />
              <span>
                {summary.fleetJobActive || applyingKey === 'all'
                  ? '更新中…'
                  : '全网一键更新'}
              </span>
            </button>
          </div>
        </div>

        {/* Summary card */}
        <div className="upd-summary-card">
          <div className="upd-summary-top">
            <div className="upd-summary-main">
              <div className="upd-rel-line">
                <span className="upd-rel-lbl">最新发布</span>
                <span className="upd-rel-ver mono">
                  {fleetLoading && !fleet
                    ? '检查中…'
                    : summary.hasCheckedRelease
                      ? formatVersionTag(summary.latestTag)
                      : summary.hasReleaseError
                        ? '获取失败'
                        : '尚未检查'}
                </span>
                {publishedDate && <span className="faint mono">{publishedDate}</span>}
                {latest?.checkedAt ? (
                  <span className="faint">· 上次检查 {relTime(latest.checkedAt)}</span>
                ) : null}
              </div>

              <div className="upd-rel-sub">
                {fleetError && !fleet ? (
                  <span className="bad-t">无法获取更新状态：{errMsg(fleetError)}</span>
                ) : (
                  <span
                    className={
                      summaryMessage.tone === 'warn'
                        ? 'warn-t'
                        : summaryMessage.tone === 'muted'
                          ? 'muted'
                          : summaryMessage.tone === 'faint'
                            ? 'faint'
                            : ''
                    }
                  >
                    {summaryMessage.text}
                  </span>
                )}
              </div>
            </div>
          </div>

          {/* In-place 2-step confirmation for fleet-wide update */}
          {armApplyAll && summary.canApplyAllFleet && (
            <div className="upd-confirm-bar" data-arm-fleet-update="1" role="region" aria-label="确认全网一键更新">
              <div className="upd-confirm-copy">
                <div className="upd-confirm-title">确认执行全网一键更新？</div>
                <div className="upd-confirm-desc">
                  {rolloutPlanText}
                  {showDesktopRow && summary.desktopUpdateAvailable
                    ? ' 本机桌面端请在下方单独点击「更新桌面端」替换 .app。'
                    : ''}
                </div>
              </div>
              <div className="upd-confirm-acts">
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => setArmApplyAll(false)}
                >
                  取消
                </button>
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={applyingKey !== null}
                  onClick={() => void handleApplyFleetAll()}
                >
                  确认全网更新
                </button>
              </div>
            </div>
          )}

          {/* Live / recent fleet job progress strip */}
          {fleetJob && (isUpdateStateActive(fleetJob.state) || fleetJob.state === 'failed' || fleetJob.state === 'succeeded') && (
            <div
              className={`upd-job-strip ${
                fleetJob.state === 'failed'
                  ? 'is-fail'
                  : fleetJob.state === 'succeeded'
                    ? 'is-ok'
                    : 'is-active'
              }`}
              role="status"
            >
              <div className="upd-job-left">
                {isUpdateStateActive(fleetJob.state) ? (
                  <StatusMark mark="running" />
                ) : fleetJob.state === 'failed' ? (
                  <CircleAlert size={13} strokeWidth={2} className="bad-t" />
                ) : (
                  <Check size={13} strokeWidth={2.2} className="ok-t" />
                )}
                <span className="upd-job-title">
                  {fleetJob.target === 'all'
                    ? '全网更新'
                    : fleetJob.target === 'hub'
                      ? '主控 Hub 更新'
                      : '节点更新'}{' '}
                  <span className="mono">{formatVersionTag(fleetJob.version)}</span>
                  {' · '}
                  {formatUpdateStateLabel(fleetJob.state)}
                </span>
                {fleetJob.target === 'all' && isUpdateStateActive(fleetJob.state) && (
                  <span className="faint">（先更新非主控节点 → 最后更新主控 Hub）</span>
                )}
              </div>
              {fleetJob.detail && (
                <div className="upd-job-detail ell" title={fleetJob.detail}>
                  {fleetJob.detail}
                </div>
              )}
            </div>
          )}

          {/* Auto-check controls & release notes toggle */}
          <div className="upd-ctrl-row">
            <div className="upd-ctrl-left">
              <label className="upd-auto-toggle">
                <button
                  type="button"
                  role="switch"
                  aria-checked={Boolean(config?.autoCheck)}
                  aria-label="自动检查更新"
                  className={`set-switch sm ${config?.autoCheck ? 'on' : ''}`}
                  disabled={!config || savingConfig}
                  onClick={() =>
                    config && void handleUpdateConfig({ autoCheck: !config.autoCheck })
                  }
                >
                  <span className="set-switch-thumb" />
                </button>
                <span>自动检查</span>
              </label>

              <select
                aria-label="自动检查周期"
                className="field upd-interval-select"
                value={config?.checkIntervalMinutes ?? 30}
                disabled={!config || !config.autoCheck || savingConfig}
                onChange={(e) => {
                  const mins = Number(e.target.value);
                  if (Number.isFinite(mins) && mins > 0) {
                    void handleUpdateConfig({ checkIntervalMinutes: mins });
                  }
                }}
              >
                {intervalOptions.map((opt) => (
                  <option key={opt.minutes} value={opt.minutes}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="upd-ctrl-right">
              {latest?.notes?.trim() && (
                <button
                  type="button"
                  className="btn ghost sm"
                  aria-expanded={notesOpen}
                  onClick={() => setNotesOpen((v) => !v)}
                >
                  {notesOpen ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                  <span>更新日志</span>
                </button>
              )}
              {releaseHref && (
                <a
                  className="btn ghost sm"
                  href={releaseHref}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  <span>GitHub</span>
                  <ArrowUpRight size={11.5} strokeWidth={1.8} />
                </a>
              )}
            </div>
          </div>

          {notesOpen && latest?.notes?.trim() && (
            <div className="upd-notes">
              <Md text={latest.notes} />
            </div>
          )}
        </div>
      </section>

      {/* Unified Device Table */}
      <section className="set-sec">
        <div className="set-hd">
          <h2>全网设备版本</h2>
          <span className="faint" style={{ fontSize: 11.5 }}>
            统一展示桌面端、主控 Hub 与各执行节点版本状态
          </span>
        </div>

        <div className="upd-list">
          {/* Desktop client row when running inside desktop shell */}
          {showDesktopRow && (
            <div className="upd-row">
              <div className="upd-dev-cell">
                <span className="upd-dev-ico muted" aria-hidden="true">
                  <WorkbenchIcon name="Laptop" size={14} />
                </span>
                <div className="upd-dev-meta">
                  <div className="upd-dev-hd">
                    <span className="upd-dev-name ell">本机桌面端</span>
                    <span className="upd-role-meta muted">
                      {desktop?.bundlePath ? '.app 客户端' : '桌面客户端'}
                    </span>
                    {desktop && (desktop.os || desktop.arch) && (
                      <span className="faint mono upd-arch">
                        · {[desktop.os, desktop.arch].filter(Boolean).join('/')}
                      </span>
                    )}
                  </div>
                  {desktop?.detail && (
                    <div
                      className={`upd-dev-detail ell ${desktop.state === 'failed' ? 'bad-t' : 'faint'}`}
                      title={desktop.detail}
                    >
                      {desktop.detail}
                    </div>
                  )}
                </div>
              </div>

              <div className="upd-ver-cell mono">
                {desktopLoading && !desktop ? (
                  <span className="faint">读取中…</span>
                ) : desktop ? (
                  <>
                    <span>{formatVersionTag(desktop.currentVersion)}</span>
                    {summary.desktopUpdateAvailable && summary.hasCheckedRelease && (
                      <>
                        <span className="faint"> → </span>
                        <span className="upd-ver-target">{formatVersionTag(summary.latestTag)}</span>
                      </>
                    )}
                  </>
                ) : (
                  <span className="faint">不可用</span>
                )}
              </div>

              <div className="upd-act-cell">
                {desktopRowDisplay.kind === 'active' ? (
                  <span className="upd-state-inline muted">
                    <span className="spin" aria-hidden="true" />
                    <span>{desktopRowDisplay.label}</span>
                  </span>
                ) : desktopRowDisplay.kind === 'actionable' ? (
                  <span className="upd-act-group">
                    {desktopRowDisplay.failed && (
                      <span className="upd-state-inline bad-t">
                        <CircleAlert size={12.5} strokeWidth={2} />
                        <span>失败</span>
                      </span>
                    )}
                    <button
                      type="button"
                      className="btn ghost sm"
                      disabled={applyingKey !== null}
                      onClick={() => void handleApplyDesktop()}
                    >
                      <Download size={11.5} strokeWidth={1.8} />
                      <span>{desktopRowDisplay.label}</span>
                    </button>
                  </span>
                ) : desktopRowDisplay.kind === 'failed' ? (
                  <span className="upd-state-inline bad-t">
                    <CircleAlert size={12.5} strokeWidth={2} />
                    <span>{desktopRowDisplay.label}</span>
                  </span>
                ) : desktopRowDisplay.kind === 'up_to_date' || desktopRowDisplay.kind === 'succeeded' ? (
                  <span className="upd-state-inline ok-t">
                    <Check size={12} strokeWidth={2.2} />
                    <span>{desktopRowDisplay.label}</span>
                  </span>
                ) : (
                  <span className="faint" title={desktopRowDisplay.kind === 'muted' ? desktopRowDisplay.title : undefined}>
                    {desktopRowDisplay.label}
                  </span>
                )}
              </div>
            </div>
          )}

          {/* Primary Hub and Runner nodes */}
          {sortedNodes.length === 0 && !showDesktopRow ? (
            <div className="upd-empty faint">
              {fleetLoading ? '正在加载节点版本信息…' : '暂无可展示的设备节点'}
            </div>
          ) : (
            sortedNodes.map((node) => {
              const machine = machineById.get(node.machineId);
              const label = machine
                ? machine.displayAlias || cleanMachineName(machine)
                : node.displayName || node.machineId;
              const targetVer = resolveNodeDisplayTargetVersion(node, summary.latestTag);
              const rowDisplay = resolveNodeRowDisplay(node, summary, fleetJob);

              return (
                <div className={`upd-row ${!node.online ? 'is-off' : ''}`} key={node.machineId}>
                  <div className="upd-dev-cell">
                    {machine ? (
                      <DeviceRoleIcon
                        machine={machine}
                        isActiveDuty={Boolean(actualHubMachineId && machine.machineId === actualHubMachineId)}
                        isCurrentDevice={machine.machineId === effectiveLocalId}
                        size={14}
                      />
                    ) : (
                      <span className="upd-dev-ico muted" aria-hidden="true">
                        <WorkbenchIcon name="Server" size={14} />
                      </span>
                    )}
                    <div className="upd-dev-meta">
                      <div className="upd-dev-hd">
                        <span className={`upd-dev-name ell ${!node.online ? 'muted' : ''}`}>{label}</span>
                        <span className="upd-role-meta muted">
                          {node.isPrimaryHub ? '主控 Hub' : '执行节点'}
                        </span>
                        {(node.os || node.arch) && (
                          <span className="faint mono upd-arch">
                            · {[node.os, node.arch].filter(Boolean).join('/')}
                          </span>
                        )}
                      </div>
                      {node.detail && (
                        <div
                          className={`upd-dev-detail ell ${node.state === 'failed' ? 'bad-t' : 'faint'}`}
                          title={node.detail}
                        >
                          {node.detail}
                        </div>
                      )}
                    </div>
                  </div>

                  <div className="upd-ver-cell mono">
                    <span>{formatVersionTag(node.currentVersion)}</span>
                    {targetVer && (
                      <>
                        <span className="faint"> → </span>
                        <span className="upd-ver-target">{formatVersionTag(targetVer)}</span>
                      </>
                    )}
                  </div>

                  <div className="upd-act-cell">
                    {rowDisplay.kind === 'active' ? (
                      <span className="upd-state-inline muted">
                        <span className="spin" aria-hidden="true" />
                        <span>{rowDisplay.label}</span>
                      </span>
                    ) : rowDisplay.kind === 'queued' ? (
                      <span className="upd-state-inline muted">{rowDisplay.label}</span>
                    ) : rowDisplay.kind === 'actionable' ? (
                      <span className="upd-act-group">
                        {rowDisplay.failed && (
                          <span className="upd-state-inline bad-t">
                            <CircleAlert size={12.5} strokeWidth={2} />
                            <span>失败</span>
                          </span>
                        )}
                        <button
                          type="button"
                          className="btn ghost sm"
                          disabled={applyingKey !== null}
                          onClick={() => void handleApplyNode(node)}
                        >
                          <Download size={11.5} strokeWidth={1.8} />
                          <span>{applyingKey === node.machineId ? '提交中…' : rowDisplay.label}</span>
                        </button>
                      </span>
                    ) : rowDisplay.kind === 'failed' ? (
                      <span className="upd-state-inline bad-t">
                        <CircleAlert size={12.5} strokeWidth={2} />
                        <span>{rowDisplay.label}</span>
                      </span>
                    ) : rowDisplay.kind === 'up_to_date' || rowDisplay.kind === 'succeeded' ? (
                      <span className="upd-state-inline ok-t">
                        <Check size={12} strokeWidth={2.2} />
                        <span>{rowDisplay.label}</span>
                      </span>
                    ) : (
                      <span className="faint" title={rowDisplay.title}>
                        {rowDisplay.label}
                      </span>
                    )}
                  </div>
                </div>
              );
            })
          )}
        </div>
      </section>

      {/* Local Core & CLI subsection (desktopHelper only) */}
      {showDesktopRow && localCore && (
        <section className="set-sec">
          <div className="set-hd">
            <h2>本机核心与 CLI</h2>
          </div>
          <div className="local-core-card">
            <div className="local-core-row">
              <div className="local-core-meta">
                <div className="local-core-title">本机后台核心</div>
                <div className="local-core-sub">
                  {localCore.running
                    ? [
                        localCore.hubRunning ? 'Hub 运行中' : null,
                        localCore.runnerRunning ? 'Runner 运行中' : null,
                      ]
                        .filter(Boolean)
                        .join(' · ') || '后台常驻中'
                    : '已停用'}
                </div>
              </div>
              <div className="local-core-acts">
                <span className={`local-core-status ${localCore.running ? 'ok-t' : 'faint'}`}>
                  {localCore.running ? '运行中' : '已停用'}
                </span>
                {localCore.running ? (
                  armStopCore ? (
                    <button
                      type="button"
                      data-arm-stop-core="1"
                      className="btn sm set-mach-rm-confirm"
                      disabled={coreBusy !== null}
                      onClick={() => void handleLocalCoreToggle('stop')}
                    >
                      {coreBusy === 'stop' ? '停用中…' : '确认停用'}
                    </button>
                  ) : (
                    <button
                      type="button"
                      data-arm-stop-core="1"
                      className="btn ghost sm bad-t"
                      disabled={coreBusy !== null}
                      onClick={() => setArmStopCore(true)}
                    >
                      停用核心
                    </button>
                  )
                ) : (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={coreBusy !== null}
                    onClick={() => void handleLocalCoreToggle('start')}
                  >
                    {coreBusy === 'start' ? '启动中…' : '启动核心'}
                  </button>
                )}
              </div>
            </div>

            <div className="local-core-row">
              <div className="local-core-meta">
                <div className="local-core-title">
                  命令行工具（<span className="mono">h8o</span>）
                </div>
                <div className="local-core-sub mono">
                  {localCore.cliInstalled
                    ? [
                        localCore.cliPath || '~/.local/bin/h8o',
                        localCore.cliVersion ? `v${localCore.cliVersion.replace(/^v/i, '')}` : null,
                      ]
                        .filter(Boolean)
                        .join(' · ')
                    : '未安装至 PATH（~/.local/bin/h8o）'}
                </div>
              </div>
              <div className="local-core-acts">
                {localCore.cliInstalled ? (
                  <>
                    <span className="local-core-cli-ok ok-t">
                      <span>已安装</span>
                      <Check size={12.5} strokeWidth={2.2} />
                    </span>
                    <button
                      type="button"
                      className="btn ghost sm"
                      onClick={() => onCopyValue('h8o doctor', '检查命令')}
                    >
                      <Copy size={11.5} strokeWidth={1.7} />
                      <span className="mono">h8o doctor</span>
                    </button>
                  </>
                ) : (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={cliInstalling}
                    onClick={() => void handleInstallDesktopCLI()}
                  >
                    <Terminal size={12} strokeWidth={1.7} />
                    <span>{cliInstalling ? '安装中…' : '安装 CLI'}</span>
                  </button>
                )}
              </div>
            </div>
          </div>
        </section>
      )}
    </div>
  );
}
