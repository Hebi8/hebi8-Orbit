const TARGET_SR = 16000;
const FRAME_N = 256;
const HOP_N = 128;
const SUB_N = 64;
const RING_SUBS = 16;

const BAND_S0 = new Int32Array([1, 4, 9, 18, 35, 65]);
const BAND_S1 = new Int32Array([4, 9, 18, 35, 65, 128]);

export interface PersonalPreVadModel {
  schema: 'orbit-personal-vad-v2';
  weight_bytes: 200;
  sample_rate: 16000;
  frame_size: 256;
  hop_size: 128;
  hpf90_s1: readonly number[];
  hpf90_s2: readonly number[];
  mu13: readonly number[];
  inv_std13: readonly number[];
  w21: readonly number[];
  b: number;
  thr_idle: number;
  thr_tts: number;
}

export const UNIVERSAL_PERSONAL_PRE_VAD_MODEL: PersonalPreVadModel = {
  schema: 'orbit-personal-vad-v2',
  weight_bytes: 200,
  sample_rate: 16000,
  frame_size: 256,
  hop_size: 128,
  hpf90_s1: [
    0.9680838584899902,
    -1.9361677169799805,
    0.9680838584899902,
    -1.9355629682540894,
    0.9367725253105164,
  ],
  hpf90_s2: [
    0.9863499999046326,
    -1.9726999998092651,
    0.9863499999046326,
    -1.9720838069915771,
    0.9733161330223083,
  ],
  mu13: [
    0.7578959465026855,
    0.5605196356773376,
    0.5214558243751526,
    0.6253824234008789,
    0.7823258638381958,
    0.0,
    -3.815063238143921,
    -1.3766223192214966,
    -3.819456100463867,
    -3.554851770401001,
    -3.580275297164917,
    -4.174191474914551,
    3.2256011962890625,
  ],
  inv_std13: [
    1.3847302198410034,
    3.2250611782073975,
    4.763975620269775,
    3.017814874649048,
    5.919519901275635,
    6.103174686431885,
    0.4327549636363983,
    0.6872707605361938,
    0.5276226997375488,
    0.5464774370193481,
    0.4901931881904602,
    0.536710798740387,
    0.3945631682872772,
  ],
  w21: [
    0.15567001700401306,
    0.38861462473869324,
    0.15728119015693665,
    0.03999999910593033,
    0.03999999910593033,
    -0.008853980340063572,
    -0.004954968579113483,
    -0.14937417209148407,
    0.02100398950278759,
    -0.04599868878722191,
    0.09726829081773758,
    -0.21924646198749542,
    -0.31479206681251526,
    -0.006366146262735128,
    0.0,
    0.0,
    0.0,
    0.0,
    -0.15833252668380737,
    0.0,
    -0.16026875376701355,
  ],
  b: -0.2529795511196887,
  thr_idle: 0.165,
  thr_tts: 0.175,
};

function isFiniteNumberArray(value: unknown, expectedLength: number): value is number[] {
  if (!Array.isArray(value) || value.length !== expectedLength) return false;
  for (let i = 0; i < expectedLength; i++) {
    if (typeof value[i] !== 'number' || !Number.isFinite(value[i])) return false;
  }
  return true;
}

export function validatePersonalPreVadModel(raw: unknown): PersonalPreVadModel | null {
  if (!raw || typeof raw !== 'object') return null;
  const m = raw as Record<string, unknown>;
  if (
    m.schema !== 'orbit-personal-vad-v2' ||
    m.weight_bytes !== 200 ||
    m.sample_rate !== 16000 ||
    m.frame_size !== 256 ||
    m.hop_size !== 128
  ) {
    return null;
  }
  if (
    !isFiniteNumberArray(m.hpf90_s1, 5) ||
    !isFiniteNumberArray(m.hpf90_s2, 5) ||
    !isFiniteNumberArray(m.mu13, 13) ||
    !isFiniteNumberArray(m.inv_std13, 13) ||
    !isFiniteNumberArray(m.w21, 21)
  ) {
    return null;
  }
  if (
    typeof m.b !== 'number' || !Number.isFinite(m.b) ||
    typeof m.thr_idle !== 'number' || !Number.isFinite(m.thr_idle) ||
    typeof m.thr_tts !== 'number' || !Number.isFinite(m.thr_tts)
  ) {
    return null;
  }
  if (m.thr_idle < -0.5 || m.thr_idle > 1.0 || m.thr_tts < -0.5 || m.thr_tts > 1.0) {
    return null;
  }
  return m as unknown as PersonalPreVadModel;
}

function makeBiquadLpfCoeffs(fcHz: number, srHz: number, q: number): Float32Array {
  const w0 = (2.0 * Math.PI * fcHz) / srHz;
  const cw = Math.cos(w0);
  const sw = Math.sin(w0);
  const alpha = sw / (2.0 * q);
  const a0 = 1.0 + alpha;
  const b0 = ((1.0 - cw) * 0.5) / a0;
  const b1 = (1.0 - cw) / a0;
  const b2 = ((1.0 - cw) * 0.5) / a0;
  const a1 = (-2.0 * cw) / a0;
  const a2 = (1.0 - alpha) / a0;
  return new Float32Array([b0, b1, b2, a1, a2]);
}

/**
 * Zero-allocation multi-rate streaming voice/barge-in pre-stage (`orbit-personal-vad-v2`, 200 Bytes).
 */
export class PersonalPreVadProcessor {
  hwSr: number;
  private ratio: number;
  private isDownsample: boolean;
  private isPassthrough: boolean;

  private aaS1: Float32Array;
  private aaS2: Float32Array;
  private readonly hpS1: Float32Array;
  private readonly hpS2: Float32Array;

  private readonly mu13: Float32Array;
  private readonly invStd13: Float32Array;
  private readonly w21: Float32Array;
  private readonly bias: number;
  private readonly thrIdle: number;
  private readonly thrTts: number;

  private readonly hann = new Float32Array(FRAME_N);
  private readonly bitRev = new Uint16Array(FRAME_N);
  private readonly cosTbl = new Float32Array(FRAME_N / 2);
  private readonly sinTbl = new Float32Array(FRAME_N / 2);

  private readonly fftRe = new Float32Array(FRAME_N);
  private readonly fftIm = new Float32Array(FRAME_N);
  private readonly power = new Float64Array(129);
  private readonly hopBuf = new Float32Array(HOP_N);
  private readonly filteredHop = new Float32Array(HOP_N);
  private readonly frameBuf = new Float32Array(FRAME_N);
  private readonly eRing = new Float32Array(RING_SUBS);
  private readonly cNorm = new Float64Array(RING_SUBS);
  private readonly core13 = new Float32Array(13);
  private readonly z13 = new Float32Array(13);

  private aaZ1a = 0.0;
  private aaZ2a = 0.0;
  private aaZ1b = 0.0;
  private aaZ2b = 0.0;
  private hpZ1a = 0.0;
  private hpZ2a = 0.0;
  private hpZ1b = 0.0;
  private hpZ2b = 0.0;
  private resamplePhase = 0.0;
  private prevHwSample = 0.0;
  private hasPrevHw = false;
  hopFill = 0;

  private ringIdx = 0;
  totalSamples16k = 0;
  warmHops = 0;

  private floorSeeded = false;
  private idleFloorDb = -52.0;
  private ttsFloorDb = -46.0;
  private wasTts = false;

  private emaScore = -0.8;
  private onsetCnt = 0;
  private quietCnt = 0;
  inSpeech = false;
  lastScore = -1.0;
  lastHopVoiceActive = false;
  lastHopQualifying = false;
  externalSpeechHold = false;

  constructor(
    model: PersonalPreVadModel = UNIVERSAL_PERSONAL_PRE_VAD_MODEL,
    hwSampleRate = 48000,
  ) {
    if (!Number.isFinite(hwSampleRate) || hwSampleRate < 8000 || hwSampleRate > 192000) {
      throw new RangeError(`Unsupported sample rate ${hwSampleRate}; expected 8000..192000 Hz`);
    }
    const valid = validatePersonalPreVadModel(model);
    if (!valid) {
      throw new TypeError('Invalid orbit-personal-vad-v2 model parameters');
    }

    this.hwSr = hwSampleRate;
    this.ratio = hwSampleRate / TARGET_SR;
    this.isDownsample = hwSampleRate > TARGET_SR + 1e-3;
    this.isPassthrough = Math.abs(hwSampleRate - TARGET_SR) <= 1e-3;

    const fcAa = Math.min(6800.0, 0.425 * TARGET_SR, 0.425 * hwSampleRate);
    this.aaS1 = this.isDownsample
      ? makeBiquadLpfCoeffs(fcAa, hwSampleRate, 0.54119610)
      : new Float32Array([1, 0, 0, 0, 0]);
    this.aaS2 = this.isDownsample
      ? makeBiquadLpfCoeffs(fcAa, hwSampleRate, 1.30656296)
      : new Float32Array([1, 0, 0, 0, 0]);

    this.hpS1 = new Float32Array(valid.hpf90_s1);
    this.hpS2 = new Float32Array(valid.hpf90_s2);
    this.mu13 = new Float32Array(valid.mu13);
    this.invStd13 = new Float32Array(valid.inv_std13);
    this.w21 = new Float32Array(valid.w21);
    this.bias = Math.fround(valid.b);
    this.thrIdle = Math.fround(valid.thr_idle);
    this.thrTts = Math.fround(valid.thr_tts);

    for (let i = 0; i < FRAME_N; i++) {
      this.hann[i] = Math.fround(0.5 - 0.5 * Math.cos((2.0 * Math.PI * i) / FRAME_N));
      let x = i;
      let r = 0;
      for (let b = 0; b < 8; b++) {
        r = (r << 1) | (x & 1);
        x >>= 1;
      }
      this.bitRev[i] = r;
    }
    for (let k = 0; k < FRAME_N / 2; k++) {
      const ang = (-2.0 * Math.PI * k) / FRAME_N;
      this.cosTbl[k] = Math.fround(Math.cos(ang));
      this.sinTbl[k] = Math.fround(Math.sin(ang));
    }

    this.reset();
  }

  reset(): void {
    this.aaZ1a = 0.0;
    this.aaZ2a = 0.0;
    this.aaZ1b = 0.0;
    this.aaZ2b = 0.0;
    this.hpZ1a = 0.0;
    this.hpZ2a = 0.0;
    this.hpZ1b = 0.0;
    this.hpZ2b = 0.0;
    this.resamplePhase = 0.0;
    this.prevHwSample = 0.0;
    this.hasPrevHw = false;
    this.hopFill = 0;

    this.frameBuf.fill(0);
    this.eRing.fill(1e-9);
    this.ringIdx = 0;
    this.totalSamples16k = 0;
    this.warmHops = 0;

    this.floorSeeded = false;
    this.idleFloorDb = -52.0;
    this.ttsFloorDb = -46.0;
    this.wasTts = false;

    this.emaScore = -0.8;
    this.onsetCnt = 0;
    this.quietCnt = 0;
    this.inSpeech = false;
    this.lastScore = -1.0;
    this.lastHopVoiceActive = false;
    this.lastHopQualifying = false;
    this.externalSpeechHold = false;
  }

  setHardwareSampleRate(newHwSampleRate: number): void {
    if (!Number.isFinite(newHwSampleRate) || newHwSampleRate < 8000 || newHwSampleRate > 192000) {
      throw new RangeError(`Unsupported sample rate ${newHwSampleRate}; expected 8000..192000 Hz`);
    }
    if (Math.abs(this.hwSr - newHwSampleRate) <= 1e-3) return;
    this.hwSr = newHwSampleRate;
    this.ratio = newHwSampleRate / TARGET_SR;
    this.isDownsample = newHwSampleRate > TARGET_SR + 1e-3;
    this.isPassthrough = Math.abs(newHwSampleRate - TARGET_SR) <= 1e-3;
    const fcAa = Math.min(6800.0, 0.425 * TARGET_SR, 0.425 * newHwSampleRate);
    this.aaS1 = this.isDownsample
      ? makeBiquadLpfCoeffs(fcAa, newHwSampleRate, 0.54119610)
      : new Float32Array([1, 0, 0, 0, 0]);
    this.aaS2 = this.isDownsample
      ? makeBiquadLpfCoeffs(fcAa, newHwSampleRate, 1.30656296)
      : new Float32Array([1, 0, 0, 0, 0]);
    this.aaZ1a = 0.0;
    this.aaZ2a = 0.0;
    this.aaZ1b = 0.0;
    this.aaZ2b = 0.0;
    this.resamplePhase = 0.0;
    this.prevHwSample = 0.0;
    this.hasPrevHw = false;
  }

  resetSpeechState(): void {
    this.inSpeech = false;
    this.onsetCnt = 0;
    this.quietCnt = 0;
  }

  flushPartialHop16k(): Float32Array {
    if (this.hopFill === 0) return new Float32Array(0);
    const tail = this.hopBuf.slice(0, this.hopFill);
    this.hopFill = 0;
    return tail;
  }

  private interpQuantile(target: number): number {
    const cn = this.cNorm;
    let prev = 0.0;
    for (let m = 0; m < RING_SUBS; m++) {
      const cur = cn[m];
      if (cur >= target) {
        const d = cur - prev > 1e-9 ? cur - prev : 1e-9;
        return (m + (target - prev) / d) / 16.0;
      }
      prev = cur;
    }
    return 1.0;
  }

  private fft256InPlace(): void {
    const re = this.fftRe;
    const im = this.fftIm;
    const rev = this.bitRev;
    const fb = this.frameBuf;
    const hann = this.hann;
    for (let i = 0; i < FRAME_N; i++) {
      re[rev[i]] = fb[i] * hann[i];
      im[rev[i]] = 0.0;
    }
    const cosT = this.cosTbl;
    const sinT = this.sinTbl;
    for (let size = 2; size <= FRAME_N; size <<= 1) {
      const half = size >> 1;
      const step = FRAME_N / size;
      for (let i = 0; i < FRAME_N; i += size) {
        let k = 0;
        for (let j = i; j < i + half; j++) {
          const l = j + half;
          const wr = cosT[k];
          const wi = sinT[k];
          const tr = wr * re[l] - wi * im[l];
          const ti = wr * im[l] + wi * re[l];
          re[l] = re[j] - tr;
          im[l] = im[j] - ti;
          re[j] = re[j] + tr;
          im[j] = im[j] + ti;
          k += step;
        }
      }
    }
    const p = this.power;
    for (let k = 0; k <= 128; k++) {
      const r = re[k];
      const m = im[k];
      p[k] = r * r + m * m;
    }
  }

  stepHop16k(hop128: Float32Array, isTts: boolean): boolean {
    const s1 = this.hpS1;
    const s2 = this.hpS2;
    const b10 = s1[0], b11 = s1[1], b12 = s1[2], a11 = s1[3], a12 = s1[4];
    const b20 = s2[0], b21 = s2[1], b22 = s2[2], a21 = s2[3], a22 = s2[4];
    let z1a = this.hpZ1a, z2a = this.hpZ2a, z1b = this.hpZ1b, z2b = this.hpZ2b;
    const y = this.filteredHop;

    let e0Acc = 0.0;
    let e1Acc = 0.0;
    for (let i = 0; i < HOP_N; i++) {
      const x = hop128[i];
      const ya = b10 * x + z1a;
      z1a = b11 * x - a11 * ya + z2a;
      z2a = b12 * x - a12 * ya;
      const yb = b20 * ya + z1b;
      z1b = b21 * ya - a21 * yb + z2b;
      z2b = b22 * ya - a22 * yb;
      y[i] = yb;
      if (i < SUB_N) e0Acc += yb * yb;
      else e1Acc += yb * yb;
    }
    this.hpZ1a = z1a;
    this.hpZ2a = z2a;
    this.hpZ1b = z1b;
    this.hpZ2b = z2b;

    const fb = this.frameBuf;
    fb.copyWithin(0, HOP_N, FRAME_N);
    fb.set(y, HOP_N);
    this.totalSamples16k += HOP_N;
    this.warmHops += 1;

    this.eRing[this.ringIdx] = e0Acc / SUB_N + 1e-10;
    this.eRing[(this.ringIdx + 1) & 15] = e1Acc / SUB_N + 1e-10;
    this.ringIdx = (this.ringIdx + 2) & 15;

    let frameSq = 0.0;
    let peakAbs = 0.0;
    for (let i = 0; i < FRAME_N; i++) {
      const v = fb[i];
      frameSq += v * v;
      const av = v < 0 ? -v : v;
      if (av > peakAbs) peakAbs = av;
    }
    const rms = Math.sqrt(frameSq / FRAME_N + 1e-12);

    this.fft256InPlace();
    const p = this.power;
    let specTot = 1e-10;
    for (let k = 1; k < 128; k++) specTot += p[k];

    let vocalPow = 0.0;
    for (let k = 4; k <= 72; k++) vocalPow += p[k];
    const vocalRms = Math.sqrt(vocalPow * (1.0 / 12288.0) + 1e-12);
    const vocalDb = Math.max(-90.0, 20.0 * Math.log10(vocalRms > 3.16227766e-5 ? vocalRms : 3.16227766e-5));

    if (!this.floorSeeded && this.warmHops >= 2) {
      const seed = Math.max(-72.0, Math.min(-46.0, vocalDb));
      this.idleFloorDb = seed;
      this.ttsFloorDb = seed;
      this.floorSeeded = true;
    }
    if (isTts && !this.wasTts) {
      this.ttsFloorDb = this.idleFloorDb;
      if (!this.inSpeech) {
        this.onsetCnt = 0;
      }
    }
    this.wasTts = isTts;

    const refFloorDb = isTts ? this.ttsFloorDb : this.idleFloorDb;
    const vocalSnr = Math.max(-0.5, Math.min(2.0, (vocalDb - refFloorDb) / 20.0));
    const vocalAbs = Math.max(-1.0, Math.min(1.2, (vocalDb + 48.0) / 30.0));

    let eTot = 1e-10;
    let logESum = 0.0;
    let eMax = 0.0;
    for (let m = 0; m < RING_SUBS; m++) {
      const ev = this.eRing[(this.ringIdx + m) & 15];
      eTot += ev;
      logESum += Math.log(ev + 1e-10);
      if (ev > eMax) eMax = ev;
    }
    let csum = 0.0;
    const cn = this.cNorm;
    for (let m = 0; m < RING_SUBS; m++) {
      csum += this.eRing[(this.ringIdx + m) & 15];
      cn[m] = csum / eTot;
    }

    const qSpan = this.interpQuantile(0.85) - this.interpQuantile(0.15);
    const tFlat = Math.exp(logESum / 16.0) / (eTot / 16.0);
    const sustainedRatio = 1.0 - eMax / eTot;
    const rawCrest = Math.log(peakAbs / (rms + 1e-6) + 1e-6) - 1.15;
    const crestExcess = rawCrest > 0.0 ? rawCrest : 0.0;

    const c = this.core13;
    c[0] = vocalSnr;
    c[1] = vocalAbs;
    c[2] = qSpan;
    c[3] = tFlat;
    c[4] = sustainedRatio;
    c[5] = crestExcess;
    for (let bi = 0; bi < 6; bi++) {
      let be = 0.0;
      const s0 = BAND_S0[bi];
      const s1i = BAND_S1[bi];
      for (let k = s0; k < s1i; k++) be += p[k];
      const ratioE = be / specTot;
      c[6 + bi] = Math.log(ratioE > 1.5e-3 ? ratioE : 1.5e-3);
    }
    let eLow = 1e-10;
    let eFormant = 1e-10;
    for (let k = 1; k < 4; k++) eLow += p[k];
    for (let k = 4; k < 45; k++) eFormant += p[k];
    const formantRatio = Math.max(-4.5, Math.min(6.0, Math.log(eFormant / eLow)));
    c[12] = formantRatio;

    if (this.warmHops < 2) {
      this.lastHopVoiceActive = false;
      this.lastHopQualifying = false;
      return false;
    }

    const mu = this.mu13;
    const invS = this.invStd13;
    const w = this.w21;
    const z = this.z13;
    let score = this.bias;
    for (let i = 0; i < 13; i++) {
      let zi = (c[i] - mu[i]) * invS[i];
      if (zi < -4.5) zi = -4.5;
      else if (zi > 4.5) zi = 4.5;
      z[i] = zi;
      score += w[i] * zi;
    }
    const z5 = z[5] > 0.0 ? z[5] : 0.0;
    score += w[13] * (z5 * z5);
    for (let j = 1; j < 7; j++) {
      const zb = z[5 + j];
      score += w[13 + j] * (zb * zb);
    }
    const z12 = z[12] < 0.0 ? z[12] : 0.0;
    score += w[20] * (z12 * z12);
    this.lastScore = Math.fround(score);

    const thr = isTts ? this.thrTts : this.thrIdle;
    const minSnrDb = isTts ? 7.0 : 8.0;
    this.emaScore = this.warmHops === 2 ? score : 0.55 * score + 0.45 * this.emaScore;
    const snrOk = vocalDb >= -45.0 && vocalDb - refFloorDb >= minSnrDb && formantRatio > -1.2;
    const qualifying = snrOk && this.emaScore >= thr;
    const voiceActive = snrOk && this.emaScore >= thr - 0.35;
    this.lastHopQualifying = qualifying;
    this.lastHopVoiceActive = voiceActive;

    let triggered = false;
    if (!this.inSpeech) {
      if (qualifying) {
        this.onsetCnt += 1;
        if (this.onsetCnt >= 5) {
          this.inSpeech = true;
          this.quietCnt = 0;
          triggered = true;
        }
      } else {
        this.onsetCnt = this.onsetCnt > 2 ? this.onsetCnt - 2 : 0;
      }
    } else {
      if (!voiceActive) {
        this.quietCnt += 1;
        if (this.quietCnt >= 35) {
          this.inSpeech = false;
          this.onsetCnt = 0;
        }
      } else {
        this.quietCnt = 0;
      }
    }

    if (this.floorSeeded && !this.inSpeech && this.onsetCnt === 0) {
      if (!isTts) {
        if (vocalDb < this.idleFloorDb) {
          this.idleFloorDb += (vocalDb - this.idleFloorDb) * 0.08;
        } else if (!this.externalSpeechHold) {
          const stepUp = Math.min(0.16, (vocalDb - this.idleFloorDb) * 0.03);
          this.idleFloorDb = Math.min(-26.0, this.idleFloorDb + stepUp);
        }
        if (this.idleFloorDb < -74.0) this.idleFloorDb = -74.0;
      } else {
        if (vocalDb < this.ttsFloorDb) {
          this.ttsFloorDb += (vocalDb - this.ttsFloorDb) * 0.06;
        } else if (!this.externalSpeechHold) {
          const stepUp = Math.min(0.10, (vocalDb - this.ttsFloorDb) * 0.025);
          this.ttsFloorDb = Math.min(-24.0, this.ttsFloorDb + stepUp);
        }
        if (this.ttsFloorDb < this.idleFloorDb) this.ttsFloorDb = this.idleFloorDb;
      }
    }

    return triggered;
  }

  processAudioBlock(
    hwBlock: Float32Array,
    isTts = false,
    onHop16k?: (
      hop16k: Float32Array,
      triggered: boolean,
      voiceActive: boolean,
      qualifying: boolean,
    ) => void,
  ): void {
    const hb = this.hopBuf;
    let fill = this.hopFill;

    if (this.isPassthrough) {
      for (let i = 0; i < hwBlock.length; i++) {
        hb[fill++] = hwBlock[i];
        if (fill === HOP_N) {
          const trig = this.stepHop16k(hb, isTts);
          onHop16k?.(hb, trig, this.lastHopVoiceActive, this.lastHopQualifying);
          fill = 0;
        }
      }
      this.hopFill = fill;
      return;
    }

    const ratio = this.ratio;
    let phase = this.resamplePhase;
    let prev = this.prevHwSample;
    let hasPrev = this.hasPrevHw;
    const isDown = this.isDownsample;
    const a1 = this.aaS1;
    const a2 = this.aaS2;
    let z1a = this.aaZ1a, z2a = this.aaZ2a, z1b = this.aaZ1b, z2b = this.aaZ2b;

    for (let i = 0; i < hwBlock.length; i++) {
      let cur = hwBlock[i];
      if (isDown) {
        const ya = a1[0] * cur + z1a;
        z1a = a1[1] * cur - a1[3] * ya + z2a;
        z2a = a1[2] * cur - a1[4] * ya;
        const yb = a2[0] * ya + z1b;
        z1b = a2[1] * ya - a2[3] * yb + z2b;
        z2b = a2[2] * ya - a2[4] * yb;
        cur = yb;
      }
      if (!hasPrev) {
        prev = cur;
        hasPrev = true;
      }
      while (phase < 1.0) {
        hb[fill++] = prev + (cur - prev) * phase;
        if (fill === HOP_N) {
          const trig = this.stepHop16k(hb, isTts);
          onHop16k?.(hb, trig, this.lastHopVoiceActive, this.lastHopQualifying);
          fill = 0;
        }
        phase += ratio;
      }
      phase -= 1.0;
      if (phase < 0.0 && phase > -1e-9) phase = 0.0;
      prev = cur;
    }

    this.aaZ1a = z1a;
    this.aaZ2a = z2a;
    this.aaZ1b = z1b;
    this.aaZ2b = z2b;
    this.hopFill = fill;
    this.resamplePhase = phase;
    this.prevHwSample = prev;
    this.hasPrevHw = hasPrev;
  }
}
