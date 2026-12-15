import { useState } from 'react';
import { Copy, Pencil } from 'lucide-react';
import { WorkbenchIcon } from '../../components/WorkbenchIcon';
import type { HubHostView } from '../../generated/protocol';
import { api, errMsg } from '../../lib/api';
import { useImeGuard } from '../../lib/ime';
import { navigate, paths } from '../../lib/router';
import { toast } from '../../store/useWorkbenchStore';
import { formatVersionTag } from './settingsHelpers';

export function HubHostRow({ host, onRefresh, onCopyValue }: {
  host: HubHostView;
  onRefresh: () => void;
  onCopyValue?: (val: string, label: string) => void;
}) {
  const pure = host.mode === 'pure_hub';
  const [draft, setDraft] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const ime = useImeGuard();
  const save = async () => {
    if (draft === null || saving) return;
    setSaving(true);
    try {
      const alias = draft.trim();
      if (pure) await api.updateNetworkSettings({ hubDisplayAlias: alias });
      else await api.updateMachine(host.machineId, { displayAlias: alias });
      setDraft(null);
      onRefresh();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="set-row hub-host-row">
      <div className="set-k">当前主控</div>
      <div className="set-v set-col">
        <div className="set-inline">
          <WorkbenchIcon name="Crown" size={15} />
          {draft === null ? (
            <>
              <span className="set-mach-name ell">{host.displayAlias || host.displayName}</span>
              <button type="button" className="ib" aria-label="编辑主控名称" onClick={() => setDraft(host.displayAlias || '')}>
                <Pencil size={12} />
              </button>
            </>
          ) : (
            <>
              <input className="field" aria-label="主控名称" autoFocus value={draft} placeholder={host.displayName}
                disabled={saving} onChange={(e) => setDraft(e.target.value)} {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter') void save();
                  if (e.key === 'Escape') setDraft(null);
                }} />
              <button type="button" className="btn pri sm" disabled={saving} onClick={() => void save()}>保存</button>
              <button type="button" className="btn ghost sm" disabled={saving} onClick={() => setDraft(null)}>取消</button>
            </>
          )}
          <span className="mono muted hub-host-meta">{host.machineId} · {host.os}/{host.arch}
            {host.hubVersion && ` · ${formatVersionTag(host.hubVersion)}`}
          </span>
        </div>
        <div className="set-inline muted">
          {pure ? onCopyValue ? '纯主控 · 仅负责调度与同步，不执行本地任务' : '纯主控 · 不执行本地 Agent 任务' : '主控 + 执行节点'}
          {!onCopyValue && (
            <button type="button" className="btn ghost sm" onClick={() => navigate(paths.settingsSection('network'))}>
              主控与交接设置 →
            </button>
          )}
        </div>
        {onCopyValue && host.hubOrigin && (
          <div className="set-inline">
            <span className="mono ell" title={host.hubOrigin}>{host.hubOrigin}</span>
            <button type="button" className="ib" aria-label="复制主控地址" onClick={() => onCopyValue(host.hubOrigin!, '主控地址')}>
              <Copy size={12} />
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
