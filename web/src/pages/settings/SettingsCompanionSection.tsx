import { useEffect, useRef, useState, type ChangeEvent } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { RotateCcw, Upload } from 'lucide-react';
import type { BootstrapResponse, CompanionSettingsView } from '../../generated/protocol';
import { CompanionAvatar, DEFAULT_COMPANION_NAME } from '../../components/CompanionIdentity';
import { api, errMsg } from '../../lib/api';
import { useImeGuard } from '../../lib/ime';
import { sha256Hex } from '../../lib/mediaUpload';
import { toast, useWorkbenchStore } from '../../store/useWorkbenchStore';

const MAX_AVATAR_BYTES = 8 * 1024 * 1024;
const DEFAULT_WAKE_BATCH_THRESHOLD = 3;
const MIN_WAKE_BATCH_THRESHOLD = 1;
const MAX_WAKE_BATCH_THRESHOLD = 20;

export interface SettingsCompanionSectionProps {
  companionSettings?: CompanionSettingsView;
  onRefreshAll: () => void;
}

export function SettingsCompanionSection({
  companionSettings: companionProp,
  onRefreshAll,
}: SettingsCompanionSectionProps) {
  const qc = useQueryClient();
  const stored = useWorkbenchStore((s) => s.companionSettings);
  const setCompanionSettings = useWorkbenchStore((s) => s.setCompanionSettings);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const ime = useImeGuard();

  const current: CompanionSettingsView = companionProp ?? stored ?? {
    displayName: DEFAULT_COMPANION_NAME,
  };

  useEffect(() => {
    if (companionProp) {
      setCompanionSettings(companionProp);
    }
  }, [companionProp, setCompanionSettings]);

  const currentThreshold = current.wakeBatchThreshold ?? DEFAULT_WAKE_BATCH_THRESHOLD;
  const [nameDraft, setNameDraft] = useState(current.displayName || DEFAULT_COMPANION_NAME);
  const [batchDraft, setBatchDraft] = useState(String(currentThreshold));
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    setNameDraft(current.displayName || DEFAULT_COMPANION_NAME);
  }, [current.displayName]);

  useEffect(() => {
    setBatchDraft(String(currentThreshold));
  }, [currentThreshold]);

  const applyUpdated = (updated: CompanionSettingsView) => {
    setCompanionSettings(updated);
    qc.setQueryData<CompanionSettingsView>(['companion-settings'], updated);
    qc.setQueryData<BootstrapResponse>(['bootstrap'], (prev) =>
      prev ? { ...prev, companionSettings: updated } : prev,
    );
    onRefreshAll();
  };

  const saveDisplayName = async () => {
    const trimmed = nameDraft.trim();
    setSaving(true);
    try {
      const updated = await api.updateCompanionSettings({ displayName: trimmed });
      applyUpdated(updated);
      setNameDraft(updated.displayName || DEFAULT_COMPANION_NAME);
      toast(`已更新主线助手名称：${updated.displayName}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSaving(false);
    }
  };

  const handleAvatarFile = async (e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = '';
    if (!file) return;
    if (file.type && !file.type.startsWith('image/')) {
      toast('请选择图片文件作为头像', 'err');
      return;
    }
    if (file.size > MAX_AVATAR_BYTES) {
      toast('头像图片不能超过 8 MB', 'err');
      return;
    }
    setSaving(true);
    try {
      const sha256 = await sha256Hex(file);
      await api.uploadBlob(sha256, file);
      qc.setQueryData<Blob>(['blob-raw', sha256], file);
      const updated = await api.updateCompanionSettings({ avatarSha256: sha256 });
      applyUpdated(updated);
      toast('已更新主线助手头像');
    } catch (err) {
      toast(errMsg(err), 'err');
    } finally {
      setSaving(false);
    }
  };

  const parsedBatch = Number(batchDraft.trim());
  const batchValid =
    /^\d+$/.test(batchDraft.trim()) &&
    parsedBatch >= MIN_WAKE_BATCH_THRESHOLD &&
    parsedBatch <= MAX_WAKE_BATCH_THRESHOLD;
  const batchChanged = batchValid && parsedBatch !== currentThreshold;

  const saveWakeBatchThreshold = async () => {
    if (!batchValid || saving) return;
    setSaving(true);
    try {
      const updated = await api.updateCompanionSettings({ wakeBatchThreshold: parsedBatch });
      applyUpdated(updated);
      setBatchDraft(String(updated.wakeBatchThreshold ?? DEFAULT_WAKE_BATCH_THRESHOLD));
      toast(`已更新监听攒批阈值：${updated.wakeBatchThreshold ?? DEFAULT_WAKE_BATCH_THRESHOLD}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSaving(false);
    }
  };

  const resetDefaults = async () => {
    setSaving(true);
    try {
      const updated = await api.updateCompanionSettings({ displayName: '', avatarSha256: '' });
      applyUpdated(updated);
      setNameDraft(updated.displayName || DEFAULT_COMPANION_NAME);
      toast('已恢复默认图标与名称');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSaving(false);
    }
  };

  const previewName = nameDraft.trim() || DEFAULT_COMPANION_NAME;
  const previewSha = current.avatarSha256 ?? '';
  const isDefault = previewName === DEFAULT_COMPANION_NAME && !previewSha && (current.displayName || DEFAULT_COMPANION_NAME) === DEFAULT_COMPANION_NAME;
  const nameChanged = previewName !== (current.displayName || DEFAULT_COMPANION_NAME);

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>主线助手</h2>
        </div>

        <div className="companion-preview" aria-label="主线助手预览">
          <div className="companion-preview-col">
            <span className="companion-preview-k">侧栏入口</span>
            <div className="companion-preview-nav">
              <CompanionAvatar sha256={previewSha} name={previewName} size={16} />
              <span className="ell">{previewName}</span>
            </div>
          </div>
          <div className="companion-preview-col">
            <span className="companion-preview-k">会话消息</span>
            <div className="companion-preview-msg">
              <CompanionAvatar sha256={previewSha} name={previewName} size={24} />
              <div className="companion-preview-bubble">
                <span className="companion-preview-who">{previewName}</span>
                <span className="companion-preview-text">早上好，今天想先推进哪一项？</span>
              </div>
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">显示名称</div>
          <div className="set-v">
            <div className="set-inline">
              <input
                className="field"
                style={{ maxWidth: 260 }}
                aria-label="主线助手名称"
                placeholder={DEFAULT_COMPANION_NAME}
                maxLength={32}
                value={nameDraft}
                onChange={(e) => setNameDraft(e.target.value)}
                {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter' && !saving) void saveDisplayName();
                }}
              />
              <button
                type="button"
                className="btn pri sm"
                disabled={saving || !nameChanged}
                onClick={() => void saveDisplayName()}
              >
                保存
              </button>
            </div>
            <div className="faint" style={{ fontSize: 11.5, marginTop: 6 }}>
              留空保存将恢复默认名称 {DEFAULT_COMPANION_NAME}（最多 32 个字符）
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">头像</div>
          <div className="set-v">
            <div className="set-inline">
              <CompanionAvatar sha256={previewSha} name={previewName} size={32} />
              <input
                ref={fileInputRef}
                type="file"
                accept="image/*"
                aria-label="选择主线助手头像图片"
                style={{ display: 'none' }}
                onChange={(e) => void handleAvatarFile(e)}
              />
              <button
                type="button"
                className="btn ghost sm"
                disabled={saving}
                onClick={() => fileInputRef.current?.click()}
              >
                <Upload size={12} strokeWidth={1.7} /> 上传头像
              </button>
              {previewSha && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={saving}
                  onClick={async () => {
                    setSaving(true);
                    try {
                      const updated = await api.updateCompanionSettings({ avatarSha256: '' });
                      applyUpdated(updated);
                      toast('已移除自定义头像');
                    } catch (e) {
                      toast(errMsg(e), 'err');
                    } finally {
                      setSaving(false);
                    }
                  }}
                >
                  移除头像
                </button>
              )}
            </div>
            <div className="faint" style={{ fontSize: 11.5, marginTop: 6 }}>
              支持 PNG / JPEG / WebP / SVG，全局同步到所有已连接客户端
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">监听攒批阈值</div>
          <div className="set-v">
            <div className="set-inline">
              <input
                type="number"
                className="field mono"
                style={{ width: 88 }}
                aria-label="监听攒批阈值"
                min={MIN_WAKE_BATCH_THRESHOLD}
                max={MAX_WAKE_BATCH_THRESHOLD}
                step={1}
                value={batchDraft}
                onChange={(e) => setBatchDraft(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && batchChanged && !saving) void saveWakeBatchThreshold();
                }}
              />
              <button
                type="button"
                className="btn pri sm"
                aria-label="保存监听攒批阈值"
                disabled={saving || !batchChanged}
                onClick={() => void saveWakeBatchThreshold()}
              >
                保存
              </button>
            </div>
            <div className="faint" style={{ fontSize: 11.5, marginTop: 6 }}>
              范围 1–20：1 = 每单即醒；3 = 默认攒满 3 单或在途监听归零时合并唤醒
            </div>
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">重置</div>
          <div className="set-v">
            <div className="set-inline">
              <button
                type="button"
                className="btn ghost sm"
                disabled={saving || isDefault}
                onClick={() => void resetDefaults()}
              >
                <RotateCcw size={12} strokeWidth={1.7} /> 恢复默认图标与名称
              </button>
            </div>
          </div>
        </div>
      </section>
    </div>
  );
}
