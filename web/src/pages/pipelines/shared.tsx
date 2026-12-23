import {
  createContext, useContext, useEffect, useId, useRef, useState, type ReactNode,
} from 'react';
import { useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { ChevronRight, Copy, Plus, X } from 'lucide-react';
import type { BootstrapResponse, BusSpawnOptions, WorkspacePresenceStatus } from '../../generated/protocol';
import { busScope, refreshBus, type BackplaneSample } from '../../hooks/queries';
import { ApiError, assertWorkWrite, errMsg } from '../../lib/api';
import { STAGE2_LABELS } from '../../lib/commandReceipts';
import { withReadHubSeq, withResponseHubSeq } from '../../lib/freshness';
import { useImeGuard } from '../../lib/ime';
import type { PipelineView } from '../../lib/router';
import { toast } from '../../store/useWorkbenchStore';

export const presenceLabels = { online: '在线', focus: '专注', away: '离开', sleeping: '休眠' } as const;
export const presenceOptions = (Object.keys(presenceLabels) as WorkspacePresenceStatus[])
  .map((id) => ({ id, label: presenceLabels[id] }));
export const priorities = [{ id: 'normal', label: '普通' }, { id: 'urgent', label: '紧急' }] as const;

export function usePendingWrites() {
  const keys = useRef(new Set<string>());
  const [, update] = useState(0);
  return {
    has: (key: string) => keys.current.has(key),
    set(key: string, value: boolean) {
      if (value) keys.current.add(key);
      else keys.current.delete(key);
      update((n) => n + 1);
    },
  };
}

export const PipelineContext = createContext<{
  boot: BootstrapResponse;
  view: PipelineView;
  sample?: BackplaneSample;
  locked: boolean;
  offline: boolean;
  disabled: boolean;
  pending: ReturnType<typeof usePendingWrites>;
} | null>(null);
export const usePipeline = () => useContext(PipelineContext)!;

export type ActionPhase = 'idle' | 'submitting' | 'reconciling' | 'applied' | 'error';

export function isBusApiPath(path: string): boolean {
  return path === '/api/v1/bus' || path.startsWith('/api/v1/bus/') || path.startsWith('/api/v1/bus?');
}

// Direct calls only. In particular, a write-only password must never become mutation variables.
export function useAction(operation?: string) {
  const qc = useQueryClient();
  const id = useId();
  const key = operation ?? id;
  const { boot, locked, pending } = usePipeline();
  const [error, setError] = useState('');
  const [phase, setPhase] = useState<ActionPhase>('idle');
  const mounted = useRef(true);
  const appliedTimer = useRef<number | undefined>(undefined);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      window.clearTimeout(appliedTimer.current);
    };
  }, []);
  async function run<T>(write: () => Promise<T>, saved?: (value: T) => void) {
    if (locked || pending.has(key)) return;
    pending.set(key, true);
    window.clearTimeout(appliedTimer.current);
    setError('');
    setPhase('submitting');
    try {
      assertWorkWrite();
      const { value, hubSeq: writeSeq } = await withResponseHubSeq(write);
      if (mounted.current) {
        saved?.(value);
        setPhase('reconciling');
      }
      const scope = busScope(boot);
      const activeBusCount = qc.getQueryCache().findAll({ queryKey: scope, type: 'active' }).length;
      const { hubSeq: readSeq, count: readCount } = await withReadHubSeq(
        () => refreshBus(qc, boot, { force: true }),
        { matchPath: isBusApiPath },
      );
      const busErrored = qc
        .getQueryCache()
        .findAll({ queryKey: scope, type: 'active' })
        .some((q) => q.state.status === 'error');
      // Verify causal convergence strictly against /api/v1/bus 2xx read Hub seqs,
      // or settle when 0 active bus queries were eligible to refetch (e.g. hidden tab after invalidation).
      const converged =
        !busErrored &&
        (activeBusCount === 0 ||
          writeSeq === null ||
          (readCount > 0 && readSeq !== null && readSeq >= writeSeq));
      if (mounted.current) {
        setPhase(converged ? 'applied' : 'reconciling');
        if (converged) {
          appliedTimer.current = window.setTimeout(() => {
            if (mounted.current) setPhase((p) => (p === 'applied' ? 'idle' : p));
          }, 1800);
        }
      }
    } catch (e) {
      if (mounted.current) {
        setError(errMsg(e));
        setPhase('error');
      }
      if (e instanceof ApiError && (e.status === 404 || e.status === 409)) void refreshBus(qc, boot);
    } finally {
      pending.set(key, false);
    }
  }
  return {
    run,
    error,
    setError,
    phase,
    disabled: locked || pending.has(key),
    busy: pending.has(key),
  };
}

export function ActionReceiptHint({ phase }: { phase?: ActionPhase }) {
  if (!phase || phase === 'idle' || phase === 'error') return null;
  const label =
    phase === 'submitting'
      ? '提交中…'
      : phase === 'reconciling'
        ? STAGE2_LABELS.pipelineReconciling
        : STAGE2_LABELS.pipelineApplied;
  return (
    <span className="pipe-receipt-hint" role="status" aria-live="polite" data-phase={phase}>
      {label}
    </span>
  );
}

export function ErrorLine({ error, phase }: { error: string; phase?: ActionPhase }) {
  if (error) return <div className="pipe-error" role="alert">{error}</div>;
  return phase ? <ActionReceiptHint phase={phase} /> : null;
}

export function Timestamp({ ms, empty = '—' }: { ms?: number | null; empty?: string }) {
  if (!ms) return <>{empty}</>;
  const date = new Date(ms);
  const title = date.toLocaleString('zh-CN', { hour12: false });
  return (
    <time className="mono" title={title} aria-label={title} dateTime={date.toISOString()} tabIndex={0}>
      {date.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })}
    </time>
  );
}

export function QueryNote({ query, label }: {
  query: Pick<UseQueryResult, 'data' | 'dataUpdatedAt' | 'isError' | 'isPending' | 'refetch'>;
  label: string;
}) {
  const { offline, disabled } = usePipeline();
  if (query.data && !query.isError && !offline) return null;
  if (query.isPending && !offline) return <p className="pipe-note">正在读取{label}…</p>;
  return <div className="pipe-note">
    {label} · {query.data ? <>上次更新 <Timestamp ms={query.dataUpdatedAt} /></> : offline ? '尚无缓存' : disabled ? '未启用' : '暂不可达'}
    {!offline && !disabled && <button className="btn" type="button" onClick={() => void query.refetch()}>重试</button>}
  </div>;
}

export function CopyValue({ value, label = '复制', children }: { value: string; label?: string; children?: ReactNode }) {
  return <button type="button" className="pipe-copy" title={label} aria-label={label} onClick={async () => {
    try {
      await navigator.clipboard.writeText(value);
      toast('已复制');
    } catch {
      toast('未能写入剪贴板，请手动复制', 'err');
    }
  }}>{children ?? <span className="mono">{value}</span>}<Copy size={12} /></button>;
}

export function SpawnInfo({ config }: { config: BusSpawnOptions }) {
  const { machineId, adapter, model, effort, title, tags } = config;
  return <div className="pipe-sub">新线程 · {[title, machineId, adapter, model, effort, tags?.join(', ')].filter(Boolean).join(' · ') || '项目默认'}</div>;
}

export function Section({ title, children, actions, id, hidden }: {
  title: string; children: ReactNode; actions?: ReactNode; id?: string; hidden?: boolean;
}) {
  return (
    <section className="pipe-section" id={id} aria-label={title} hidden={hidden}>
      <div className="pipe-section-head"><h2>{title}</h2>{actions}</div>
      {children}
    </section>
  );
}

export function AddButton({ label, open, onClick }: { label: string; open: boolean; onClick: () => void }) {
  const { locked } = usePipeline();
  return <button type="button" aria-expanded={open} aria-label={label} title={open ? '关闭并放弃草稿' : label}
    className="pipe-add" disabled={locked} onClick={onClick}>{open ? <X size={16} /> : <Plus size={16} />}</button>;
}

export function Disclosure({ label, title, sub, value, actions, open, onToggle, keepMounted, children }: {
  label: string; title: ReactNode; sub?: ReactNode; value?: ReactNode; actions?: ReactNode;
  open?: boolean; onToggle?: (expanded: boolean) => void; keepMounted?: boolean; children: ReactNode;
}) {
  const [expanded, setExpanded] = useState(false);
  const show = open ?? expanded;
  return (
    <div className="pipe-item">
      <div className="pipe-row">
        <button type="button" className="pipe-disclosure" aria-expanded={show} aria-label={label}
          onClick={() => (onToggle ?? setExpanded)(!show)}>
          <ChevronRight className="pipe-caret" size={13} />
          <span className="pipe-summary">
            <span className="ell">{title}</span>
            {sub && <span className="pipe-sub ell">{sub}</span>}
          </span>
        </button>
        {value != null && <div className="pipe-value">{value}</div>}
        {actions && <div className="pipe-actions">{actions}</div>}
      </div>
      {(show || keepMounted) && <div className="pipe-detail" hidden={!show}>{children}</div>}
    </div>
  );
}

export function Confirm({ label, confirm, note, disabled, onConfirm }: {
  label: string; confirm: string; note?: string; disabled?: boolean; onConfirm: () => void;
}) {
  const { view, locked } = usePipeline();
  const [armed, setArmed] = useState(false);
  const wrap = useRef<HTMLDivElement>(null);
  useEffect(() => setArmed(false), [view, locked]);
  useEffect(() => {
    if (!armed) return;
    const outside = (e: MouseEvent) => { if (!wrap.current?.contains(e.target as Node)) setArmed(false); };
    const escape = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing && e.keyCode !== 229) setArmed(false);
    };
    document.addEventListener('mousedown', outside);
    document.addEventListener('click', outside);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('mousedown', outside);
      document.removeEventListener('click', outside);
      document.removeEventListener('keydown', escape);
    };
  }, [armed]);
  return <div ref={wrap} className="pipe-confirm">
    {armed && note && <span className="pipe-note">{note}</span>}
    <button className={armed ? 'btn danger' : 'btn ghost'} type="button" disabled={locked || disabled}
      onClick={() => { if (armed) onConfirm(); setArmed(!armed); }}>{armed ? confirm : label}</button>
  </div>;
}

export function Editor({ title, action, onSubmit, onCancel, save = '保存', children }: {
  title: string; action: ReturnType<typeof useAction>; onSubmit: () => void; onCancel: () => void;
  save?: string; children: ReactNode;
}) {
  const ime = useImeGuard();
  return <form className="pipe-editor" aria-label={title} noValidate {...ime.compositionProps}
    onKeyDownCapture={(e) => {
      if (!ime.isImeEnter(e)) return;
      if (e.key === 'Enter' && !e.nativeEvent.isComposing) e.preventDefault();
      e.stopPropagation();
    }}
    onSubmit={(e) => {
      e.preventDefault();
      if (!action.disabled) onSubmit();
    }}>
    <fieldset className="pipe-fields" disabled={action.disabled}>
      <legend>{title}</legend>
      {children}
    </fieldset>
    <ErrorLine error={action.error} phase={action.phase} />
    <div className="pipe-inline">
      <button className="btn pri" type="submit" disabled={action.disabled}>{action.busy ? '保存中…' : save}</button>
      <button className="btn" type="button" disabled={action.busy} onClick={onCancel}>取消</button>
    </div>
  </form>;
}

export function Field({ label, wide = false, children }: { label: string; wide?: boolean; children: ReactNode }) {
  return <div className={wide ? 'pipe-field pipe-wide' : 'pipe-field'}>
    <span className="pipe-label">{label}</span>{children}
  </div>;
}

export function matches(q: string, ...values: (string | undefined)[]) {
  return !q.trim() || values.join(' ').toLowerCase().includes(q.trim().toLowerCase());
}
