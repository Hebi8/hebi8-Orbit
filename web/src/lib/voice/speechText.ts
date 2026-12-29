import type { VoiceSettingsView } from '../../generated/protocol';
import type { OrbitLocale } from '../../store/useWorkbenchStore';

export type VoiceCallInputMode = 'vad' | 'ptt';

export interface VoiceUtteranceClassification {
  action: 'ignore' | 'stop_tts' | 'send';
  text: string;
}

export interface InterruptedSayPrefix {
  heardBody: string;
  heardSpoken?: string;
  wasTruncated: boolean;
}

const LEAD_IN_MAX_CHUNK_LEN = 22;
const LEAD_IN_CLAUSE_MIN_LEN = 10;
const DEFAULT_MAX_CHUNK_LEN = 64;

const STOP_TTS_EXACT = new Set([
  '停',
  '停一下',
  '停止',
  '别说了',
  '先别说了',
  '先停一下',
  '暂停',
  '住嘴',
  'stop',
  'pause',
  'quiet',
  'be quiet',
  'hold on',
  'shut up',
  '止めて',
  'とめて',
  'ストップ',
  'ちょっと待って',
]);

export const CJK_KANA_RE = /[\u3040-\u30ff\u3400-\u9fff\uf900-\ufaff]/g;
const LATIN_WORD_RE = /[A-Za-z0-9_]+/g;
const JAPANESE_KANA_RE = /[\u3040-\u30ff]/;
const CJK_IDEOGRAPH_RE = /[\u3400-\u9fff]/;

/** Strips fenced code blocks, Markdown tables, URLs, and syntax markers before TTS playback. */
export function stripSpeakableMarkdown(raw: string): string {
  if (!raw) return '';
  let text = raw
    .replace(/```[\s\S]*?```/g, ' ')
    .replace(/~~~[\s\S]*?~~~/g, ' ')
    .replace(/^\s*\|.*\|\s*$/gm, ' ')
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/https?:\/\/\S+/g, ' ')
    .replace(/`([^`]+)`/g, '$1')
    .replace(/^[#>*\-\s]+/gm, '');
  // Omit GFM ~~strikethrough~~ spans (e.g. edit_of hypothesis revisions `~~old guess~~ → verified fact`)
  // from TTS speech unless the entire bubble was crossed out.
  const withoutDeleted = text.replace(/~~(?:(?!~~)[^\n])+~~/g, ' ').replace(/\s*→\s*/g, ' ');
  if (withoutDeleted.replace(/[*_~\s]+/g, '').length > 0) {
    text = withoutDeleted;
  }
  text = text
    .replace(/[*_~]+/g, '')
    .replace(/\r/g, '');
  text = text.replace(/[ \t]+/g, ' ').replace(/\n{2,}/g, '\n').trim();
  return text;
}

function findLeadInClauseCut(piece: string): number {
  const scanLimit = Math.min(piece.length - 1, LEAD_IN_MAX_CHUNK_LEN - 1);
  for (let i = LEAD_IN_CLAUSE_MIN_LEN - 1; i <= scanLimit; i++) {
    const ch = piece[i];
    const next = piece[i + 1];
    const isCjkClause = ch === '、' || ch === '，' || ch === '：';
    const isAsciiClause =
      (ch === ',' || ch === ':') &&
      (next === undefined || /\s/.test(next) || CJK_IDEOGRAPH_RE.test(next) || JAPANESE_KANA_RE.test(next));
    if (isCjkClause || isAsciiClause) {
      const rem = piece.slice(i + 1).trim();
      if (rem.length >= 4 || piece.length > LEAD_IN_MAX_CHUNK_LEN) {
        return i + 1;
      }
    }
  }
  if (piece.length <= LEAD_IN_MAX_CHUNK_LEN) return -1;
  for (let i = LEAD_IN_MAX_CHUNK_LEN - 1; i >= Math.floor(LEAD_IN_MAX_CHUNK_LEN * 0.45); i--) {
    if ('，、,：: '.includes(piece[i])) {
      return i + 1;
    }
  }
  return LEAD_IN_MAX_CHUNK_LEN;
}

/**
 * Splits clean spoken text into natural TTS chunks for low-latency prefetching.
 * When maxChunkLen is omitted (default Voice Mode), applies asymmetric clause-first chunking:
 * Chunk 0 breaks at the first sentence end or natural clause boundary (>=10 chars) capped at 22 chars
 * for fast opening synthesis, and subsequent chunks cap at 64 chars.
 */
export function splitSpokenSentences(raw: string, maxChunkLen?: number): string[] {
  const cleaned = stripSpeakableMarkdown(raw);
  if (!cleaned) return [];

  const rawPieces: string[] = [];
  for (const para of cleaned.split('\n')) {
    const line = para.trim();
    if (!line) continue;
    let start = 0;
    for (let i = 0; i < line.length; i++) {
      const ch = line[i];
      const next = line[i + 1];
      const isCjkEnd = ch === '。' || ch === '！' || ch === '？' || ch === '；';
      const isAsciiEnd =
        (ch === '.' || ch === '!' || ch === '?' || ch === ';') &&
        (next === undefined || /\s/.test(next));
      if (isCjkEnd || isAsciiEnd) {
        const seg = line.slice(start, i + 1).trim();
        if (seg) rawPieces.push(seg);
        start = i + 1;
      }
    }
    const tail = line.slice(start).trim();
    if (tail) rawPieces.push(tail);
  }

  const splitLong = (piece: string, limit: number): string[] => {
    if (piece.length <= limit) return [piece];
    const parts: string[] = [];
    let rest = piece;
    while (rest.length > limit) {
      let cut = -1;
      for (let i = limit - 1; i >= Math.floor(limit * 0.45); i--) {
        if ('，、,：: '.includes(rest[i])) {
          cut = i + 1;
          break;
        }
      }
      if (cut <= 0) cut = limit;
      parts.push(rest.slice(0, cut).trim());
      rest = rest.slice(cut).trim();
    }
    if (rest) parts.push(rest);
    return parts.filter(Boolean);
  };

  const explicitCap = typeof maxChunkLen === 'number' && maxChunkLen > 0 ? maxChunkLen : undefined;
  const restCap = explicitCap ?? DEFAULT_MAX_CHUNK_LEN;

  const expanded: string[] = [];
  for (let idx = 0; idx < rawPieces.length; idx++) {
    const piece = rawPieces[idx];
    if (idx === 0 && explicitCap === undefined) {
      const leadCut = findLeadInClauseCut(piece);
      if (leadCut > 0 && leadCut < piece.length) {
        const head = piece.slice(0, leadCut).trim();
        const tail = piece.slice(leadCut).trim();
        if (head) expanded.push(head);
        if (tail) expanded.push(...splitLong(tail, restCap));
        continue;
      }
    }
    expanded.push(...splitLong(piece, restCap));
  }

  const merged: string[] = [];
  for (const piece of expanded) {
    const prevIdx = merged.length - 1;
    const prevCap = prevIdx === 0 && explicitCap === undefined ? LEAD_IN_MAX_CHUNK_LEN : restCap;
    if (prevIdx >= 0 && piece.length < 4 && merged[prevIdx].length + piece.length <= prevCap) {
      merged[prevIdx] = `${merged[prevIdx]}${piece}`;
    } else {
      merged.push(piece);
    }
  }
  return merged;
}

function joinSpokenPieces(pieces: readonly string[]): string {
  let out = '';
  for (const raw of pieces) {
    const p = raw.trim();
    if (!p) continue;
    if (!out) {
      out = p;
      continue;
    }
    const prevChar = out[out.length - 1];
    const nextChar = p[0];
    const needsSpace = /[A-Za-z0-9.,!?;:)]/.test(prevChar) && /[A-Za-z0-9("']/.test(nextChar);
    out += (needsSpace ? ' ' : '') + p;
  }
  return out;
}

function trimTrailingPartialPunct(s: string): string {
  const trimmed = s.trim();
  const stripped = trimmed.replace(/[，,、；;：:。！？.!?\-—~·…\s]+$/u, '').trim();
  return stripped || trimmed;
}

function sliceSentencePrefix(
  sentences: readonly string[],
  chunkIndex: number,
  chunkRatio: number,
): { text: string; takenRunes: number; totalRunes: number } {
  const totalRunes = sentences.reduce((sum, s) => sum + Array.from(s).length, 0);
  const priorPieces = sentences.slice(0, chunkIndex);
  const priorRunes = priorPieces.reduce((sum, s) => sum + Array.from(s).length, 0);
  const curRunes = Array.from(sentences[chunkIndex] ?? '');
  const isLast = chunkIndex >= sentences.length - 1;
  let take = Math.round(curRunes.length * chunkRatio);
  if (priorRunes === 0) {
    take = Math.max(2, take);
  }
  if (isLast && curRunes.length > 2 && take >= curRunes.length) {
    take = curRunes.length - 1;
  }
  take = Math.max(0, Math.min(curRunes.length, take));
  const curPart = curRunes.slice(0, take).join('');
  const combined = joinSpokenPieces(curPart ? [...priorPieces, curPart] : priorPieces);
  return {
    text: combined,
    takenRunes: priorRunes + take,
    totalRunes,
  };
}

/**
 * Computes the actually heard prefix (with trailing "…") for a Say bubble interrupted mid-playback.
 * Avoids truncating essentially completed bubbles (>=96% of final chunk) and maps bilingual spoken
 * progress proportionally (or sentence-aligned when sentence counts match) onto written body text.
 */
export function computeInterruptedSayPrefix(
  bodyText: string,
  spokenText: string | undefined,
  sentences: readonly string[],
  chunkIndex: number,
  chunkRatio: number,
): InterruptedSayPrefix {
  const cleanBody = bodyText.trim();
  const cleanSpoken = spokenText?.trim() || '';
  const hasDistinctSpoken = Boolean(cleanSpoken && cleanSpoken !== cleanBody);
  const clampedRatio = Number.isFinite(chunkRatio) ? Math.max(0, Math.min(1, chunkRatio)) : 0.35;

  if (!cleanBody || sentences.length === 0) {
    return {
      heardBody: cleanBody,
      ...(hasDistinctSpoken ? { heardSpoken: cleanSpoken } : {}),
      wasTruncated: false,
    };
  }

  const idx = Math.max(0, Math.min(sentences.length - 1, Math.floor(chunkIndex)));
  if (idx === 0 && clampedRatio <= 0) {
    return {
      heardBody: cleanBody,
      ...(hasDistinctSpoken ? { heardSpoken: cleanSpoken } : {}),
      wasTruncated: false,
    };
  }
  if (idx >= sentences.length - 1 && clampedRatio >= 0.96) {
    return {
      heardBody: cleanBody,
      ...(hasDistinctSpoken ? { heardSpoken: cleanSpoken } : {}),
      wasTruncated: false,
    };
  }

  const spokenSlice = sliceSentencePrefix(sentences, idx, clampedRatio);
  const bodyClean = stripSpeakableMarkdown(cleanBody) || cleanBody;

  if (!hasDistinctSpoken) {
    const base = trimTrailingPartialPunct(spokenSlice.text) || Array.from(bodyClean).slice(0, 2).join('');
    return {
      heardBody: `${base}…`,
      wasTruncated: true,
    };
  }

  const spokenBase =
    trimTrailingPartialPunct(spokenSlice.text) || Array.from(cleanSpoken).slice(0, 2).join('');
  const heardSpoken = `${spokenBase}…`;

  const bodySentences = splitSpokenSentences(bodyClean);
  let bodyPrefixRaw = '';
  if (bodySentences.length === sentences.length && bodySentences.length > 0) {
    bodyPrefixRaw = sliceSentencePrefix(bodySentences, idx, clampedRatio).text;
  } else {
    const overallRatio =
      spokenSlice.totalRunes > 0
        ? Math.max(0, Math.min(1, spokenSlice.takenRunes / spokenSlice.totalRunes))
        : clampedRatio;
    const bodyRunes = Array.from(bodyClean);
    let takeBody = Math.max(2, Math.round(bodyRunes.length * overallRatio));
    if (bodyRunes.length > 2 && takeBody >= bodyRunes.length) {
      takeBody = bodyRunes.length - 1;
    }
    bodyPrefixRaw = bodyRunes.slice(0, Math.min(bodyRunes.length, takeBody)).join('');
  }
  const bodyBase =
    trimTrailingPartialPunct(bodyPrefixRaw) || Array.from(bodyClean).slice(0, 2).join('');
  return {
    heardBody: `${bodyBase}…`,
    heardSpoken,
    wasTruncated: true,
  };
}

/**
 * Classifies transcribed voice input in Voice Mode:
 * - Control phrases ("停", "别说了", "stop", etc.) stop active TTS without dispatching a turn.
 * - In hands-free VAD mode, short coughs / single-syllable misfires (< 4 CJK chars AND < 3 English words)
 *   are silently dropped so ambient noise does not trigger accidental turns.
 * - In PTT mode (explicit Spacebar hold), any non-control non-empty utterance is sent.
 */
export function classifyVoiceUtterance(raw: string, mode: VoiceCallInputMode): VoiceUtteranceClassification {
  const text = raw.trim();
  if (!text) return { action: 'ignore', text: '' };

  const normControl = text
    .toLowerCase()
    .replace(/^[.,!?;:~，。！？；：、\s]+|[.,!?;:~，。！？；：、\s]+$/g, '')
    .replace(/\s+/g, ' ');
  if (STOP_TTS_EXACT.has(normControl)) {
    return { action: 'stop_tts', text };
  }

  if (mode === 'vad') {
    const cjkCount = (text.match(CJK_KANA_RE) ?? []).length;
    const enWords = (text.match(LATIN_WORD_RE) ?? []).length;
    if (cjkCount < 4 && enWords < 3) {
      return { action: 'ignore', text: '' };
    }
  }

  return { action: 'send', text };
}

/** Reports whether Hub /api/audio/speech has an active external TTS endpoint (explicit or external same-origin). */
export function canUseExternalTts(vs: VoiceSettingsView | null | undefined): boolean {
  if (!vs || !vs.ttsEnabled) return false;
  if (vs.ttsEndpointUrl?.trim()) return true;
  return vs.provider === 'external' && Boolean(vs.endpointUrl?.trim());
}

/** Selects the speech synthesis locale for browser speechSynthesis fallback. */
export function detectSpeechLang(
  text: string,
  fallbackLocale: OrbitLocale = 'zh-CN',
  configuredSpokenLang?: string,
): string {
  if (configuredSpokenLang?.trim()) return configuredSpokenLang.trim();
  if (JAPANESE_KANA_RE.test(text)) return 'ja-JP';
  if (CJK_IDEOGRAPH_RE.test(text)) return 'zh-CN';
  if (/[A-Za-z]/.test(text) && !CJK_IDEOGRAPH_RE.test(text)) return 'en-US';
  return fallbackLocale;
}

/** Shared polish eligibility check used by both dictation and full-duplex Voice Mode. */
export function shouldRunVoicePolish(vs: VoiceSettingsView | null | undefined, previewMode: boolean): boolean {
  if (!vs?.polishEnabled) return false;
  if (previewMode) return true;
  return Boolean(vs.polishEndpointUrl?.trim() || vs.endpointUrl?.trim());
}

export function estimateChunkDurationMs(sentence: string): number {
  const cjk = (sentence.match(CJK_KANA_RE) ?? []).length;
  const nonCjk = Math.max(0, sentence.length - cjk);
  return Math.max(700, cjk * 190 + nonCjk * 70);
}
