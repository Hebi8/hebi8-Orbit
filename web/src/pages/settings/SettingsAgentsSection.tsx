import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Plus, SlidersHorizontal } from 'lucide-react';
import {
  SessionAdapterValues,
  type AgentProbe,
  type GlobalAgentDefaultView,
  type HubHostView,
  type MachineView,
  type SessionAdapter,
} from '../../generated/protocol';
import { agentDisplayName } from '../../components/AgentAuthCard';
import { DeviceRoleIcon } from '../../components/DeviceRoleIcon';
import { StatusMark } from '../../components/StatusMark';
import { useGlobalAgentDefaults, useVisibleMachines } from '../../hooks/queries';
import { isReadableAgentEnvKey, isReadableAgentEnvValue, validateAgentEnvKey } from '../../lib/agentCaps';
import { cleanMachineName, type SessionMark } from '../../lib/format';
import { AgentDetailPane, type AgentFormDraftCache } from './AgentDetailPane';
import { GLOBAL_AGENT_SCOPE, resolveDefaultAgentAdapter } from './settingsHelpers';

function agentTabMark(scope: string, probe: AgentProbe | undefined): SessionMark {
  if (scope === GLOBAL_AGENT_SCOPE || !probe) return null;
  if (probe.state === 'ready') return 'ready';
  if (probe.state === 'needs_login') return 'needs-you';
  if (probe.state === 'error') return 'failed';
  if (probe.state === 'installing' || probe.state === 'checking') return 'running';
  return null;
}

export interface SettingsAgentsSectionProps {
  machines: MachineView[];
  hubHost?: HubHostView | null;
  actualHubMachineId?: string;
  effectiveLocalId?: string;
  initialAgentDefaults?: Record<string, GlobalAgentDefaultView>;
  scope: string;
  initialAdapter?: string;
  onScopeChange: (nextScope: string) => void;
  onAdapterChange?: (nextAdapter: SessionAdapter) => void;
  onOpenPair: () => void;
  onRefreshAgents: () => void;
}

export function SettingsAgentsSection({
  machines: initialMachines,
  hubHost,
  actualHubMachineId,
  effectiveLocalId,
  initialAgentDefaults,
  scope,
  initialAdapter,
  onScopeChange,
  onAdapterChange,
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
  // Initial mount prefers explicit deep-link adapter -> first attention adapter -> first ready adapter.
  const [selectedAdapter, setSelectedAdapter] = useState<SessionAdapter>(() =>
    resolveDefaultAgentAdapter(activeMachine, initialAdapter),
  );

  // Sync explicit deep-link adapter changes (e.g. clicking a machine's `管理 Agent →` or `详细配置 →`).
  useEffect(() => {
    const raw = (initialAdapter ?? '').trim();
    if (raw && (SessionAdapterValues as readonly string[]).includes(raw)) {
      setSelectedAdapter(raw as SessionAdapter);
    }
  }, [initialAdapter]);

  // Cache non-secret form drafts per `scope::adapter` with monotonic revisions so typing triggers zero parent
  // re-renders, tab/scope switches preserve drafts, and late saves never wipe newer edits.
  const draftsRef = useRef<Record<string, { rev: number; sig: string; draft: AgentFormDraftCache }>>({});
  const draftRevSeqRef = useRef(0);
  const [settledEpochByKey, setSettledEpochByKey] = useState<Record<string, number>>({});
  const handleDraftChange = useCallback(
    (cacheKey: string, next: AgentFormDraftCache | null, expectedRev?: number, fromUnmountedSave?: boolean): number => {
      const cur = draftsRef.current[cacheKey];
      if (!next) {
        if (cur && expectedRev !== undefined && cur.rev !== expectedRev) return cur.rev;
        const hadCached = Boolean(cur);
        delete draftsRef.current[cacheKey];
        if (fromUnmountedSave && hadCached) {
          setSettledEpochByKey((prev) => ({ ...prev, [cacheKey]: (prev[cacheKey] ?? 0) + 1 }));
        }
        return 0;
      }
      const sig = JSON.stringify(next);
      if (cur && cur.sig === sig) return cur.rev;
      const rev = ++draftRevSeqRef.current;
      draftsRef.current[cacheKey] = { rev, sig, draft: next };
      return rev;
    },
    [],
  );

  const handleSelectAdapter = (adp: SessionAdapter) => {
    setSelectedAdapter(adp);
    onAdapterChange?.(adp);
  };

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>Agent</h2>
          <button type="button" className="btn ghost sm" onClick={onOpenPair}>
            <Plus size={12} strokeWidth={1.8} />
            <span>添加机器</span>
          </button>
        </div>

        <div className="ag-scope-bar" role="tablist" aria-label="Agent 配置范围">
          <button
            type="button"
            role="tab"
            data-scope={GLOBAL_AGENT_SCOPE}
            aria-selected={activeScope === GLOBAL_AGENT_SCOPE}
            className={`ag-scope-pill ${activeScope === GLOBAL_AGENT_SCOPE ? 'on' : ''}`}
            onClick={() => onScopeChange(GLOBAL_AGENT_SCOPE)}
          >
            <SlidersHorizontal size={12.5} strokeWidth={1.35} />
            <span>通用默认</span>
          </button>

          {execMachines.map((m) => {
            const selected = activeScope === m.machineId;
            const label = m.displayAlias || cleanMachineName(m);
            const isDuty =
              hubHost?.mode !== 'pure_hub' &&
              Boolean(actualHubMachineId) &&
              m.machineId === actualHubMachineId;
            const isCurrent = Boolean(effectiveLocalId) && m.machineId === effectiveLocalId;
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
                <DeviceRoleIcon
                  machine={m}
                  isActiveDuty={isDuty}
                  isCurrentDevice={isCurrent}
                  size={13}
                />
                <span className="ell">{label}</span>
              </button>
            );
          })}
        </div>

        <div className="ag-tabs" role="tablist" aria-label="Agent">
          {SessionAdapterValues.map((adp) => {
            const active = selectedAdapter === adp;
            const probe = activeMachine?.agents?.find((a) => a.adapter === adp);
            const mark = agentTabMark(activeScope, probe);
            return (
              <button
                key={adp}
                type="button"
                role="tab"
                data-adapter={adp}
                aria-selected={active}
                className={`ag-tab ${active ? 'on' : ''}`}
                onClick={() => handleSelectAdapter(adp)}
              >
                <span>{agentDisplayName(adp)}</span>
                {mark && <StatusMark mark={mark} />}
              </button>
            );
          })}
        </div>

        <AgentDetailPane
          key={`${activeScope}::${selectedAdapter}::${settledEpochByKey[`${activeScope}::${selectedAdapter}`] ?? 0}`}
          scope={activeScope}
          adapter={selectedAdapter}
          machine={activeMachine}
          machines={machines}
          globalDefaults={globalDefaults}
          cachedDraft={draftsRef.current[`${activeScope}::${selectedAdapter}`]?.draft}
          cachedDraftRev={draftsRef.current[`${activeScope}::${selectedAdapter}`]?.rev}
          onDraftChange={handleDraftChange}
          onRefreshAgents={onRefreshAgents}
        />
      </section>
    </div>
  );
}

export interface AgentEnvSectionProps {
  adapterLabel: string;
  isGlobal: boolean;
  disabled: boolean;
  existingEnvKeys: readonly string[];
  readableEnv: Record<string, string>;
  inheritedEnvKeys: readonly string[];
  globalEnvKeys: readonly string[];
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
  disabled,
  existingEnvKeys,
  readableEnv,
  inheritedEnvKeys,
  globalEnvKeys,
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
