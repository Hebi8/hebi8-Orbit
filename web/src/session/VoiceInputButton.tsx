import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { Check, Mic, X } from 'lucide-react';
import { ORBIT_LOCALES, toast, useWorkbenchStore, type OrbitLocale } from '../store/useWorkbenchStore';

const LOCALE_SHORT_LABEL: Record<OrbitLocale, string> = {
  'zh-CN': '中文',
  'ja-JP': '日本語',
  'en-US': 'EN',
};

function nextOrbitLocale(cur: OrbitLocale): OrbitLocale {
  const idx = ORBIT_LOCALES.indexOf(cur);
  return ORBIT_LOCALES[(idx + 1) % ORBIT_LOCALES.length];
}

export interface SpeechRecognitionAlternativeLike {
  transcript: string;
}

export interface SpeechRecognitionResultLike {
  isFinal: boolean;
  length: number;
  [index: number]: SpeechRecognitionAlternativeLike | undefined;
}

export interface SpeechRecognitionEventLike {
  resultIndex?: number;
  results: ArrayLike<SpeechRecognitionResultLike>;
}

export interface SpeechRecognitionErrorEventLike {
  error?: string;
}

export interface SpeechRecognitionLike {
  continuous: boolean;
  interimResults: boolean;
  lang: string;
  onresult: ((ev: SpeechRecognitionEventLike) => void) | null;
  onerror: ((ev: SpeechRecognitionErrorEventLike) => void) | null;
  onend: (() => void) | null;
  start: () => void;
  stop: () => void;
  abort: () => void;
}

export type SpeechRecognitionCtor = new () => SpeechRecognitionLike;

export interface VoiceInputButtonProps {
  value: string;
  onChange: (nextValue: string) => void;
  textareaRef: RefObject<HTMLTextAreaElement | null>;
  disabled?: boolean;
  /** Optional recognition factory (used in component tests). */
  recognitionFactory?: () => SpeechRecognitionLike | null;
}

const ASCII_WORD_RE = /[A-Za-z0-9]/;

export function getSpeechRecognitionCtor(): SpeechRecognitionCtor | null {
  if (typeof window === 'undefined') return null;
  const w = window as unknown as {
    SpeechRecognition?: SpeechRecognitionCtor;
    webkitSpeechRecognition?: SpeechRecognitionCtor;
  };
  return w.SpeechRecognition ?? w.webkitSpeechRecognition ?? null;
}

/**
 * Inserts recognized speech into a draft at the current selection range without auto-sending.
 * Adds a single space only at ASCII word boundaries so mixed Chinese/English dictation reads cleanly.
 */
export function insertTranscriptAtSelection(
  currentValue: string,
  transcript: string,
  selectionStart?: number | null,
  selectionEnd?: number | null,
): { value: string; cursor: number } {
  const clean = transcript.trim();
  const len = currentValue.length;
  const start =
    typeof selectionStart === 'number' && Number.isFinite(selectionStart)
      ? Math.max(0, Math.min(len, selectionStart))
      : len;
  const end =
    typeof selectionEnd === 'number' && Number.isFinite(selectionEnd)
      ? Math.max(start, Math.min(len, selectionEnd))
      : start;

  if (!clean) return { value: currentValue, cursor: end };

  const before = currentValue.slice(0, start);
  const after = currentValue.slice(end);
  const needSpaceBefore = before.length > 0 && ASCII_WORD_RE.test(before[before.length - 1]) && ASCII_WORD_RE.test(clean[0]);
  const needSpaceAfter = after.length > 0 && ASCII_WORD_RE.test(clean[clean.length - 1]) && ASCII_WORD_RE.test(after[0]);
  const inserted = `${needSpaceBefore ? ' ' : ''}${clean}${needSpaceAfter ? ' ' : ''}`;
  const cursor = before.length + (needSpaceBefore ? 1 : 0) + clean.length;
  return { value: before + inserted + after, cursor };
}

function joinTranscriptResults(results: ArrayLike<SpeechRecognitionResultLike>): string {
  let out = '';
  for (let i = 0; i < results.length; i++) {
    const piece = (results[i]?.[0]?.transcript ?? '').trim();
    if (!piece) continue;
    if (!out) {
      out = piece;
      continue;
    }
    const needSpace = ASCII_WORD_RE.test(out[out.length - 1]) && ASCII_WORD_RE.test(piece[0]);
    out += needSpace ? ` ${piece}` : piece;
  }
  return out;
}

function speechErrorMessage(code: string): string {
  switch (code) {
    case 'not-allowed':
    case 'service-not-allowed':
      return '麦克风或语音识别权限未开启，也可使用系统听写';
    case 'audio-capture':
      return '未检测到可用麦克风';
    case 'network':
      return '系统语音识别暂不可用，请重试或使用系统听写';
    default:
      return '语音识别中断，请重试或使用系统听写';
  }
}

/**
 * Native WebKit / Apple SpeechRecognition dictation control mounted inside Composer's meta bar.
 * Streams interim and final transcripts directly into the draft cursor position and never auto-sends.
 */
export function VoiceInputButton({
  value,
  onChange,
  textareaRef,
  disabled = false,
  recognitionFactory,
}: VoiceInputButtonProps) {
  const orbitLocale: OrbitLocale = useWorkbenchStore((s) => s.orbitLocale) ?? 'zh-CN';
  const setOrbitLocale = useWorkbenchStore((s) => s.setOrbitLocale);
  const [listening, setListening] = useState(false);

  const recRef = useRef<SpeechRecognitionLike | null>(null);
  const stoppingRef = useRef(false);
  const stopTimerRef = useRef<number | null>(null);
  const anchorRef = useRef<{
    baseValue: string;
    cancelCursor: number;
    baseDraft: string;
    start: number;
    lastWritten: string;
    lastCursor: number;
    hasOutput: boolean;
  } | null>(null);
  const latestValueRef = useRef(value);
  const latestOnChangeRef = useRef(onChange);
  latestValueRef.current = value;
  latestOnChangeRef.current = onChange;

  const ctor = recognitionFactory ? null : getSpeechRecognitionCtor();
  const supported = Boolean(recognitionFactory || ctor);

  const clearStopTimer = useCallback(() => {
    if (stopTimerRef.current !== null) {
      window.clearTimeout(stopTimerRef.current);
      stopTimerRef.current = null;
    }
  }, []);

  const detachRecognition = useCallback((mode: 'stop' | 'abort') => {
    clearStopTimer();
    stoppingRef.current = false;
    const rec = recRef.current;
    recRef.current = null;
    if (!rec) return;
    rec.onresult = null;
    rec.onerror = null;
    rec.onend = null;
    try {
      if (mode === 'stop') rec.stop();
      else rec.abort();
    } catch {
      // Ignore already-stopped recognition errors from WebKit/Safari.
    }
  }, [clearStopTimer]);

  const focusCursor = useCallback(
    (cursor: number) => {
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
    [textareaRef],
  );

  const finishDictation = useCallback(() => {
    const rec = recRef.current;
    if (!rec) {
      anchorRef.current = null;
      setListening(false);
      return;
    }
    if (stoppingRef.current) return;
    stoppingRef.current = true;
    // Keep onresult/onend attached so WebKit flushes any trailing final utterance before onend closes the session.
    clearStopTimer();
    stopTimerRef.current = window.setTimeout(() => {
      if (recRef.current !== rec) return;
      const cursor = anchorRef.current?.lastCursor ?? latestValueRef.current.length;
      detachRecognition('abort');
      anchorRef.current = null;
      setListening(false);
      focusCursor(cursor);
    }, 600);
    try {
      rec.stop();
    } catch {
      const cursor = anchorRef.current?.lastCursor ?? latestValueRef.current.length;
      detachRecognition('abort');
      anchorRef.current = null;
      setListening(false);
      focusCursor(cursor);
    }
  }, [clearStopTimer, detachRecognition, focusCursor]);

  const cancelDictation = useCallback(() => {
    const anchor = anchorRef.current;
    detachRecognition('abort');
    anchorRef.current = null;
    setListening(false);
    if (anchor && latestValueRef.current === anchor.lastWritten && latestValueRef.current !== anchor.baseValue) {
      latestOnChangeRef.current(anchor.baseValue);
      focusCursor(anchor.cancelCursor);
      return;
    }
    textareaRef.current?.focus();
  }, [detachRecognition, focusCursor, textareaRef]);

  useEffect(() => () => detachRecognition('abort'), [detachRecognition]);

  useEffect(() => {
    if (disabled && listening) {
      detachRecognition('abort');
      anchorRef.current = null;
      setListening(false);
    }
  }, [detachRecognition, disabled, listening]);

  useEffect(() => {
    if (!listening) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing) {
        e.preventDefault();
        e.stopPropagation();
        cancelDictation();
      }
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, [cancelDictation, listening]);

  const startDictation = useCallback((
    lang: OrbitLocale,
    restartAnchor?: {
      baseValue: string;
      cancelCursor: number;
      baseDraft: string;
      start: number;
      lastWritten: string;
      lastCursor: number;
      hasOutput: boolean;
    },
    isRestart = false,
  ) => {
    if (disabled || (!isRestart && recRef.current)) return;
    const rec = recognitionFactory ? recognitionFactory() : ctor ? new ctor() : null;
    if (!rec) return;

    const el = textareaRef.current;
    const cur = latestValueRef.current;
    if (restartAnchor) {
      anchorRef.current = restartAnchor;
    } else {
      const start =
        typeof el?.selectionStart === 'number' ? Math.max(0, Math.min(cur.length, el.selectionStart)) : cur.length;
      const end =
        typeof el?.selectionEnd === 'number' ? Math.max(start, Math.min(cur.length, el.selectionEnd)) : start;
      anchorRef.current = {
        baseValue: cur,
        cancelCursor: start,
        baseDraft: cur.slice(0, start) + cur.slice(end),
        start,
        lastWritten: cur,
        lastCursor: end,
        hasOutput: false,
      };
    }

    rec.continuous = true;
    rec.interimResults = true;
    rec.lang = lang;

    rec.onresult = (ev) => {
      if (recRef.current !== rec || !anchorRef.current) return;
      const anchor = anchorRef.current;
      // If the user manually edited the textarea while dictating, stop without clobbering their edit.
      if (latestValueRef.current !== anchor.lastWritten) {
        detachRecognition('stop');
        anchorRef.current = null;
        setListening(false);
        return;
      }
      const transcript = joinTranscriptResults(ev.results);
      if (!transcript) return;
      const next = insertTranscriptAtSelection(anchor.baseDraft, transcript, anchor.start, anchor.start);
      anchor.lastWritten = next.value;
      anchor.lastCursor = next.cursor;
      anchor.hasOutput = true;
      latestOnChangeRef.current(next.value);
    };

    rec.onerror = (ev) => {
      if (recRef.current !== rec) return;
      const code = (ev.error ?? '').trim();
      if (code === 'aborted' || code === 'no-speech') return;
      detachRecognition('abort');
      anchorRef.current = null;
      setListening(false);
      toast(speechErrorMessage(code), 'err');
    };

    rec.onend = () => {
      if (recRef.current !== rec) return;
      clearStopTimer();
      stoppingRef.current = false;
      const cursor = anchorRef.current?.lastCursor ?? latestValueRef.current.length;
      recRef.current = null;
      anchorRef.current = null;
      setListening(false);
      focusCursor(cursor);
    };

    recRef.current = rec;
    try {
      rec.start();
      setListening(true);
    } catch {
      detachRecognition('abort');
      anchorRef.current = null;
      setListening(false);
      toast(speechErrorMessage('not-allowed'), 'err');
    }
  }, [clearStopTimer, ctor, detachRecognition, disabled, focusCursor, recognitionFactory, textareaRef]);

  useEffect(() => {
    if (!listening || disabled || stoppingRef.current) return;
    const rec = recRef.current;
    if (!rec || rec.lang === orbitLocale) return;

    const prev = anchorRef.current;
    const cur = latestValueRef.current;
    let nextAnchor: typeof prev = null;
    if (prev && cur === prev.lastWritten) {
      if (!prev.hasOutput) {
        nextAnchor = { ...prev };
      } else {
        const insertAt = Math.max(0, Math.min(cur.length, prev.lastCursor));
        nextAnchor = {
          baseValue: prev.baseValue,
          cancelCursor: prev.cancelCursor,
          baseDraft: cur,
          start: insertAt,
          lastWritten: cur,
          lastCursor: insertAt,
          hasOutput: false,
        };
      }
    }
    detachRecognition('abort');
    startDictation(orbitLocale, nextAnchor ?? undefined, true);
  }, [detachRecognition, disabled, listening, orbitLocale, startDictation]);

  if (!supported) return null;

  return (
    <>
      <button
        type="button"
        className={`voice-icon-btn ${listening ? 'is-active' : ''}`}
        disabled={disabled}
        title={listening ? '结束语音输入' : '语音输入（Apple / 浏览器原生听写）'}
        aria-label={listening ? '结束语音输入' : '语音输入'}
        onClick={listening ? finishDictation : () => startDictation(orbitLocale)}
      >
        <Mic size={14} strokeWidth={1.8} />
      </button>

      {listening && (
        <div className="voice-bar" role="region" aria-label="语音输入中">
          <div className="voice-bar-status">
            <span className="voice-rec-dot" aria-hidden="true" />
            <span className="voice-status-lbl">正在听写，实时写入草稿…</span>
          </div>
          <div className="voice-bar-acts">
            <button
              type="button"
              className="voice-bar-btn is-lang"
              title={`当前听写语言：${LOCALE_SHORT_LABEL[orbitLocale]}，点击切换`}
              aria-label={`切换听写语言（当前 ${LOCALE_SHORT_LABEL[orbitLocale]}）`}
              onClick={() => setOrbitLocale(nextOrbitLocale(orbitLocale))}
            >
              <span>{LOCALE_SHORT_LABEL[orbitLocale]}</span>
            </button>
            <button
              type="button"
              className="voice-bar-btn is-cancel"
              title="取消本次听写 (Esc)"
              aria-label="取消听写"
              onClick={cancelDictation}
            >
              <X size={13.5} strokeWidth={1.9} />
              <span>取消</span>
            </button>
            <button
              type="button"
              className="voice-bar-btn is-done"
              title="完成听写并保留草稿"
              aria-label="完成听写"
              onClick={finishDictation}
            >
              <Check size={13.5} strokeWidth={2.1} />
              <span>完成</span>
            </button>
          </div>
        </div>
      )}
    </>
  );
}
