import { useMemo, useState } from 'react';
import { Check, Plus, SlidersHorizontal, XCircle } from 'lucide-react';
import {
  SessionAdapterValues,
  type AgentProbe,
  type GlobalAgentDefaultView,
  type MachineView,
  type SessionAdapter,
} from '../../generated/protocol';
import { agentDisplayName } from '../../components/AgentAuthCard';
import { StatusMark } from '../../components/StatusMark';
import { useGlobalAgentDefaults, useVisibleMachines } from '../../hooks/queries';
import { effortLabel, formatAgentVersionLine, isReadableAgentEnvKey, isReadableAgentEnvValue, validateAgentEnvKey } from '../../lib/agentCaps';
import { cleanMachineName } from '../../lib/format';
import { resolveMachineLatency } from '../../lib/v41';
import { AgentDetailPane } from './AgentDetailPane';
import { GLOBAL_AGENT_SCOPE } from './settingsHelpers';

function formatRailSubtitle(
  scope: string,
  probe: AgentProbe | undefined,
  globalDefault: GlobalAgentDefaultView | undefined,
): string {
  if (scope === GLOBAL_AGENT_SCOPE) {
    if (globalDefault?.defaultModel) return globalDefault.defaultModel;
    const parts: string[] = [];
    if (globalDefault?.defaultEffort) parts.push(effortLabel(globalDefault.defaultEffort));
    if (globalDefault?.systemPrompt) parts.push('提示词');
    const envCount = globalDefault?.envKeys?.length ?? 0;
    if (envCount > 0) parts.push(`${envCount} 项变量`);
    return parts.length > 0 ? parts.join(' · ') : '未配置';
  }
  if (!probe) return '未安装';
  switch (probe.state) {
    case 'installing':
      return '安装中…';
    case 'checking':
      return '检查中…';
    case 'ready':
      return formatAgentVersionLine(probe) || (probe.defaultModel ?? '已配置');
    case 'needs_login':
      return '未登录';
    case 'missing_bridge':
      return probe.hintCode === 'missing_npm' ? '缺少 npm' : '缺少适配器';
    case 'disabled':
      return '已停用';
    case 'error':
      return '检查异常';
    default:
      return '未安装';
  }
}

export interface SettingsAgentsSectionProps {
  machines: MachineView[];
  initialAgentDefaults?: Record<string, GlobalAgentDefaultView>;
  scope: string;
  onScopeChange: (nextScope: string) => void;
  onOpenPair: () => void;
  onRefreshAgents: () => void;
}

export function SettingsAgentsSection({
  machines: initialMachines,
  initialAgentDefaults,
  scope,
  onScopeChange,
  onOpenPair,
  onRefreshAgents,
}: SettingsAgentsSectionProps) {
  const machines = useVisibleMachines(initialMachines);
  const defaultsQ = useGlobalAgentDefaults(true);
  const globalDefaults = useMemo(
    () => defaultsQ.data?.agentDefaults ?? initialAgentDefaults ?? {},
    [defaultsQ.data?.agentDefaults, initialAgentDefaults],
  );

  const execMachines = useMemo(
    () => machines.filter((m) => m.transportMode !== 'ssh_outbound'),
    [machines],
  );

  const activeScope = useMemo(() => {
    if (scope === GLOBAL_AGENT_SCOPE) return GLOBAL_AGENT_SCOPE;
    return execMachines.some((m) => m.machineId === scope) ? scope : GLOBAL_AGENT_SCOPE;
  }, [scope, execMachines]);

  const activeMachine = useMemo(
    () => (activeScope === GLOBAL_AGENT_SCOPE ? undefined : execMachines.find((m) => m.machineId === activeScope)),
    [activeScope, execMachines],
  );

  // Switching between 通用默认 (_global) and machine pills strictly preserves selectedAdapter.
  const [selectedAdapter, setSelectedAdapter] = useState<SessionAdapter>('agy');

  return (
    <div className="ag-wb">
      <div className="ag-scope-bar" role="tablist" aria-label="Agent 配置范围">
        <button
          type="button"
          role="tab"
          data-scope={GLOBAL_AGENT_SCOPE}
          aria-selected={activeScope === GLOBAL_AGENT_SCOPE}
          className={`ag-scope-pill ${activeScope === GLOBAL_AGENT_SCOPE ? 'on' : ''}`}
          onClick={() => onScopeChange(GLOBAL_AGENT_SCOPE)}
        >
          <SlidersHorizontal size={12} strokeWidth={1.7} />
          <span>通用默认</span>
        </button>

        {execMachines.map((m) => {
          const selected = activeScope === m.machineId;
          const label = m.displayAlias || cleanMachineName(m);
          const lat = resolveMachineLatency(m, { offlineRelative: false });
          const latToneClass = lat.hasLatency ? lat.tone : lat.tone === 'off' ? 'off' : 'faint';
          return (
            <button
              key={m.machineId}
              type="button"
              role="tab"
              data-scope={m.machineId}
              aria-selected={selected}
              className={`ag-scope-pill ${selected ? 'on' : ''}`}
              onClick={() => onScopeChange(m.machineId)}
            >
              <span className="ell">{label}</span>
              <span className={`ag-scope-lat mono ${latToneClass}`}>{lat.label}</span>
            </button>
          );
        })}

        <button type="button" className="btn ghost sm ag-scope-add" onClick={onOpenPair}>
          <Plus size={12} strokeWidth={1.8} />
          <span>添加机器</span>
        </button>
      </div>

      <div className="ag-wb-body">
        <div className="ag-rail" role="tablist" aria-label="Agent 适配器">
          {SessionAdapterValues.map((adp) => {
            const active = selectedAdapter === adp;
            const probe = activeMachine?.agents?.find((a) => a.adapter === adp);
            const subtitle = formatRailSubtitle(activeScope, probe, globalDefaults[adp]);
            const showMark =
              activeScope !== GLOBAL_AGENT_SCOPE && probe
                ? probe.state === 'ready'
                  ? 'ready'
                  : probe.state === 'error'
                    ? 'error'
                    : probe.state === 'installing' || probe.state === 'checking'
                      ? 'running'
                      : null
                : null;

            return (
              <button
                key={adp}
                type="button"
                role="tab"
                data-adapter={adp}
                aria-selected={active}
                className={`ag-rail-item ${active ? 'on' : ''}`}
                onClick={() => setSelectedAdapter(adp)}
              >
                <span className="ag-rail-copy">
                  <span className="ag-rail-name">{agentDisplayName(adp)}</span>
                  <span className="ag-rail-sub ell">{subtitle}</span>
                </span>
                <span className="ag-rail-mark" aria-hidden="true">
                  {showMark === 'ready' ? (
                    <Check size={13.5} strokeWidth={2.2} className="ok-t" />
                  ) : showMark === 'error' ? (
                    <XCircle size={13.5} strokeWidth={2} className="bad-t" />
                  ) : showMark === 'running' ? (
                    <StatusMark mark="running" />
                  ) : null}
                </span>
              </button>
            );
          })}
        </div>

        <AgentDetailPane
          key={`${activeScope}::${selectedAdapter}`}
          scope={activeScope}
          adapter={selectedAdapter}
          machine={activeMachine}
          machines={machines}
          globalDefaults={globalDefaults}
          onRefreshAgents={onRefreshAgents}
        />
      </div>
    </div>
  );
}

export interface AgentEnvSectionProps {
  adapterLabel: string;
  isGlobal: boolean;
  isWorker: boolean;
  disabled: boolean;
  existingEnvKeys: readonly string[];
  readableEnv: Record<string, string>;
  inheritedEnvKeys: readonly string[];
  globalEnvKeys: readonly string[];
  globalSecretCount: number;
  draftEnv: ReadonlyMap<string, string>;
  editingEnvKeys: ReadonlySet<string>;
  pendingUnsetEnv: ReadonlySet<string>;
  prefillSourceLabel?: string;
  activeCopyKeys: readonly string[];
  manualPendingKeys: readonly string[];
  newEnvKey: string;
  newEnvVal: string;
  envError: string;
  onStartEdit: (key: string, initialValue?: string) => void;
  onUpdateEditValue: (key: string, val: string) => void;
  onCancelEdit: (key: string) => void;
  onMarkRemove: (key: string) => void;
  onUndoRemove: (key: string) => void;
  onClearStaged: (key: string) => void;
  onRemoveCopyKey: (key: string) => void;
  onRemoveManualKey: (key: string) => void;
  onNewEnvKeyChange: (val: string) => void;
  onNewEnvValChange: (val: string) => void;
  onStageNewEnv: () => void;
}

export function AgentEnvSection({
  adapterLabel,
  isGlobal,
  isWorker,
  disabled,
  existingEnvKeys,
  readableEnv,
  inheritedEnvKeys,
  globalEnvKeys,
  globalSecretCount,
  draftEnv,
  editingEnvKeys,
  pendingUnsetEnv,
  prefillSourceLabel,
  activeCopyKeys,
  manualPendingKeys,
  newEnvKey,
  newEnvVal,
  envError,
  onStartEdit,
  onUpdateEditValue,
  onCancelEdit,
  onMarkRemove,
  onUndoRemove,
  onClearStaged,
  onRemoveCopyKey,
  onRemoveManualKey,
  onNewEnvKeyChange,
  onNewEnvValChange,
  onStageNewEnv,
}: AgentEnvSectionProps) {
  const inheritedEnvSet = new Set(inheritedEnvKeys);
  const globalKeySet = new Set(globalEnvKeys);
  const existingEnvSet = new Set(existingEnvKeys);
  const stagedCopySet = new Set(activeCopyKeys);
  const manualSet = new Set(manualPendingKeys);
  const visibleCopyExtraKeys = activeCopyKeys.filter((k) => !existingEnvSet.has(k) && !draftEnv.has(k) && !pendingUnsetEnv.has(k));
  const visibleManualExtraKeys = manualPendingKeys.filter((k) => !existingEnvSet.has(k) && !stagedCopySet.has(k));
  const stagedExtraKeys = [...draftEnv.keys()].filter((k) => !existingEnvSet.has(k) && !manualSet.has(k)).sort();
  const liveNewKeyError = newEnvKey.trim() ? validateAgentEnvKey(newEnvKey) : null;
  const newKeyIsReadable = isReadableAgentEnvKey(newEnvKey);

  return (
    <div className="ag-env-wrap">
      {(existingEnvKeys.length > 0 || visibleCopyExtraKeys.length > 0 || visibleManualExtraKeys.length > 0 || stagedExtraKeys.length > 0) && (
        <div className="ag-env-list">
          {existingEnvKeys.map((k) => {
            const isInherited = !isGlobal && inheritedEnvSet.has(k);
            const shadowsGlobal = !isGlobal && !isInherited && globalKeySet.has(k);
            const readableVal = Object.prototype.hasOwnProperty.call(readableEnv, k) ? readableEnv[k] : undefined;
            const isRemoved = pendingUnsetEnv.has(k);
            const isManualPending = manualSet.has(k);
            const isEditing = editingEnvKeys.has(k);
            const hasStaged = draftEnv.has(k);
            const stagedVal = draftEnv.get(k);
            const isCopyTarget = stagedCopySet.has(k) && !hasStaged && !isRemoved;
            const stagedReadable = stagedVal !== undefined && isReadableAgentEnvValue(k, stagedVal);
            const editInputType = readableVal !== undefined || isReadableAgentEnvKey(k) ? 'text' : 'password';

            return (
              <div key={k} className={`ag-env-item ${isRemoved ? 'is-removed' : ''}`}>
                <code className="ag-env-key mono">{k}</code>
                {isRemoved ? (
                  <>
                    <span className="ag-env-hint">{shadowsGlobal ? '待恢复默认' : '待移除'}</span>
                    <span className="ag-env-acts">
                      <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => onUndoRemove(k)}>撤销</button>
                    </span>
                  </>
                ) : isManualPending ? (
                  <>
                    <input
                      type={isReadableAgentEnvKey(k) ? 'text' : 'password'}
                      className="field mono ag-env-edit"
                      aria-label={`手动填写环境变量 ${k} 的值`}
                      value={draftEnv.get(k) ?? ''}
                      disabled={disabled}
                      autoComplete="off"
                      spellCheck={false}
                      placeholder="手动输入密钥值（不沿用源密钥）"
                      onChange={(e) => onUpdateEditValue(k, e.target.value)}
                    />
                    <span className="ag-env-hint">待手动填写</span>
                    <span className="ag-env-acts">
                      <button type="button" className="btn ghost sm" disabled={disabled} aria-label={`移除待填写变量 ${k}`} onClick={() => onRemoveManualKey(k)}>取消</button>
                    </span>
                  </>
                ) : isEditing ? (
                  <>
                    <input
                      type={editInputType}
                      className="field mono ag-env-edit"
                      aria-label={`更新环境变量 ${k} 的值`}
                      value={draftEnv.get(k) ?? ''}
                      disabled={disabled}
                      autoComplete="off"
                      spellCheck={false}
                      placeholder={editInputType === 'text' ? '输入端点地址（如 http://127.0.0.1:11434）' : '输入新值（不回显旧值）'}
                      onChange={(e) => onUpdateEditValue(k, e.target.value)}
                    />
                    <span className="ag-env-acts">
                      <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => onCancelEdit(k)}>取消</button>
                      {!isInherited && (
                        <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => onMarkRemove(k)}>
                          {shadowsGlobal ? '恢复默认' : '移除'}
                        </button>
                      )}
                    </span>
                  </>
                ) : (
                  <>
                    {hasStaged ? (
                      <span className={stagedReadable ? 'ag-env-val mono ell' : 'ag-env-mask mono'}>
                        {stagedReadable ? stagedVal : '••••••••'}
                      </span>
                    ) : readableVal !== undefined ? (
                      <span className="ag-env-val mono ell" title={readableVal}>{readableVal}</span>
                    ) : (
                      <span className="ag-env-mask mono">••••••••</span>
                    )}
                    {hasStaged ? (
                      <span className="ag-env-hint">{isInherited ? '待本机覆盖' : '待更新'}</span>
                    ) : isCopyTarget ? (
                      <span className="ag-env-hint">待沿用自 {prefillSourceLabel || '源配置'}</span>
                    ) : isInherited ? (
                      <span className="ag-env-hint">继承自通用默认</span>
                    ) : shadowsGlobal ? (
                      <span className="ag-env-hint">本机覆盖</span>
                    ) : null}
                    <span className="ag-env-acts">
                      <button
                        type="button"
                        className="btn ghost sm"
                        disabled={disabled}
                        aria-label={isInherited ? `本机覆盖环境变量 ${k}` : `更新环境变量 ${k}`}
                        onClick={() => onStartEdit(k, hasStaged ? stagedVal : readableVal)}
                      >
                        {isInherited ? '本机覆盖' : '更新值'}
                      </button>
                      {hasStaged && (
                        <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => onClearStaged(k)}>撤销</button>
                      )}
                      {!isInherited && (
                        <button
                          type="button"
                          className="btn ghost sm"
                          disabled={disabled}
                          aria-label={shadowsGlobal ? `恢复默认环境变量 ${k}` : `移除环境变量 ${k}`}
                          onClick={() => onMarkRemove(k)}
                        >
                          {shadowsGlobal ? '恢复默认' : '移除'}
                        </button>
                      )}
                    </span>
                  </>
                )}
              </div>
            );
          })}

          {visibleCopyExtraKeys.map((k) => (
            <div key={`copy-${k}`} className="ag-env-item">
              <code className="ag-env-key mono">{k}</code>
              <span className="ag-env-mask mono">••••••••</span>
              <span className="ag-env-hint">待沿用自 {prefillSourceLabel || '源配置'}</span>
              <span className="ag-env-acts">
                <button type="button" className="btn ghost sm" disabled={disabled} aria-label={`取消沿用环境变量 ${k}`} onClick={() => onRemoveCopyKey(k)}>移除</button>
              </span>
            </div>
          ))}

          {visibleManualExtraKeys.map((k) => (
            <div key={`manual-${k}`} className="ag-env-item">
              <code className="ag-env-key mono">{k}</code>
              <input
                type={isReadableAgentEnvKey(k) ? 'text' : 'password'}
                className="field mono ag-env-edit"
                aria-label={`手动填写环境变量 ${k} 的值`}
                value={draftEnv.get(k) ?? ''}
                disabled={disabled}
                autoComplete="off"
                spellCheck={false}
                placeholder="手动输入密钥值（不沿用源密钥）"
                onChange={(e) => onUpdateEditValue(k, e.target.value)}
              />
              <span className="ag-env-hint">待手动填写</span>
              <span className="ag-env-acts">
                <button type="button" className="btn ghost sm" disabled={disabled} aria-label={`移除待填写变量 ${k}`} onClick={() => onRemoveManualKey(k)}>移除</button>
              </span>
            </div>
          ))}

          {stagedExtraKeys.map((k) => {
            const val = draftEnv.get(k) ?? '';
            const showReadable = isReadableAgentEnvValue(k, val);
            return (
              <div key={`add-${k}`} className="ag-env-item">
                <code className="ag-env-key mono">{k}</code>
                {showReadable ? (
                  <span className="ag-env-val mono ell" title={val}>{val}</span>
                ) : (
                  <span className="ag-env-mask mono">••••••••</span>
                )}
                <span className="ag-env-hint">待新增</span>
                <span className="ag-env-acts">
                  <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => onClearStaged(k)}>移除</button>
                </span>
              </div>
            );
          })}
        </div>
      )}

      {!isGlobal && isWorker && globalSecretCount > 0 && (
        <div className="ag-field-note">受限节点不自动继承通用密钥；如需复用，可通过上方「从其他配置预填」显式导入。</div>
      )}

      <div className="ag-env-add">
        <input
          type="text"
          className="field mono"
          aria-label={`${adapterLabel} 新增环境变量名`}
          value={newEnvKey}
          disabled={disabled}
          autoComplete="off"
          spellCheck={false}
          placeholder="KEY（如 OLLAMA_HOST）"
          onChange={(e) => onNewEnvKeyChange(e.target.value)}
        />
        <input
          type={newKeyIsReadable ? 'text' : 'password'}
          className="field mono"
          aria-label={`${adapterLabel} 新增环境变量值`}
          value={newEnvVal}
          disabled={disabled}
          autoComplete="off"
          spellCheck={false}
          placeholder={newKeyIsReadable ? 'VALUE（端点 URL 可读展示）' : 'VALUE（密钥单向写入）'}
          onChange={(e) => onNewEnvValChange(e.target.value)}
          onKeyDown={(e) => { if (e.key === 'Enter') { e.preventDefault(); onStageNewEnv(); } }}
        />
        <button
          type="button"
          className="btn ghost sm"
          disabled={disabled || !newEnvKey.trim() || !newEnvVal || Boolean(liveNewKeyError)}
          onClick={onStageNewEnv}
        >
          添加
        </button>
      </div>
      {(liveNewKeyError || envError) && <div className="ag-env-err" role="alert">{liveNewKeyError || envError}</div>}
    </div>
  );
}
