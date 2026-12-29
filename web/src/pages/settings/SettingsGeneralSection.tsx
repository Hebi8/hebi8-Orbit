import { useEffect, useState } from 'react';
import { ArrowLeftRight, Copy, LogOut } from 'lucide-react';
import type { UpdateVoiceSettingsRequest, VoiceProviderMode, VoiceSettingsView } from '../../generated/protocol';
import { VisualStyleControls } from '../../components/VisualStyleControls';
import { defaultCurfew } from '../../lib/orbit';
import {
  api,
  errMsg,
  hasDesktopBridge,
  openDesktopSetup,
  setStoredClientToken,
} from '../../lib/api';
import { useImeGuard } from '../../lib/ime';
import { toast, useWorkbenchStore, type OrbitLocale } from '../../store/useWorkbenchStore';

const LOCALE_OPTIONS: ReadonlyArray<{ value: OrbitLocale; label: string }> = [
  { value: 'zh-CN', label: '简体中文' },
  { value: 'ja-JP', label: '日本語' },
  { value: 'en-US', label: 'English' },
];

const VOICE_PROVIDER_OPTIONS: ReadonlyArray<{ value: VoiceProviderMode; label: string }> = [
  { value: 'native', label: '系统原生' },
  { value: 'external', label: '外置兼容服务' },
];

const TTS_SPOKEN_LANG_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: '跟随书面语' },
  { value: 'ja-JP', label: '日本語' },
  { value: 'zh-CN', label: '简体中文' },
  { value: 'en-US', label: 'English' },
];

export interface SettingsGeneralSectionProps {
  workspaceName: string;
  discoveryId: string;
  inDesktop: boolean;
  canOpenHostSetup?: boolean;
  hasCurrentClient: boolean;
  voiceSettings?: VoiceSettingsView;
  onRefreshAll: () => void;
  onCopyValue: (val: string, label: string) => void;
}

export function SettingsGeneralSection({
  workspaceName,
  discoveryId,
  inDesktop,
  canOpenHostSetup,
  hasCurrentClient,
  voiceSettings: voiceSettingsProp,
  onRefreshAll,
  onCopyValue,
}: SettingsGeneralSectionProps) {
  const showHostSetup = canOpenHostSetup ?? inDesktop;
  const orbitLocale = useWorkbenchStore((s) => s.orbitLocale);
  const setOrbitLocale = useWorkbenchStore((s) => s.setOrbitLocale);
  const storedVoiceSettings = useWorkbenchStore((s) => s.voiceSettings);
  const setVoiceSettings = useWorkbenchStore((s) => s.setVoiceSettings);
  const desktopNotificationsEnabled = useWorkbenchStore((s) => s.desktopNotificationsEnabled);
  const setDesktopNotificationsEnabled = useWorkbenchStore((s) => s.setDesktopNotificationsEnabled);
  const cutoff = useWorkbenchStore((s) => s.curfewCutoff);
  const setCutoff = useWorkbenchStore((s) => s.setCurfewCutoff);
  const setWorkspaceNameOverride = useWorkbenchStore((s) => s.setWorkspaceNameOverride);

  const effectiveVoice: VoiceSettingsView = voiceSettingsProp ?? storedVoiceSettings ?? {
    provider: 'native',
    hubNativeAvailable: false,
    hasApiKey: false,
    polishEnabled: false,
    ttsEnabled: false,
  };

  useEffect(() => {
    if (voiceSettingsProp) {
      setVoiceSettings(voiceSettingsProp);
    }
  }, [voiceSettingsProp, setVoiceSettings]);

  const [endpointDraft, setEndpointDraft] = useState(effectiveVoice.endpointUrl ?? '');
  const [modelDraft, setModelDraft] = useState(effectiveVoice.model ?? '');
  const [apiKeyDraft, setApiKeyDraft] = useState('');
  const [vocabDraft, setVocabDraft] = useState(effectiveVoice.customVocabulary ?? '');
  const [polishEndpointDraft, setPolishEndpointDraft] = useState(effectiveVoice.polishEndpointUrl ?? '');
  const [polishModelDraft, setPolishModelDraft] = useState(effectiveVoice.polishModel ?? '');
  const [ttsEndpointDraft, setTtsEndpointDraft] = useState(effectiveVoice.ttsEndpointUrl ?? '');
  const [ttsModelDraft, setTtsModelDraft] = useState(effectiveVoice.ttsModel ?? '');
  const [ttsVoiceDraft, setTtsVoiceDraft] = useState(effectiveVoice.ttsVoice ?? '');
  const [savingVoice, setSavingVoice] = useState(false);

  useEffect(() => {
    setEndpointDraft(effectiveVoice.endpointUrl ?? '');
    setModelDraft(effectiveVoice.model ?? '');
    setVocabDraft(effectiveVoice.customVocabulary ?? '');
    setPolishEndpointDraft(effectiveVoice.polishEndpointUrl ?? '');
    setPolishModelDraft(effectiveVoice.polishModel ?? '');
    setTtsEndpointDraft(effectiveVoice.ttsEndpointUrl ?? '');
    setTtsModelDraft(effectiveVoice.ttsModel ?? '');
    setTtsVoiceDraft(effectiveVoice.ttsVoice ?? '');
  }, [
    effectiveVoice.endpointUrl,
    effectiveVoice.model,
    effectiveVoice.customVocabulary,
    effectiveVoice.polishEndpointUrl,
    effectiveVoice.polishModel,
    effectiveVoice.ttsEndpointUrl,
    effectiveVoice.ttsModel,
    effectiveVoice.ttsVoice,
  ]);

  const saveVoicePatch = async (patch: UpdateVoiceSettingsRequest, successMsg: string) => {
    setSavingVoice(true);
    try {
      const updated = await api.updateVoiceSettings(patch);
      setVoiceSettings(updated);
      if (patch.apiKey !== undefined) {
        setApiKeyDraft('');
      }
      onRefreshAll();
      toast(successMsg);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSavingVoice(false);
    }
  };

  const [desktopNotifSupported, setDesktopNotifSupported] = useState<boolean | null>(() =>
    inDesktop || hasDesktopBridge() ? null : false,
  );
  const [notifPerm, setNotifPerm] = useState<NotificationPermission | 'unsupported'>(() =>
    typeof Notification === 'undefined' ? 'unsupported' : Notification.permission,
  );

  useEffect(() => {
    if (!inDesktop && !hasDesktopBridge()) {
      setDesktopNotifSupported(false);
      return;
    }
    let cancelled = false;
    void api.getDesktopNotificationSupport().then((res) => {
      if (!cancelled) setDesktopNotifSupported(Boolean(res.supported));
    });
    return () => {
      cancelled = true;
    };
  }, [inDesktop]);

  useEffect(() => {
    if (typeof Notification === 'undefined') return;
    const syncPerm = () => setNotifPerm(Notification.permission);
    window.addEventListener('focus', syncPerm);
    return () => window.removeEventListener('focus', syncPerm);
  }, []);

  const effectiveNotifStatus: NotificationPermission | 'unsupported' | 'checking' =
    desktopNotifSupported === true
      ? 'granted'
      : desktopNotifSupported === null
        ? 'checking'
        : notifPerm;

  const requestSystemNotifPermission = async () => {
    if (typeof Notification === 'undefined') return;
    try {
      const next = await Notification.requestPermission();
      setNotifPerm(next);
      if (next === 'granted') {
        setDesktopNotificationsEnabled(true);
        toast('已开启系统通知权限');
      } else if (next === 'denied') {
        toast('浏览器已拦截系统通知权限', 'err');
      }
    } catch {
      // ignore permission prompt cancellation
    }
  };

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
          <div className="set-v voice-settings-col">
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

            <div className="voice-settings-sub">
              <div className="voice-settings-line">
                <span className="voice-settings-lbl">听写引擎</span>
                <div className="seg set-seg" role="group" aria-label="听写引擎">
                  {VOICE_PROVIDER_OPTIONS.map((opt) => (
                    <button
                      key={opt.value}
                      type="button"
                      disabled={savingVoice}
                      className={effectiveVoice.provider === opt.value ? 'on' : ''}
                      aria-pressed={effectiveVoice.provider === opt.value}
                      onClick={() => {
                        if (effectiveVoice.provider !== opt.value) {
                          void saveVoicePatch({ provider: opt.value }, `已切换听写引擎：${opt.label}`);
                        }
                      }}
                    >
                      {opt.label}
                    </button>
                  ))}
                </div>
                {effectiveVoice.provider === 'native' && (
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    {effectiveVoice.hubNativeAvailable
                      ? '桌面端与浏览器优先使用本机语音，无 Web Speech 时自动走 Hub 原生转写'
                      : '桌面端与浏览器使用系统原生听写'}
                  </span>
                )}
              </div>

              {effectiveVoice.provider === 'external' && (
                <div className="voice-settings-card" aria-label="外置语音转写配置">
                  <div className="voice-settings-grid">
                    <label className="voice-settings-field">
                      <span className="voice-settings-lbl">Endpoint URL</span>
                      <input
                        className="field"
                        type="url"
                        placeholder="http://127.0.0.1:8000/v1/audio/transcriptions"
                        value={endpointDraft}
                        onChange={(e) => setEndpointDraft(e.target.value)}
                      />
                    </label>
                    <label className="voice-settings-field">
                      <span className="voice-settings-lbl">Model</span>
                      <input
                        className="field"
                        type="text"
                        placeholder="whisper-1"
                        value={modelDraft}
                        onChange={(e) => setModelDraft(e.target.value)}
                      />
                    </label>
                    <label className="voice-settings-field">
                      <span className="voice-settings-lbl">
                        API Key {effectiveVoice.hasApiKey ? '（已配置）' : '（可选）'}
                      </span>
                      <div className="set-inline">
                        <input
                          className="field"
                          type="password"
                          autoComplete="off"
                          placeholder={effectiveVoice.hasApiKey ? '留空保持不变，输入新密钥覆盖' : '可选 Bearer API Key'}
                          value={apiKeyDraft}
                          onChange={(e) => setApiKeyDraft(e.target.value)}
                        />
                        {effectiveVoice.hasApiKey && (
                          <button
                            type="button"
                            className="btn ghost sm"
                            disabled={savingVoice}
                            onClick={() => void saveVoicePatch({ apiKey: '' }, '已清空语音服务 API Key')}
                          >
                            清空密钥
                          </button>
                        )}
                      </div>
                    </label>
                  </div>
                  <div className="set-inline">
                    <button
                      type="button"
                      className="btn pri sm"
                      disabled={savingVoice}
                      onClick={() => {
                        const patch: UpdateVoiceSettingsRequest = {
                          provider: 'external',
                          endpointUrl: endpointDraft.trim(),
                          model: modelDraft.trim(),
                        };
                        if (apiKeyDraft.trim()) {
                          patch.apiKey = apiKeyDraft.trim();
                        }
                        void saveVoicePatch(patch, '已保存外置语音转写配置');
                      }}
                    >
                      保存外置配置
                    </button>
                  </div>
                </div>
              )}

              <div className="voice-settings-field">
                <span className="voice-settings-lbl">自定义热词</span>
                <div className="set-inline">
                  <input
                    className="field"
                    type="text"
                    aria-label="自定义热词"
                    placeholder="逗号分隔，例如：hebi8-Orbit, Ryugi, worktree, bus_say"
                    value={vocabDraft}
                    onChange={(e) => setVocabDraft(e.target.value)}
                  />
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={savingVoice}
                    onClick={() =>
                      void saveVoicePatch({ customVocabulary: vocabDraft.trim() }, '已保存自定义热词')
                    }
                  >
                    保存热词
                  </button>
                </div>
              </div>

              <div className="voice-settings-polish">
                <div className="set-inline">
                  <button
                    type="button"
                    className={`set-switch ${effectiveVoice.polishEnabled ? 'on' : ''}`}
                    role="switch"
                    aria-labelledby="voice-polish-label"
                    aria-checked={effectiveVoice.polishEnabled}
                    disabled={savingVoice}
                    onClick={() =>
                      void saveVoicePatch(
                        { polishEnabled: !effectiveVoice.polishEnabled },
                        !effectiveVoice.polishEnabled ? '已开启听写文本纠偏' : '已关闭听写文本纠偏',
                      )
                    }
                  >
                    <span className="set-switch-thumb" />
                  </button>
                  <span id="voice-polish-label" style={{ fontSize: 12.5 }}>
                    听写文本纠偏 (Polish)
                  </span>
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    对系统原生与外置兼容听写均生效，仅纠偏同音代码词与去口水词
                  </span>
                </div>

                {effectiveVoice.polishEnabled && (
                  <div className="voice-settings-card" aria-label="听写文本纠偏配置">
                    <div className="voice-settings-grid">
                      <label className="voice-settings-field">
                        <span className="voice-settings-lbl">Polish Endpoint URL（可选，留空自动复用同源地址）</span>
                        <input
                          className="field"
                          type="url"
                          placeholder="http://127.0.0.1:11434/v1/chat/completions"
                          value={polishEndpointDraft}
                          onChange={(e) => setPolishEndpointDraft(e.target.value)}
                        />
                      </label>
                      <label className="voice-settings-field">
                        <span className="voice-settings-lbl">Polish Model（可选）</span>
                        <input
                          className="field"
                          type="text"
                          placeholder="gpt-4o-mini / qwen2.5:7b"
                          value={polishModelDraft}
                          onChange={(e) => setPolishModelDraft(e.target.value)}
                        />
                      </label>
                      {effectiveVoice.provider === 'native' && (
                        <label className="voice-settings-field">
                          <span className="voice-settings-lbl">
                            API Key {effectiveVoice.hasApiKey ? '（已配置）' : '（可选）'}
                          </span>
                          <div className="set-inline">
                            <input
                              className="field"
                              type="password"
                              autoComplete="off"
                              placeholder={effectiveVoice.hasApiKey ? '留空保持不变，输入新密钥覆盖' : '可选 Bearer API Key'}
                              value={apiKeyDraft}
                              onChange={(e) => setApiKeyDraft(e.target.value)}
                            />
                            {effectiveVoice.hasApiKey && (
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={savingVoice}
                                onClick={() => void saveVoicePatch({ apiKey: '' }, '已清空语音服务 API Key')}
                              >
                                清空密钥
                              </button>
                            )}
                          </div>
                        </label>
                      )}
                    </div>
                    <div className="set-inline">
                      <button
                        type="button"
                        className="btn pri sm"
                        disabled={savingVoice}
                        onClick={() => {
                          const patch: UpdateVoiceSettingsRequest = {
                            polishEnabled: true,
                            polishEndpointUrl: polishEndpointDraft.trim(),
                            polishModel: polishModelDraft.trim(),
                          };
                          if (effectiveVoice.provider === 'native' && apiKeyDraft.trim()) {
                            patch.apiKey = apiKeyDraft.trim();
                          }
                          void saveVoicePatch(patch, '已保存听写纠偏配置');
                        }}
                      >
                        保存纠偏配置
                      </button>
                    </div>
                  </div>
                )}
              </div>

              <div className="voice-settings-tts">
                <div className="set-inline">
                  <button
                    type="button"
                    className={`set-switch ${effectiveVoice.ttsEnabled ? 'on' : ''}`}
                    role="switch"
                    aria-labelledby="voice-tts-label"
                    aria-checked={effectiveVoice.ttsEnabled}
                    disabled={savingVoice}
                    onClick={() =>
                      void saveVoicePatch(
                        { ttsEnabled: !effectiveVoice.ttsEnabled },
                        !effectiveVoice.ttsEnabled ? '已开启外置语音播报 (TTS)' : '已切换为浏览器内置朗读兜底',
                      )
                    }
                  >
                    <span className="set-switch-thumb" />
                  </button>
                  <span id="voice-tts-label" style={{ fontSize: 12.5 }}>
                    语音播报与纯语音模式 (TTS)
                  </span>
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    未配置外置 TTS 时自动回退浏览器朗读
                  </span>
                </div>

                <div className="voice-settings-line">
                  <span className="voice-settings-lbl">口语播报语言</span>
                  <div className="seg set-seg" role="group" aria-label="口语播报语言">
                    {TTS_SPOKEN_LANG_OPTIONS.map((opt) => {
                      const active = (effectiveVoice.ttsSpokenLang ?? '') === opt.value;
                      return (
                        <button
                          key={opt.value || 'auto'}
                          type="button"
                          disabled={savingVoice}
                          className={active ? 'on' : ''}
                          aria-pressed={active}
                          onClick={() => {
                            if (!active) {
                              void saveVoicePatch(
                                { ttsSpokenLang: opt.value },
                                `已切换口语播报语言：${opt.label}`,
                              );
                            }
                          }}
                        >
                          {opt.label}
                        </button>
                      );
                    })}
                  </div>
                </div>

                {effectiveVoice.ttsEnabled && (
                  <div className="voice-settings-card" aria-label="语音播报与纯语音模式配置">
                    <div className="voice-settings-grid">
                      <label className="voice-settings-field">
                        <span className="voice-settings-lbl">TTS 服务地址（OpenAI 兼容 /v1/audio/speech）</span>
                        <input
                          className="field"
                          type="url"
                          placeholder="http://127.0.0.1:8766"
                          value={ttsEndpointDraft}
                          onChange={(e) => setTtsEndpointDraft(e.target.value)}
                        />
                      </label>
                      <label className="voice-settings-field">
                        <span className="voice-settings-lbl">TTS Model</span>
                        <input
                          className="field"
                          type="text"
                          placeholder="Irodori-TTS-v4.1-Small-MF-fp16"
                          value={ttsModelDraft}
                          onChange={(e) => setTtsModelDraft(e.target.value)}
                        />
                      </label>
                      <label className="voice-settings-field">
                        <span className="voice-settings-lbl">音色标识 (Voice)</span>
                        <input
                          className="field"
                          type="text"
                          placeholder="assistant-ja"
                          value={ttsVoiceDraft}
                          onChange={(e) => setTtsVoiceDraft(e.target.value)}
                        />
                      </label>
                    </div>
                    <div className="set-inline">
                      <button
                        type="button"
                        className="btn pri sm"
                        disabled={savingVoice}
                        onClick={() =>
                          void saveVoicePatch(
                            {
                              ttsEnabled: true,
                              ttsEndpointUrl: ttsEndpointDraft.trim(),
                              ttsModel: ttsModelDraft.trim(),
                              ttsVoice: ttsVoiceDraft.trim(),
                            },
                            '已保存语音播报配置',
                          )
                        }
                      >
                        保存语音播报配置
                      </button>
                    </div>
                  </div>
                )}
              </div>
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

        <div className="set-row">
          <div className="set-k" id="session-notify-label">会话通知</div>
          <div className="set-v">
            <div className="set-inline">
              <button
                type="button"
                className={`set-switch ${desktopNotificationsEnabled ? 'on' : ''}`}
                role="switch"
                aria-labelledby="session-notify-label"
                aria-checked={desktopNotificationsEnabled}
                onClick={() => {
                  const next = !desktopNotificationsEnabled;
                  setDesktopNotificationsEnabled(next);
                  if (next && effectiveNotifStatus === 'default') {
                    void requestSystemNotifPermission();
                  }
                }}
              >
                <span className="set-switch-thumb" />
              </button>
              <span style={{ fontSize: 12.5 }}>启用系统通知</span>
              {effectiveNotifStatus === 'default' && (
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => void requestSystemNotifPermission()}
                >
                  开启系统通知权限
                </button>
              )}
              {effectiveNotifStatus === 'granted' && (
                <span className="ok-t" style={{ fontSize: 11.5 }}>已开启</span>
              )}
              {effectiveNotifStatus === 'denied' && (
                <span className="faint" style={{ fontSize: 11.5 }}>浏览器已拦截，请在系统设置中允许</span>
              )}
              {effectiveNotifStatus === 'unsupported' && (
                <span className="faint" style={{ fontSize: 11.5 }}>当前环境不支持系统通知</span>
              )}
            </div>
          </div>
        </div>
      </section>

      {(showHostSetup || hasCurrentClient) && (
        <section className="set-sec">
          <div className="set-hd">
            <h2>连接与会话</h2>
          </div>

          {showHostSetup && (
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
