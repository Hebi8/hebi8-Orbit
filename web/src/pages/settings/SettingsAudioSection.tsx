import { useEffect, useState } from 'react';
import type { UpdateVoiceSettingsRequest, VoiceProviderMode, VoiceSettingsView } from '../../generated/protocol';
import { api, errMsg } from '../../lib/api';
import { toast, useWorkbenchStore } from '../../store/useWorkbenchStore';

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

export interface SettingsAudioSectionProps {
  voiceSettings?: VoiceSettingsView;
  onRefreshAll: () => void;
}

export function SettingsAudioSection({
  voiceSettings: voiceSettingsProp,
  onRefreshAll,
}: SettingsAudioSectionProps) {
  const storedVoiceSettings = useWorkbenchStore((s) => s.voiceSettings);
  const setVoiceSettings = useWorkbenchStore((s) => s.setVoiceSettings);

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

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>音频与语音</h2>
        </div>

        <div className="set-row">
          <div className="set-k">听写与热词</div>
          <div className="set-v voice-settings-col">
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
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">语音播报</div>
          <div className="set-v voice-settings-col">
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
      </section>
    </div>
  );
}
