import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, vi } from 'vitest';
import { useWorkbenchStore } from '../../src/store/useWorkbenchStore';

export function mountWithQuery(el, existingQc) {
  const container = document.createElement('div');
  document.body.appendChild(container);
  const qc =
    existingQc ??
    new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
  const root = createRoot(container);
  act(() => {
    root.render(createElement(QueryClientProvider, { client: qc }, el));
  });
  return {
    container,
    qc,
    rerender(nextEl) {
      act(() => {
        root.render(createElement(QueryClientProvider, { client: qc }, nextEl));
      });
    },
    unmount() {
      act(() => root.unmount());
      container.remove();
    },
  };
}

afterEach(() => {
  vi.restoreAllMocks();
  useWorkbenchStore.setState({
    curfew: { enabled: false, timeHHMM: '23:30', resumeHHMM: '07:30' },
    wsConnected: true,
    hubReachable: true,
  });
});
