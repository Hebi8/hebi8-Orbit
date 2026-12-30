import { useEffect, useId, useRef, useSyncExternalStore } from 'react';
import { AudioLines, Loader2, Mic, MicOff, PhoneOff } from 'lucide-react';
import type {
  ChildTaskView,
  EventRecord,
  ProjectView,
  PromptAttachment,
  TaskSummary,
  VoiceInterruptNote,
  VoiceStreamNote,
} from '../generated/protocol';
import { shouldForceDetailSurface } from '../lib/segments';
import {
  attachNonInterruptibleReplyIds,
  voiceCallController,
  type VoiceCallPhase,
  type VoiceCallSubmitResult,
  type VoiceReplyCandidate,
} from '../lib/voiceCall';

/**
 * Extracts bus_say(to="user") message candidates from timeline/raw event streams,
 * folding editOf revisions in-place onto the root origEventId before filtering empty text
 * so VoiceCallController never re-speaks edited/truncated Say bubbles and clears stale
 * TTS candidates when a spoken bubble is edited into a detail-only block.
 */
export function extractBusReplyCandidates(
  events: readonly EventRecord[],
): VoiceReplyCandidate[] {
  const sorted = [...events].sort((a, b) => a.seq - b.seq);
  const out: VoiceReplyCandidate[] = [];
  const byRootId = new Map<string, VoiceReplyCandidate>();
  const revToRoot = new Map<string, string>();
  const nonInterruptibleIds = new Set<string>();
  const seenEventIds = new Set<string>();

  for (const ev of sorted) {
    if (ev.kind !== 'acp.message_batch') continue;
    const p = ev.payload ?? {};
    if (p.source !== 'bus_say') continue;
    const evId = (ev.eventId ?? '').trim() || `br-${ev.seq}`;
    if (seenEventIds.has(evId)) continue;
    seenEventIds.add(evId);

    const text = typeof p.text === 'string' ? p.text.trim() : '';
    const detail = typeof p.detail === 'string' ? p.detail.trim() : '';
    if (!text && !detail) continue;

    const isNonInterruptible = !text || shouldForceDetailSurface(text);
    const spoken = typeof p.spoken === 'string' ? p.spoken.trim() || undefined : undefined;
    const validSpoken = spoken && !shouldForceDetailSurface(spoken) ? spoken : undefined;
    const speakableBody = text && !shouldForceDetailSurface(text) ? text : '';
    const hasSpeakable = speakableBody.length > 0 || Boolean(text && validSpoken);
    const phase = p.phase === 'final_answer' || p.phase === 'commentary' ? p.phase : undefined;
    const late = p.late_arrival === true;
    const interrupted = p.interrupted === true;
    const rawEditOf = typeof p.editOf === 'string' ? p.editOf.trim() : '';

    if (rawEditOf) {
      const rootId = revToRoot.get(rawEditOf) ?? rawEditOf;
      revToRoot.set(evId, rootId);
      if (isNonInterruptible) nonInterruptibleIds.add(rootId);
      else nonInterruptibleIds.delete(rootId);
      const existing = byRootId.get(rootId);
      if (existing) {
        existing.text = speakableBody;
        if (isNonInterruptible) {
          existing.spoken = text ? validSpoken : undefined;
        } else if (spoken !== undefined) {
          existing.spoken = validSpoken;
        }
        if (phase) existing.phase = phase;
        existing.edited = true;
        existing.interrupted = interrupted;
      } else if (hasSpeakable) {
        const entry: VoiceReplyCandidate = {
          eventId: rootId,
          seq: ev.seq,
          text: speakableBody,
          ...(validSpoken ? { spoken: validSpoken } : {}),
          ...(phase ? { phase } : {}),
          edited: true,
          ...(interrupted ? { interrupted: true } : {}),
          late,
        };
        byRootId.set(rootId, entry);
        out.push(entry);
      }
      continue;
    }

    if (isNonInterruptible) nonInterruptibleIds.add(evId);
    if (!hasSpeakable) continue;
    const existing = byRootId.get(evId);
    if (existing) {
      if (ev.seq < existing.seq) existing.seq = ev.seq;
      continue;
    }
    const entry: VoiceReplyCandidate = {
      eventId: evId,
      seq: ev.seq,
      text: speakableBody,
      ...(validSpoken ? { spoken: validSpoken } : {}),
      ...(phase ? { phase } : {}),
      ...(interrupted ? { interrupted: true } : {}),
      late,
    };
    byRootId.set(evId, entry);
    out.push(entry);
  }
  const result = out.filter((c) => c.text.length > 0 || Boolean(c.spoken));
  attachNonInterruptibleReplyIds(result, nonInterruptibleIds);
  return result;
}

function callPhaseLabel(phase: VoiceCallPhase, muted: boolean, inputMode: 'vad' | 'ptt', pttPressed: boolean): string {
  if (muted) return '已静音';
  switch (phase) {
    case 'starting':
      return '正在连接麦克风…';
    case 'transcribing':
      return '识别中…';
    case 'thinking':
      return '思考中…';
    case 'speaking':
      return '播报中';
    case 'listening':
      if (inputMode === 'ptt') {
        return pttPressed ? '正在收音（松开发送）' : '按住空格说话';
      }
      return '倾听中';
    default:
      return '';
  }
}

export interface VoiceCallButtonProps {
  scopeKey?: string;
  taskId?: string | null;
  inDrawer?: boolean;
  ready?: boolean;
  disabled?: boolean;
  busy?: boolean;
  project?: ProjectView | null;
  task?: Pick<TaskSummary, 'projectId' | 'title'> | Pick<ChildTaskView, 'projectId' | 'title'> | null;
  changedPaths?: readonly string[];
  getInitialReplies?: () => VoiceReplyCandidate[];
  getBaselineSeq?: () => number;
  onVoiceInterrupted?: () => void;
  onSubmitUtterance: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
    voiceStream?: VoiceStreamNote,
    attachments?: PromptAttachment[],
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

/**
 * Icon button rendered beside VoiceInputButton inside `.cfoot-acts`.
 * Renders strictly a single 28x28 icon button when idle so Composer height stays invariant (Δtop=0px / Δheight=0px).
 */
export function VoiceCallButton({
  scopeKey,
  taskId = null,
  inDrawer = false,
  ready = true,
  disabled = false,
  busy = false,
  project,
  task,
  changedPaths,
  getInitialReplies,
  getBaselineSeq,
  onVoiceInterrupted,
  onSubmitUtterance,
}: VoiceCallButtonProps) {
  const fallbackId = useId();
  const effectiveScopeKey = scopeKey || `voice-call:${fallbackId}`;

  const snap = useSyncExternalStore(
    voiceCallController.subscribe,
    voiceCallController.getSnapshot,
  );

  const latestRef = useRef({
    disabled,
    busy,
    project,
    task,
    changedPaths,
    getInitialReplies,
    getBaselineSeq,
    onVoiceInterrupted,
    onSubmitUtterance,
  });
  latestRef.current = {
    disabled,
    busy,
    project,
    task,
    changedPaths,
    getInitialReplies,
    getBaselineSeq,
    onVoiceInterrupted,
    onSubmitUtterance,
  };

  const prevBusyRef = useRef(busy);
  useEffect(() => {
    const wasBusy = prevBusyRef.current;
    prevBusyRef.current = busy;
    if (wasBusy && !busy && taskId) {
      voiceCallController.notifyTaskIdle(taskId);
    }
  }, [busy, taskId]);

  useEffect(() => {
    if (!ready) return;
    return voiceCallController.registerTarget({
      scopeKey: effectiveScopeKey,
      taskId,
      inDrawer,
      get disabled() {
        return latestRef.current.disabled;
      },
      isBusy: () => latestRef.current.busy,
      getBaselineSeq: () => latestRef.current.getBaselineSeq?.() ?? 0,
      getContextInput: () => ({
        project: latestRef.current.project,
        task: latestRef.current.task,
        changedPaths: latestRef.current.changedPaths,
      }),
      onVoiceInterrupted: () => latestRef.current.onVoiceInterrupted?.(),
      onSubmitUtterance: (
        text: string,
        callGen: number,
        voiceInterrupt?: VoiceInterruptNote,
        voiceStream?: VoiceStreamNote,
        attachments?: PromptAttachment[],
      ) =>
        latestRef.current.onSubmitUtterance(text, callGen, voiceInterrupt, voiceStream, attachments),
    });
  }, [ready, effectiveScopeKey, taskId, inDrawer]);

  const supported = voiceCallController.canUseVoiceCall();
  const isThisScope = snap.active && snap.scopeKey === effectiveScopeKey;
  if (!supported && !isThisScope) return null;

  const isStarting = isThisScope && snap.phase === 'starting';

  const handleToggle = () => {
    if (isThisScope) {
      voiceCallController.stop();
      return;
    }
    if (!disabled) {
      const initial = latestRef.current.getInitialReplies?.() ?? [];
      const baselineSeq = latestRef.current.getBaselineSeq?.() ?? 0;
      void voiceCallController.start(effectiveScopeKey, initial, baselineSeq);
    }
  };

  return (
    <button
      type="button"
      className={`voice-icon-btn voice-call-btn ${isThisScope ? 'is-active is-calling' : ''}`}
      disabled={!isThisScope && disabled}
      title={isThisScope ? '退出纯语音模式 (Esc)' : '开启纯语音模式'}
      aria-label={isThisScope ? '退出纯语音模式' : '纯语音模式'}
      aria-pressed={isThisScope}
      onClick={handleToggle}
    >
      {isStarting ? (
        <Loader2 size={14} strokeWidth={1.9} className="voice-spin" aria-hidden="true" />
      ) : (
        <AudioLines size={14} strokeWidth={1.85} aria-hidden="true" />
      )}
    </button>
  );
}

export const VOICE_CALL_HIGH_CONTEXT_TOKENS = 250_000;

/**
 * Compact Lunar Umbra call control bar rendered above the Composer input ONLY while Voice Mode is active.
 */
export function VoiceCallBar({
  scopeKey,
  contextUsedTokens,
  compactBusy = false,
  onCompactContext,
}: {
  scopeKey?: string;
  contextUsedTokens?: number | null;
  compactBusy?: boolean;
  onCompactContext?: () => void;
}) {
  const snap = useSyncExternalStore(
    voiceCallController.subscribe,
    voiceCallController.getSnapshot,
  );

  if (!scopeKey || !snap.active || snap.scopeKey !== scopeKey) {
    return null;
  }

  const label = callPhaseLabel(snap.phase, snap.muted, snap.inputMode, snap.pttPressed);
  const isWorking = snap.phase === 'starting' || snap.phase === 'transcribing' || snap.phase === 'thinking';
  const levelPct = snap.muted ? 0 : Math.round(Math.max(8, Math.min(100, snap.level * 100)));
  const showCompactHint =
    typeof contextUsedTokens === 'number' &&
    Number.isFinite(contextUsedTokens) &&
    contextUsedTokens >= VOICE_CALL_HIGH_CONTEXT_TOKENS &&
    typeof onCompactContext === 'function';
  const usedK = showCompactHint ? Math.round(contextUsedTokens / 1000) : 0;

  return (
    <div
      className="voice-call-bar"
      role="region"
      aria-label="纯语音模式控制条"
      data-voice-call-phase={snap.phase}
      data-voice-call-mode={snap.inputMode}
    >
      <div className="voice-call-status">
        {isWorking ? (
          <Loader2 size={13} strokeWidth={2} className="voice-spin" aria-hidden="true" />
        ) : (
          <span
            className={`voice-call-dot ${snap.phase === 'speaking' ? 'is-speaking' : ''} ${snap.muted ? 'is-muted' : ''}`}
            aria-hidden="true"
          />
        )}
        <span className="voice-call-lbl">{label}</span>
        {!snap.muted && (snap.phase === 'listening' || snap.phase === 'speaking') && (
          <span className="voice-level-track" aria-hidden="true">
            <span className="voice-level-fill" style={{ width: `${levelPct}%` }} />
          </span>
        )}
      </div>

      {snap.liveTranscript && (
        <span
          className="voice-call-caption"
          data-testid="voice-call-live-caption"
          title={snap.liveTranscript}
        >
          <span className="voice-call-caption-inner">{snap.liveTranscript}</span>
        </span>
      )}

      <div className="voice-call-acts">
        {showCompactHint && (
          <button
            type="button"
            className="voice-bar-btn is-compact-hint"
            disabled={compactBusy}
            title={
              compactBusy
                ? `上下文已达 ${usedK}k tokens，等待当前轮结束后可压缩`
                : `当前上下文已达 ${usedK}k tokens，语音首响较慢；点击发送 /compact 压缩加速`
            }
            aria-label="压缩上下文加速语音回复"
            onClick={onCompactContext}
          >
            <span>{compactBusy ? `${usedK}k · 待压缩` : `${usedK}k · 压缩加速`}</span>
          </button>
        )}
        <button
          type="button"
          className={`voice-bar-btn is-lang ${snap.inputMode === 'ptt' ? 'is-ptt' : ''}`}
          title={snap.inputMode === 'vad' ? '当前：免手按自动切句，点击切换按住空格' : '当前：按住空格说话，点击切换免手按'}
          aria-label="切换收音方式"
          onClick={() => voiceCallController.setInputMode(snap.inputMode === 'vad' ? 'ptt' : 'vad')}
        >
          <span>{snap.inputMode === 'vad' ? '免手按' : '按住空格'}</span>
        </button>

        <button
          type="button"
          className={`voice-bar-btn is-raw-audio ${snap.rawAudioMode ? 'is-active' : ''}`}
          data-testid="voice-bar-raw-audio"
          aria-pressed={snap.rawAudioMode}
          aria-label="切换原声直通"
          title={
            snap.rawAudioMode
              ? '原声直通已开启：整句 16kHz 原声 WAV 与转写文本双路送入模型（点击切回极速流式文字）'
              : '开启原声直通：将整句 16kHz 原声 WAV 连同转写文本送入模型（适合练口语纠音与自检回听）'
          }
          onClick={() => voiceCallController.toggleRawAudioMode()}
        >
          <span>原声</span>
        </button>

        {snap.inputMode === 'ptt' && !snap.muted && (
          <button
            type="button"
            className={`voice-bar-btn is-ptt-hold ${snap.pttPressed ? 'is-pressed' : ''}`}
            aria-label="按住说话"
            aria-pressed={snap.pttPressed}
            onPointerDown={() => voiceCallController.setPttPressed(true)}
            onPointerUp={() => voiceCallController.setPttPressed(false)}
            onPointerLeave={() => {
              if (snap.pttPressed) voiceCallController.setPttPressed(false);
            }}
            onPointerCancel={() => voiceCallController.setPttPressed(false)}
          >
            <span>{snap.pttPressed ? '松开发送' : '按住说'}</span>
          </button>
        )}

        <button
          type="button"
          className={`voice-bar-btn is-mute ${snap.muted ? 'is-muted' : ''}`}
          title={snap.muted ? '取消静音' : '静音麦克风'}
          aria-label={snap.muted ? '取消静音' : '静音'}
          aria-pressed={snap.muted}
          onClick={() => voiceCallController.toggleMute()}
        >
          {snap.muted ? <MicOff size={13} strokeWidth={1.85} /> : <Mic size={13} strokeWidth={1.85} />}
        </button>

        <button
          type="button"
          className="voice-bar-btn is-hangup"
          title="挂断并退出纯语音模式 (Esc)"
          aria-label="挂断"
          onClick={() => voiceCallController.stop()}
        >
          <PhoneOff size={13} strokeWidth={1.9} />
          <span>挂断</span>
        </button>
      </div>
    </div>
  );
}
