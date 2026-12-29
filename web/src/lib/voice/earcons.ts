export type VoiceEarconKind = 'commit' | 'thinking_pulse';

export const THINKING_PULSE_INITIAL_MS = 2200;
export const THINKING_PULSE_REPEAT_MS = 4000;

export interface PlayVoiceEarconOptions {
  previewMode: boolean;
  getAudioContext: () => AudioContext | null;
  hook?: ((kind: VoiceEarconKind) => void) | null;
}

export interface ThinkingPulseOptions {
  initialMs?: number;
  repeatMs?: number;
  shouldFire: () => boolean;
  onPulse: () => void;
}

/**
 * Synthesizes low-stimulus WebAudio earcons (`commit` micro-chime and `thinking_pulse` breath)
 * with zero static audio assets and manages the bounded thinking-pulse repeat timer.
 */
export class VoiceEarconController {
  private thinkingPulseTimer: ReturnType<typeof setTimeout> | null = null;

  play(kind: VoiceEarconKind, opts: PlayVoiceEarconOptions): void {
    if (opts.hook) {
      try {
        opts.hook(kind);
      } catch {
        // ignore test hook errors
      }
      return;
    }
    if (opts.previewMode) return;
    const ctx = opts.getAudioContext();
    if (!ctx || typeof ctx.createOscillator !== 'function' || typeof ctx.createGain !== 'function') {
      return;
    }
    try {
      const now = ctx.currentTime;
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      if (kind === 'commit') {
        osc.type = 'triangle';
        osc.frequency.setValueAtTime(523.25, now);
        osc.frequency.setValueAtTime(659.25, now + 0.036);
        gain.gain.setValueAtTime(0.0001, now);
        gain.gain.exponentialRampToValueAtTime(0.032, now + 0.012);
        gain.gain.exponentialRampToValueAtTime(0.0001, now + 0.075);
      } else {
        osc.type = 'sine';
        osc.frequency.setValueAtTime(240, now);
        gain.gain.setValueAtTime(0.0001, now);
        gain.gain.exponentialRampToValueAtTime(0.018, now + 0.015);
        gain.gain.exponentialRampToValueAtTime(0.0001, now + 0.06);
      }
      osc.connect(gain);
      gain.connect(ctx.destination);
      osc.onended = () => {
        try {
          osc.disconnect();
          gain.disconnect();
        } catch {
          // ignore
        }
      };
      osc.start(now);
      osc.stop(now + (kind === 'commit' ? 0.08 : 0.065));
    } catch {
      // Never disrupt voice flow if AudioContext is closed or mocked.
    }
  }

  clearThinkingPulse(): void {
    if (this.thinkingPulseTimer !== null) {
      clearTimeout(this.thinkingPulseTimer);
      this.thinkingPulseTimer = null;
    }
  }

  startThinkingPulse(opts: ThinkingPulseOptions): void {
    this.clearThinkingPulse();
    const initialMs = opts.initialMs ?? THINKING_PULSE_INITIAL_MS;
    const repeatMs = opts.repeatMs ?? THINKING_PULSE_REPEAT_MS;
    const schedule = (delayMs: number) => {
      this.thinkingPulseTimer = setTimeout(() => {
        this.thinkingPulseTimer = null;
        if (!opts.shouldFire()) {
          return;
        }
        opts.onPulse();
        schedule(repeatMs);
      }, delayMs);
    };
    schedule(initialMs);
  }
}
