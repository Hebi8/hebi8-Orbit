import { useState } from 'react';
import { ArrowLeftRight, Copy, LogOut } from 'lucide-react';
import { VisualStyleControls } from '../../components/VisualStyleControls';
import { defaultCurfew } from '../../lib/orbit';
import { api, errMsg, openDesktopSetup, setStoredClientToken } from '../../lib/api';
import { useImeGuard } from '../../lib/ime';
import { toast, useWorkbenchStore, type OrbitLocale } from '../../store/useWorkbenchStore';

const LOCALE_OPTIONS: ReadonlyArray<{ value: OrbitLocale; label: string }> = [
  { value: 'zh-CN', label: '简体中文' },
  { value: 'ja-JP', label: '日本語' },
  { value: 'en-US', label: 'English' },
];

export interface SettingsGeneralSectionProps {
  workspaceName: string;
  discoveryId: string;
  inDesktop: boolean;
  hasCurrentClient: boolean;
  onRefreshAll: () => void;
  onCopyValue: (val: string, label: string) => void;
}

export function SettingsGeneralSection({
  workspaceName,
  discoveryId,
  inDesktop,
  hasCurrentClient,
  onRefreshAll,
  onCopyValue,
}: SettingsGeneralSectionProps) {
  const orbitLocale = useWorkbenchStore((s) => s.orbitLocale);
  const setOrbitLocale = useWorkbenchStore((s) => s.setOrbitLocale);
  const cutoff = useWorkbenchStore((s) => s.curfewCutoff);
  const setCutoff = useWorkbenchStore((s) => s.setCurfewCutoff);
  const setWorkspaceNameOverride = useWorkbenchStore((s) => s.setWorkspaceNameOverride);

  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState(workspaceName);
  const [savingName, setSavingName] = useState(false);
  const ime = useImeGuard();

  const saveWorkspaceName = async () => {
    const trimmed = nameDraft.trim();
    if (!trimmed) return;
    setSavingName(true);
    try {
      await api.updateNetworkSettings({ workspaceName: trimmed });
      setWorkspaceNameOverride('');
      setEditingName(false);
      onRefreshAll();
      toast(`已更新工作区名称：${trimmed}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSavingName(false);
    }
  };

  const logoutCurrentDevice = async () => {
    try {
      await api.logoutClient();
    } catch {
      // ignore if already revoked
    } finally {
      setStoredClientToken('');
      window.location.reload();
    }
  };

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>常规与外观</h2>
        </div>

        <div className="set-row">
          <div className="set-k">工作区名称</div>
          <div className="set-v">
            {editingName ? (
              <div className="set-inline">
                <input
                  className="field"
                  style={{ maxWidth: 260 }}
                  value={nameDraft}
                  onChange={(e) => setNameDraft(e.target.value)}
                  {...ime.compositionProps}
                  onKeyDown={(e) => {
                    if (ime.isImeEnter(e)) return;
                    if (e.key === 'Enter') void saveWorkspaceName();
                    if (e.key === 'Escape') setEditingName(false);
                  }}
                  autoFocus
                />
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={savingName || !nameDraft.trim()}
                  onClick={() => void saveWorkspaceName()}
                >
                  保存
                </button>
                <button type="button" className="btn ghost sm" onClick={() => setEditingName(false)}>
                  取消
                </button>
              </div>
            ) : (
              <div className="set-inline">
                <b>{workspaceName}</b>
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => {
                    setNameDraft(workspaceName);
                    setEditingName(true);
                  }}
                >
                  改名
                </button>
              </div>
            )}
          </div>
        </div>

        {discoveryId && (
          <div className="set-row">
            <div className="set-k">网络发现 ID</div>
            <div className="set-v">
              <div className="set-inline">
                <code className="set-id-code mono">{discoveryId}</code>
                <button
                  type="button"
                  className="btn ghost sm"
                  title="复制工作区网络发现 ID"
                  onClick={() => onCopyValue(discoveryId, '网络 ID')}
                >
                  <Copy size={11.5} strokeWidth={1.7} /> 复制网络 ID
                </button>
              </div>
            </div>
          </div>
        )}

        <div className="set-row">
          <div className="set-k">界面外观</div>
          <div className="set-v">
            <div className="set-inline">
              <VisualStyleControls />
              <span className="faint" style={{ fontSize: 11.5 }}>
                也可通过 ⌘K 随时切换
              </span>
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">语言与语音</div>
          <div className="set-v">
            <div className="set-inline">
              <div className="seg set-seg" role="group" aria-label="语言与语音">
                {LOCALE_OPTIONS.map((opt) => (
                  <button
                    key={opt.value}
                    type="button"
                    className={orbitLocale === opt.value ? 'on' : ''}
                    aria-pressed={orbitLocale === opt.value}
                    onClick={() => setOrbitLocale(opt.value)}
                  >
                    {opt.label}
                  </button>
                ))}
              </div>
              <span className="faint" style={{ fontSize: 11.5 }}>
                语音听写同步使用此语言，后续界面多语言亦沿用此项
              </span>
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k" id="curfew-label">夜间自动物理隔断</div>
          <div className="set-v">
            <div className="set-inline curfew-controls">
              <button type="button" className={`set-switch ${cutoff.enabled ? 'on' : ''}`} role="switch" aria-labelledby="curfew-label"
                aria-checked={cutoff.enabled} onClick={() => setCutoff({ ...cutoff, enabled: !cutoff.enabled })}><span className="set-switch-thumb" /></button>
              <input type="time" aria-label="开始静默" value={cutoff.timeHHMM}
                onChange={(e) => { if (e.target.value) setCutoff({ ...cutoff, timeHHMM: e.target.value }); }} />
              <span className="muted">至</span>
              <input type="time" aria-label="自动接续" value={cutoff.resumeHHMM ?? defaultCurfew.resumeHHMM}
                onChange={(e) => { if (e.target.value) setCutoff({ ...cutoff, resumeHHMM: e.target.value }); }} />
            </div>
          </div>
        </div>
      </section>

      {(inDesktop || hasCurrentClient) && (
        <section className="set-sec">
          <div className="set-hd">
            <h2>连接与会话</h2>
          </div>

          {inDesktop && (
            <div className="set-row">
              <div className="set-k">切换网络</div>
              <div className="set-v">
                <div className="set-inline">
                  <button type="button" className="btn ghost sm" onClick={() => openDesktopSetup()}>
                    <ArrowLeftRight size={12} strokeWidth={1.7} /> 打开网络引导
                  </button>
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    连接或配对至其他 Orbit 工作区网络
                  </span>
                </div>
              </div>
            </div>
          )}

          {hasCurrentClient && (
            <div className="set-row">
              <div className="set-k">当前设备</div>
              <div className="set-v">
                <div className="set-inline">
                  <button
                    type="button"
                    className="btn ghost sm bad-t"
                    onClick={() => void logoutCurrentDevice()}
                  >
                    <LogOut size={12} strokeWidth={1.7} /> 退出登录
                  </button>
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    撤销当前浏览器/客户端的访问令牌
                  </span>
                </div>
              </div>
            </div>
          )}
        </section>
      )}
    </div>
  );
}
