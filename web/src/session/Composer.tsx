import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore, type ReactNode, type RefObject } from 'react';
import { createPortal } from 'react-dom';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Check, ChevronDown, MessageSquare, Pencil, RefreshCw, SlidersHorizontal, X } from 'lucide-react';
import type {
  AgentModeOption,
  AgentProbe,
  AgentSlashCommand,
  AnnotationView,
  ChildTaskView,
  ContextUsage,
  FollowupMode,
  MachineView,
  PendingInput,
  ProjectView,
  PromptAttachment,
  QuotaWindow,
  RefreshMachineQuotasRequest,
  SessionAdapter,
  TaskSummary,
  TaskTimelineResponse,
  TaskTokenUsageSummary,
  VoiceInterruptNote,
} from '../generated/protocol';
import { SessionAdapterValues } from '../generated/protocol';
import { updateTaskMCPsSerialized, useAllTasks, useMachines, useTaskMCPsPending } from '../hooks/queries';
import { STAGE2_LABELS, shouldArmStoppingForAttempt } from '../lib/commandReceipts';
import { composerDrafts } from '../lib/drafts';
import {
  PermAskIcon,
  PermAutoIcon,
  PermPlanIcon,
  PermYoloIcon,
  SendUpIcon,
  StopSquareIcon,
} from '../components/Icons';
import { MediaAttachButton, MediaDraftChips } from '../components/MediaAttachments';
import { TaskRefButton, TaskRefChips } from '../components/TaskRefPicker';
import {
  ADAPTER_LABELS,
  classifyPermissionMode,
  defaultModeDisplayLabel,
  defaultModeFor,
  effortLabel,
  findAgentProbe,
  isFullBypassMode,
  modeLabel,
  nextModeOverrideAfterSend,
  probeEfforts,
  probeModels,
  probeModes,
  resolveModeSelection,
  type PermissionIconKind,
} from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
import { loadComposerPrefs, pickRememberedRuntime, updateComposerPrefs } from '../lib/composerPrefs';
import { PA_PROJECT_ID, formatTokenCount, formatTokenUsage, isTaskBusy } from '../lib/format';
import { useImeGuard } from '../lib/ime';
import {
  detectInlineRefTrigger,
  stripInlineRefToken,
} from '../lib/inlineRefTrigger';
import {
  formatMCPNamesCSV,
  parseMCPNamesCSV,
  resolveMachineAvailableMCPs,
  toggleMCPName,
} from '../lib/mcp';
import {
  MAX_PROMPT_ATTACHMENTS,
  defaultClipboardFileName,
  extractTransferFiles,
  mergePromptAttachments,
  uploadPromptFiles,
} from '../lib/mediaUpload';
import { useAnchoredPopover } from '../lib/popover';
import {
  formatStagedOrbitUiAdjustments,
  orbitUiStore,
  useStagedOrbitUiAdjustments,
  type StagedOrbitUiAdjustment,
} from '../lib/orbitUi';
import { formatQuotaResetTime, resolveAgentQuota } from '../lib/quota';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { buildInlineRefOptions, InlineRefMenu, type InlineRefOption } from './InlineRefMenu';
import { matchingSlashCommands, SlashCommandMenu } from './SlashCommandMenu';
import {
  RunningActionControls,
  resolveRunningFollowupMode,
  runningComposerPlaceholder,
  type RunningSendMode,
} from './RunningActionControls';
import { shouldHideRolloverCommand } from './rolloverHelpers';
import { VoiceCallBar, VoiceCallButton } from './VoiceCallControls';
import type { VoiceCallSubmitResult } from '../lib/voiceCall';
import { VoiceInputButton } from './VoiceInputButton';
import type { VoiceReplyCandidate } from '../lib/voiceCall';

export type ComposerIndicatorMode = 'context' | 'quota';

export interface SessionComposerProps {
  standalone?: false;
  task: TaskSummary | ChildTaskView;
  waitingForTimeline?: boolean;
  busEnabled?: boolean;
  editing: PendingInput | null;
  needsVerifyAttemptId?: string;
  onEditDone: () => void;
  openAnnotations?: AnnotationView[];
  runtimeConfig?: Record<string, string>;
  contextUsage?: ContextUsage | null;
  tokenUsage?: TaskTokenUsageSummary | null;
  commands?: AgentSlashCommand[];
  commandsAdapter?: string;
  indicatorMode?: ComposerIndicatorMode;
  machines?: MachineView[];
  projects?: ProjectView[];
  machineId?: string;
  availableMcps?: readonly string[];
  runningAttemptMcps?: readonly string[];
  compact?: boolean;
  inDrawer?: boolean;
  placeholder?: string;
  topSlot?: (appendDraft?: (text: string) => void) => ReactNode;
  onOpenReview?: () => void;
  changedPaths?: readonly string[];
  getInitialVoiceReplies?: () => VoiceReplyCandidate[];
  getVoiceBaselineSeq?: () => number;
}

export interface StandaloneComposerProps {
  standalone: true;
  value: string;
  onChange: (value: string) => void;
  onSubmit: () => void;
  placeholder?: string;
  autoFocus?: boolean;
  textareaRef?: RefObject<HTMLTextAreaElement | null>;
  canSend: boolean;
  submitting?: boolean;
  controlsDisabled?: boolean;
  indicatorMode?: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
  availableAdapters: readonly SessionAdapter[];
  effectiveAdapter: SessionAdapter | '';
  onAdapterChange: (adapter: SessionAdapter) => void;
  activeProbe?: AgentProbe;
  effectiveModel: string;
  modelChoices: readonly string[];
  onModelChange: (model: string) => void;
  effectiveEffort: string;
  effortChoices: readonly string[];
  onEffortChange: (effort: string) => void;
  effectiveMode: string;
  modeChoices: readonly AgentModeOption[];
  onModeChange: (mode: string) => void;
  refIds: string[];
  onRefIdsChange: (ids: string[]) => void;
  attachments?: PromptAttachment[];
  onAttachmentsChange?: (attachments: PromptAttachment[]) => void;
  onUploadingChange?: (uploading: boolean) => void;
  projects?: readonly ProjectView[];
  machines?: readonly MachineView[];
  machineId?: string;
  availableMcps?: readonly string[];
  selectedMcps?: readonly string[];
  onToggleMcp?: (name: string) => void;
  refProminent?: boolean;
  chipsSlot?: ReactNode;
  topSlot?: ReactNode;
  voiceScopeKey?: string;
  voiceDraftKey?: string;
  voiceProject?: ProjectView | null;
  onVoiceSubmit?: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

export type ComposerProps = SessionComposerProps | StandaloneComposerProps;

const RING_RADIUS = 5.2;
const RING_CIRC = 2 * Math.PI * RING_RADIUS;

function PermissionGlyph({ kind, size = 13.5 }: { kind: PermissionIconKind; size?: number }) {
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
 * Icon-only permission mode picker anchored flush after `Effort`.
 * Gray geometric icons distinguish Ask / Auto / Plan; amber warning icon highlights YOLO / Full.
 */
function PermissionModeControl({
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

/**
 * Lody-style single 14px ring + percentage micro-button (immediately left of send/stop).
 * Shows real live context usage in active sessions and real 5h/7d agent quotas in New Thread & detail popover.
 */
function LodyTelemetryControl({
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
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [refreshingQuota, setRefreshingQuota] = useState(false);
  const btnRef = useRef<HTMLButtonElement | null>(null);
  const popRef = useRef<HTMLDivElement | null>(null);
  const mountedRef = useRef(true);
  const inFlightKeysRef = useRef<Set<string>>(new Set());
  const lastAutoRefreshKeyRef = useRef<string | null>(null);
  const close = useCallback(() => setOpen(false), []);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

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

  const quota = useMemo(
    () => resolveAgentQuota({ machines, machineId, adapter, model }),
    [machines, machineId, adapter, model],
  );

  const targetAdapter = useMemo<SessionAdapter | ''>(() => {
    const cand = (quota.adapter || adapter || '').trim();
    return (SessionAdapterValues as readonly string[]).includes(cand) ? (cand as SessionAdapter) : '';
  }, [adapter, quota.adapter]);

  const runRefreshQuota = useCallback(
    async (silent: boolean) => {
      if (!quota.machineId || !quota.machineOnline || !quota.canRefresh) return;
      const reqKey = `${quota.machineId}:${targetAdapter || '*'}`;
      if (inFlightKeysRef.current.has(reqKey)) return;
      inFlightKeysRef.current.add(reqKey);
      if (mountedRef.current) {
        setRefreshingQuota(true);
      }
      try {
        const body: RefreshMachineQuotasRequest = targetAdapter ? { adapter: targetAdapter } : {};
        await api.refreshMachineQuotas(quota.machineId, body);
        void qc.invalidateQueries({ queryKey: ['bootstrap'] });
        void qc.invalidateQueries({ queryKey: ['machines'] });
      } catch (e) {
        if (!silent) {
          toast(errMsg(e), 'err');
        }
      } finally {
        inFlightKeysRef.current.delete(reqKey);
        if (mountedRef.current) {
          setRefreshingQuota(inFlightKeysRef.current.size > 0);
        }
      }
    },
    [qc, quota.canRefresh, quota.machineId, quota.machineOnline, targetAdapter],
  );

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

  const handleRefreshQuota = () => runRefreshQuota(false);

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

  const ctxSummaryText = isNewQuota
    ? '0 / — · 新会话'
    : hasContext && ctxPct !== null
      ? `${formatTokenCount(contextUsage.used)} / ${formatTokenCount(contextUsage.size)} (${ctxPct}%)`
      : '暂无上下文数据';

  const btnTitle = isNewQuota
    ? quotaPct !== null
      ? `${agentLabel || 'Agent'} 剩余额度 ${quotaPct}% · 点击查看上下文与额度详情`
      : !quota.machineOnline && quota.machineId
        ? `${agentLabel || 'Agent'} 目标设备离线 · 点击查看详情`
        : `${agentLabel || 'Agent'} 额度暂未上报 · 点击查看上下文与额度详情`
    : hasContext && ctxPct !== null
      ? `当前对话上下文 ${formatTokenCount(contextUsage.used)} / ${formatTokenCount(contextUsage.size)} (${ctxPct}%) · 点击查看详情`
      : '当前对话上下文暂未上报 · 点击查看上下文与额度详情';

  const renderQuotaRow = (title: string, win?: QuotaWindow) => {
    if (!win) {
      return (
        <div className="tel-pop-row">
          <div className="tel-pop-row-top">
            <span>{title}</span>
            <span className="tel-pop-val faint">
              {!quota.machineOnline && quota.machineId ? '设备离线' : '暂未上报'}
            </span>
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
  };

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
              <div className="tel-pop-hd">
                <span>当前对话上下文</span>
                <span className={`tel-pop-val ${ctxIsWarn ? 'is-warn' : ''}`}>{ctxSummaryText}</span>
              </div>
              <div className={`tel-meter-bar ${ctxIsWarn ? 'is-warn' : hasContext && !isNewQuota ? 'is-accent' : ''}`}>
                <i style={{ width: `${!isNewQuota && ctxPct !== null ? ctxPct : 0}%` }} />
              </div>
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
                      onClick={() => void handleRefreshQuota()}
                    >
                      <RefreshCw size={11} strokeWidth={1.8} className={refreshingQuota ? 'spin-ico' : ''} />
                    </button>
                  )}
                </span>
              </div>
              {renderQuotaRow('5 小时额度', quota.win5h)}
              {renderQuotaRow('7 天额度', quota.win7d)}
            </div>
          </div>,
          document.body,
        )}
    </div>
  );
}

interface ComposerViewProps {
  standalone?: boolean;
  inDrawer?: boolean;
  compact?: boolean;
  editing?: boolean;
  editingScopeKey?: string;
  topSlot?: ReactNode;
  banners?: ReactNode;
  attachRow?: ReactNode;
  chipsRow?: ReactNode;
  value: string;
  placeholder: string;
  autoFocus?: boolean;
  textareaRef: RefObject<HTMLTextAreaElement | null>;
  onChange: (value: string) => void;
  onKeyDown: (e: React.KeyboardEvent<HTMLTextAreaElement>) => void;
  isImeKeyEvent: (e: React.KeyboardEvent<HTMLTextAreaElement>) => boolean;
  onKeyUp?: () => void;
  onInput?: (e: React.FormEvent<HTMLTextAreaElement>) => void;
  onCompositionStart?: () => void;
  onCompositionEnd?: () => void;
  availableMcps?: readonly string[];
  attachedMcps?: readonly string[];
  onToggleMcp?: (name: string) => void;
  hideRef?: boolean;
  hideMcps?: boolean;
  hideMedia?: boolean;
  refIds: string[];
  onRefIdsChange: (ids: string[]) => void;
  attachments?: readonly PromptAttachment[];
  uploadingNames?: readonly string[];
  onUploadFiles?: (files: File[]) => void;
  onRemoveAttachment?: (sha256: string) => void;
  projects?: readonly ProjectView[];
  machines?: readonly MachineView[];
  machineId?: string;
  currentTaskId?: string;
  refProminent?: boolean;
  controlsDisabled?: boolean;
  availableAdapters: readonly SessionAdapter[];
  effectiveAdapter: SessionAdapter | '';
  onAdapterChange: (adapter: SessionAdapter) => void;
  activeProbe?: AgentProbe;
  commands?: AgentSlashCommand[];
  hideRolloverCommand?: boolean;
  effectiveModel: string;
  modelChoices: readonly string[];
  onModelChange: (model: string) => void;
  effectiveEffort: string;
  effortChoices: readonly string[];
  onEffortChange: (effort: string) => void;
  effectiveMode: string;
  modeChoices: readonly AgentModeOption[];
  onModeChange: (mode: string) => void;
  indicatorMode: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
  tokenUsage?: TaskTokenUsageSummary | null;
  actionSlot: ReactNode;
  voiceScopeKey?: string;
  voiceDraftKey?: string;
  voiceProject?: ProjectView | null;
  voiceTask?: Pick<TaskSummary, 'projectId' | 'title'> | Pick<ChildTaskView, 'projectId' | 'title'> | null;
  voiceChangedPaths?: readonly string[];
  voiceCallTaskId?: string | null;
  voiceCallBusy?: boolean;
  getInitialVoiceReplies?: () => VoiceReplyCandidate[];
  getVoiceBaselineSeq?: () => number;
  onVoiceInterrupted?: () => void;
  onVoiceSubmit?: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

/**
 * Shared visual shell for all Composer instances across the app (New Thread, Main Session,
 * Split Child Drawer, Full Child Page, Hebi8, ReviewOverlay, and Mobile).
 * Guarantees strict left-to-right control order and equal dock height across split views.
 */
function ComposerView({
  standalone = false,
  inDrawer = false,
  compact = false,
  editing = false,
  editingScopeKey,
  topSlot,
  banners,
  attachRow,
  chipsRow,
  value,
  placeholder,
  autoFocus = false,
  textareaRef,
  onChange,
  onKeyDown,
  isImeKeyEvent,
  onKeyUp,
  onInput,
  onCompositionStart,
  onCompositionEnd,
  availableMcps = [],
  attachedMcps = [],
  onToggleMcp,
  hideRef = false,
  hideMcps = false,
  hideMedia = false,
  refIds,
  onRefIdsChange,
  attachments = [],
  uploadingNames = [],
  onUploadFiles,
  onRemoveAttachment,
  projects,
  machines,
  machineId,
  currentTaskId,
  refProminent = false,
  controlsDisabled = false,
  availableAdapters,
  effectiveAdapter,
  onAdapterChange,
  activeProbe,
  commands,
  hideRolloverCommand = false,
  effectiveModel,
  modelChoices,
  onModelChange,
  effectiveEffort,
  effortChoices,
  onEffortChange,
  effectiveMode,
  modeChoices,
  onModeChange,
  indicatorMode,
  contextUsage,
  tokenUsage,
  actionSlot,
  voiceScopeKey,
  voiceDraftKey,
  voiceProject,
  voiceTask,
  voiceChangedPaths,
  voiceCallTaskId,
  voiceCallBusy,
  getInitialVoiceReplies,
  getVoiceBaselineSeq,
  onVoiceInterrupted,
  onVoiceSubmit,
}: ComposerViewProps) {
  const resting = useResting();
  const qc = useQueryClient();
  const [mobileSheetOpen, setMobileSheetOpen] = useState(false);
  const [refreshingMobileQuota, setRefreshingMobileQuota] = useState(false);
  const [slashSelected, setSlashSelected] = useState(0);
  const [slashDismissed, setSlashDismissed] = useState<string | null>(null);
  const [caret, setCaret] = useState<number>(value.length);
  const [refSelected, setRefSelected] = useState(0);
  const [refDismissedKey, setRefDismissedKey] = useState<string | null>(null);
  const [debouncedRefQuery, setDebouncedRefQuery] = useState('');
  const [dragOver, setDragOver] = useState(false);
  const dragDepthRef = useRef(0);
  const catalog = useMachines(
    !commands && !activeProbe?.commands?.length && (standalone || value.startsWith('/')),
  );
  const probeCommands = activeProbe?.commands?.length
    ? activeProbe.commands
    : findAgentProbe(catalog.data, machineId, effectiveAdapter)?.commands;
  const slashMatches = matchingSlashCommands(value, commands ?? probeCommands ?? [], {
    hideRollover: hideRolloverCommand,
    hideRef,
  });
  const showSlash = slashDismissed !== value && slashMatches.length > 0;
  const clampedSlashSelected = slashMatches.length > 0 ? Math.min(slashSelected, slashMatches.length - 1) : 0;

  const effectiveCaret = Math.min(caret, value.length);
  const rawInlineRefTrigger = !showSlash
    ? detectInlineRefTrigger(value, effectiveCaret)
    : null;
  const rawAtQuery = rawInlineRefTrigger?.kind === 'at' ? rawInlineRefTrigger.query.trim().toLowerCase() : '';
  const isMcpOnlyQuery = !hideMcps && rawInlineRefTrigger?.kind === 'at' && rawAtQuery.startsWith('mcp:');
  const canTriggerAtMenu =
    rawInlineRefTrigger?.kind === 'at' &&
    (!hideRef || (!hideMcps && (availableMcps.length > 0 || isMcpOnlyQuery)));
  const inlineRefTrigger =
    rawInlineRefTrigger && (canTriggerAtMenu || (!hideRef && rawInlineRefTrigger.kind === 'slash-ref'))
      ? rawInlineRefTrigger
      : null;
  const inlineRefTriggerKey = inlineRefTrigger
    ? `${inlineRefTrigger.kind}:${inlineRefTrigger.start}:${inlineRefTrigger.end}:${inlineRefTrigger.query}`
    : null;
  const showInlineRef = Boolean(inlineRefTrigger && inlineRefTriggerKey !== refDismissedKey);

  useEffect(() => {
    if (!showInlineRef || !inlineRefTrigger || isMcpOnlyQuery) {
      setDebouncedRefQuery('');
      return;
    }
    const q = inlineRefTrigger.query.trim();
    if (!q) {
      setDebouncedRefQuery('');
      return;
    }
    const timer = window.setTimeout(() => setDebouncedRefQuery(q), 140);
    return () => window.clearTimeout(timer);
  }, [showInlineRef, inlineRefTrigger?.query, isMcpOnlyQuery]);

  const refTasksQ = useAllTasks({
    limit: 80,
    q: debouncedRefQuery || undefined,
    enabled: showInlineRef && !hideRef && !isMcpOnlyQuery,
  });

  const inlineRefOptions = useMemo(() => {
    if (!showInlineRef || !inlineRefTrigger) return [];
    return buildInlineRefOptions({
      query: inlineRefTrigger.query,
      triggerKind: inlineRefTrigger.kind,
      availableMcps,
      attachedMcps,
      tasks: refTasksQ.data,
      selectedIds: refIds,
      currentTaskId,
      projects,
      hideTasks: hideRef,
      hideMcps,
    });
  }, [
    showInlineRef,
    inlineRefTrigger,
    availableMcps,
    attachedMcps,
    refTasksQ.data,
    refIds,
    currentTaskId,
    projects,
    hideRef,
    hideMcps,
  ]);

  const clampedRefSelected =
    inlineRefOptions.length > 0 ? Math.min(refSelected, inlineRefOptions.length - 1) : 0;

  const mobileQuota = useMemo(
    () => resolveAgentQuota({ machines, machineId, adapter: effectiveAdapter, model: effectiveModel || activeProbe?.defaultModel || '' }),
    [machines, machineId, effectiveAdapter, effectiveModel, activeProbe?.defaultModel],
  );
  useEffect(() => {
    setSlashSelected((current) =>
      slashMatches.length === 0 ? 0 : Math.min(current, slashMatches.length - 1),
    );
  }, [slashMatches.length]);
  useEffect(() => {
    setRefSelected((current) =>
      inlineRefOptions.length === 0 ? 0 : Math.min(current, inlineRefOptions.length - 1),
    );
  }, [inlineRefOptions.length]);
  useEffect(() => {
    setCaret((prev) => Math.min(prev, value.length));
  }, [value.length]);
  useEffect(() => {
    if (resting && mobileSheetOpen) {
      setMobileSheetOpen(false);
    }
  }, [resting, mobileSheetOpen]);
  useEffect(() => {
    if (!mobileSheetOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented) {
        e.preventDefault();
        setMobileSheetOpen(false);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [mobileSheetOpen]);
  if (resting) {
    return (
      <div className={standalone ? 'composer-standalone-wrap is-resting' : 'cwrap is-resting'}>
        {!standalone && topSlot}
        <div className="composer rest-rail" role="status">已转入夜间背阳静默 · 明日自动接续</div>
      </div>
    );
  }
  const focusAtCaret = (nextCaret: number) => {
    setCaret(nextCaret);
    requestAnimationFrame(() => {
      const el = textareaRef.current;
      if (!el) return;
      try {
        el.setSelectionRange(nextCaret, nextCaret);
      } catch {
        // ignore selection errors on detached inputs
      }
      el.focus();
      try {
        el.setSelectionRange(nextCaret, nextCaret);
      } catch {
        // ignore selection errors on detached inputs
      }
      setCaret(nextCaret);
    });
  };
  const selectSlash = (command: AgentSlashCommand) => {
    const next = `/${command.name} `;
    onChange(next);
    setSlashDismissed(next);
    setSlashSelected(0);
    setRefDismissedKey(null);
    setRefSelected(0);
    focusAtCaret(next.length);
  };
  const selectInlineRefOption = (option: InlineRefOption) => {
    if (!inlineRefTrigger) return;
    if (option.kind === 'mcp') {
      const { text: nextText, caret: nextCaret } = stripInlineRefToken(
        value,
        inlineRefTrigger.start,
        inlineRefTrigger.end,
      );
      onChange(nextText);
      setRefSelected(0);
      setRefDismissedKey(null);
      onToggleMcp?.(option.mcpName);
      focusAtCaret(nextCaret);
      return;
    }
    if (option.disabled) {
      toast('最多同时引用 6 个对话', 'err');
      return;
    }
    if (option.checked) {
      onRefIdsChange(refIds.filter((id) => id !== option.task.taskId));
    } else if (refIds.length < 6) {
      onRefIdsChange([...refIds, option.task.taskId]);
    }
    const { text: nextText, caret: nextCaret } = stripInlineRefToken(
      value,
      inlineRefTrigger.start,
      inlineRefTrigger.end,
    );
    onChange(nextText);
    setRefSelected(0);
    setRefDismissedKey(null);
    focusAtCaret(nextCaret);
  };
  const syncCaretFromTarget = (el: HTMLTextAreaElement) => {
    const pos = typeof el.selectionStart === 'number' ? el.selectionStart : el.value.length;
    setCaret(pos);
  };
  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (isImeKeyEvent(e)) return;
    if (showSlash) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault();
        setSlashSelected((current) => {
          const base = Math.min(current, slashMatches.length - 1);
          return (base + (e.key === 'ArrowDown' ? 1 : -1) + slashMatches.length) % slashMatches.length;
        });
        return;
      }
      if (e.key === 'Escape') { e.preventDefault(); setSlashDismissed(value); return; }
      if (e.key === 'Tab' || (e.key === 'Enter' && !e.metaKey && !e.ctrlKey && !e.shiftKey)) {
        e.preventDefault();
        selectSlash(slashMatches[clampedSlashSelected]);
        return;
      }
    }
    if (showInlineRef) {
      if (e.key === 'Escape') {
        e.preventDefault();
        setRefDismissedKey(inlineRefTriggerKey);
        return;
      }
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        if (inlineRefOptions.length > 0) {
          e.preventDefault();
          setRefSelected((current) => {
            const base = Math.min(current, inlineRefOptions.length - 1);
            return (base + (e.key === 'ArrowDown' ? 1 : -1) + inlineRefOptions.length) % inlineRefOptions.length;
          });
        }
        return;
      }
      if (e.key === 'Tab' || (e.key === 'Enter' && !e.metaKey && !e.ctrlKey && !e.shiftKey)) {
        e.preventDefault();
        if (inlineRefOptions.length > 0) {
          selectInlineRefOption(inlineRefOptions[clampedRefSelected]);
        }
        return;
      }
    }
    onKeyDown(e);
  };
  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    if (hideMedia || !onUploadFiles || controlsDisabled) return;
    const files = extractTransferFiles(e.clipboardData);
    if (files.length === 0) return;
    const plain = e.clipboardData?.getData('text/plain') ?? '';
    const trimmedPlain = plain.trim();
    const plainIsJustFilename = !trimmedPlain || files.some((f) => f.name && f.name === trimmedPlain);
    if (plainIsJustFilename) {
      e.preventDefault();
    }
    onUploadFiles(files);
  };
  const canDropFiles = !hideMedia && !controlsDisabled && Boolean(onUploadFiles);
  const handleDragEnter = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const types = Array.from(e.dataTransfer?.types ?? []);
    if (!types.includes('Files')) return;
    e.preventDefault();
    dragDepthRef.current += 1;
    setDragOver(true);
  };
  const handleDragOver = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const types = Array.from(e.dataTransfer?.types ?? []);
    if (!types.includes('Files')) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = 'copy';
  };
  const handleDragLeave = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles || dragDepthRef.current <= 0) return;
    e.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setDragOver(false);
  };
  const handleDrop = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const files = extractTransferFiles(e.dataTransfer);
    dragDepthRef.current = 0;
    setDragOver(false);
    if (files.length === 0) return;
    e.preventDefault();
    onUploadFiles?.(files);
  };
  const agentDisplay = effectiveAdapter ? ADAPTER_LABELS[effectiveAdapter] ?? effectiveAdapter : '无可用 Agent';
  const modelDisplay = effectiveModel || activeProbe?.defaultModel || '默认模型';
  const effortDisplay = effectiveEffort ? effortLabel(effectiveEffort) : '默认';
  const resolvedPermModeId = effectiveMode || activeProbe?.defaultMode || '';
  const permIconKind = classifyPermissionMode(resolvedPermModeId);
  const activePermOpt = effectiveMode ? modeChoices.find((o) => o.id === effectiveMode) : undefined;
  const defaultPermLabel = defaultModeDisplayLabel(activeProbe, modeChoices);
  const currentPermLabel = activePermOpt ? modeLabel(activePermOpt) : effectiveMode || defaultPermLabel;

  const hasContext = !!contextUsage && contextUsage.size > 0;
  const ctxPct = hasContext
    ? Math.min(100, Math.max(0, Math.round((contextUsage.used / contextUsage.size) * 100)))
    : null;
  const ctxIsWarn = indicatorMode !== 'quota' && ctxPct !== null && ctxPct >= 80;
  const hasMobileBadge = permIconKind === 'yolo' || refIds.length > 0 || attachments.length > 0 || ctxIsWarn;

  const refreshMobileQuota = async () => {
    if (!mobileQuota.machineId || !mobileQuota.machineOnline || !mobileQuota.canRefresh || refreshingMobileQuota) return;
    setRefreshingMobileQuota(true);
    try {
      const cand = (mobileQuota.adapter || effectiveAdapter || '').trim();
      const target = (SessionAdapterValues as readonly string[]).includes(cand) ? (cand as SessionAdapter) : undefined;
      await api.refreshMachineQuotas(mobileQuota.machineId, target ? { adapter: target } : {});
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
      void qc.invalidateQueries({ queryKey: ['machines'] });
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setRefreshingMobileQuota(false);
    }
  };

  const renderMobileQuotaBar = (title: string, win?: QuotaWindow) => {
    if (!win) {
      return (
        <div className="tel-pop-row">
          <div className="tel-pop-row-top">
            <span>{title}</span>
            <span className="tel-pop-val faint">
              {!mobileQuota.machineOnline && mobileQuota.machineId ? '设备离线' : '暂未上报'}
            </span>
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
  };

  const effectiveVoiceScopeKey =
    voiceScopeKey ??
    `${currentTaskId ?? 'standalone'}:${editingScopeKey ?? 'draft'}`;
  const effectiveVoiceCallScopeKey =
    !editing && onVoiceSubmit ? `call:${effectiveVoiceScopeKey}` : undefined;

  const box = (
    <div
      className={`composer ${standalone ? 'is-standalone' : ''} ${editing ? 'editing' : ''} ${inDrawer ? 'in-drawer' : ''} ${compact ? 'is-compact' : ''} ${dragOver ? 'is-drag-over' : ''}`}
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDrop={handleDrop}
    >
      <VoiceCallBar scopeKey={effectiveVoiceCallScopeKey} />
      {banners}
      {attachRow}
      {!hideMedia && (attachments.length > 0 || uploadingNames.length > 0) && onRemoveAttachment && (
        <MediaDraftChips
          attachments={attachments}
          uploadingNames={uploadingNames}
          onRemove={onRemoveAttachment}
        />
      )}
      {chipsRow}

      {showSlash && <SlashCommandMenu commands={slashMatches} selected={clampedSlashSelected} adapter={effectiveAdapter} onSelect={selectSlash} />}
      {showInlineRef && inlineRefTrigger && (
        <InlineRefMenu
          options={inlineRefOptions}
          selected={clampedRefSelected}
          selectedCount={refIds.length}
          loading={refTasksQ.isLoading}
          query={inlineRefTrigger.query}
          availableMcpCount={hideMcps ? 0 : availableMcps.length}
          onSelect={selectInlineRefOption}
        />
      )}

      <button
        type="button"
        className={`composer-mobile-tune only-mobile ${permIconKind === 'yolo' ? 'is-yolo' : ''} ${mobileSheetOpen ? 'open' : ''}`}
        title={`${agentDisplay} · ${modelDisplay} · ${effortDisplay} · ${currentPermLabel}`}
        aria-label="会话运行配置"
        aria-haspopup="dialog"
        aria-expanded={mobileSheetOpen}
        onClick={() => setMobileSheetOpen(true)}
      >
        {permIconKind === 'yolo' ? (
          <PermissionGlyph kind="yolo" size={15} />
        ) : (
          <SlidersHorizontal size={15} strokeWidth={1.75} />
        )}
        {hasMobileBadge && permIconKind !== 'yolo' && (
          <span className={`composer-tune-dot ${ctxIsWarn ? 'is-warn' : ''}`} aria-hidden="true" />
        )}
      </button>

      <textarea
        ref={textareaRef}
        className={standalone ? 'composer-ta-standalone' : 'composer-ta-dock'}
        value={value}
        rows={1}
        autoFocus={autoFocus}
        placeholder={placeholder}
        onChange={(e) => {
          setSlashSelected(0);
          setSlashDismissed(null);
          setRefSelected(0);
          setRefDismissedKey(null);
          syncCaretFromTarget(e.target);
          onChange(e.target.value);
        }}
        onClick={(e) => syncCaretFromTarget(e.currentTarget)}
        onSelect={(e) => syncCaretFromTarget(e.currentTarget)}
        onPaste={handlePaste}
        onInput={onInput}
        onCompositionStart={onCompositionStart}
        onCompositionEnd={onCompositionEnd}
        onKeyDown={handleKeyDown}
        onKeyUp={(e) => {
          syncCaretFromTarget(e.currentTarget);
          onKeyUp?.();
        }}
        aria-label="输入"
      />

      <div className="composer-meta-bar">
        <div className="runtime-controls" aria-label="会话运行配置">
          {!hideMedia && onUploadFiles && (
            <>
              <MediaAttachButton
                count={attachments.length}
                uploading={uploadingNames.length > 0}
                disabled={controlsDisabled}
                onSelectFiles={onUploadFiles}
              />
              <span className="rt-sep">·</span>
            </>
          )}

          <div className="rt-scroll">
            <label className={`rt-pill rt-pill-agent ${controlsDisabled ? 'is-disabled' : ''}`} title={`Agent：${agentDisplay}`}>
              <span className="rt-pill-val">{agentDisplay}</span>
              <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
              <select
                value={effectiveAdapter}
                disabled={controlsDisabled || availableAdapters.length === 0}
                onChange={(e) => onAdapterChange(e.target.value as SessionAdapter)}
                aria-label="Agent"
              >
                {availableAdapters.length === 0 ? (
                  <option value="">无可用 Agent</option>
                ) : (
                  availableAdapters.map((a) => (
                    <option key={a} value={a}>
                      {ADAPTER_LABELS[a] ?? a}
                    </option>
                  ))
                )}
              </select>
            </label>

            <span className="rt-sep">·</span>

            <label className={`rt-pill rt-pill-model ${controlsDisabled ? 'is-disabled' : ''}`} title={`模型：${modelDisplay}`}>
              <span className="rt-pill-val">{modelDisplay}</span>
              <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
              <select
                value={effectiveModel}
                disabled={controlsDisabled}
                onChange={(e) => onModelChange(e.target.value)}
                aria-label="模型"
              >
                <option value="">
                  {activeProbe?.defaultModel ? `默认 (${activeProbe.defaultModel})` : '跟随 Agent 默认值'}
                </option>
                {modelChoices.map((mc) => (
                  <option key={mc} value={mc}>
                    {mc}
                  </option>
                ))}
              </select>
            </label>

            {effortChoices.length > 0 && (
              <>
                <span className="rt-sep">·</span>
                <label className={`rt-pill rt-pill-effort ${controlsDisabled ? 'is-disabled' : ''}`} title={`思考强度：${effortDisplay}`}>
                  <span className="rt-pill-val">{effortDisplay}</span>
                  <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
                  <select
                    value={effectiveEffort}
                    disabled={controlsDisabled}
                    onChange={(e) => onEffortChange(e.target.value)}
                    aria-label="思考强度"
                  >
                    <option value="">跟随 Agent 默认值</option>
                    {effortChoices.map((eff) => (
                      <option key={eff} value={eff}>
                        {effortLabel(eff)}
                      </option>
                    ))}
                  </select>
                </label>
              </>
            )}
          </div>

          <span className="rt-sep">·</span>

          <PermissionModeControl
            effectiveMode={effectiveMode}
            activeProbe={activeProbe}
            modeChoices={modeChoices}
            disabled={controlsDisabled}
            onChange={onModeChange}
          />
        </div>

        <div className="cfoot-acts">
          {!editing && (
            <LodyTelemetryControl
              indicatorMode={indicatorMode}
              contextUsage={contextUsage}
              tokenUsage={tokenUsage}
              agentLabel={effectiveAdapter ? ADAPTER_LABELS[effectiveAdapter] ?? effectiveAdapter : ''}
              adapter={effectiveAdapter}
              model={effectiveModel || activeProbe?.defaultModel || ''}
              machines={machines}
              machineId={machineId}
            />
          )}
          <VoiceInputButton
            scopeKey={effectiveVoiceScopeKey}
            persistentDraftKey={voiceDraftKey}
            inDrawer={inDrawer}
            project={voiceProject}
            task={voiceTask}
            changedPaths={voiceChangedPaths}
            value={value}
            onChange={onChange}
            textareaRef={textareaRef}
            disabled={controlsDisabled}
          />
          {effectiveVoiceCallScopeKey && onVoiceSubmit && (
            <VoiceCallButton
              scopeKey={effectiveVoiceCallScopeKey}
              taskId={voiceCallTaskId ?? null}
              inDrawer={inDrawer}
              ready={!controlsDisabled}
              disabled={controlsDisabled || resting}
              busy={Boolean(voiceCallBusy)}
              project={voiceProject}
              task={voiceTask}
              changedPaths={voiceChangedPaths}
              getInitialReplies={getInitialVoiceReplies}
              getBaselineSeq={getVoiceBaselineSeq}
              onVoiceInterrupted={onVoiceInterrupted}
              onSubmitUtterance={onVoiceSubmit}
            />
          )}
          <span className="cfoot-send-slot">{actionSlot}</span>
        </div>
      </div>

      {mobileSheetOpen &&
        typeof document !== 'undefined' &&
        createPortal(
          <div
            className="mobile-sheet-scrim"
            onClick={(e) => {
              if (e.target === e.currentTarget) setMobileSheetOpen(false);
            }}
          >
            <div className="mobile-sheet" role="dialog" aria-modal="true" aria-label="会话运行配置">
              <div className="mobile-sheet-grabber" aria-hidden="true" />
              <div className="mobile-sheet-hd">
                <span className="mobile-sheet-title">运行与上下文</span>
                <button
                  type="button"
                  className="ib"
                  aria-label="关闭会话配置"
                  onClick={() => setMobileSheetOpen(false)}
                >
                  <X size={16} strokeWidth={1.8} />
                </button>
              </div>

              <div className="mobile-sheet-body">
                {!hideMedia && onUploadFiles && (
                  <div className="mobile-sheet-sec">
                    <div className="mobile-sheet-row">
                      <span className="mobile-sheet-lbl">媒体与文件</span>
                      <MediaAttachButton
                        count={attachments.length}
                        uploading={uploadingNames.length > 0}
                        disabled={controlsDisabled}
                        prominent
                        onSelectFiles={(files) => {
                          onUploadFiles(files);
                          setMobileSheetOpen(false);
                        }}
                      />
                    </div>
                  </div>
                )}

                {!hideRef && (
                  <div className="mobile-sheet-sec">
                    <div className="mobile-sheet-row">
                      <span className="mobile-sheet-lbl">上下文引用</span>
                      <TaskRefButton
                        selectedIds={refIds}
                        onChange={onRefIdsChange}
                        projects={projects}
                        currentTaskId={currentTaskId}
                        prominent={refProminent || true}
                        placement="down"
                        disabled={controlsDisabled}
                      />
                    </div>
                    {refIds.length > 0 && (
                      <TaskRefChips
                        selectedIds={refIds}
                        onRemove={(id) => onRefIdsChange(refIds.filter((x) => x !== id))}
                        projects={projects}
                      />
                    )}
                  </div>
                )}

                <div className="mobile-sheet-sec">
                  <span className="mobile-sheet-lbl">Agent</span>
                  <div className="mobile-sheet-pills">
                    {availableAdapters.length === 0 ? (
                      <span className="faint" style={{ fontSize: 12 }}>无可用 Agent</span>
                    ) : (
                      availableAdapters.map((a) => (
                        <button
                          key={a}
                          type="button"
                          disabled={controlsDisabled}
                          className={`mobile-sheet-pill ${effectiveAdapter === a ? 'on' : ''}`}
                          onClick={() => onAdapterChange(a)}
                        >
                          {ADAPTER_LABELS[a] ?? a}
                        </button>
                      ))
                    )}
                  </div>
                </div>

                <label className="mobile-sheet-sec">
                  <span className="mobile-sheet-lbl">模型</span>
                  <select
                    className="field mobile-sheet-select"
                    value={effectiveModel}
                    disabled={controlsDisabled}
                    onChange={(e) => onModelChange(e.target.value)}
                  >
                    <option value="">
                      {activeProbe?.defaultModel ? `默认 (${activeProbe.defaultModel})` : '跟随 Agent 默认值'}
                    </option>
                    {modelChoices.map((mc) => (
                      <option key={mc} value={mc}>
                        {mc}
                      </option>
                    ))}
                  </select>
                </label>

                {effortChoices.length > 0 && (
                  <div className="mobile-sheet-sec">
                    <span className="mobile-sheet-lbl">思考强度</span>
                    <div className="mobile-sheet-pills">
                      <button
                        type="button"
                        disabled={controlsDisabled}
                        className={`mobile-sheet-pill ${!effectiveEffort ? 'on' : ''}`}
                        onClick={() => onEffortChange('')}
                      >
                        默认
                      </button>
                      {effortChoices.map((eff) => (
                        <button
                          key={eff}
                          type="button"
                          disabled={controlsDisabled}
                          className={`mobile-sheet-pill ${effectiveEffort === eff ? 'on' : ''}`}
                          onClick={() => onEffortChange(eff)}
                        >
                          {effortLabel(eff)}
                        </button>
                      ))}
                    </div>
                  </div>
                )}

                <div className="mobile-sheet-sec">
                  <span className="mobile-sheet-lbl">权限模式</span>
                  <div className="mobile-sheet-pills">
                    <button
                      type="button"
                      disabled={controlsDisabled}
                      className={`mobile-sheet-pill ${!effectiveMode ? 'on' : ''} ${classifyPermissionMode(activeProbe?.defaultMode) === 'yolo' ? 'is-yolo' : ''}`}
                      onClick={() => onModeChange('')}
                    >
                      <PermissionGlyph kind={classifyPermissionMode(activeProbe?.defaultMode)} size={13} />
                      <span>{defaultPermLabel}</span>
                    </button>
                    {modeChoices.map((opt) => {
                      const k = classifyPermissionMode(opt.id);
                      return (
                        <button
                          key={opt.id}
                          type="button"
                          disabled={controlsDisabled}
                          className={`mobile-sheet-pill ${effectiveMode === opt.id ? 'on' : ''} ${k === 'yolo' ? 'is-yolo' : ''}`}
                          onClick={() => onModeChange(opt.id)}
                        >
                          <PermissionGlyph kind={k} size={13} />
                          <span>{modeLabel(opt)}</span>
                        </button>
                      );
                    })}
                  </div>
                </div>

                {!editing && (
                  <div className="mobile-sheet-sec mobile-sheet-telemetry">
                    <div className="tel-pop-hd">
                      <span>当前对话上下文</span>
                      <span className={`tel-pop-val ${ctxIsWarn ? 'is-warn' : ''}`}>
                        {indicatorMode === 'quota'
                          ? '0 / — · 新会话'
                          : hasContext && ctxPct !== null
                            ? `${formatTokenCount(contextUsage!.used)} / ${formatTokenCount(contextUsage!.size)} (${ctxPct}%)`
                            : '暂无上下文数据'}
                      </span>
                    </div>
                    <div className={`tel-meter-bar ${ctxIsWarn ? 'is-warn' : hasContext && indicatorMode !== 'quota' ? 'is-accent' : ''}`}>
                      <i style={{ width: `${indicatorMode !== 'quota' && ctxPct !== null ? ctxPct : 0}%` }} />
                    </div>
                    <div className="tel-pop-hd" style={{ marginTop: 8 }}>
                      <span>Agent 额度 ({agentDisplay})</span>
                      {mobileQuota.machineId && (
                        <button
                          type="button"
                          className="tel-refresh-btn"
                          disabled={!mobileQuota.machineOnline || !mobileQuota.canRefresh || refreshingMobileQuota}
                          aria-label="刷新 Agent 额度"
                          onClick={() => void refreshMobileQuota()}
                        >
                          <RefreshCw size={12} strokeWidth={1.8} className={refreshingMobileQuota ? 'spin-ico' : ''} />
                        </button>
                      )}
                    </div>
                    {renderMobileQuotaBar('5 小时额度', mobileQuota.win5h)}
                    {renderMobileQuotaBar('7 天额度', mobileQuota.win7d)}
                  </div>
                )}
              </div>
            </div>
          </div>,
          document.body,
        )}
    </div>
  );

  if (standalone) {
    return (
      <div className="composer-standalone-wrap">
        {topSlot}
        {box}
      </div>
    );
  }

  return (
    <div className={`cwrap ${inDrawer ? 'in-drawer' : ''} ${compact ? 'is-compact' : ''}`}>
      {topSlot}
      {box}
    </div>
  );
}

function usePromptAttachmentUploader({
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
            MAX_PROMPT_ATTACHMENTS,
          );
          callbacksRef.current.setAttachments(merged);
          if (overflowed > 0) {
            toast(`单条消息最多附加 ${MAX_PROMPT_ATTACHMENTS} 个文件，已忽略超出部分`, 'err');
          }
        }
        for (const msg of errors) toast(msg, 'err');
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

function StandaloneComposer(props: StandaloneComposerProps) {
  const internalRef = useRef<HTMLTextAreaElement | null>(null);
  const taRef = props.textareaRef ?? internalRef;
  const ime = useImeGuard();
  const attachments = props.attachments ?? [];
  const attachmentsRef = useRef(attachments);
  attachmentsRef.current = attachments;
  const onAttachmentsChange = props.onAttachmentsChange;
  const { uploadingNames, handleUploadFiles, handleRemoveAttachment } = usePromptAttachmentUploader({
    enabled: Boolean(onAttachmentsChange),
    getAttachments: () => attachmentsRef.current,
    setAttachments: (next) => {
      attachmentsRef.current = next;
      onAttachmentsChange?.(next);
    },
    onUploadingChange: props.onUploadingChange,
  });

  const canSend = props.canSend && uploadingNames.length === 0;
  const actionSlot = (
    <button
      type="button"
      className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
      disabled={!canSend}
      title="发送 (Enter)"
      aria-label="发送"
      onClick={props.onSubmit}
    >
      {props.submitting ? <span className="spin" /> : <SendUpIcon size={14} />}
    </button>
  );

  return (
    <ComposerView
      standalone
      hideRolloverCommand
      topSlot={props.topSlot}
      chipsRow={
        <>
          {props.refIds.length > 0 && (
            <TaskRefChips
              selectedIds={props.refIds}
              onRemove={(id) => props.onRefIdsChange(props.refIds.filter((x) => x !== id))}
              projects={props.projects}
            />
          )}
          {props.chipsSlot}
        </>
      }
      value={props.value}
      placeholder={props.placeholder ?? ''}
      autoFocus={props.autoFocus}
      textareaRef={taRef}
      onChange={props.onChange}
      onInput={ime.onInput}
      onCompositionStart={ime.onCompositionStart}
      onCompositionEnd={ime.onCompositionEnd}
      onKeyUp={ime.onKeyUp}
      isImeKeyEvent={ime.isImeEnter}
      onKeyDown={(e) => {
        if (ime.isImeEnter(e)) return;
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault();
          if (canSend) props.onSubmit();
        }
      }}
      refIds={props.refIds}
      onRefIdsChange={props.onRefIdsChange}
      availableMcps={props.availableMcps ?? resolveMachineAvailableMCPs(props.machines, props.machineId)}
      attachedMcps={props.selectedMcps ?? []}
      hideMcps={!props.onToggleMcp}
      onToggleMcp={props.onToggleMcp}
      attachments={attachments}
      uploadingNames={uploadingNames}
      onUploadFiles={onAttachmentsChange ? handleUploadFiles : undefined}
      onRemoveAttachment={onAttachmentsChange ? handleRemoveAttachment : undefined}
      hideMedia={!onAttachmentsChange}
      projects={props.projects}
      machines={props.machines}
      machineId={props.machineId}
      refProminent={props.refProminent}
      controlsDisabled={props.controlsDisabled}
      availableAdapters={props.availableAdapters}
      effectiveAdapter={props.effectiveAdapter}
      onAdapterChange={props.onAdapterChange}
      activeProbe={props.activeProbe}
      effectiveModel={props.effectiveModel}
      modelChoices={props.modelChoices}
      onModelChange={props.onModelChange}
      effectiveEffort={props.effectiveEffort}
      effortChoices={props.effortChoices}
      onEffortChange={props.onEffortChange}
      effectiveMode={props.effectiveMode}
      modeChoices={props.modeChoices}
      onModeChange={props.onModeChange}
      indicatorMode={props.indicatorMode ?? 'quota'}
      contextUsage={props.contextUsage}
      actionSlot={actionSlot}
      voiceScopeKey={props.voiceScopeKey}
      voiceDraftKey={props.voiceDraftKey}
      voiceProject={props.voiceProject}
      voiceCallTaskId={null}
      voiceCallBusy={Boolean(props.submitting)}
      onVoiceSubmit={props.onVoiceSubmit}
    />
  );
}

function SessionComposer({
  task,
  waitingForTimeline = false,
  editing,
  needsVerifyAttemptId,
  onEditDone,
  openAnnotations = [],
  runtimeConfig,
  contextUsage,
  tokenUsage,
  commands,
  commandsAdapter,
  indicatorMode = 'context',
  machines = [],
  projects = [],
  machineId,
  availableMcps: availableMcpsProp,
  runningAttemptMcps,
  compact = false,
  inDrawer = false,
  placeholder: placeholderProp,
  topSlot,
  onOpenReview,
  changedPaths,
  getInitialVoiceReplies,
  getVoiceBaselineSeq,
}: SessionComposerProps) {
  const qc = useQueryClient();
  const ime = useImeGuard();
  const resting = useResting();
  const remember = useWorkbenchStore((s) => s.rememberPrompt);
  const clearDeselected = useWorkbenchStore((s) => s.clearDeselectedAnnotations);
  const draftKey = task.taskId;
  // A failed send can restore the draft after this task was closed and reopened.
  const draft = useSyncExternalStore(
    useCallback((notify) => composerDrafts.subscribe(draftKey, notify), [draftKey]),
    () => composerDrafts.get(draftKey),
  );
  const stagedUi = useStagedOrbitUiAdjustments(task.taskId);
  const [editText, setEditText] = useState('');
  const text = editing ? editText : draft.text;
  const refIds = draft.refIds;
  const mediaAttachments = useMemo(() => draft.attachments ?? [], [draft.attachments]);
  const [adapterOverride, setAdapterOverride] = useState<string>('');
  const [modelOverride, setModelOverride] = useState<string>('');
  const [effortOverride, setEffortOverride] = useState<string>('');
  const [modeOverride, setModeOverride] = useState<string>('');
  const [runningSendMode, setRunningSendMode] = useState<RunningSendMode>('inject');
  const saveText = (value: string) => {
    composerDrafts.set(draftKey, { ...composerDrafts.get(draftKey), text: value });
  };
  const setRefIds = (value: string[]) => {
    composerDrafts.set(draftKey, { ...composerDrafts.get(draftKey), refIds: value });
  };
  const taRef = useRef<HTMLTextAreaElement | null>(null);
  const activeTaskIdRef = useRef(task.taskId);
  activeTaskIdRef.current = task.taskId;
  const activeDraftKeyRef = useRef(draftKey);
  activeDraftKeyRef.current = draftKey;
  const editingRef = useRef(Boolean(editing));
  editingRef.current = Boolean(editing);
  const { uploadingNames, handleUploadFiles, handleRemoveAttachment } = usePromptAttachmentUploader({
    getAttachments: () => composerDrafts.get(activeDraftKeyRef.current).attachments ?? [],
    setAttachments: (next) => {
      const k = activeDraftKeyRef.current;
      composerDrafts.set(k, { ...composerDrafts.get(k), attachments: next });
    },
  });

  useEffect(() => {
    const flushDomDraft = () => {
      if (editingRef.current) return;
      const domVal = taRef.current?.value;
      if (!domVal) return;
      const key = activeDraftKeyRef.current;
      const stored = composerDrafts.get(key);
      if (domVal !== stored.text) {
        composerDrafts.set(key, { ...stored, text: domVal });
      }
    };
    window.addEventListener('pagehide', flushDomDraft);
    window.addEventListener('beforeunload', flushDomDraft);
    return () => {
      window.removeEventListener('pagehide', flushDomDraft);
      window.removeEventListener('beforeunload', flushDomDraft);
    };
  }, []);
  const busy = isTaskBusy(task);
  const isPA = task.projectId === PA_PROJECT_ID;

  const taskAdapter = (task.preferredAdapter || 'agy') as SessionAdapter;
  const availableAdapters = useMemo(() => {
    const list: SessionAdapter[] = [];
    const seen = new Set<string>();
    for (const mach of machines) {
      if (mach.transportMode === 'ssh_outbound') continue;
      for (const ag of mach.agents ?? []) {
        if (
          ag.state === 'ready' &&
          ag.enabled &&
          (SessionAdapterValues as readonly string[]).includes(ag.adapter) &&
          !seen.has(ag.adapter)
        ) {
          seen.add(ag.adapter);
          list.push(ag.adapter as SessionAdapter);
        }
      }
      for (const adp of mach.adapters ?? []) {
        if ((SessionAdapterValues as readonly string[]).includes(adp) && !seen.has(adp)) {
          seen.add(adp);
          list.push(adp as SessionAdapter);
        }
      }
    }
    if ((SessionAdapterValues as readonly string[]).includes(taskAdapter) && !seen.has(taskAdapter)) {
      list.unshift(taskAdapter);
    }
    if (list.length === 0) list.push('agy');
    return list;
  }, [machines, taskAdapter]);

  const effectiveAdapter = (adapterOverride || taskAdapter) as SessionAdapter;
  const activeProbe = useMemo(
    () => findAgentProbe(machines, machineId, effectiveAdapter),
    [machines, machineId, effectiveAdapter],
  );

  const persistedSameAdapter = effectiveAdapter === taskAdapter;
  const persistedModel = persistedSameAdapter ? (runtimeConfig?.model ?? '') : '';
  const persistedEffort = persistedSameAdapter
    ? (runtimeConfig?.thought_level || runtimeConfig?.effort || runtimeConfig?.reasoning_effort || '')
    : '';
  const persistedMode =
    persistedSameAdapter && !(effectiveAdapter !== 'agy' && isFullBypassMode(runtimeConfig?.mode))
      ? (runtimeConfig?.mode ?? '')
      : '';
  const effectiveModel = modelOverride || persistedModel || activeProbe?.defaultModel || '';
  const effectiveEffort = effortOverride || persistedEffort || activeProbe?.defaultEffort || '';
  const effectiveMode =
    modeOverride ||
    persistedMode ||
    defaultModeFor(activeProbe, effectiveAdapter, isPA);

  const effectiveAvailableMcps = useMemo(
    () => (availableMcpsProp !== undefined ? [...availableMcpsProp] : resolveMachineAvailableMCPs(machines, machineId)),
    [availableMcpsProp, machines, machineId],
  );
  const persistedMcps = useMemo(() => parseMCPNamesCSV(runtimeConfig?.mcps), [runtimeConfig?.mcps]);
  const persistedMcpCSV = useMemo(() => formatMCPNamesCSV(persistedMcps), [persistedMcps]);
  const runningMcpCSV = useMemo(
    () => (runningAttemptMcps !== undefined ? formatMCPNamesCSV(runningAttemptMcps) : persistedMcpCSV),
    [runningAttemptMcps, persistedMcpCSV],
  );
  const mcpUpdating = useTaskMCPsPending(task.taskId);
  const hasRunningMcpMismatch = busy && persistedMcpCSV !== runningMcpCSV;

  const hasAdapterChange = Boolean(adapterOverride && adapterOverride !== taskAdapter);
  const hasModelChange = Boolean(modelOverride && modelOverride !== persistedModel);
  const hasEffortChange = Boolean(effortOverride && effortOverride !== persistedEffort);
  const hasModeChange = Boolean(modeOverride && modeOverride !== persistedMode);

  useEffect(() => {
    if (adapterOverride && adapterOverride === taskAdapter) setAdapterOverride('');
  }, [adapterOverride, taskAdapter]);
  useEffect(() => {
    if (modelOverride && persistedModel && modelOverride === persistedModel) setModelOverride('');
  }, [modelOverride, persistedModel]);
  useEffect(() => {
    if (effortOverride && persistedEffort && effortOverride === persistedEffort) setEffortOverride('');
  }, [effortOverride, persistedEffort]);

  const modelChoices = useMemo(
    () => probeModels(activeProbe, effectiveAdapter, effectiveModel),
    [activeProbe, effectiveAdapter, effectiveModel],
  );
  const effortChoices = useMemo(
    () => probeEfforts(activeProbe, effectiveEffort),
    [activeProbe, effectiveEffort],
  );
  const modeChoices = useMemo(
    () => probeModes(activeProbe, effectiveAdapter, effectiveMode),
    [activeProbe, effectiveAdapter, effectiveMode],
  );

  useEffect(() => {
    setAdapterOverride('');
    setModelOverride('');
    setEffortOverride('');
    setModeOverride('');
    setRunningSendMode('inject');
  }, [task.taskId, needsVerifyAttemptId]);

  function appendDraft(prompt: string) {
    const current = composerDrafts.get(draftKey).text;
    if (current !== prompt && !current.endsWith('\n' + prompt)) {
      saveText(current + (current && !current.endsWith('\n') ? '\n' : '') + prompt);
    }
    taRef.current?.focus();
  }

  useEffect(() => {
    if (editing) {
      setEditText(editing.body);
      requestAnimationFrame(() => taRef.current?.focus());
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [editing?.inputId]);

  const grow = useCallback(() => {
    const el = taRef.current;
    if (!el) return;
    el.style.height = '30px';
    el.style.height = `${Math.min(Math.max(el.scrollHeight, 30), 140)}px`;
  }, []);
  useEffect(grow, [text, grow, resting]);
  useEffect(() => {
    const el = taRef.current;
    if (!el) return;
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
  }, [grow, resting]);

  const setDraft = (v: string) => {
    if (editing) setEditText(v);
    else saveText(v);
  };

  const refresh = (
    targetTaskId = task.taskId,
    targetParentId = task.parentTaskId,
    targetProjectId = task.projectId,
  ) => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['task-review', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['task-review-diff', targetTaskId] });
    if (targetParentId) {
      void qc.invalidateQueries({ queryKey: ['task-timeline', targetParentId] });
      void qc.invalidateQueries({ queryKey: ['task-children', targetParentId] });
    }
    void qc.invalidateQueries({ queryKey: ['task-children', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['project-tasks', targetProjectId] });
    void qc.invalidateQueries({ queryKey: ['all-tasks'] });
    void qc.invalidateQueries({ queryKey: ['delivery'] });
    void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
    if (targetProjectId === PA_PROJECT_ID) {
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-line'] });
    }
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };

  const finishEdit = () => {
    setEditText('');
    onEditDone();
  };

  const buildRuntimePayload = () => {
    const cfg: Record<string, string> = {};
    if (hasModelChange) cfg.model = modelOverride;
    if (hasEffortChange) cfg.thought_level = effortOverride;
    if (hasModeChange) cfg.mode = modeOverride;
    const explicitFullPermission = hasModeChange && isFullBypassMode(modeOverride) ? true : undefined;
    return {
      adapter: hasAdapterChange ? (adapterOverride as SessionAdapter) : undefined,
      config: Object.keys(cfg).length > 0 ? cfg : undefined,
      explicitFullPermission,
    };
  };

  const handleToggleMcp = (mcpName: string) => {
    if (resting || waitingForTimeline || editing || isPA) return;
    void updateTaskMCPsSerialized(
      qc,
      task.taskId,
      (cur) => toggleMCPName(cur, mcpName),
      persistedMcps,
    );
  };

  const saveEdit = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      inputId: string;
      body: string;
    }) => api.updateQueueInput(v.submittedTaskId, v.inputId, v.body),
    onSuccess: (pi, v) => {
      remember(`inp:${pi.inputId}`, pi.body);
      toast('已更新');
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
      if (activeTaskIdRef.current === v.submittedTaskId) {
        finishEdit();
      }
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const followup = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      message: string;
      mode: FollowupMode;
      deferToNextTurn?: boolean;
      voiceMode?: boolean;
      voiceInterrupt?: VoiceInterruptNote;
      runtime: ReturnType<typeof buildRuntimePayload>;
      attachments?: PromptAttachment[];
      referencedTaskIds?: string[];
      verifiedSite?: boolean;
      verifiedAttemptId?: string;
      stagedUiSnapshot?: readonly StagedOrbitUiAdjustment[];
    }) => {
      return api.followup(v.submittedTaskId, {
        message: v.message,
        mode: v.mode,
        deferToNextTurn: v.deferToNextTurn,
        voiceMode: v.voiceMode,
        voiceInterrupt: v.voiceInterrupt,
        ...v.runtime,
        attachments: v.attachments && v.attachments.length > 0 ? v.attachments : undefined,
        referencedTaskIds: v.referencedTaskIds && v.referencedTaskIds.length > 0 ? v.referencedTaskIds : undefined,
        verifiedSite: v.verifiedSite,
        verifiedAttemptId: v.verifiedAttemptId,
      });
    },
    onMutate: (v) => {
      const submitted = v.voiceMode ? null : composerDrafts.get(v.submittedTaskId);
      if (!v.voiceMode) {
        composerDrafts.clear(v.submittedTaskId);
        if (v.stagedUiSnapshot && v.stagedUiSnapshot.length > 0) {
          orbitUiStore.clearStaged(v.submittedTaskId);
        }
      }
      if (activeTaskIdRef.current === v.submittedTaskId) {
        setModeOverride((cur) => nextModeOverrideAfterSend(cur, effectiveAdapter));
      }
      const now = Date.now();
      const inputId = 'optimistic-' + now;
      const key = ['task-timeline', v.submittedTaskId];
      void qc.cancelQueries({ queryKey: key, exact: true });
      qc.setQueryData<TaskTimelineResponse>(key, (tl) => {
        if (!tl) return;
        const payload: Record<string, unknown> = { mode: v.mode };
        if (v.voiceMode) {
          payload.voiceMode = true;
        }
        if (v.attachments && v.attachments.length > 0) {
          payload.attachments = v.attachments;
        }
        const input: PendingInput = {
          inputId, taskId: v.submittedTaskId, projectId: v.submittedProjectId, kind: 'followup',
          source: 'human', body: v.message, payload, state: 'queued',
          position: (tl.pendingInputs.at(-1)?.position ?? 0) + 1, createdAt: now, updatedAt: now,
        };
        return { ...tl, pendingInputs: [...tl.pendingInputs, input] };
      });
      return { submitted, stagedUiSnapshot: v.stagedUiSnapshot, inputId, key };
    },
    onSuccess: (res, v, optimistic) => {
      if (res.attempt) remember(`att:${res.attempt.attemptId}`, v.message);
      if (res.pendingInput) remember(`inp:${res.pendingInput.inputId}`, v.message);
      qc.setQueryData<TaskTimelineResponse>(optimistic.key, (tl) => {
        if (!tl || !tl.pendingInputs.some((input) => input.inputId === optimistic.inputId)) return;
        const pendingInputs = tl.pendingInputs.filter((input) => input.inputId !== optimistic.inputId);
        const alreadyInjected = Boolean(
          res.pendingInput && tl.inTurnInputs?.some((item) => item.inputId === res.pendingInput?.inputId),
        );
        if (
          res.pendingInput &&
          !alreadyInjected &&
          !pendingInputs.some((input) => input.inputId === res.pendingInput?.inputId)
        ) {
          pendingInputs.push(res.pendingInput);
        }
        const attempts = res.attempt && !tl.attempts.some((a) => a.attemptId === res.attempt?.attemptId)
          ? [...tl.attempts, res.attempt] : tl.attempts;
        return { ...tl, task: res.task, pendingInputs, attempts };
      });
      if (activeTaskIdRef.current === v.submittedTaskId) {
        setRunningSendMode('inject');
      }
      const isRolloverSwitch = res.rollover?.status === 'switching';
      const isPASubmission = v.submittedProjectId === PA_PROJECT_ID;
      if (res.dispatched === false && !res.pendingInput && !isRolloverSwitch) {
        toast(STAGE2_LABELS.queuedUndispatched);
      } else if (res.pendingInput && v.mode === 'queue' && !isRolloverSwitch && !isPASubmission) {
        toast('已留到下轮，本轮结束后发出');
      } else if (v.mode === 'steer' && !res.rollover) {
        toast(STAGE2_LABELS.steerQueued);
      }
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
    },
    onError: (e, v, optimistic) => {
      if (optimistic) {
        qc.setQueryData<TaskTimelineResponse>(optimistic.key, (tl) => tl && ({
          ...tl, pendingInputs: tl.pendingInputs.filter((input) => input.inputId !== optimistic.inputId),
        }));
        const draft = composerDrafts.get(v.submittedTaskId);
        if (optimistic.submitted && !draft.text && !draft.refIds.length && !(draft.attachments?.length)) {
          composerDrafts.set(v.submittedTaskId, optimistic.submitted);
        }
        if (optimistic.stagedUiSnapshot && optimistic.stagedUiSnapshot.length > 0) {
          orbitUiStore.restoreStaged(v.submittedTaskId, optimistic.stagedUiSnapshot);
        }
      }
      toast(errMsg(e), 'err');
    },
  });

  const dispatchAnns = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      ids: string[];
      message: string;
      mode: FollowupMode;
      verifiedSite?: boolean;
      verifiedAttemptId?: string;
      stagedUiSnapshot?: readonly StagedOrbitUiAdjustment[];
    }) =>
      api.dispatchAnnotations(v.submittedTaskId, {
        annotationIds: v.ids,
        message: v.message || undefined,
        mode: v.mode,
        verifiedSite: v.verifiedSite,
        verifiedAttemptId: v.verifiedAttemptId,
      }),
    onMutate: (v) => {
      const submitted = composerDrafts.get(v.submittedTaskId);
      if (v.stagedUiSnapshot && v.stagedUiSnapshot.length > 0) {
        orbitUiStore.clearStaged(v.submittedTaskId);
      }
      return { submitted, stagedUiSnapshot: v.stagedUiSnapshot };
    },
    onSuccess: (res, v, ctx) => {
      clearDeselected(v.submittedTaskId);
      if (ctx) {
        composerDrafts.clearSubmitted(v.submittedTaskId, ctx.submitted);
      }
      if (res.pendingInput) toast(`已入队 · ${v.ids.length} 条批注`);
      else if (res.dispatched === false) toast(STAGE2_LABELS.queuedUndispatched);
      else if (res.attempt) toast(`已连同 ${v.ids.length} 条批注发出`);
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
    },
    onError: (e, v, ctx) => {
      if (ctx?.stagedUiSnapshot && ctx.stagedUiSnapshot.length > 0) {
        orbitUiStore.restoreStaged(v.submittedTaskId, ctx.stagedUiSnapshot);
      }
      toast(errMsg(e), 'err');
    },
  });

  const activeAttemptId = task.activeAttemptId ?? null;
  const isStopping = useWorkbenchStore((s) => {
    if (!s.stoppingTaskIds[task.taskId]) return false;
    const pinned = s.stoppingAttemptByTask[task.taskId];
    if (pinned && activeAttemptId && pinned !== activeAttemptId) return false;
    return true;
  });
  const cancel = useMutation({
    mutationFn: async () => {
      const targetAttemptId = activeAttemptId;
      const res = await api.cancelTask(task.taskId, 'stopped from composer');
      return { res, targetAttemptId };
    },
    onSuccess: ({ res, targetAttemptId }) => {
      const immediate = (res as { immediateState?: string } | undefined)?.immediateState;
      const cached = qc.getQueryData<TaskTimelineResponse>(['task-timeline', task.taskId]);
      const curTaskState = immediate ?? cached?.task?.state ?? task.state;
      const curAttemptId = cached?.task?.activeAttemptId ?? task.activeAttemptId ?? null;
      const shouldArm = shouldArmStoppingForAttempt({
        targetAttemptId,
        currentAttemptId: curAttemptId,
        taskState: curTaskState,
        attempts: cached?.attempts,
      });
      if (!shouldArm) {
        useWorkbenchStore.getState().setTaskStopping(task.taskId, false, targetAttemptId);
        toast('已停止');
      } else {
        useWorkbenchStore.getState().setTaskStopping(task.taskId, true, targetAttemptId);
        toast(STAGE2_LABELS.stopping);
      }
      refresh();
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const pending = followup.isPending || dispatchAnns.isPending || saveEdit.isPending || mcpUpdating;
  const uploading = uploadingNames.length > 0;
  const needsVerifyGate = !editing && !busy && !!needsVerifyAttemptId;
  const hasAnnotations = !editing && openAnnotations.length > 0;
  const hasMediaAttachments = !editing && mediaAttachments.length > 0;
  const hasStagedUi = !editing && stagedUi.length > 0;
  const hasPayload = !uploading && (!!text.trim() || hasAnnotations || hasMediaAttachments || hasStagedUi);
  const canInjectInTurn = !hasAnnotations && !hasMediaAttachments && !refIds.length &&
    !hasAdapterChange && !hasModelChange && !hasEffortChange && !hasModeChange &&
    !mcpUpdating && !hasRunningMcpMismatch;

  const submit = (explicitMode?: FollowupMode) => {
    const msg = text.trim();
    if (resting || pending || uploading || waitingForTimeline) return;
    const submittedTaskId = task.taskId;
    const submittedParentId = task.parentTaskId;
    const submittedProjectId = task.projectId;
    if (editing) {
      if (!msg) return;
      saveEdit.mutate({
        submittedTaskId,
        submittedParentId,
        submittedProjectId,
        inputId: editing.inputId,
        body: msg,
      });
      return;
    }
    if (!hasPayload) return;
    if (hasAnnotations && hasMediaAttachments) {
      toast('Review 批注暂不支持与媒体附件一起发送，请先移除附件或先发出批注', 'err');
      return;
    }
    if (hasMediaAttachments && /^\/rollover(?:\s|$)/i.test(msg)) {
      toast('/rollover 暂不支持同时携带媒体附件，请先移除附件或单独执行', 'err');
      return;
    }
    const stagedUiSnapshot = orbitUiStore.getStaged(submittedTaskId);
    const stagedUiBlock = formatStagedOrbitUiAdjustments(stagedUiSnapshot);
    const composedMessage = stagedUiBlock
      ? (msg ? `${msg}\n\n${stagedUiBlock}` : stagedUiBlock)
      : msg;
    const mode: FollowupMode = busy
      ? (explicitMode ?? (isPA ? (canInjectInTurn ? 'inject' : 'queue') : resolveRunningFollowupMode(runningSendMode, canInjectInTurn)))
      : 'queue';
    const submission = {
      submittedTaskId,
      submittedParentId,
      submittedProjectId,
      message: composedMessage,
      mode,
      deferToNextTurn: busy && mode === 'queue' ? true : undefined,
      verifiedSite: needsVerifyGate ? true : undefined,
      verifiedAttemptId: needsVerifyGate ? needsVerifyAttemptId : undefined,
      stagedUiSnapshot: stagedUiSnapshot.length > 0 ? stagedUiSnapshot : undefined,
    };
    if (hasAnnotations) {
      dispatchAnns.mutate({ ...submission, ids: openAnnotations.map((a) => a.annotationId) });
      return;
    }
    const runtime = buildRuntimePayload();
    if (hasAdapterChange || hasModelChange || hasEffortChange || hasModeChange) {
      updateComposerPrefs(loadComposerPrefs(), effectiveAdapter, {
        ...(hasModelChange ? { model: modelOverride } : {}),
        ...(hasEffortChange ? { effort: effortOverride } : {}),
        ...(hasModeChange ? { mode: modeOverride } : {}),
      });
    }
    followup.mutate({
      ...submission,
      runtime,
      attachments: mediaAttachments.length > 0 ? mediaAttachments : undefined,
      referencedTaskIds: refIds.length > 0 ? refIds : undefined,
    });
  };

  const submitVoiceUtterance = useCallback(
    (utterance: string, _callGen?: number, voiceInterrupt?: VoiceInterruptNote) => {
      const msg = utterance.trim();
      if (!msg || resting || waitingForTimeline || editing) return;
      if (needsVerifyGate) {
        toast('上一轮中途断了，请先手动查看工作区后再继续发送', 'err');
        return;
      }
      // Option 2A: when busy in Voice Mode, prefer lossless in-turn inject whenever supported,
      // falling back to steer only when in-turn inject is unavailable.
      const mode: FollowupMode = busy ? (canInjectInTurn ? 'inject' : 'steer') : 'queue';
      const runtime = buildRuntimePayload();
      followup.mutate({
        submittedTaskId: task.taskId,
        submittedParentId: task.parentTaskId,
        submittedProjectId: task.projectId,
        message: msg,
        mode,
        voiceMode: true,
        voiceInterrupt,
        runtime,
      });
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [
      resting,
      waitingForTimeline,
      editing,
      busy,
      canInjectInTurn,
      task.taskId,
      task.parentTaskId,
      task.projectId,
      needsVerifyGate,
      hasAdapterChange,
      hasModelChange,
      hasEffortChange,
      hasModeChange,
      adapterOverride,
      modelOverride,
      effortOverride,
      modeOverride,
    ],
  );

  const handleVoiceInterrupted = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['attempt-raw'] });
    refresh(task.taskId, task.parentTaskId, task.projectId);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [qc, task.taskId, task.parentTaskId, task.projectId]);

  let placeholder = placeholderProp ?? '发消息继续对话…';
  if (editing) placeholder = '编辑这条…';
  else if (busy && isPA) placeholder = '发消息给 Hebi8…';
  else if (busy) placeholder = runningComposerPlaceholder(runningSendMode, canInjectInTurn);
  else if (isPA && !placeholderProp) placeholder = '问问 Hebi8，或输入 @ / /ref 引用对话上下文…';

  const renderActionSlot = () => {
    if (waitingForTimeline) {
      return <button type="button" className="send-icon-btn is-idle" disabled aria-label="发送"><SendUpIcon size={14} /></button>;
    }
    if (editing) {
      return (
        <>
          <button type="button" className="btn ghost sm" onClick={finishEdit}>
            取消
          </button>
          <button
            type="button"
            className={`send-icon-btn ${text.trim() && !pending ? 'is-ready' : 'is-idle'}`}
            disabled={!text.trim() || pending}
            title="保存 (Enter)"
            aria-label="保存"
            onClick={() => submit()}
          >
            {saveEdit.isPending ? <span className="spin" /> : <Check size={14} strokeWidth={2} />}
          </button>
        </>
      );
    }

    if (busy) {
      if (isPA) {
        if (hasPayload) {
          const directMode: FollowupMode = canInjectInTurn ? 'inject' : 'queue';
          const canSend = !pending && !uploading;
          return (
            <button
              type="button"
              className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
              disabled={!canSend}
              title="发送 (Enter)"
              aria-label="发送"
              onClick={() => submit(directMode)}
            >
              {pending ? <span className="spin" /> : <SendUpIcon size={14} />}
            </button>
          );
        }
        return (
          <>
            {isStopping && (
              <span className="receipt-stage2" role="status">
                {STAGE2_LABELS.stopping}
              </span>
            )}
            <button
              type="button"
              className="send-icon-btn is-stop"
              disabled={cancel.isPending || isStopping}
              title={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
              aria-label={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
              onClick={() => cancel.mutate()}
            >
              {cancel.isPending || isStopping ? <span className="spin" /> : <StopSquareIcon size={12} />}
            </button>
          </>
        );
      }
      return (
        <RunningActionControls
          hasPayload={hasPayload}
          canInjectInTurn={canInjectInTurn}
          selectedMode={runningSendMode}
          onSelectMode={setRunningSendMode}
          isStopping={isStopping}
          cancelPending={cancel.isPending}
          sendPending={pending}
          onCancel={() => cancel.mutate()}
          onSend={(mode) => submit(mode)}
        />
      );
    }

    const canSend = hasPayload && !pending && !uploading;
    return (
      <button
        type="button"
        className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
        disabled={!canSend}
        title={
          hasAnnotations
            ? '连同 Review 批注一起发送 (Enter)'
            : hasStagedUi
              ? '连同界面调整一起发送 (Enter)'
              : '发送 (Enter)'
        }
        aria-label="发送"
        onClick={() => submit()}
      >
        {pending ? <span className="spin" /> : <SendUpIcon size={14} />}
      </button>
    );
  };

  return (
    <ComposerView
      inDrawer={inDrawer}
      compact={compact}
      controlsDisabled={waitingForTimeline}
      editing={!!editing}
      editingScopeKey={editing ? `edit:${editing.inputId}` : undefined}
      topSlot={topSlot?.(editing ? undefined : appendDraft)}
      banners={
        <>
          {editing && (
            <div className="cbanner">
              <Pencil size={12} strokeWidth={1.6} /> 编辑中
              <span className="r">Esc 取消</span>
            </div>
          )}
          {needsVerifyGate && (
            <div className="cbanner">
              <span>上一轮中途断了，先看一眼工作区</span>
            </div>
          )}
        </>
      }
      attachRow={
        hasAnnotations || hasStagedUi ? (
          <div className="composer-attach-row">
            {hasAnnotations && (
              <button
                type="button"
                className="attach-chip"
                title="发送将一并附带这些 Review 批注"
                onClick={() => onOpenReview?.()}
              >
                <MessageSquare size={12} strokeWidth={1.8} />
                <span>{openAnnotations.length} 条 Review 批注</span>
              </button>
            )}
            {hasStagedUi && (
              <span
                className="attach-chip orbit-ui-stage-chip"
                title={stagedUi.map((item) => `${item.label}: ${item.displayValue}`).join('\n')}
              >
                <span>已附带 {stagedUi.length} 项界面调整</span>
                <button
                  type="button"
                  className="orbit-ui-stage-clear"
                  aria-label="清除界面调整"
                  title="清除已暂存的界面调整"
                  onClick={() => orbitUiStore.clearStaged(task.taskId)}
                >
                  <X size={11} strokeWidth={2} aria-hidden="true" />
                </button>
              </span>
            )}
          </div>
        ) : undefined
      }
      chipsRow={
        !editing && refIds.length > 0 ? (
          <TaskRefChips
            selectedIds={refIds}
            onRemove={(id) => setRefIds(refIds.filter((x) => x !== id))}
            projects={projects}
          />
        ) : undefined
      }
      value={text}
      placeholder={placeholder}
      textareaRef={taRef}
      onChange={setDraft}
      onInput={ime.onInput}
      onCompositionStart={ime.onCompositionStart}
      onCompositionEnd={ime.onCompositionEnd}
      onKeyUp={ime.onKeyUp}
      isImeKeyEvent={ime.isImeEnter}
      onKeyDown={(e) => {
        if (ime.isImeEnter(e)) return;
        if (e.key === 'Escape' && editing) {
          e.preventDefault();
          e.stopPropagation();
          finishEdit();
          return;
        }
        if (e.key === 'Enter' && (e.metaKey || e.ctrlKey || (e.altKey && !e.shiftKey))) {
          e.preventDefault();
          submit('steer');
          return;
        }
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault();
          submit();
        }
      }}
      availableMcps={effectiveAvailableMcps}
      attachedMcps={persistedMcps}
      onToggleMcp={handleToggleMcp}
      hideRef={!!editing}
      hideMcps={!!editing || isPA}
      hideMedia={!!editing}
      refIds={refIds}
      onRefIdsChange={setRefIds}
      attachments={mediaAttachments}
      uploadingNames={uploadingNames}
      onUploadFiles={handleUploadFiles}
      onRemoveAttachment={handleRemoveAttachment}
      projects={projects}
      machines={machines}
      machineId={machineId}
      currentTaskId={task.taskId}
      voiceScopeKey={
        editing
          ? `${task.taskId}:edit:${editing.inputId}`
          : `${task.taskId}:draft`
      }
      voiceDraftKey={!editing ? draftKey : undefined}
      voiceProject={projects.find((p) => p.projectId === task.projectId) ?? null}
      voiceTask={task}
      voiceChangedPaths={changedPaths}
      voiceCallTaskId={task.taskId}
      voiceCallBusy={busy}
      getInitialVoiceReplies={getInitialVoiceReplies}
      getVoiceBaselineSeq={getVoiceBaselineSeq}
      onVoiceInterrupted={!editing ? handleVoiceInterrupted : undefined}
      onVoiceSubmit={!editing ? submitVoiceUtterance : undefined}
      refProminent={isPA}
      availableAdapters={availableAdapters}
      effectiveAdapter={effectiveAdapter}
      onAdapterChange={(next) => {
        if (next === taskAdapter) {
          setAdapterOverride('');
          setModelOverride('');
          setEffortOverride('');
          setModeOverride('');
          return;
        }
        setAdapterOverride(next);
        const remembered = pickRememberedRuntime(
          loadComposerPrefs(),
          next,
          findAgentProbe(machines, machineId, next),
        );
        setModelOverride(remembered.model);
        setEffortOverride(remembered.effort);
        setModeOverride(remembered.mode);
      }}
      activeProbe={activeProbe}
      commands={effectiveAdapter === (commandsAdapter || taskAdapter) ? commands : undefined}
      hideRolloverCommand={shouldHideRolloverCommand({
        isPA,
        projectId: task.projectId,
        preferredAdapter: task.preferredAdapter,
        effectiveAdapter,
        archivedAt: task.archivedAt,
      })}
      effectiveModel={effectiveModel}
      modelChoices={modelChoices}
      onModelChange={setModelOverride}
      effectiveEffort={effectiveEffort}
      effortChoices={effortChoices}
      onEffortChange={setEffortOverride}
      effectiveMode={effectiveMode}
      modeChoices={modeChoices}
      onModeChange={(next) =>
        setModeOverride(resolveModeSelection(next, persistedMode, activeProbe, effectiveAdapter))
      }
      indicatorMode={indicatorMode}
      contextUsage={contextUsage}
      tokenUsage={tokenUsage}
      actionSlot={renderActionSlot()}
    />
  );
}

export function Composer(props: ComposerProps) {
  if (props.standalone) {
    return <StandaloneComposer {...props} />;
  }
  return <SessionComposer {...props} />;
}
