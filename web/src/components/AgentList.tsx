import { useCallback, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { RefreshCw } from 'lucide-react';
import type { AgentProbe, MachineView, SessionAdapter } from '../generated/protocol';
import { isSingleTrackAdapter } from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
import type { SessionMark } from '../lib/format';
import { navigate, paths } from '../lib/router';
import { shouldAutoStartAuthAfterInstall } from '../lib/v41';
import { toast } from '../store/useWorkbenchStore';
import { AgentAuthCard, agentDisplayName } from './AgentAuthCard';
import { StatusMark } from './StatusMark';
import { useAgentAuthFlow } from './useAgentAuthFlow';

export { agentDisplayName };

function stripLeadingV(ver?: string): string {
  return (ver ?? '').trim().replace(/^v/i, '');
}

function formatReadySummary(probe: AgentProbe): string {
  const singleTrack = isSingleTrackAdapter(probe.adapter);
  const mainVer = stripLeadingV(probe.mainCliVersion);
  const bridgeVer = stripLeadingV(probe.bridgeVersion);
  const modelCnt = probe.models?.length ?? 0;
  const parts: string[] = [];
  if (!singleTrack && mainVer && bridgeVer && mainVer !== bridgeVer) {
    parts.push(`CLI v${mainVer}`, `Bridge v${bridgeVer}`);
  } else {
    const ver = bridgeVer || mainVer;
    parts.push(ver ? `v${ver}` : '已就绪');
  }
  if (modelCnt > 0) parts.push(`${modelCnt} 个模型`);
  return parts.join(' · ');
}

function probeStatusMark(probe: AgentProbe, isInstalling: boolean, isTesting: boolean): SessionMark {
  if (isInstalling || isTesting || probe.state === 'installing' || probe.state === 'checking') return 'running';
  if (probe.state === 'ready') return 'ready';
  if (probe.state === 'needs_login') return 'needs-you';
  if (probe.state === 'error') return 'failed';
  return null;
}

interface AgentRowProps {
  machine: MachineView;
  probe: AgentProbe;
  canControl: boolean;
  supportsInAppAuth: boolean;
  onRefreshDone: () => void;
  onNavigateDetail?: () => void;
}

function AgentRow({
  machine,
  probe,
  canControl,
  supportsInAppAuth,
  onRefreshDone,
  onNavigateDetail,
}: AgentRowProps) {
  const [busy, setBusy] = useState<'test' | 'install' | null>(null);
  const machineIdRef = useRef(machine.machineId);
  machineIdRef.current = machine.machineId;
  const adapterRef = useRef(probe.adapter);
  adapterRef.current = probe.adapter;

  const auth = useAgentAuthFlow({
    isGlobal: false,
    machine,
    adapter: probe.adapter as SessionAdapter,
    probe,
    supportsInAppAuth,
    onRefreshDone,
  });

  const online = machine.status === 'online';
  const name = agentDisplayName(probe.adapter);
  const isMissingNpm = probe.hintCode === 'missing_npm';
  const isInstalling = busy === 'install' || probe.state === 'installing';
  const canSingleStepInstall =
    Boolean(probe.canInstall) && (probe.state === 'not_installed' || probe.state === 'missing_bridge');

  const runTest = async () => {
    setBusy('test');
    try {
      const res = await api.testMachineAgent(machine.machineId, probe.adapter);
      if (res.probe?.lastTest?.ok) {
        toast(`${name} 连通正常`);
      } else {
        toast(res.probe?.detail || `${name} 连通性检查未通过`, 'err');
      }
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (auth.mountedRef.current) setBusy(null);
    }
  };

  const runInstall = async () => {
    const installOpSeq = auth.opSeqRef.current;
    const installMachineId = machine.machineId;
    const installAdapter = probe.adapter;
    setBusy('install');
    try {
      const res = await api.installMachineAgent(installMachineId, installAdapter);
      onRefreshDone();
      if (
        shouldAutoStartAuthAfterInstall({
          mounted: auth.mountedRef.current,
          installOpSeq,
          currentOpSeq: auth.opSeqRef.current,
          installMachineId,
          currentMachineId: machineIdRef.current,
          installAdapter,
          currentAdapter: adapterRef.current,
          probeState: res.probe?.state,
        })
      ) {
        toast(`${name} 已安装，请完成登录`);
        await auth.startAuthFlow();
      } else if (!auth.mountedRef.current || machineIdRef.current !== installMachineId) {
        return;
      } else if (res.probe?.state === 'ready') {
        toast(`${name} 已安装并就绪`);
      } else {
        toast(`${name} 安装已完成`);
      }
    } catch (e) {
      if (auth.mountedRef.current) toast(errMsg(e), 'err');
      onRefreshDone();
    } finally {
      if (auth.mountedRef.current) setBusy(null);
    }
  };

  let statusNote = '';
  let noteTone = '';
  if (isInstalling) {
    statusNote = '正在安装连接组件…';
  } else if (busy === 'test' || probe.state === 'checking') {
    statusNote = '验证连通性中…';
  } else if (probe.state === 'ready') {
    statusNote = formatReadySummary(probe);
  } else if (probe.state === 'needs_login') {
    statusNote = '已安装，未登录';
    noteTone = 'is-warn';
  } else if (probe.state === 'missing_bridge') {
    statusNote = isMissingNpm
      ? '需先安装 Node.js / npm'
      : probe.mainCli
        ? '主 CLI 已装，缺协议桥接'
        : '待安装连接组件';
  } else if (probe.state === 'disabled') {
    statusNote = '已停用';
  } else if (probe.state === 'error') {
    statusNote = probe.detail || '检查未通过';
    noteTone = 'bad-t';
  } else {
    statusNote = isMissingNpm
      ? '需先安装 Node.js / npm'
      : probe.hintCode === 'missing_main_cli'
        ? '主 CLI 未安装'
        : '未安装';
  }

  const mark = probeStatusMark(probe, isInstalling, busy === 'test');

  return (
    <div className={`ag-row ${probe.state === 'disabled' ? 'is-off' : ''}`}>
      <div className="ag-main">
        <div className="ag-left">
          <span className="ag-name">{name}</span>
          {statusNote && (
            <span
              className={`ag-note ${probe.state === 'ready' ? 'mono' : ''} ell ${noteTone}`}
              title={probe.detail || statusNote}
            >
              {statusNote}
            </span>
          )}
        </div>

        <div className="ag-right">
          {isInstalling ? (
            <button type="button" className="btn ghost sm" disabled>
              安装中…
            </button>
          ) : canSingleStepInstall ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null || isMissingNpm}
              title={
                !online
                  ? '设备离线'
                  : isMissingNpm
                    ? '目标设备缺少 Node.js / npm，请先安装 Node.js'
                    : '由 Orbit 独立安装（不改动系统原有 CLI）'
              }
              onClick={() => void runInstall()}
            >
              一键安装
            </button>
          ) : probe.state === 'needs_login' ? (
            auth.authOpen ? (
              <button type="button" className="btn ghost sm" onClick={() => void auth.cancelAuthFlow()}>
                取消登录
              </button>
            ) : (
              <button
                type="button"
                className="btn ghost sm"
                disabled={!online || busy !== null}
                title={!online ? '设备离线' : '在 Orbit 内直接完成登录授权'}
                onClick={() => void auth.startAuthFlow()}
              >
                登录
              </button>
            )
          ) : probe.state === 'ready' && (online ? canControl : true) ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null}
              title={!online ? '设备离线' : '验证连通性'}
              onClick={() => void runTest()}
            >
              {busy === 'test' ? '验证中…' : '验证连通性'}
            </button>
          ) : probe.state === 'error' ? (
            <>
              {supportsInAppAuth && (
                auth.authOpen ? (
                  <button type="button" className="btn ghost sm" onClick={() => void auth.cancelAuthFlow()}>
                    取消登录
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={!online || busy !== null}
                    title={!online ? '设备离线' : '重新登录或切换凭据'}
                    onClick={() => void auth.startAuthFlow()}
                  >
                    重新登录
                  </button>
                )
              )}
              {(online ? canControl : true) && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={!online || !canControl || busy !== null}
                  title={!online ? '设备离线' : '重试检测'}
                  onClick={() => void runTest()}
                >
                  {busy === 'test' ? '检查中…' : '重试'}
                </button>
              )}
            </>
          ) : null}

          <button
            type="button"
            className="lk faint"
            style={{ fontSize: 11.5, whiteSpace: 'nowrap' }}
            aria-label={`${name} 详细配置`}
            onClick={() => {
              onNavigateDetail?.();
              navigate(paths.settingsAgents(machine.machineId, probe.adapter));
            }}
          >
            详细配置 →
          </button>

          <span className="ag-mark" title={statusNote || probe.state}>
            <StatusMark mark={mark} reserveSlot />
          </span>
        </div>
      </div>

      {auth.authOpen && (
        <AgentAuthCard
          machine={machine}
          probe={probe}
          session={auth.authSession}
          legacyFallback={auth.authLegacyFallback}
          starting={auth.authStarting}
          onStart={auth.startAuthFlow}
          onCancel={auth.cancelAuthFlow}
          onRefreshDone={onRefreshDone}
        />
      )}
    </div>
  );
}

export function AgentList({
  machine,
  onNavigateDetail,
}: {
  machine: MachineView;
  onNavigateDetail?: () => void;
}) {
  const qc = useQueryClient();
  const [probing, setProbing] = useState(false);

  const caps = machine.runnerCapabilities ?? [];
  const canControl = caps.includes('agents.v1');
  const supportsInAppAuth = caps.includes('agent_auth.v1');
  const online = machine.status === 'online';
  const agents = machine.agents ?? [];

  const refresh = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['machines'] });
  }, [qc]);

  const runProbeAll = async () => {
    setProbing(true);
    try {
      await api.probeMachineAgents(machine.machineId);
      refresh();
      toast('已刷新 Agent 状态');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setProbing(false);
    }
  };

  return (
    <div className="ag-block">
      <div className="ag-block-hd">
        <div className="ag-block-title-wrap">
          <span className="ag-block-lbl">Agent</span>
          <span className="ag-sub-note">由 Orbit 独立安装（不改动系统原有 CLI）</span>
        </div>
        <div className="ag-block-acts">
          {!online && <span className="ag-offline-hint">设备离线</span>}
          {(online ? canControl : true) && (
            <button
              type="button"
              className="ib"
              title={!online ? '设备离线' : '刷新 Agent 状态'}
              aria-label={!online ? '设备离线，无法刷新 Agent 状态' : '刷新 Agent 状态'}
              disabled={!online || !canControl || probing}
              onClick={() => void runProbeAll()}
            >
              <RefreshCw size={12.5} strokeWidth={1.7} className={probing ? 'spin-ico' : ''} />
            </button>
          )}
        </div>
      </div>
      <div className="ag-list">
        {agents.map((probe) => (
          <AgentRow
            key={probe.adapter}
            machine={machine}
            probe={probe}
            canControl={canControl}
            supportsInAppAuth={supportsInAppAuth}
            onRefreshDone={refresh}
            onNavigateDetail={onNavigateDetail}
          />
        ))}
      </div>
    </div>
  );
}
