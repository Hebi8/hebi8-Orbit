import { apiCredentials, isDesktopShell } from './api';
import { isPreview } from '../preview/mode';
import type { OrbitLocale } from '../store/useWorkbenchStore';

export interface DesktopSpeechStatus {
  available: boolean;
  engine?: string;
  supportsContextualStrings?: boolean;
  platform?: string;
}

export type DesktopSpeechEvent =
  | { type: 'listening'; engine?: string }
  | { type: 'transcript'; text: string; isFinal: boolean }
  | { type: 'level'; rms: number }
  | { type: 'fallback'; engine?: string; reason?: string }
  | { type: 'error'; code: string; message?: string }
  | { type: 'ended' };

export interface DesktopSpeechStartOptions {
  locale: OrbitLocale;
  contextualStrings?: string[];
  onEvent: (ev: DesktopSpeechEvent) => void;
  signal?: AbortSignal;
  fetchImpl?: typeof fetch;
}

export interface DesktopSpeechSessionHandle {
  sessionId: string;
  stop: () => Promise<void>;
  cancel: () => Promise<void>;
}

let cachedStatusPromise: Promise<DesktopSpeechStatus> | null = null;

export function resetDesktopSpeechStatusCache(): void {
  cachedStatusPromise = null;
}

/**
 * Returns true ONLY when running inside the `h8o-client` desktop shell / loopback gateway
 * outside `?preview=1`. Regular browsers hitting a local `127.0.0.1` Hub MUST return false
 * so they never probe `/api/local-speech/status` and hit 404.
 */
export function hasDesktopLoopbackGateway(): boolean {
  if (isPreview) return false;
  if (typeof document !== 'undefined') {
    if (
      document.querySelector('meta[name="orbit-desktop-loopback"]') ||
      document.querySelector('meta[name="orbit-hub-origin"]')
    ) {
      return true;
    }
  }
  return isDesktopShell();
}

export function canProbeDesktopNativeSpeech(): boolean {
  return !isPreview && hasDesktopLoopbackGateway();
}

export function probeDesktopSpeechStatus(fetchImpl?: typeof fetch): Promise<DesktopSpeechStatus> {
  if (!canProbeDesktopNativeSpeech()) {
    return Promise.resolve({ available: false });
  }
  if (!fetchImpl && cachedStatusPromise) {
    return cachedStatusPromise;
  }
  const doFetch = fetchImpl ?? fetch;
  const p = (async (): Promise<DesktopSpeechStatus> => {
    try {
      const resp = await doFetch('/api/local-speech/status', {
        method: 'GET',
        credentials: apiCredentials(),
      });
      if (!resp.ok) return { available: false };
      const data = (await resp.json()) as Partial<DesktopSpeechStatus>;
      if (!data || data.available !== true) return { available: false };
      return {
        available: true,
        engine: typeof data.engine === 'string' ? data.engine : undefined,
        supportsContextualStrings: Boolean(data.supportsContextualStrings),
        platform: typeof data.platform === 'string' ? data.platform : undefined,
      };
    } catch {
      return { available: false };
    }
  })();

  if (!fetchImpl) {
    cachedStatusPromise = p;
  }
  return p;
}

export function parseNdjsonLine(line: string): DesktopSpeechEvent | null {
  const trimmed = line.trim();
  if (!trimmed) return null;
  let raw: unknown;
  try {
    raw = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (!raw || typeof raw !== 'object') return null;
  const obj = raw as Record<string, unknown>;
  switch (obj.type) {
    case 'listening':
      return {
        type: 'listening',
        engine: typeof obj.engine === 'string' ? obj.engine : undefined,
      };
    case 'transcript':
      return {
        type: 'transcript',
        text: typeof obj.text === 'string' ? obj.text : '',
        isFinal: Boolean(obj.isFinal),
      };
    case 'level':
      return {
        type: 'level',
        rms: typeof obj.rms === 'number' && Number.isFinite(obj.rms) ? obj.rms : 0,
      };
    case 'fallback':
      return {
        type: 'fallback',
        engine: typeof obj.engine === 'string' ? obj.engine : undefined,
        reason: typeof obj.reason === 'string' ? obj.reason : undefined,
      };
    case 'error':
      return {
        type: 'error',
        code: typeof obj.code === 'string' && obj.code.trim() ? obj.code.trim() : 'native-error',
        message: typeof obj.message === 'string' ? obj.message : undefined,
      };
    case 'ended':
      return { type: 'ended' };
    default:
      return null;
  }
}

/** Incrementally decodes an `application/x-ndjson` ReadableStream across arbitrary UTF-8 chunk boundaries. */
export async function parseNdjsonStream(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  onEvent: (ev: DesktopSpeechEvent) => void,
): Promise<void> {
  const decoder = new TextDecoder('utf-8');
  let carry = '';
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      carry += decoder.decode(value, { stream: true });
      let nl = carry.indexOf('\n');
      while (nl >= 0) {
        const line = carry.slice(0, nl);
        carry = carry.slice(nl + 1);
        const ev = parseNdjsonLine(line);
        if (ev) onEvent(ev);
        nl = carry.indexOf('\n');
      }
    }
    carry += decoder.decode();
    if (carry.trim()) {
      const ev = parseNdjsonLine(carry);
      if (ev) onEvent(ev);
    }
  } finally {
    try {
      reader.releaseLock();
    } catch {
      // ignore already released reader
    }
  }
}

function makeSpeechSessionId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `sp_${crypto.randomUUID()}`;
  }
  return `sp_${Date.now()}_${Math.random().toString(36).slice(2, 10)}`;
}

/**
 * Starts a streaming desktop native speech recognition session against `/api/local-speech/start`.
 * Calls `onEvent` for each parsed NDJSON frame and emits a synthetic `ended` event when the stream closes.
 */
export async function startDesktopNativeSpeech(
  opts: DesktopSpeechStartOptions,
): Promise<DesktopSpeechSessionHandle> {
  const doFetch = opts.fetchImpl ?? fetch;
  const sessionId = makeSpeechSessionId();
  const controller = new AbortController();

  const postControl = async (path: '/api/local-speech/stop' | '/api/local-speech/cancel') => {
    try {
      await doFetch(path, {
        method: 'POST',
        credentials: apiCredentials(),
        headers: {
          'Content-Type': 'application/json',
          'X-Orbit-Request': '1',
        },
        body: JSON.stringify({ sessionId }),
      });
    } catch {
      // ignore transport errors during stop/cancel
    }
  };

  const onExternalAbort = () => {
    controller.abort();
    void postControl('/api/local-speech/cancel');
  };
  if (opts.signal) {
    if (opts.signal.aborted) {
      controller.abort();
    } else {
      opts.signal.addEventListener('abort', onExternalAbort, { once: true });
    }
  }

  let resp: Response;
  try {
    resp = await doFetch('/api/local-speech/start', {
      method: 'POST',
      credentials: apiCredentials(),
      headers: {
        'Content-Type': 'application/json',
        'X-Orbit-Request': '1',
      },
      body: JSON.stringify({
        sessionId,
        locale: opts.locale,
        contextualStrings: opts.contextualStrings ?? [],
      }),
      signal: controller.signal,
    });
  } catch (err) {
    opts.signal?.removeEventListener('abort', onExternalAbort);
    throw err;
  }

  if (!resp.ok || !resp.body) {
    opts.signal?.removeEventListener('abort', onExternalAbort);
    throw new Error(`local speech start failed (HTTP ${resp.status})`);
  }

  let ended = false;
  const emitEnded = () => {
    if (ended) return;
    ended = true;
    opts.signal?.removeEventListener('abort', onExternalAbort);
    opts.onEvent({ type: 'ended' });
  };

  const reader = resp.body.getReader();
  const streamDone = parseNdjsonStream(reader, (ev) => {
    if (ev.type === 'ended') {
      emitEnded();
      return;
    }
    opts.onEvent(ev);
  })
    .catch((err: unknown) => {
      if (!controller.signal.aborted && !ended) {
        opts.onEvent({
          type: 'error',
          code: 'stream-error',
          message: err instanceof Error ? err.message : String(err),
        });
      }
    })
    .finally(() => {
      emitEnded();
    });

  return {
    sessionId,
    stop: async () => {
      await postControl('/api/local-speech/stop');
      await Promise.race([
        streamDone,
        new Promise<void>((resolve) => {
          setTimeout(() => {
            controller.abort();
            resolve();
          }, 1500);
        }),
      ]);
    },
    cancel: async () => {
      ended = true;
      opts.signal?.removeEventListener('abort', onExternalAbort);
      controller.abort();
      await postControl('/api/local-speech/cancel');
    },
  };
}
