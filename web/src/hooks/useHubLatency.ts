import { useEffect } from 'react';
import { isPreview } from '../preview/mode';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

const HEALTH_PING_INTERVAL_MS = 15_000;

/** One visible-tab probe for both the orbit and the workspace popover. */
export function useHubLatency(enabled: boolean) {
  const reconnect = useWorkbenchStore((s) => s.wsReconnectSeq);
  useEffect(() => {
    if (!enabled || isPreview) return;
    let pending: AbortController | undefined;
    const setLatency = (hubLatency: number | null) => useWorkbenchStore.setState({ hubLatency });
    const cancel = () => {
      pending?.abort();
      pending = undefined;
    };
    const offline = () => {
      cancel();
      setLatency(null);
    };
    const measure = async () => {
      if (pending || document.hidden) return;
      if (!navigator.onLine) return offline();
      const request = new AbortController();
      pending = request;
      const start = performance.now();
      const timeout = window.setTimeout(() => request.abort(), 5000);
      try {
        const res = await fetch('/api/health', { cache: 'no-store', credentials: 'omit', signal: request.signal });
        if (pending === request) setLatency(res.ok ? Math.max(1, Math.round(performance.now() - start)) : null);
      } catch {
        if (pending === request) setLatency(null);
      } finally {
        window.clearTimeout(timeout);
        if (pending === request) pending = undefined;
      }
    };
    const onVisibility = () => document.hidden ? cancel() : void measure();
    void measure();
    const timer = window.setInterval(measure, HEALTH_PING_INTERVAL_MS);
    window.addEventListener('offline', offline);
    window.addEventListener('online', measure);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      cancel();
      window.clearInterval(timer);
      window.removeEventListener('offline', offline);
      window.removeEventListener('online', measure);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [enabled, reconnect]);
}
