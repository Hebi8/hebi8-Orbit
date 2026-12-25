/**
 * Pure TypeScript 3-stage voice DSP pipeline (zero external dependencies):
 * 1. 80 Hz RBJ 2nd-order High-Pass Filter (Q = 1/sqrt(2)) to strip desk rumble & DC offset.
 * 2. Dynamic noise-floor tracker & downward expander (up to -18 dB attenuation in silence).
 * 3. Adaptive -20 dBFS RMS auto-gain control (boost-only 0..+24 dB, slew <= 6 dB/s) + soft limiter.
 */

export interface VoiceDspFrameResult {
  output: Float32Array;
  /** Smoothed normalized 0..1 level for subtle UI metering. */
  level: number;
  /** Post-HPF frame RMS in dBFS. */
  rmsDb: number;
  /** Current AGC gain in dB (0..24). */
  gainDb: number;
  /** Current downward expander attenuation gain (linear, ~0.126..1.0). */
  expanderGain: number;
}

const MIN_DB = -96;
const TARGET_RMS_DB = -20;
const MAX_AGC_GAIN_DB = 24;
const MAX_AGC_SLEW_DB_PER_SEC = 6;
const MAX_EXPANDER_ATTEN_DB = 18;
const EXPANDER_HEADROOM_DB = 10;
const EXPANDER_SLOPE = 1.5;
const HPF_FREQ_HZ = 80;

function linearToDb(amp: number): number {
  if (amp <= 1e-5) return MIN_DB;
  return Math.max(MIN_DB, 20 * Math.log10(amp));
}

function dbToLinear(db: number): number {
  return Math.pow(10, db / 20);
}

/** Smooth soft clipper keeping normal signals transparent (<0.85) and preventing hard clipping. */
function softLimit(x: number): number {
  const knee = 0.85;
  const abs = Math.abs(x);
  if (abs <= knee) return x;
  const headroom = 1 - knee;
  const excess = (abs - knee) / headroom;
  const limited = knee + headroom * Math.tanh(excess);
  return x < 0 ? -limited : limited;
}

export function computeLinearRmsLevel(samples: Float32Array): number {
  if (samples.length === 0) return 0;
  let sumSq = 0;
  for (let i = 0; i < samples.length; i++) {
    const v = samples[i];
    sumSq += v * v;
  }
  const rms = Math.sqrt(sumSq / samples.length);
  const db = linearToDb(rms);
  // Map [-56 dBFS .. -10 dBFS] to [0 .. 1]
  const norm = (db + 56) / 46;
  return Math.max(0, Math.min(1, norm));
}

export class VoiceDspProcessor {
  readonly sampleRate: number;
  // RBJ 2nd-order HPF coefficients (Direct Form II Transposed)
  private readonly b0: number;
  private readonly b1: number;
  private readonly b2: number;
  private readonly a1: number;
  private readonly a2: number;
  private z1 = 0;
  private z2 = 0;

  // Stage 2: dynamic noise floor & downward expander state
  private noiseFloorDb = -58;
  private expanderGain = 1;

  // Stage 3: adaptive boost-only AGC state
  private agcGainDb = 0;
  private smoothedLevel = 0;

  constructor(sampleRate = 16000) {
    this.sampleRate = Number.isFinite(sampleRate) && sampleRate >= 8000 ? sampleRate : 16000;
    const w0 = (2 * Math.PI * HPF_FREQ_HZ) / this.sampleRate;
    const cosW0 = Math.cos(w0);
    const sinW0 = Math.sin(w0);
    const q = Math.SQRT1_2; // 1 / sqrt(2)
    const alpha = sinW0 / (2 * q);
    const a0 = 1 + alpha;

    this.b0 = (1 + cosW0) / 2 / a0;
    this.b1 = -(1 + cosW0) / a0;
    this.b2 = (1 + cosW0) / 2 / a0;
    this.a1 = (-2 * cosW0) / a0;
    this.a2 = (1 - alpha) / a0;
  }

  reset(): void {
    this.z1 = 0;
    this.z2 = 0;
    this.noiseFloorDb = -58;
    this.expanderGain = 1;
    this.agcGainDb = 0;
    this.smoothedLevel = 0;
  }

  process(input: Float32Array): VoiceDspFrameResult {
    const n = input.length;
    const out = new Float32Array(n);
    if (n === 0) {
      return {
        output: out,
        level: this.smoothedLevel,
        rmsDb: MIN_DB,
        gainDb: this.agcGainDb,
        expanderGain: this.expanderGain,
      };
    }

    const frameSec = n / this.sampleRate;

    // Stage 1: 80 Hz RBJ biquad high-pass filter
    let sumSq = 0;
    let z1 = this.z1;
    let z2 = this.z2;
    const { b0, b1, b2, a1, a2 } = this;
    for (let i = 0; i < n; i++) {
      const x = input[i];
      const y = b0 * x + z1;
      z1 = b1 * x - a1 * y + z2;
      z2 = b2 * x - a2 * y;
      out[i] = y;
      sumSq += y * y;
    }
    this.z1 = z1;
    this.z2 = z2;

    const rms = Math.sqrt(sumSq / n);
    const rmsDb = linearToDb(rms);

    // Stage 2: Dynamic noise floor tracking & downward expander (up to -18 dB)
    const floorAlphaDown = Math.min(1, frameSec / 0.25);
    const floorAlphaUp = Math.min(1, frameSec / 4.0);
    if (rmsDb < this.noiseFloorDb) {
      this.noiseFloorDb += (rmsDb - this.noiseFloorDb) * floorAlphaDown;
    } else if (rmsDb < this.noiseFloorDb + 6) {
      this.noiseFloorDb += (rmsDb - this.noiseFloorDb) * floorAlphaUp;
    }
    this.noiseFloorDb = Math.max(-78, Math.min(-30, this.noiseFloorDb));

    const expThresholdDb = this.noiseFloorDb + EXPANDER_HEADROOM_DB;
    let targetExpDb = 0;
    if (rmsDb < expThresholdDb) {
      const deficit = expThresholdDb - rmsDb;
      targetExpDb = -Math.min(MAX_EXPANDER_ATTEN_DB, deficit * EXPANDER_SLOPE);
    }
    const targetExpGain = dbToLinear(targetExpDb);
    const expSmooth = targetExpGain > this.expanderGain
      ? Math.min(1, frameSec / 0.015) // fast attack when voice enters
      : Math.min(1, frameSec / 0.14); // smooth release during pauses
    const startExpGain = this.expanderGain;
    this.expanderGain += (targetExpGain - this.expanderGain) * expSmooth;

    // Stage 3: Boost-only adaptive -20 dBFS RMS AGC (0..+24 dB, slew <= 6 dB/s)
    const isActiveSpeech = rmsDb > expThresholdDb && rmsDb > -56;
    const maxStepDb = MAX_AGC_SLEW_DB_PER_SEC * frameSec;
    if (isActiveSpeech) {
      const desiredGainDb = Math.max(0, Math.min(MAX_AGC_GAIN_DB, TARGET_RMS_DB - rmsDb));
      const delta = desiredGainDb - this.agcGainDb;
      const clampedDelta = Math.max(-maxStepDb, Math.min(maxStepDb, delta));
      this.agcGainDb = Math.max(0, Math.min(MAX_AGC_GAIN_DB, this.agcGainDb + clampedDelta));
    } else if (rmsDb > TARGET_RMS_DB && this.agcGainDb > 0) {
      this.agcGainDb = Math.max(0, this.agcGainDb - maxStepDb);
    }

    const startTotalGain = startExpGain * dbToLinear(this.agcGainDb);
    const endTotalGain = this.expanderGain * dbToLinear(this.agcGainDb);
    const invN = n > 1 ? 1 / (n - 1) : 0;

    let outSumSq = 0;
    for (let i = 0; i < n; i++) {
      const g = startTotalGain + (endTotalGain - startTotalGain) * (i * invN);
      const sample = softLimit(out[i] * g);
      out[i] = sample;
      outSumSq += sample * sample;
    }

    const outRmsDb = linearToDb(Math.sqrt(outSumSq / n));
    const rawLevel = Math.max(0, Math.min(1, (outRmsDb + 56) / 46));
    const levelAlpha = rawLevel > this.smoothedLevel ? 0.45 : 0.2;
    this.smoothedLevel += (rawLevel - this.smoothedLevel) * levelAlpha;

    return {
      output: out,
      level: this.smoothedLevel,
      rmsDb,
      gainDb: this.agcGainDb,
      expanderGain: this.expanderGain,
    };
  }
}

export function createVoiceDspProcessor(sampleRate = 16000): VoiceDspProcessor {
  return new VoiceDspProcessor(sampleRate);
}

/**
 * Resamples mono Float32 PCM to 16000 Hz.
 * Uses box-averaging decimation when downsampling by >= 1.5x to prevent high-frequency aliasing,
 * and linear interpolation otherwise.
 */
export function resampleTo16kHz(samples: Float32Array, fromSampleRate: number): Float32Array {
  const targetRate = 16000;
  if (samples.length === 0 || !Number.isFinite(fromSampleRate) || fromSampleRate <= 0) {
    return new Float32Array(0);
  }
  if (Math.round(fromSampleRate) === targetRate) {
    return new Float32Array(samples);
  }
  const ratio = fromSampleRate / targetRate;
  const outLength = Math.max(1, Math.round(samples.length / ratio));
  const out = new Float32Array(outLength);

  if (ratio >= 1.5) {
    for (let i = 0; i < outLength; i++) {
      const start = Math.floor(i * ratio);
      const end = Math.min(samples.length, Math.max(start + 1, Math.floor((i + 1) * ratio)));
      let acc = 0;
      for (let j = start; j < end; j++) acc += samples[j];
      out[i] = acc / (end - start);
    }
    return out;
  }

  for (let i = 0; i < outLength; i++) {
    const pos = i * ratio;
    const idx = Math.floor(pos);
    const frac = pos - idx;
    const s0 = samples[Math.min(idx, samples.length - 1)];
    const s1 = samples[Math.min(idx + 1, samples.length - 1)];
    out[i] = s0 + (s1 - s0) * frac;
  }
  return out;
}

/** Encodes 16000 Hz mono Float32 PCM into standard 16-bit little-endian RIFF/WAVE bytes. */
export function encodeWav16kMonoBytes(samples16k: Float32Array): Uint8Array {
  const sampleRate = 16000;
  const numChannels = 1;
  const bitsPerSample = 16;
  const bytesPerSample = bitsPerSample / 8;
  const dataSize = samples16k.length * bytesPerSample;
  const buffer = new ArrayBuffer(44 + dataSize);
  const view = new DataView(buffer);

  const writeAscii = (offset: number, text: string) => {
    for (let i = 0; i < text.length; i++) {
      view.setUint8(offset + i, text.charCodeAt(i));
    }
  };

  writeAscii(0, 'RIFF');
  view.setUint32(4, 36 + dataSize, true);
  writeAscii(8, 'WAVE');
  writeAscii(12, 'fmt ');
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true);
  view.setUint16(22, numChannels, true);
  view.setUint32(24, sampleRate, true);
  view.setUint32(28, sampleRate * numChannels * bytesPerSample, true);
  view.setUint16(32, numChannels * bytesPerSample, true);
  view.setUint16(34, bitsPerSample, true);
  writeAscii(36, 'data');
  view.setUint32(40, dataSize, true);

  let offset = 44;
  for (let i = 0; i < samples16k.length; i++) {
    const clamped = Math.max(-1, Math.min(1, samples16k[i]));
    const pcm = clamped < 0 ? Math.round(clamped * 0x8000) : Math.round(clamped * 0x7fff);
    view.setInt16(offset, pcm, true);
    offset += 2;
  }

  return new Uint8Array(buffer);
}

export function encodeWav16kMonoBlob(samples16k: Float32Array): Blob {
  const bytes = encodeWav16kMonoBytes(samples16k);
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);
  return new Blob([copy.buffer], { type: 'audio/wav' });
}
