import { useEffect, useId, useRef, useSyncExternalStore } from 'react';
import { AudioLines, Loader2, Mic, MicOff, PhoneOff } from 'lucide-react';
import type { ChildTaskView, EventRecord, ProjectView, TaskSummary } from '../generated/protocol';
import {
  voiceCallController,
  type VoiceCallPhase,
  type VoiceCallSubmitResult,
  type VoiceReplyCandidate,
} from '../lib/voiceCall';

/** Extracts bus_say(to="user") message candidates from timeline/raw event streams. */
export function extractBusReplyCandidates(
  events: readonly EventRecord[],
): VoiceReplyCandidate[] {
  const out: VoiceReplyCandidate[] = [];
  const seen = new Set<string>();
  for (const ev of events) {
    if (ev.kind !== 'acp.message_batch') continue;
    const p = ev.payload ?? {};
    if (p.source !== 'bus_say') continue;
    const text = typeof p.text === 'string' ? p.text.trim() : '';
    if (!text) continue;
    const eventId = (ev.eventId ?? '').trim() || `br-${ev.seq}`;
    if (seen.has(eventId)) continue;
    seen.add(eventId);
    const spoken = typeof p.spoken === 'string' ? p.spoken.trim() || undefined : undefined;
    const late = p.late_arrival === true;
    out.push({ eventId, seq: ev.seq, text, spoken, late });
  }
  return out;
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
  onSubmitUtterance: (text: string, callGen: number) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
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
    onSubmitUtterance,
  };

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
      getContextInput: () => ({
        project: latestRef.current.project,
        task: latestRef.current.task,
        changedPaths: latestRef.current.changedPaths,
      }),
      onSubmitUtterance: (text: string, callGen: number) =>
        latestRef.current.onSubmitUtterance(text, callGen),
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

/**
 * Compact Lunar Umbra call control bar rendered above the Composer input ONLY while Voice Mode is active.
 */
export function VoiceCallBar({ scopeKey }: { scopeKey?: string }) {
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

      <div className="voice-call-acts">
        <button
          type="button"
          className={`voice-bar-btn is-lang ${snap.inputMode === 'ptt' ? 'is-ptt' : ''}`}
          title={snap.inputMode === 'vad' ? '当前：免手按自动切句，点击切换按住空格' : '当前：按住空格说话，点击切换免手按'}
          aria-label="切换收音方式"
          onClick={() => voiceCallController.setInputMode(snap.inputMode === 'vad' ? 'ptt' : 'vad')}
        >
          <span>{snap.inputMode === 'vad' ? '免手按' : '按住空格'}</span>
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
