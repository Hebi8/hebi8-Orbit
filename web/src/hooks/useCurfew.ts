import { useEffect } from 'react';
import { isCurfewActive } from '../lib/orbit';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export function useCurfew() {
  const cutoff = useWorkbenchStore((s) => s.curfewCutoff);
  useEffect(() => {
    if (!cutoff.enabled) return;
    let timer: number;
    const sync = () => {
      clearTimeout(timer);
      const now = new Date();
      const curfewActive = isCurfewActive(cutoff, now);
      if (curfewActive !== useWorkbenchStore.getState().curfewActive) {
        useWorkbenchStore.setState({ curfewActive });
      }
      if (!document.hidden) timer = window.setTimeout(sync, 60_000 - (now.getTime() % 60_000));
    };
    sync();
    document.addEventListener('visibilitychange', sync);
    window.addEventListener('focus', sync);
    window.addEventListener('pageshow', sync);
    return () => {
      clearTimeout(timer);
      document.removeEventListener('visibilitychange', sync);
      window.removeEventListener('focus', sync);
      window.removeEventListener('pageshow', sync);
    };
  }, [cutoff]);
}
