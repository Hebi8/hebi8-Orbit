import {
  computeLinearRmsLevel,
  createVoiceDspProcessor,
  encodeWav16kMonoBlob,
  resampleTo16kHz,
  type VoiceDspProcessor,
} from './voiceDsp';

export interface RecordedAudioClip {
  blob: Blob;
  durationMs: number;
  usedBareFallback: boolean;
  sampleCount: number;
}

export interface AudioRecorderCallbacks {
  onLevel?: (level: number) => void;
  onBareFallback?: () => void;
  onError?: (code: string, message: string) => void;
}

export interface PcmCaptureCallbacks extends AudioRecorderCallbacks {
  /** Invoked for each captured mono PCM frame at `sampleRate` (post-DSP when bare fallback is active). */
  onFrame: (samples: Float32Array, sampleRate: number, level: number) => void;
  /** Invoked when the capture stream resets (e.g. watchdog reopens with bare mic constraints). */
  onReset?: () => void;
}

export interface AudioRecorderOptions {
  /** Guard duration before declaring VoiceProcessingIO / Bluetooth mic frozen (default 1500 ms). */
  watchdogMs?: number;
  /** ScriptProcessorNode fallback buffer size when AudioWorklet is unavailable (default 4096). */
  scriptBufferSize?: number;
  /** Optional external AbortSignal to abort an in-flight start/init cleanly. */
  signal?: AbortSignal;
  /** Optional injectable getUserMedia for deterministic unit testing. */
  getUserMedia?: (constraints: MediaStreamConstraints) => Promise<MediaStream>;
  /** Optional injectable AudioContext factory for deterministic unit testing. */
  createAudioContext?: () => AudioContext;
}

export interface PcmCaptureHandle {
  stop: () => Promise<void>;
  cancel: () => void;
  getSampleRate: () => number;
  getAudioContext: () => AudioContext | null;
  isUsedBareFallback: () => boolean;
}

export interface AudioRecorderHandle {
  stop: () => Promise<RecordedAudioClip>;
  cancel: () => void;
  isUsedBareFallback: () => boolean;
}

const ZERO_PEAK_EPSILON = 1e-6;
const DEFAULT_WATCHDOG_MS = 1500;

export function hasAudioRecorderSupport(): boolean {
  if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) return false;
  if (typeof window === 'undefined') return false;
  const w = window as unknown as { AudioContext?: typeof AudioContext; webkitAudioContext?: typeof AudioContext };
  return Boolean(w.AudioContext ?? w.webkitAudioContext);
}

export function concatFloat32(chunks: readonly Float32Array[]): Float32Array {
  let total = 0;
  for (const c of chunks) total += c.length;
  const out = new Float32Array(total);
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.length;
  }
  return out;
}

function stopStreamTracks(s: MediaStream | null | undefined): void {
  if (!s) return;
  for (const track of s.getTracks()) {
    try {
      track.stop();
    } catch {
      // ignore track stop errors
    }
  }
}

function closeAudioContext(ctx: AudioContext | null | undefined): void {
  if (!ctx) return;
  try {
    void ctx.close();
  } catch {
    // ignore close errors
  }
}

function awaitWithAbort<T>(
  promise: Promise<T>,
  signal: AbortSignal,
): Promise<{ aborted: true } | { aborted: false; value: T }> {
  if (signal.aborted) {
    promise.catch(() => {});
    return Promise.resolve({ aborted: true });
  }
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      cleanup();
      promise.catch(() => {});
      resolve({ aborted: true });
    };
    const cleanup = () => {
      signal.removeEventListener('abort', onAbort);
    };
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then(
      (value) => {
        if (signal.aborted) return;
        cleanup();
        resolve({ aborted: false, value });
      },
      (err) => {
        if (signal.aborted) return;
        cleanup();
        reject(err);
      },
    );
  });
}

const WORKLET_PROCESSOR_SOURCE = `
class OrbitVoiceCaptureProcessor extends AudioWorkletProcessor {
  process(inputs) {
    const input = inputs && inputs[0];
    if (input && input[0] && input[0].length > 0) {
      const copy = new Float32Array(input[0].length);
      copy.set(input[0]);
      this.port.postMessage(copy, [copy.buffer]);
    }
    return true;
  }
}
registerProcessor('orbit-voice-capture', OrbitVoiceCaptureProcessor);
`;

function maxAbsSample(buf: Float32Array): number {
  let peak = 0;
  for (let i = 0; i < buf.length; i++) {
    const a = Math.abs(buf[i]);
    if (a > peak) peak = a;
  }
  return peak;
}

function defaultGetUserMedia(constraints: MediaStreamConstraints): Promise<MediaStream> {
  if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
    return Promise.reject(new Error('当前环境不支持麦克风录音'));
  }
  return navigator.mediaDevices.getUserMedia(constraints);
}

function defaultCreateAudioContext(): AudioContext {
  const w = window as unknown as { AudioContext?: typeof AudioContext; webkitAudioContext?: typeof AudioContext };
  const Ctor = w.AudioContext ?? w.webkitAudioContext;
  if (!Ctor) throw new Error('当前浏览器不支持 AudioContext');
  return new Ctor();
}

/**
 * Shared streaming WebAudio PCM capture pipeline with a 1.5s frozen-stream watchdog.
 * Used by both push-to-record dictation (`startAudioRecorder`) and full-duplex Voice Mode (`voiceCall`).
 * If the initial managed stream delivers 0 frames or all-zero peaks (< 1e-6) within `watchdogMs`,
 * it transparently re-opens once with bare microphone constraints and applies `voiceDsp`.
 */
export async function startPcmCaptureStream(
  callbacks: PcmCaptureCallbacks,
  options: AudioRecorderOptions = {},
): Promise<PcmCaptureHandle> {
  const watchdogMs = options.watchdogMs ?? DEFAULT_WATCHDOG_MS;
  const scriptBufferSize = options.scriptBufferSize ?? 4096;
  const getUserMedia = options.getUserMedia ?? defaultGetUserMedia;
  const createAudioContext = options.createAudioContext ?? defaultCreateAudioContext;

  let closed = false;
  let usedBareFallback = false;
  let capturedSampleRate = 16000;
  let frameCount = 0;
  let maxPeak = 0;
  let dsp: VoiceDspProcessor | null = null;

  let pipelineGen = 0;
  let pipelineAbort: AbortController | null = null;
  let stream: MediaStream | null = null;
  let audioCtx: AudioContext | null = null;
  let sourceNode: MediaStreamAudioSourceNode | null = null;
  let workletNode: AudioWorkletNode | null = null;
  let scriptNode: ScriptProcessorNode | null = null;
  let muteGain: GainNode | null = null;
  let workletUrl: string | null = null;
  let watchdogTimer: ReturnType<typeof setTimeout> | null = null;
  let reopenInFlight: Promise<void> | null = null;

  const clearWatchdog = () => {
    if (watchdogTimer !== null) {
      clearTimeout(watchdogTimer);
      watchdogTimer = null;
    }
  };

  const teardownGraph = () => {
    clearWatchdog();
    if (pipelineAbort) {
      const ctrl = pipelineAbort;
      pipelineAbort = null;
      ctrl.abort();
    }
    if (workletNode) {
      try {
        workletNode.port.onmessage = null;
        workletNode.disconnect();
      } catch {
        // ignore disconnect errors
      }
      workletNode = null;
    }
    if (scriptNode) {
      try {
        scriptNode.onaudioprocess = null;
        scriptNode.disconnect();
      } catch {
        // ignore disconnect errors
      }
      scriptNode = null;
    }
    if (sourceNode) {
      try {
        sourceNode.disconnect();
      } catch {
        // ignore disconnect errors
      }
      sourceNode = null;
    }
    if (muteGain) {
      try {
        muteGain.disconnect();
      } catch {
        // ignore disconnect errors
      }
      muteGain = null;
    }
    if (stream) {
      stopStreamTracks(stream);
      stream = null;
    }
    if (audioCtx) {
      const ctxToClose = audioCtx;
      audioCtx = null;
      closeAudioContext(ctxToClose);
    }
    if (workletUrl) {
      try {
        URL.revokeObjectURL(workletUrl);
      } catch {
        // ignore revoke errors
      }
      workletUrl = null;
    }
  };

  const onExternalAbort = () => {
    closed = true;
    pipelineGen += 1;
    teardownGraph();
  };
  const detachExternalSignal = () => {
    options.signal?.removeEventListener('abort', onExternalAbort);
  };
  if (options.signal) {
    if (options.signal.aborted) {
      closed = true;
    } else {
      options.signal.addEventListener('abort', onExternalAbort, { once: true });
    }
  }

  const handlePcmFrame = (rawFrame: Float32Array) => {
    if (closed || rawFrame.length === 0) return;
    frameCount += 1;
    const peak = maxAbsSample(rawFrame);
    if (peak > maxPeak) maxPeak = peak;

    if (usedBareFallback && dsp) {
      const processed = dsp.process(rawFrame);
      callbacks.onLevel?.(processed.level);
      callbacks.onFrame(processed.output, capturedSampleRate, processed.level);
    } else {
      const copy = new Float32Array(rawFrame.length);
      copy.set(rawFrame);
      const level = computeLinearRmsLevel(copy);
      callbacks.onLevel?.(level);
      callbacks.onFrame(copy, capturedSampleRate, level);
    }
  };

  const openPipeline = async (bare: boolean): Promise<void> => {
    if (closed) return;
    const myGen = ++pipelineGen;
    const abortCtrl = new AbortController();
    pipelineAbort = abortCtrl;
    const isStale = () => closed || pipelineGen !== myGen || abortCtrl.signal.aborted;

    const constraints: MediaStreamConstraints = bare
      ? {
          audio: {
            echoCancellation: false,
            noiseSuppression: false,
            autoGainControl: false,
          },
        }
      : {
          audio: {
            channelCount: 1,
            echoCancellation: true,
            noiseSuppression: true,
            autoGainControl: true,
          },
        };

    const gumPromise = getUserMedia(constraints);
    const gumRes = await awaitWithAbort(gumPromise, abortCtrl.signal);
    if (gumRes.aborted || isStale()) {
      if (!gumRes.aborted) {
        stopStreamTracks(gumRes.value);
      } else {
        gumPromise.then(stopStreamTracks, () => {});
      }
      return;
    }
    const nextStream = gumRes.value;

    // Claim stream immediately so any subsequent init failure, timeout, or cancel stops all tracks.
    stream = nextStream;
    usedBareFallback = bare;
    frameCount = 0;
    maxPeak = 0;
    dsp = null;
    callbacks.onReset?.();

    // Arm watchdog right after stream acquisition so hangs in resume() or addModule()
    // are recovered within watchdogMs identically to silent/zero-frame streams.
    clearWatchdog();
    watchdogTimer = setTimeout(() => {
      if (isStale()) return;
      if (frameCount > 0 && maxPeak >= ZERO_PEAK_EPSILON) return;

      if (!bare) {
        teardownGraph();
        reopenInFlight = openPipeline(true)
          .then(() => {
            if (!closed) callbacks.onBareFallback?.();
          })
          .catch(() => {
            if (closed) return;
            closed = true;
            teardownGraph();
            callbacks.onError?.('audio-capture', '未检测到麦克风音频输入，请检查系统麦克风权限或输入设备');
          });
        return;
      }

      closed = true;
      teardownGraph();
      callbacks.onError?.('audio-capture', '未检测到麦克风音频输入，请检查系统麦克风权限或输入设备');
    }, watchdogMs);

    try {
      const nextCtx = createAudioContext();
      audioCtx = nextCtx;
      if (isStale()) {
        if (pipelineGen === myGen) teardownGraph();
        else closeAudioContext(nextCtx);
        return;
      }

      if (nextCtx.state === 'suspended' && typeof nextCtx.resume === 'function') {
        try {
          const resumeRes = await awaitWithAbort(nextCtx.resume(), abortCtrl.signal);
          if (resumeRes.aborted || isStale()) {
            if (!bare && !closed && reopenInFlight) {
              await reopenInFlight;
            }
            return;
          }
        } catch {
          if (isStale()) {
            if (!bare && !closed && reopenInFlight) {
              await reopenInFlight;
            }
            return;
          }
        }
      }

      capturedSampleRate = nextCtx.sampleRate || 16000;
      dsp = bare ? createVoiceDspProcessor(capturedSampleRate) : null;

      sourceNode = nextCtx.createMediaStreamSource(nextStream);
      muteGain = nextCtx.createGain();
      muteGain.gain.value = 0;
      muteGain.connect(nextCtx.destination);

      let attachedWorklet = false;
      if (
        typeof AudioWorkletNode !== 'undefined' &&
        nextCtx.audioWorklet &&
        typeof nextCtx.audioWorklet.addModule === 'function' &&
        typeof URL !== 'undefined' &&
        typeof URL.createObjectURL === 'function'
      ) {
        try {
          workletUrl = URL.createObjectURL(
            new Blob([WORKLET_PROCESSOR_SOURCE], { type: 'application/javascript' }),
          );
          const modRes = await awaitWithAbort(nextCtx.audioWorklet.addModule(workletUrl), abortCtrl.signal);
          if (modRes.aborted || isStale()) {
            if (!bare && !closed && reopenInFlight) {
              await reopenInFlight;
            }
            return;
          }
          const node = new AudioWorkletNode(nextCtx, 'orbit-voice-capture', {
            numberOfInputs: 1,
            numberOfOutputs: 1,
            channelCount: 1,
          });
          node.port.onmessage = (ev: MessageEvent) => {
            if (ev.data instanceof Float32Array) {
              handlePcmFrame(ev.data);
            }
          };
          sourceNode.connect(node);
          node.connect(muteGain);
          workletNode = node;
          attachedWorklet = true;
        } catch {
          if (isStale()) {
            if (!bare && !closed && reopenInFlight) {
              await reopenInFlight;
            }
            return;
          }
          if (workletUrl) {
            try {
              URL.revokeObjectURL(workletUrl);
            } catch {
              // ignore
            }
            workletUrl = null;
          }
        }
      }

      if (!attachedWorklet) {
        if (typeof nextCtx.createScriptProcessor !== 'function') {
          throw new Error('当前浏览器不支持音频采集节点');
        }
        const sp = nextCtx.createScriptProcessor(scriptBufferSize, 1, 1);
        sp.onaudioprocess = (ev: AudioProcessingEvent) => {
          const ch = ev.inputBuffer?.getChannelData?.(0);
          if (ch) handlePcmFrame(ch);
        };
        sourceNode.connect(sp);
        sp.connect(muteGain);
        scriptNode = sp;
      }
    } catch (err) {
      if (pipelineGen === myGen) {
        teardownGraph();
      }
      throw err;
    }
  };

  try {
    await openPipeline(false);
  } catch (err) {
    detachExternalSignal();
    throw err;
  }

  return {
    stop: async () => {
      detachExternalSignal();
      if (closed) return;
      closed = true;
      pipelineGen += 1;
      teardownGraph();
      if (reopenInFlight) {
        try {
          await reopenInFlight;
        } catch {
          // ignore cancelled reopen error
        }
      }
    },
    cancel: () => {
      detachExternalSignal();
      closed = true;
      pipelineGen += 1;
      teardownGraph();
    },
    getSampleRate: () => capturedSampleRate,
    getAudioContext: () => audioCtx,
    isUsedBareFallback: () => usedBareFallback,
  };
}

/**
 * Unified 16 kHz mono 16-bit PCM WAV microphone recorder built on `startPcmCaptureStream`.
 */
export async function startAudioRecorder(
  callbacks: AudioRecorderCallbacks = {},
  options: AudioRecorderOptions = {},
): Promise<AudioRecorderHandle> {
  let closed = false;
  let chunks: Float32Array[] = [];
  let startedAt = Date.now();

  const handle = await startPcmCaptureStream(
    {
      onLevel: callbacks.onLevel,
      onBareFallback: callbacks.onBareFallback,
      onError: (code, msg) => {
        closed = true;
        chunks = [];
        callbacks.onError?.(code, msg);
      },
      onReset: () => {
        chunks = [];
        startedAt = Date.now();
      },
      onFrame: (samples) => {
        if (!closed) chunks.push(samples);
      },
    },
    options,
  );

  return {
    stop: async () => {
      if (closed) {
        return {
          blob: encodeWav16kMonoBlob(new Float32Array(0)),
          durationMs: 0,
          usedBareFallback: handle.isUsedBareFallback(),
          sampleCount: 0,
        };
      }
      closed = true;
      const sampleRate = handle.getSampleRate();
      const elapsedMs = Math.max(0, Date.now() - startedAt);
      const capturedChunks = chunks;
      chunks = [];
      await handle.stop();

      const merged = concatFloat32(capturedChunks);
      const resampled = resampleTo16kHz(merged, sampleRate);
      const durationMs = resampled.length > 0 ? Math.round((resampled.length / 16000) * 1000) : elapsedMs;
      return {
        blob: encodeWav16kMonoBlob(resampled),
        durationMs,
        usedBareFallback: handle.isUsedBareFallback(),
        sampleCount: resampled.length,
      };
    },
    cancel: () => {
      closed = true;
      chunks = [];
      handle.cancel();
    },
    isUsedBareFallback: () => handle.isUsedBareFallback(),
  };
}
