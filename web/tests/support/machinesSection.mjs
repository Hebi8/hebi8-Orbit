import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { vi } from 'vitest';
import { SettingsMachinesSection } from '../../src/pages/settings/SettingsMachinesSection';

export const flush = (ms = 0) => new Promise((resolve) => setTimeout(resolve, ms));

export function makeWorkerMachine(overrides = {}) {
  return {
    machineId: 'worker-1',
    displayName: 'Worker Node',
    role: 'worker',
    transportMode: 'remote_ws',
    status: 'online',
    hasCredentials: true,
    capabilities: [],
    resources: {},
    updatedAt: Date.now(),
    ...overrides,
  };
}

export function forbidLiveFetch() {
  const fetchSpy = vi.fn(() => {
    throw new Error('Unexpected live fetch in offline test');
  });
  globalThis.fetch = fetchSpy;
  return fetchSpy;
}

export async function renderMachinesSection({
  container,
  root,
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  machines,
  actualHubMachineId = 'hub-1',
  effectiveLocalId = actualHubMachineId,
  expandedMachine = machines[0]?.machineId ?? '',
  onRefreshAll = vi.fn(),
  waitMs = 10,
}) {
  const ownRoot = !root;
  const targetRoot = root ?? createRoot(container);
  await act(async () => {
    targetRoot.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(SettingsMachinesSection, {
          machines,
          actualHubMachineId,
          effectiveLocalId,
          expandedMachine,
          onToggleMachine: () => {},
          onClearExpanded: () => {},
          onOpenPair: () => {},
          onRefreshAll,
        }),
      ),
    );
    await flush(waitMs);
  });
  return { qc, root: targetRoot, unmount: () => ownRoot && act(() => targetRoot.unmount()) };
}

export function findButton(scope, match, exact = false) {
  return [...scope.querySelectorAll('button')].find((b) =>
    exact ? b.textContent?.trim() === match : b.textContent?.includes(match),
  );
}

export async function clickEl(el, waitMs = 10) {
  await act(async () => {
    el.click();
    await flush(waitMs);
  });
}

export async function setInputValue(el, value, waitMs = 5) {
  const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
  await act(async () => {
    setter.call(el, value);
    el.dispatchEvent(new Event('input', { bubbles: true }));
    await flush(waitMs);
  });
}
