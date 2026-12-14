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

export function orbitPhase(rest: boolean, reconnecting: boolean, latency: number | null | undefined): OrbitPhase {
  if (rest) return 'umbra';
  return reconnecting || latency === null || (latency !== undefined && latency > 800) ? 'coasting' : 'in-orbit';
}
