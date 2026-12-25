import { useEffect, useId, useRef, useSyncExternalStore, type RefObject } from 'react';
import { Check, Loader2, Mic, X } from 'lucide-react';
import type { ChildTaskView, ProjectView, TaskSummary } from '../generated/protocol';
import {
  getSpeechRecognitionCtor,
  insertTranscriptAtSelection,
  voiceDictationController,
  type SpeechRecognitionAlternativeLike,
  type SpeechRecognitionCtor,
  type SpeechRecognitionErrorEventLike,
  type SpeechRecognitionEventLike,
  type SpeechRecognitionLike,
  type SpeechRecognitionResultLike,
  type VoiceDictationPhase,
} from '../lib/voiceDictation';
import { ORBIT_LOCALES, useWorkbenchStore, type OrbitLocale } from '../store/useWorkbenchStore';

export {
  getSpeechRecognitionCtor,
  insertTranscriptAtSelection,
  type SpeechRecognitionAlternativeLike,
  type SpeechRecognitionCtor,
  type SpeechRecognitionErrorEventLike,
  type SpeechRecognitionEventLike,
  type SpeechRecognitionLike,
  type SpeechRecognitionResultLike,
};

const LOCALE_SHORT_LABEL: Record<OrbitLocale, string> = {
  'zh-CN': '中文',
  'ja-JP': '日本語',
  'en-US': 'EN',
};

function nextOrbitLocale(cur: OrbitLocale): OrbitLocale {
  const idx = ORBIT_LOCALES.indexOf(cur);
  return ORBIT_LOCALES[(idx + 1) % ORBIT_LOCALES.length];
}

function phaseStatusLabel(phase: VoiceDictationPhase, engine: string | null): string {
  switch (phase) {
    case 'starting':
      return '正在准备麦克风…';
    case 'stopping':
      return '正在收尾听写…';
    case 'transcribing':
      return '正在转写语音…';
    case 'polishing':
      return '正在纠偏听写文本…';
    case 'listening':
      if (engine === 'external_wav' || engine === 'hub_native_wav') {
        return '正在录音，完成后转写写入草稿…';
      }
      return '正在听写，实时写入草稿…';
    default:
      return '';
  }
}

export interface VoiceInputButtonProps {
  value: string;
  onChange: (nextValue: string) => void;
  textareaRef: RefObject<HTMLTextAreaElement | null>;
  disabled?: boolean;
  /** Logical scope key identifying this Composer instance for cross-session dictation routing. */
  scopeKey?: string;
  /** Persistent composerDrafts key (e.g. taskId or 'new-thread') so dictation survives route switches. */
  persistentDraftKey?: string;
  inDrawer?: boolean;
  project?: ProjectView | null;
  task?: Pick<TaskSummary, 'projectId' | 'title'> | Pick<ChildTaskView, 'projectId' | 'title'> | null;
  changedPaths?: readonly string[];
  /** Optional recognition factory (used in component tests). */
  recognitionFactory?: () => SpeechRecognitionLike | null;
}

/**
 * Unified Composer voice dictation control backed by the global cross-session controller.
 * Streams or transcribes voice directly into the owning Composer draft and never auto-sends.
 */
export function VoiceInputButton({
  value,
  onChange,
  textareaRef,
  disabled = false,
  scopeKey,
  persistentDraftKey,
  inDrawer = false,
  project,
  task,
  changedPaths,
  recognitionFactory,
}: VoiceInputButtonProps) {
  const fallbackId = useId();
  const effectiveScopeKey = scopeKey || `voice:${fallbackId}`;

  const orbitLocale: OrbitLocale = useWorkbenchStore((s) => s.orbitLocale) ?? 'zh-CN';
  const setOrbitLocale = useWorkbenchStore((s) => s.setOrbitLocale);
  const voiceSettings = useWorkbenchStore((s) => s.voiceSettings);

  const snap = useSyncExternalStore(
    voiceDictationController.subscribe,
    voiceDictationController.getSnapshot,
  );

  const prevPropValueRef = useRef(value);
  const latestValueRef = useRef(value);
  if (value !== prevPropValueRef.current) {
    prevPropValueRef.current = value;
    latestValueRef.current = value;
  }
  const latestOnChangeRef = useRef(onChange);
  latestOnChangeRef.current = onChange;
  const latestDisabledRef = useRef(disabled);
  latestDisabledRef.current = disabled;
  const latestContextRef = useRef({ project, task, changedPaths });
  latestContextRef.current = { project, task, changedPaths };
  const latestRecognitionFactoryRef = useRef(recognitionFactory);
  latestRecognitionFactoryRef.current = recognitionFactory;

  useEffect(() => {
    voiceDictationController.ensureDesktopSpeechProbed();
    return voiceDictationController.registerTarget({
      scopeKey: effectiveScopeKey,
      persistentDraftKey,
      inDrawer,
      get disabled() {
        return latestDisabledRef.current;
      },
      getValue: () => latestValueRef.current,
      setValue: (nextValue: string) => {
        // Advance latestValueRef synchronously so consecutive NDJSON frames in the same tick never drop text.
        latestValueRef.current = nextValue;
        latestOnChangeRef.current(nextValue);
      },
      getSelection: () => {
        const el = textareaRef.current;
        const cur = latestValueRef.current;
        const start =
          typeof el?.selectionStart === 'number'
            ? Math.max(0, Math.min(cur.length, el.selectionStart))
            : cur.length;
        const end =
          typeof el?.selectionEnd === 'number'
            ? Math.max(start, Math.min(cur.length, el.selectionEnd))
            : start;
        return { start, end };
      },
      focusCursor: (cursor: number) => {
        requestAnimationFrame(() => {
          const el = textareaRef.current;
          if (!el) return;
          el.focus();
          try {
            el.setSelectionRange(cursor, cursor);
          } catch {
            // Ignore unsupported selection range.
          }
        });
      },
      isFocused: () => {
        const el = textareaRef.current;
        return Boolean(el && typeof document !== 'undefined' && document.activeElement === el);
      },
      getContextInput: () => {
        const ctx = latestContextRef.current;
        return {
          project: ctx.project,
          task: ctx.task,
          changedPaths: ctx.changedPaths,
        };
      },
      get recognitionFactory() {
        return latestRecognitionFactoryRef.current;
      },
    });
  }, [effectiveScopeKey, persistentDraftKey, inDrawer, textareaRef]);

  const supported = voiceDictationController.canDictate({
    recognitionFactory,
    voiceSettings,
  });

  const isThisScope = snap.phase !== 'idle' && snap.scopeKey === effectiveScopeKey;
  const isListening = isThisScope && snap.phase === 'listening';
  const isStarting = isThisScope && snap.phase === 'starting';
  const isBusyProcessing =
    isThisScope && (snap.phase === 'stopping' || snap.phase === 'transcribing' || snap.phase === 'polishing');

  if (!supported && !isThisScope) return null;

  const handleToggle = () => {
    if (isListening) {
      void voiceDictationController.finish();
      return;
    }
    if (isStarting) {
      void voiceDictationController.cancel();
      return;
    }
    if (!disabled && !isBusyProcessing) {
      void voiceDictationController.start(effectiveScopeKey);
    }
  };

  return (
    <>
      <button
        type="button"
        className={`voice-icon-btn ${isThisScope ? 'is-active' : ''}`}
        disabled={(!isThisScope && disabled) || isBusyProcessing}
        title={isListening ? '结束语音输入 (⌘⇧V)' : isStarting ? '取消麦克风准备' : '语音输入 (⌘⇧V)'}
        aria-label={isListening ? '结束语音输入' : '语音输入'}
        onClick={handleToggle}
      >
        {isStarting || isBusyProcessing ? (
          <Loader2 size={14} strokeWidth={1.9} className="voice-spin" aria-hidden="true" />
        ) : (
          <Mic size={14} strokeWidth={1.8} />
        )}
      </button>

      {isThisScope && (
        <div
          className="voice-bar"
          role="region"
          aria-label="语音输入中"
          data-voice-phase={snap.phase}
        >
          <div className="voice-bar-status">
            {isListening ? (
              <span className="voice-rec-dot" aria-hidden="true" />
            ) : (
              <Loader2 size={13} strokeWidth={2} className="voice-spin" aria-hidden="true" />
            )}
            <span className="voice-status-lbl">{phaseStatusLabel(snap.phase, snap.engine)}</span>
            {isListening && snap.level > 0.01 && (
              <span className="voice-level-track" aria-hidden="true">
                <span
                  className="voice-level-fill"
                  style={{ width: `${Math.round(Math.max(8, Math.min(100, snap.level * 100)))}%` }}
                />
              </span>
            )}
          </div>

          <div className="voice-bar-acts">
            {(isListening || isStarting) && (
              <button
                type="button"
                className="voice-bar-btn is-lang"
                title={`当前听写语言：${LOCALE_SHORT_LABEL[orbitLocale]}，点击切换`}
                aria-label={`切换听写语言（当前 ${LOCALE_SHORT_LABEL[orbitLocale]}）`}
                onClick={() => setOrbitLocale(nextOrbitLocale(orbitLocale))}
              >
                <span>{LOCALE_SHORT_LABEL[orbitLocale]}</span>
              </button>
            )}
            {!isBusyProcessing && (
              <button
                type="button"
                className="voice-bar-btn is-cancel"
                title="取消本次听写 (Esc)"
                aria-label="取消听写"
                onClick={() => void voiceDictationController.cancel()}
              >
                <X size={13.5} strokeWidth={1.9} />
                <span>取消</span>
              </button>
            )}
            {isListening && (
              <button
                type="button"
                className="voice-bar-btn is-done"
                title="完成听写并保留草稿"
                aria-label="完成听写"
                onClick={() => void voiceDictationController.finish()}
              >
                <Check size={13.5} strokeWidth={2.1} />
                <span>完成</span>
              </button>
            )}
          </div>
        </div>
      )}
    </>
  );
}
