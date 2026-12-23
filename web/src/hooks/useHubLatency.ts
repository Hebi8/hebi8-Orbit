import { useEffect, useRef } from 'react';
import { apiCredentials } from '../lib/api';
import { isPreview } from '../preview/mode';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

const HEALTH_PING_INTERVAL_MS = 15_000;

/** One visible-tab probe for both the orbit and the workspace popover. */
export function useHubLatency(enabled: boolean) {
  const reconnect = useWorkbenchStore((s) => s.wsReconnectSeq);
  const recent = useRef<number[]>([]);
  useEffect(() => {
    if (!enabled || isPreview) return;
    let pending: AbortController | undefined;
    let confirmation: number | undefined;
    const samples = recent.current;
    const setLatency = (hubLatency: number | null) => useWorkbenchStore.setState({ hubLatency });
    const cancel = () => {
      pending?.abort();
      pending = undefined;
      window.clearTimeout(confirmation);
      confirmation = undefined;
    };
    const offline = () => {
      cancel();
      samples.length = 0;
      setLatency(null);
    };
    const measure = async (confirming = false) => {
      if (pending || confirmation !== undefined || document.hidden) return;
      if (!navigator.onLine) return offline();
      const request = new AbortController();
      pending = request;
      const start = performance.now();
      const timeout = window.setTimeout(() => request.abort(), 5000);
      let rtt: number | null = null;
      try {
        const res = await fetch('/api/health', { cache: 'no-store', credentials: apiCredentials(), signal: request.signal });
        if (res.ok) rtt = Math.max(1, Math.round(performance.now() - start));
      } catch {
        // Timeouts and transport errors count as failed probes.
      } finally {
        window.clearTimeout(timeout);
      }
      if (pending !== request) return;
      pending = undefined;
      if (rtt !== null && rtt <= 800) {
        samples.push(rtt);
        if (samples.length > 3) samples.shift();
        const sorted = [...samples].sort((a, b) => a - b);
        setLatency(sorted.length === 2 ? Math.round((sorted[0] + sorted[1]) / 2) : sorted[sorted.length >> 1]);
      } else if (!confirming && samples.length && navigator.onLine && useWorkbenchStore.getState().wsStatus === 'live') {
        confirmation = window.setTimeout(() => {
          confirmation = undefined;
          void measure(true);
        }, 400);
      } else {
        samples.length = 0;
        setLatency(rtt);
      }
    };
    const probe = () => void measure();
    const onVisibility = () => document.hidden ? cancel() : probe();
    probe();
    const timer = window.setInterval(probe, HEALTH_PING_INTERVAL_MS);
    window.addEventListener('offline', offline);
    window.addEventListener('online', probe);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      cancel();
      window.clearInterval(timer);
      window.removeEventListener('offline', offline);
      window.removeEventListener('online', probe);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [enabled, reconnect]);
}
