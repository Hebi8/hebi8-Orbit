import { useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { RefreshCw, RotateCcw } from 'lucide-react';
import { useRolloverSettings } from '../../hooks/queries';
import { api, errMsg, type SessionRolloverConfig } from '../../lib/api';
import { toast } from '../../store/useWorkbenchStore';
import {
  DEFAULT_ROLLOVER_CONFIG,
  formatRatioPct,
  formatTokensK,
  isRolloverConfigEqual,
  isRolloverDefault,
  parseAndValidateRolloverDraft,
  rolloverConfigToDraft,
  type RolloverFormDraft,
} from './settingsHelpers';

export function SettingsSessionSection() {
  const qc = useQueryClient();
  const rolloverQ = useRolloverSettings(true);

  const serverConfig = rolloverQ.data ?? null;
  const unavailable = rolloverQ.isError && !serverConfig;
  const initialLoading = !serverConfig && !unavailable;

  const [draft, setDraft] = useState<RolloverFormDraft>(() =>
    rolloverConfigToDraft(serverConfig ?? DEFAULT_ROLLOVER_CONFIG),
  );
  const [hydrated, setHydrated] = useState(Boolean(serverConfig));
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);

  // Hydrate draft strictly from the returned server config once initial GET completes;
  // inputs stay disabled until `hydrated` is true so defaults can never overwrite Hub settings.
  useEffect(() => {
    if (!serverConfig) return;
    if (!hydrated || !dirty) {
      setDraft(rolloverConfigToDraft(serverConfig));
      setHydrated(true);
      setDirty(false);
    }
  }, [serverConfig, hydrated, dirty]);

  const inputsDisabled = unavailable || !hydrated || !serverConfig || saving;

  const parsed = useMemo(() => parseAndValidateRolloverDraft(draft), [draft]);
  const hasChanges = useMemo(() => {
    if (!serverConfig || !hydrated) return false;
    if (!parsed.ok) return true;
    return !isRolloverConfigEqual(parsed.value, serverConfig);
  }, [parsed, serverConfig, hydrated]);

  const isDraftDefault = useMemo(() => {
    if (!parsed.ok) return false;
    return isRolloverDefault(parsed.value);
  }, [parsed]);

  const updateField = <K extends keyof RolloverFormDraft>(key: K, value: RolloverFormDraft[K]) => {
    if (inputsDisabled) return;
    setDirty(true);
    setDraft((prev) => ({ ...prev, [key]: value }));
  };

  const resetToDefaults = () => {
    if (inputsDisabled) return;
    setDirty(true);
    setDraft(rolloverConfigToDraft(DEFAULT_ROLLOVER_CONFIG));
  };

  const saveRollover = async () => {
    if (!parsed.ok || inputsDisabled || !hasChanges) return;
    setSaving(true);
    try {
      const updated = await api.updateRolloverSettings(parsed.value);
      qc.setQueryData<SessionRolloverConfig>(['rollover-settings'], updated);
      setDraft(rolloverConfigToDraft(updated));
      setHydrated(true);
      setDirty(false);
      toast('已保存自动节点切换配置');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>自动节点切换（Linear Session Rollover）</h2>
          {!unavailable && (
            <button
              type="button"
              className="btn ghost sm"
              disabled={inputsDisabled || isDraftDefault}
              onClick={resetToDefaults}
            >
              <RotateCcw size={11.5} strokeWidth={1.7} /> 恢复默认
            </button>
          )}
        </div>

        <p className="set-lead">
          当底层 ACP 会话的上下文持续增长时，Orbit 会按下方阈值自动开启新节点并携带精简摘要无缝延续任务，无需依赖不稳定的{' '}
          <code className="mono">/compact</code> 压缩命令。
        </p>

        {unavailable && (
          <div className="set-note-bar">
            <span>
              当前 Hub 尚未启用自动节点切换配置接口，以下仅展示默认参数。
            </span>
            <button
              type="button"
              className="btn ghost sm"
              onClick={() => void rolloverQ.refetch()}
            >
              <RefreshCw size={11.5} strokeWidth={1.7} className={rolloverQ.isFetching ? 'spin-ico' : ''} />
              重试
            </button>
          </div>
        )}

        <div className={`set-panel ${unavailable || initialLoading ? 'is-disabled' : ''}`}>
          <div className="set-panel-row">
            <div className="set-panel-meta">
              <div className="set-panel-title">启用自动节点切换</div>
              <div className="set-panel-sub">
                默认阈值：{formatTokensK(DEFAULT_ROLLOVER_CONFIG.minTokens)} / {formatRatioPct(DEFAULT_ROLLOVER_CONFIG.windowRatio)} 软触发，
                {formatTokensK(DEFAULT_ROLLOVER_CONFIG.maxTokens)} / {formatRatioPct(DEFAULT_ROLLOVER_CONFIG.maxWindowRatio)} 强制触发，
                间隔至少 {formatTokensK(DEFAULT_ROLLOVER_CONFIG.minDeltaTokens)}
              </div>
            </div>
            <button
              type="button"
              role="switch"
              aria-checked={draft.enabled}
              aria-label="启用自动节点切换"
              className={`set-switch ${draft.enabled ? 'on' : ''}`}
              disabled={inputsDisabled}
              onClick={() => updateField('enabled', !draft.enabled)}
            >
              <span className="set-switch-thumb" />
            </button>
          </div>

          <div className={`set-rollover-grid ${!draft.enabled ? 'is-muted' : ''}`}>
            <label className="set-num-field">
              <span className="set-num-lbl">最小切换阈值</span>
              <div className="set-num-input-wrap">
                <input
                  type="number"
                  inputMode="decimal"
                  min={0}
                  max={5000}
                  step="any"
                  className="field mono"
                  value={draft.minTokensK}
                  disabled={inputsDisabled}
                  onChange={(e) => updateField('minTokensK', e.target.value)}
                />
                <span className="set-num-unit mono">K</span>
              </div>
              <span className="set-num-hint">
                默认 {formatTokensK(DEFAULT_ROLLOVER_CONFIG.minTokens)} · 需同时达到最小窗口占比
              </span>
            </label>

            <label className="set-num-field">
              <span className="set-num-lbl">强制切换上限</span>
              <div className="set-num-input-wrap">
                <input
                  type="number"
                  inputMode="decimal"
                  min={0}
                  max={5000}
                  step="any"
                  className="field mono"
                  value={draft.maxTokensK}
                  disabled={inputsDisabled}
                  onChange={(e) => updateField('maxTokensK', e.target.value)}
                />
                <span className="set-num-unit mono">K</span>
              </div>
              <span className="set-num-hint">
                默认 {formatTokensK(DEFAULT_ROLLOVER_CONFIG.maxTokens)} · 超过该 token 数立即切换
              </span>
            </label>

            <label className="set-num-field">
              <span className="set-num-lbl">最小窗口占比</span>
              <div className="set-num-input-wrap">
                <input
                  type="number"
                  inputMode="decimal"
                  min={5}
                  max={95}
                  step="any"
                  className="field mono"
                  value={draft.windowRatioPct}
                  disabled={inputsDisabled}
                  onChange={(e) => updateField('windowRatioPct', e.target.value)}
                />
                <span className="set-num-unit mono">%</span>
              </div>
              <span className="set-num-hint">
                默认 {formatRatioPct(DEFAULT_ROLLOVER_CONFIG.windowRatio)} · 与最小切换阈值组合判断
              </span>
            </label>

            <label className="set-num-field">
              <span className="set-num-lbl">强制窗口占比</span>
              <div className="set-num-input-wrap">
                <input
                  type="number"
                  inputMode="decimal"
                  min={5}
                  max={98}
                  step="any"
                  className="field mono"
                  value={draft.maxWindowRatioPct}
                  disabled={inputsDisabled}
                  onChange={(e) => updateField('maxWindowRatioPct', e.target.value)}
                />
                <span className="set-num-unit mono">%</span>
              </div>
              <span className="set-num-hint">
                默认 {formatRatioPct(DEFAULT_ROLLOVER_CONFIG.maxWindowRatio)} · 达到模型上下文占比上限时触发
              </span>
            </label>

            <label className="set-num-field">
              <span className="set-num-lbl">最小增量间隔</span>
              <div className="set-num-input-wrap">
                <input
                  type="number"
                  inputMode="decimal"
                  min={0}
                  max={5000}
                  step="any"
                  className="field mono"
                  value={draft.minDeltaTokensK}
                  disabled={inputsDisabled}
                  onChange={(e) => updateField('minDeltaTokensK', e.target.value)}
                />
                <span className="set-num-unit mono">K</span>
              </div>
              <span className="set-num-hint">
                默认 {formatTokensK(DEFAULT_ROLLOVER_CONFIG.minDeltaTokens)} · 两次切换间至少新增 token 数
              </span>
            </label>
          </div>

          <div className="set-panel-foot">
            <div className="set-panel-foot-msg">
              {initialLoading ? (
                <span className="faint">正在读取当前配置…</span>
              ) : !parsed.ok ? (
                <span className="bad-t">{parsed.error}</span>
              ) : hasChanges && !unavailable ? (
                <span className="muted">有未保存的更改</span>
              ) : (
                <span className="faint">
                  {unavailable ? '接口就绪后可保存自定义阈值' : '变更将在下一次回合结算时生效'}
                </span>
              )}
            </div>
            {!unavailable && (
              <div className="set-inline">
                {dirty && serverConfig && (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={saving}
                    onClick={() => {
                      setDraft(rolloverConfigToDraft(serverConfig));
                      setDirty(false);
                    }}
                  >
                    取消
                  </button>
                )}
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={!parsed.ok || !hasChanges || inputsDisabled}
                  onClick={() => void saveRollover()}
                >
                  {saving ? '保存中…' : '保存配置'}
                </button>
              </div>
            )}
          </div>
        </div>
      </section>

      <section className="set-sec">
        <div className="set-hd">
          <h2>推理过程展示</h2>
        </div>

        <div className="set-panel">
          <div className="set-panel-row">
            <div className="set-panel-meta">
              <div className="set-panel-title">单块折叠与实时摘要预览（Option C）</div>
              <div className="set-panel-sub">
                执行中在过程栏顶部实时预览当前思考摘要，结束后收拢为单个可展开过程块；工具步骤（含非零退出）均以中性低刺激样式记录，历次回答正文始终保持可见。
              </div>
            </div>
            <span className="faint" style={{ fontSize: 11.5, flexShrink: 0 }}>
              默认开启
            </span>
          </div>
        </div>
      </section>
    </div>
  );
}
