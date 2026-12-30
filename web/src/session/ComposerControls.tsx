import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type RefObject } from 'react';
import { createPortal } from 'react-dom';
import { useQueryClient } from '@tanstack/react-query';
import { Check, RefreshCw } from 'lucide-react';
import type {
  AgentModeOption,
  AgentProbe,
  ContextUsage,
  MachineView,
  PromptAttachment,
  QuotaWindow,
  RefreshMachineQuotasRequest,
  SessionAdapter,
  TaskTokenUsageSummary,
} from '../generated/protocol';
import { SessionAdapterValues } from '../generated/protocol';
import {
  PermAskIcon,
  PermAutoIcon,
  PermPlanIcon,
  PermYoloIcon,
} from '../components/Icons';
import {
  classifyPermissionMode,
  defaultModeDisplayLabel,
  modeLabel,
  type PermissionIconKind,
} from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
import { formatTokenCount, formatTokenUsage } from '../lib/format';
import {
  MAX_PROMPT_ATTACHMENTS,
  defaultClipboardFileName,
  mergePromptAttachments,
  uploadPromptFiles,
} from '../lib/mediaUpload';
import { useAnchoredPopover } from '../lib/popover';
import { formatQuotaResetTime, resolveAgentQuota } from '../lib/quota';
import { toast } from '../store/useWorkbenchStore';
import { getModelUnavailableReason } from './composerMachineScope';

export type ComposerIndicatorMode = 'context' | 'quota';

const RING_RADIUS = 5.2;
const RING_CIRC = 2 * Math.PI * RING_RADIUS;

export function PermissionGlyph({ kind, size = 13.5 }: { kind: PermissionIconKind; size?: number }) {
  switch (kind) {
    case 'yolo':
      return <PermYoloIcon size={size} />;
    case 'ask':
      return <PermAskIcon size={size} />;
    case 'plan':
      return <PermPlanIcon size={size} />;
    default:
      return <PermAutoIcon size={size} />;
  }
}

/**
 * Shared auto-grow hook for both SessionComposer and StandaloneComposer (`/new`).
 * Reads CSS min-height / max-height bounds from computed styles with explicit numeric fallbacks.
 */
export function useComposerAutoGrow(
  taRef: RefObject<HTMLTextAreaElement | null>,
  value: string,
  defaultMinHeight: number,
  defaultMaxHeight: number,
  rebindDep?: unknown,
) {
  const grow = useCallback(() => {
    const el = taRef.current;
    if (!el) return;
    const cs =
      typeof window !== 'undefined' && typeof window.getComputedStyle === 'function'
        ? window.getComputedStyle(el)
        : null;
    const parsedMin = cs ? Number.parseFloat(cs.minHeight) : Number.NaN;
    const parsedMax = cs ? Number.parseFloat(cs.maxHeight) : Number.NaN;
    const minH = Number.isFinite(parsedMin) && parsedMin > 0 ? parsedMin : defaultMinHeight;
    const maxH = Number.isFinite(parsedMax) && parsedMax >= minH ? parsedMax : defaultMaxHeight;
    el.style.height = `${minH}px`;
    el.style.height = `${Math.min(Math.max(el.scrollHeight, minH), maxH)}px`;
  }, [taRef, defaultMinHeight, defaultMaxHeight]);

  useEffect(grow, [value, grow, rebindDep]);
  useEffect(() => {
    const el = taRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    let lastW = Math.round(el.getBoundingClientRect().width);
    const ro = new ResizeObserver(() => {
      const nextW = Math.round(el.getBoundingClientRect().width);
      if (nextW > 0 && nextW !== lastW) {
        lastW = nextW;
        grow();
      }
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, [taRef, grow, rebindDep]);
}

/** Flushes uncommitted textarea DOM value into composerDrafts on pagehide / beforeunload. */
export function useFlushDomDraftOnUnload(
  taRef: RefObject<HTMLTextAreaElement | null>,
  flush: (domValue: string) => void,
) {
  const flushRef = useRef(flush);
  flushRef.current = flush;
  useEffect(() => {
    const onUnload = () => {
      const domVal = taRef.current?.value;
      if (domVal) flushRef.current(domVal);
    };
    window.addEventListener('pagehide', onUnload);
    window.addEventListener('beforeunload', onUnload);
    return () => {
      window.removeEventListener('pagehide', onUnload);
      window.removeEventListener('beforeunload', onUnload);
    };
  }, [taRef]);
}

export function usePromptAttachmentUploader({
  enabled = true,
  getAttachments,
  setAttachments,
  onUploadingChange,
}: {
  enabled?: boolean;
  getAttachments: () => PromptAttachment[];
  setAttachments: (next: PromptAttachment[]) => void;
  onUploadingChange?: (uploading: boolean) => void;
}) {
  const [uploadingNames, setUploadingNames] = useState<string[]>([]);
  const callbacksRef = useRef({ enabled, getAttachments, setAttachments, onUploadingChange });
  callbacksRef.current = { enabled, getAttachments, setAttachments, onUploadingChange };

  const handleUploadFiles = useCallback((files: File[]) => {
    if (!callbacksRef.current.enabled || files.length === 0) return;
    const names = files.map(defaultClipboardFileName);
    setUploadingNames((prev) => {
      const next = [...prev, ...names];
      callbacksRef.current.onUploadingChange?.(next.length > 0);
      return next;
    });
    void uploadPromptFiles(files, callbacksRef.current.getAttachments())
      .then(({ added, errors }) => {
        if (added.length > 0) {
          const { merged, overflowed } = mergePromptAttachments(
            callbacksRef.current.getAttachments(),
            added,
          );
          callbacksRef.current.setAttachments(merged);
          if (overflowed > 0) {
            toast(`单次最多附带 ${MAX_PROMPT_ATTACHMENTS} 个附件，已忽略多余文件`, 'err');
          }
        }
        if (errors.length > 0) {
          toast(errors[0], 'err');
        }
      })
      .finally(() => {
        setUploadingNames((prev) => {
          const next = [...prev];
          for (const n of names) {
            const idx = next.indexOf(n);
            if (idx >= 0) next.splice(idx, 1);
          }
          callbacksRef.current.onUploadingChange?.(next.length > 0);
          return next;
        });
      });
  }, []);

  const handleRemoveAttachment = useCallback((sha256: string) => {
    if (!callbacksRef.current.enabled) return;
    const cur = callbacksRef.current.getAttachments();
    callbacksRef.current.setAttachments(cur.filter((a) => a.sha256 !== sha256));
  }, []);

  return { uploadingNames, handleUploadFiles, handleRemoveAttachment };
}

/** Shared IME-safe inline custom model ID editor used by desktop pill and mobile sheet. */
export function useCustomModelEditor({
  activeProbe,
  effectiveModel,
  effectiveAdapter,
  machineId,
  isCurrentCustom,
  onModelChange,
}: {
  activeProbe?: AgentProbe;
  effectiveModel: string;
  effectiveAdapter: string;
  machineId?: string;
  isCurrentCustom: boolean;
  onModelChange: (model: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState('');
  const inputRef = useRef<HTMLInputElement | null>(null);
  const composingRef = useRef(false);
  const handledRef = useRef(false);

  useEffect(() => {
    handledRef.current = true;
    setEditing(false);
  }, [effectiveAdapter, machineId]);

  const open = useCallback(() => {
    handledRef.current = false;
    setDraft(isCurrentCustom ? effectiveModel : '');
    setEditing(true);
    requestAnimationFrame(() => {
      const el = inputRef.current;
      if (!el) return;
      el.focus();
      try {
        el.select();
      } catch {
        // ignore selection errors on detached inputs
      }
    });
  }, [effectiveModel, isCurrentCustom]);

  const commit = useCallback(
    (rawValue?: string) => {
      if (handledRef.current) return;
      handledRef.current = true;
      const trimmed = (rawValue ?? inputRef.current?.value ?? draft).trim();
      setEditing(false);
      if (!trimmed) return;
      const unavailableReason = getModelUnavailableReason(activeProbe, trimmed);
      if (unavailableReason) {
        toast(`模型 ${trimmed} 不可用：${unavailableReason}`, 'err');
        return;
      }
      onModelChange(trimmed);
    },
    [activeProbe, draft, onModelChange],
  );

  const cancel = useCallback(() => {
    handledRef.current = true;
    setEditing(false);
  }, []);

  const onKeyDown = useCallback(
    (e: KeyboardEvent<HTMLInputElement>) => {
      if (e.nativeEvent.isComposing || composingRef.current || e.keyCode === 229) return;
      if (e.key === 'Enter') {
        e.preventDefault();
        e.stopPropagation();
        commit(e.currentTarget.value);
      } else if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        cancel();
      }
    },
    [commit, cancel],
  );

  return {
    editing,
    draft,
    setDraft,
    inputRef,
    open,
    commit,
    cancel,
    onKeyDown,
    onCompositionStart: () => {
      composingRef.current = true;
    },
    onCompositionEnd: () => {
      composingRef.current = false;
    },
  };
}

/**
 * Icon-only permission mode picker anchored flush after `Effort`.
 * Gray geometric icons distinguish Ask / Auto / Plan; amber warning icon highlights YOLO / Full.
 */
export function PermissionModeControl({
  effectiveMode,
  activeProbe,
  modeChoices,
  disabled,
  onChange,
}: {
  effectiveMode: string;
  activeProbe?: AgentProbe;
  modeChoices: readonly AgentModeOption[];
  disabled?: boolean;
  onChange: (mode: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const btnRef = useRef<HTMLButtonElement | null>(null);
  const popRef = useRef<HTMLDivElement | null>(null);
  const close = useCallback(() => setOpen(false), []);

  const popStyle = useAnchoredPopover({
    open,
    anchorRef: btnRef,
    popRef,
    width: 268,
    align: 'left',
    placement: 'up',
    gap: 8,
    minSpaceUp: 200,
    onClose: close,
  });

  const resolvedModeId = effectiveMode || activeProbe?.defaultMode || '';
  const iconKind = classifyPermissionMode(resolvedModeId);
  const activeOpt = effectiveMode ? modeChoices.find((o) => o.id === effectiveMode) : undefined;
  const defaultLabel = defaultModeDisplayLabel(activeProbe, modeChoices);
  const currentLabel = activeOpt ? modeLabel(activeOpt) : effectiveMode || defaultLabel;

  return (
    <div className="perm-anchor">
      <button
        ref={btnRef}
        type="button"
        disabled={disabled}
        className={`perm-icon-btn ${iconKind === 'yolo' ? 'is-yolo' : ''} ${open ? 'open' : ''}`}
        title={`权限模式：${currentLabel}`}
        aria-label={`权限模式：${currentLabel}`}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <PermissionGlyph kind={iconKind} size={13.5} />
      </button>
      {open &&
        popStyle &&
        createPortal(
          <div ref={popRef} className="perm-pop" style={popStyle} role="menu" aria-label="Agent 权限模式">
            <div className="ov-menu-sec">Agent 权限模式</div>
            <button
              type="button"
              role="menuitem"
              className={`perm-pop-item ${!effectiveMode ? 'active' : ''}`}
              onClick={() => {
                onChange('');
                close();
              }}
            >
              <div className="perm-item-row">
                <span className={`perm-item-ico ${classifyPermissionMode(activeProbe?.defaultMode) === 'yolo' ? 'is-yolo' : ''}`}>
                  <PermissionGlyph kind={classifyPermissionMode(activeProbe?.defaultMode)} size={12.5} />
                </span>
                <span className="grow ell">{defaultLabel}</span>
                {!effectiveMode && <Check size={12} strokeWidth={2.2} className="ok-t" />}
              </div>
            </button>
            {modeChoices.length === 0 ? (
              <div className="perm-pop-empty">当前 Agent 暂未上报可选权限模式</div>
            ) : (
              modeChoices.map((opt) => {
                const k = classifyPermissionMode(opt.id);
                const selected = effectiveMode === opt.id;
                return (
                  <button
                    key={opt.id}
                    type="button"
                    role="menuitem"
                    className={`perm-pop-item ${selected ? 'active' : ''}`}
                    onClick={() => {
                      onChange(opt.id);
                      close();
                    }}
                  >
                    <div className="perm-item-row">
                      <span className={`perm-item-ico ${k === 'yolo' ? 'is-yolo' : ''}`}>
                        <PermissionGlyph kind={k} size={12.5} />
                      </span>
                      <span className="grow ell">{modeLabel(opt)}</span>
                      {selected && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                    </div>
                    {opt.description && <div className="perm-pop-desc">{opt.description}</div>}
                  </button>
                );
              })
            )}
          </div>,
          document.body,
        )}
    </div>
  );
}

/** Shared machine quota lookup & deduplicated refresh hook used by both desktop popover and mobile sheet. */
export function useMachineQuotaRefresh({
  machines,
  machineId,
  adapter,
  model,
}: {
  machines?: readonly MachineView[];
  machineId?: string;
  adapter: SessionAdapter | '';
  model: string;
}) {
  const qc = useQueryClient();
  const [refreshing, setRefreshing] = useState(false);
  const mountedRef = useRef(true);
  const inFlightKeysRef = useRef<Set<string>>(new Set());

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const quota = useMemo(
    () => resolveAgentQuota({ machines, machineId, adapter, model }),
    [machines, machineId, adapter, model],
  );

  const targetAdapter = useMemo<SessionAdapter | ''>(() => {
    const cand = (quota.adapter || adapter || '').trim();
    return (SessionAdapterValues as readonly string[]).includes(cand) ? (cand as SessionAdapter) : '';
  }, [adapter, quota.adapter]);

  const refresh = useCallback(
    async (silent = false) => {
      if (!quota.machineId || !quota.machineOnline || !quota.canRefresh) return;
      const reqKey = `${quota.machineId}:${targetAdapter || '*'}`;
      if (inFlightKeysRef.current.has(reqKey)) return;
      inFlightKeysRef.current.add(reqKey);
      if (mountedRef.current) setRefreshing(true);
      try {
        const body: RefreshMachineQuotasRequest = targetAdapter ? { adapter: targetAdapter } : {};
        await api.refreshMachineQuotas(quota.machineId, body);
        void qc.invalidateQueries({ queryKey: ['bootstrap'] });
        void qc.invalidateQueries({ queryKey: ['machines'] });
      } catch (e) {
        if (!silent) toast(errMsg(e), 'err');
      } finally {
        inFlightKeysRef.current.delete(reqKey);
        if (mountedRef.current) setRefreshing(inFlightKeysRef.current.size > 0);
      }
    },
    [qc, quota.canRefresh, quota.machineId, quota.machineOnline, targetAdapter],
  );

  return { quota, targetAdapter, refreshing, refresh };
}

export function QuotaMeterRow({
  title,
  win,
  offline,
}: {
  title: string;
  win?: QuotaWindow;
  offline: boolean;
}) {
  if (!win) {
    return (
      <div className="tel-pop-row">
        <div className="tel-pop-row-top">
          <span>{title}</span>
          <span className="tel-pop-val faint">{offline ? '设备离线' : '暂未上报'}</span>
        </div>
        <div className="tel-meter-bar">
          <i style={{ width: '0%' }} />
        </div>
      </div>
    );
  }
  const rem = Math.min(100, Math.max(0, Math.round(win.remainingPercent)));
  const low = rem <= 20;
  const resetText = formatQuotaResetTime(win.resetsAt);
  return (
    <div className="tel-pop-row">
      <div className="tel-pop-row-top">
        <span>{title}</span>
        <span className={`tel-pop-val ${low ? 'is-warn' : ''}`}>剩 {rem}%</span>
      </div>
      <div className={`tel-meter-bar ${low ? 'is-warn' : 'is-accent'}`}>
        <i style={{ width: `${rem}%` }} />
      </div>
      {resetText && <div className="tel-pop-reset">{resetText}</div>}
    </div>
  );
}

export function ContextUsageMeter({
  indicatorMode,
  contextUsage,
}: {
  indicatorMode: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
}) {
  const isNewQuota = indicatorMode === 'quota';
  const hasContext = !!contextUsage && contextUsage.size > 0;
  const ctxPct = hasContext
    ? Math.min(100, Math.max(0, Math.round((contextUsage.used / contextUsage.size) * 100)))
    : null;
  const ctxIsWarn = !isNewQuota && ctxPct !== null && ctxPct >= 80;
  const ctxSummaryText = isNewQuota
    ? '0 / — · 新会话'
    : hasContext && ctxPct !== null
      ? `${formatTokenCount(contextUsage.used)} / ${formatTokenCount(contextUsage.size)} (${ctxPct}%)`
      : '暂无上下文数据';

  return (
    <>
      <div className="tel-pop-hd">
        <span>当前对话上下文</span>
        <span className={`tel-pop-val ${ctxIsWarn ? 'is-warn' : ''}`}>{ctxSummaryText}</span>
      </div>
      <div className={`tel-meter-bar ${ctxIsWarn ? 'is-warn' : hasContext && !isNewQuota ? 'is-accent' : ''}`}>
        <i style={{ width: `${!isNewQuota && ctxPct !== null ? ctxPct : 0}%` }} />
      </div>
    </>
  );
}

/**
 * Lody-style single 14px ring + percentage micro-button (immediately left of send/stop).
 * Shows real live context usage in active sessions and real 5h/7d agent quotas in New Thread & detail popover.
 */
export function LodyTelemetryControl({
  indicatorMode,
  contextUsage,
  tokenUsage,
  agentLabel,
  adapter,
  model,
  machines,
  machineId,
}: {
  indicatorMode: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
  tokenUsage?: TaskTokenUsageSummary | null;
  agentLabel: string;
  adapter: SessionAdapter | '';
  model: string;
  machines?: readonly MachineView[];
  machineId?: string;
}) {
  const [open, setOpen] = useState(false);
  const btnRef = useRef<HTMLButtonElement | null>(null);
  const popRef = useRef<HTMLDivElement | null>(null);
  const lastAutoRefreshKeyRef = useRef<string | null>(null);
  const close = useCallback(() => setOpen(false), []);

  const popStyle = useAnchoredPopover({
    open,
    anchorRef: btnRef,
    popRef,
    width: 276,
    align: 'right',
    placement: 'up',
    gap: 8,
    minSpaceUp: 230,
    onClose: close,
  });

  const { quota, targetAdapter, refreshing: refreshingQuota, refresh: runRefreshQuota } =
    useMachineQuotaRefresh({ machines, machineId, adapter, model });

  useEffect(() => {
    if (!open) {
      lastAutoRefreshKeyRef.current = null;
      return;
    }
    if (!targetAdapter || !quota.machineId || !quota.machineOnline || !quota.canRefresh) {
      return;
    }
    const autoKey = `${quota.machineId}:${targetAdapter}`;
    if (lastAutoRefreshKeyRef.current === autoKey) {
      return;
    }
    lastAutoRefreshKeyRef.current = autoKey;
    void runRefreshQuota(true);
  }, [open, quota.canRefresh, quota.machineId, quota.machineOnline, runRefreshQuota, targetAdapter]);

  const hasContext = !!contextUsage && contextUsage.size > 0;
  const ctxPct = hasContext
    ? Math.min(100, Math.max(0, Math.round((contextUsage.used / contextUsage.size) * 100)))
    : null;

  const isNewQuota = indicatorMode === 'quota';
  const ctxIsWarn = !isNewQuota && ctxPct !== null && ctxPct >= 80;
  const quotaPct = quota.available ? quota.primaryRemainingPercent : null;
  const quotaIsWarn = quotaPct !== null && quotaPct <= 20;

  const primaryPct = isNewQuota ? quotaPct : ctxPct;
  const isWarn = isNewQuota ? quotaIsWarn : ctxIsWarn;
  const dashOffset = primaryPct !== null ? RING_CIRC * (1 - primaryPct / 100) : RING_CIRC;
  const primaryText = primaryPct !== null ? `${primaryPct}%` : '—';
  const offline = !quota.machineOnline && Boolean(quota.machineId);

  const btnTitle = isNewQuota
    ? quotaPct !== null
      ? `${agentLabel || 'Agent'} 剩余额度 ${quotaPct}% · 点击查看上下文与额度详情`
      : offline
        ? `${agentLabel || 'Agent'} 目标设备离线 · 点击查看详情`
        : `${agentLabel || 'Agent'} 额度暂未上报 · 点击查看上下文与额度详情`
    : hasContext && ctxPct !== null
      ? `当前对话上下文 ${formatTokenCount(contextUsage.used)} / ${formatTokenCount(contextUsage.size)} (${ctxPct}%) · 点击查看详情`
      : '当前对话上下文暂未上报 · 点击查看上下文与额度详情';

  return (
    <div className="tel-anchor">
      <button
        ref={btnRef}
        type="button"
        className={`tel-btn ${isWarn ? 'is-warn' : ''} ${open ? 'open' : ''}`}
        data-tel-mode={indicatorMode}
        aria-haspopup="dialog"
        aria-expanded={open}
        title={btnTitle}
        aria-label={btnTitle}
        onClick={() => setOpen((v) => !v)}
      >
        <svg className="ctx-ring-svg" viewBox="0 0 14 14" aria-hidden="true">
          <circle className="ctx-ring-track" cx="7" cy="7" r={RING_RADIUS} />
          <circle
            className="ctx-ring-arc"
            cx="7"
            cy="7"
            r={RING_RADIUS}
            strokeDasharray={RING_CIRC.toFixed(2)}
            strokeDashoffset={dashOffset.toFixed(2)}
          />
        </svg>
        <span>{primaryText}</span>
      </button>
      {open &&
        popStyle &&
        createPortal(
          <div ref={popRef} className="tel-pop" style={popStyle} role="dialog" aria-label="上下文与额度详情">
            <div className="tel-pop-sec">
              <ContextUsageMeter indicatorMode={indicatorMode} contextUsage={contextUsage} />
            </div>
            {(() => {
              if (indicatorMode !== 'context' || !tokenUsage) return null;
              const selfFmt = formatTokenUsage(tokenUsage.self);
              const childrenFmt = formatTokenUsage(tokenUsage.children);
              const totalFmt = formatTokenUsage(tokenUsage.total);
              const childCount = tokenUsage.childCount ?? 0;
              const coldResets = tokenUsage.coldResetCount ?? 0;
              if (!selfFmt && !childrenFmt && !totalFmt && coldResets <= 0) return null;
              const showTreeBreakdown = childCount > 0 || Boolean(childrenFmt);
              const singleFmt = selfFmt ?? totalFmt;
              return (
                <>
                  <div className="tel-pop-div" />
                  <div className="tel-pop-sec tel-pop-usage-sec" data-task-token-rollup="">
                    <div className="tel-pop-hd">
                      <span>累计消耗</span>
                      {coldResets > 0 ? (
                        <span className="tel-pop-val is-warn" data-rollup-cold-resets="">
                          冷恢复 {coldResets} 次
                        </span>
                      ) : showTreeBreakdown ? (
                        <span className="tel-pop-sub">含 {childCount} 个子会话</span>
                      ) : null}
                    </div>
                    {showTreeBreakdown ? (
                      <>
                        <div className="tel-pop-row tel-pop-usage-row" data-rollup-row="self">
                          <div className="tel-pop-row-top">
                            <span>本会话</span>
                            <span className="tel-pop-val" title={selfFmt?.title}>
                              {selfFmt ? selfFmt.text : '—'}
                            </span>
                          </div>
                        </div>
                        <div className="tel-pop-row tel-pop-usage-row" data-rollup-row="children">
                          <div className="tel-pop-row-top">
                            <span>子会话{childCount > 0 ? ` (${childCount})` : ''}</span>
                            <span className="tel-pop-val" title={childrenFmt?.title}>
                              {childrenFmt ? childrenFmt.text : '—'}
                            </span>
                          </div>
                        </div>
                        <div className="tel-pop-row tel-pop-usage-row" data-rollup-row="total">
                          <div className="tel-pop-row-top">
                            <span>合计</span>
                            <span className="tel-pop-val is-total" title={totalFmt?.title}>
                              {totalFmt ? totalFmt.text : '—'}
                            </span>
                          </div>
                        </div>
                      </>
                    ) : (
                      singleFmt && (
                        <div className="tel-pop-row tel-pop-usage-row" data-rollup-row="self">
                          <div className="tel-pop-row-top">
                            <span>本会话</span>
                            <span className="tel-pop-val" title={singleFmt.title}>
                              {singleFmt.text}
                            </span>
                          </div>
                        </div>
                      )
                    )}
                  </div>
                </>
              );
            })()}
            <div className="tel-pop-div" />
            <div className="tel-pop-sec">
              <div className="tel-pop-hd">
                <span className="tel-pop-title">
                  <span>Agent 额度</span>
                  {quota.group && (
                    <span className="tel-pop-grp ell" title={quota.group}>
                      {quota.group}
                    </span>
                  )}
                </span>
                <span className="tel-pop-hd-r">
                  <span className="tel-pop-sub">{agentLabel || '—'}</span>
                  {quota.machineId && (
                    <button
                      type="button"
                      className="tel-refresh-btn"
                      disabled={!quota.machineOnline || !quota.canRefresh || refreshingQuota}
                      title={
                        !quota.machineOnline
                          ? '目标设备离线，无法刷新额度'
                          : !quota.canRefresh
                            ? '当前 Runner 暂不支持刷新额度'
                            : '刷新 Agent 额度'
                      }
                      aria-label="刷新 Agent 额度"
                      onClick={() => void runRefreshQuota(false)}
                    >
                      <RefreshCw size={11} strokeWidth={1.8} className={refreshingQuota ? 'spin-ico' : ''} />
                    </button>
                  )}
                </span>
              </div>
              <QuotaMeterRow title="5 小时额度" win={quota.win5h} offline={offline} />
              <QuotaMeterRow title="7 天额度" win={quota.win7d} offline={offline} />
            </div>
          </div>,
          document.body,
        )}
    </div>
  );
}
