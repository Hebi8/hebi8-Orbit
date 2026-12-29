export type OrbitPhase = 'in-orbit' | 'coasting' | 'umbra';

export interface CurfewCutoff {
  enabled: boolean;
  timeHHMM: string;
  resumeHHMM?: string;
}

export const defaultCurfew = { enabled: false, timeHHMM: '23:30', resumeHHMM: '07:30' };

/** Local civil time, inclusive cutoff and exclusive resume. Equal endpoints mean no interval. */
export function isCurfewActive(cutoff: CurfewCutoff, now = new Date()): boolean {
  if (!cutoff.enabled) return false;
  const start = cutoff.timeHHMM;
  const end = cutoff.resumeHHMM ?? defaultCurfew.resumeHHMM;
  const time = String(now.getHours()).padStart(2, '0') + ':' + String(now.getMinutes()).padStart(2, '0');
  return start > end ? time >= start || time < end : time >= start && time < end;
}

function isLoopbackIPv4(host: string): boolean {
  const parts = host.split('.');
  if (parts.length !== 4 || parts[0] !== '127') return false;
  return parts.every((p) => /^\d+$/.test(p) && Number(p) >= 0 && Number(p) <= 255);
}

/** Resolves the effective Hub origin: desktop gateway `<meta name="orbit-hub-origin">` takes precedence over `window.location.origin`. */
export function resolveEffectiveHubOrigin(): string {
  if (typeof document !== 'undefined') {
    const meta = document.querySelector<HTMLMetaElement>('meta[name="orbit-hub-origin"]');
    const val = meta?.content?.trim();
    if (val) return val.replace(/\/+$/, '');
  }
  return typeof window !== 'undefined' ? window.location.origin : '';
}

/** Reports whether the effective Hub origin points to a loopback address (`127.0.0.0/8`, `localhost`, `::1`). */
export function isLoopbackHubOrigin(origin?: string): boolean {
  const raw = (origin === undefined ? resolveEffectiveHubOrigin() : origin).trim();
  if (!raw) return false;
  if (raw === '::1' || raw === '[::1]') return true;
  let hostname = '';
  try {
    const hasScheme = /^[a-zA-Z][a-zA-Z\d+.-]*:\/\//.test(raw);
    const parsed = new URL(hasScheme ? raw : `http://${raw}`);
    if (
      hasScheme &&
      parsed.protocol !== 'http:' &&
      parsed.protocol !== 'https:' &&
      parsed.protocol !== 'ws:' &&
      parsed.protocol !== 'wss:'
    ) {
      return false;
    }
    hostname = parsed.hostname;
  } catch {
    return false;
  }
  const host = hostname.replace(/^\[|\]$/g, '').toLowerCase();
  if (host === 'localhost' || host === 'localhost.' || host === '::1') return true;
  return isLoopbackIPv4(host);
}

export function orbitPhase(
  rest: boolean,
  reconnecting: boolean,
  latency: number | null | undefined,
  localLive = false,
): OrbitPhase {
  if (rest) return 'umbra';
  if (reconnecting || latency === null) return 'coasting';
  if (!localLive && latency !== undefined && latency > 800) return 'coasting';
  return 'in-orbit';
}
