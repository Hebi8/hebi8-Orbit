import { vi } from 'vitest';
import { voiceCallController } from '../../src/lib/voiceCall';
import { useWorkbenchStore as store } from '../../src/store/useWorkbenchStore';

export function makeTone(amp, ms = 80) {
  const n = Math.round((16000 * ms) / 1000);
  const buf = new Float32Array(n);
  for (let i = 0; i < n; i++) {
    const t = i / 16000;
    const raw =
      0.5 * Math.sin(2 * Math.PI * 200 * t) +
      0.3 * Math.sin(2 * Math.PI * 600 * t) +
      0.15 * Math.sin(2 * Math.PI * 1400 * t) +
      0.05 * Math.sin(2 * Math.PI * 2400 * t);
    buf[i] = amp * raw;
  }
  let peak = 0;
  for (let i = 0; i < n; i++) peak = Math.max(peak, Math.abs(buf[i]));
  if (peak > 1e-12) {
    const scale = amp / peak;
    for (let i = 0; i < n; i++) buf[i] *= scale;
  }
  return buf;
}

export const QUIET_FRAME = makeTone(0.0005, 80);
export const VOICE_FRAME = makeTone(0.25, 80);
export const LOUD_FRAME = makeTone(0.35, 80);

export function createFakeRecognition() {
  return {
    continuous: false,
    interimResults: false,
    lang: '',
    onresult: null,
    onerror: null,
    onend: null,
    start: vi.fn(),
    stop: vi.fn(),
    abort: vi.fn(),
  };
}

export function createMockAudioContext(overrides = {}) {
  return {
    sampleRate: 16000,
    state: 'running',
    destination: {},
    createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
    createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
    createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
    close: vi.fn(async () => {}),
    ...overrides,
  };
}

export function feedFrames(frame, count) {
  for (let i = 0; i < count; i++) voiceCallController.feedTestPcmFrame(frame);
}

export const CLAUSE_QUIET_FRAMES = 7; // 7 * 80ms = 560ms (> 440ms clause threshold, < 1400ms EOT)
export const EOT_QUIET_FRAMES = 20; // 20 * 80ms = 1600ms (> 1400ms EOT commit threshold)

export async function feedUtterance(voiceFrames = 4, quietFrames = EOT_QUIET_FRAMES, frame = LOUD_FRAME, waitMs = 15) {
  feedFrames(frame, voiceFrames);
  feedFrames(QUIET_FRAME, quietFrames);
  if (waitMs > 0) await new Promise((r) => setTimeout(r, waitMs));
  else {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  }
}

export async function feedPttUtterance(voiceFrames = 4, frame = LOUD_FRAME, waitMs = 15) {
  voiceCallController.setPttPressed(true);
  feedFrames(frame, voiceFrames);
  voiceCallController.setPttPressed(false);
  voiceCallController.feedTestPcmFrame(QUIET_FRAME);
  if (waitMs > 0) await new Promise((r) => setTimeout(r, waitMs));
}

export function setVoiceSettings(overrides = {}) {
  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: true,
      ttsEndpointUrl: 'http://127.0.0.1:8766',
      ...overrides,
    },
  });
}

export function createVoiceCallHarness(hooks = {}) {
  const synthCalls = [];
  const browserCalls = [];
  const earcons = [];
  const interruptCalls = [];
  const prewarmCalls = [];
  const state = { abortedPlayback: false, releasePlayback: null };

  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: () => createMockAudioContext(),
    playEarcon: (kind) => earcons.push(kind),
    getPlaybackProgress: () => 0.45,
    transcribeAudio: async () => ({ text: '' }),
    synthesizeSpeech: async (req) => {
      synthCalls.push(req.input);
      return new Blob([new Uint8Array([1, 2, 3, 4])], { type: 'audio/wav' });
    },
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        const done = () => resolve();
        signal.addEventListener('abort', () => {
          state.abortedPlayback = true;
          done();
        }, { once: true });
        state.releasePlayback = done;
      }),
    speakBrowser: async (text, lang) => {
      browserCalls.push({ text, lang });
    },
    interruptVoiceSay: async (taskId, req) => {
      interruptCalls.push({ taskId, req });
      return { ok: true, eventId: req.eventId, revisionEventId: 'evt_rev_1', seq: 99 };
    },
    prewarmVoiceTask: async (taskId) => {
      prewarmCalls.push(taskId);
      return { ok: true, prewarmed: true, attemptId: 'att_prewarm_1', dispatched: true };
    },
    ...hooks,
  });

  return {
    synthCalls,
    browserCalls,
    earcons,
    interruptCalls,
    prewarmCalls,
    get abortedPlayback() {
      return state.abortedPlayback;
    },
    releasePlayback: () => state.releasePlayback?.(),
  };
}
