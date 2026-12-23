// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { SettingsMachinesSection } from '../src/pages/settings/SettingsMachinesSection';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

function flush(ms = 0) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

describe('SettingsMachinesSection Passkey elevation UI', () => {
  let container;
  let root;
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    vi.restoreAllMocks();
  });

  it('shows Passkey controls and approves/disarms worker requests without live network calls in preview mock', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;

    const machines = [
      {
        machineId: 'worker-1',
        displayName: 'Worker Node',
        role: 'worker',
        transportMode: 'remote_ws',
        status: 'online',
        hasCredentials: true,
        capabilities: [],
        resources: {},
        updatedAt: Date.now(),
      },
    ];

    const preview = createPreviewApi(Date.now(), false);
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    vi.spyOn(api, 'getArmStatus').mockImplementation(preview.getArmStatus);
    vi.spyOn(api, 'beginPasskeyCeremony').mockImplementation(preview.beginPasskeyCeremony);
    vi.spyOn(api, 'rejectArmRequest').mockImplementation(preview.rejectArmRequest);
    vi.spyOn(api, 'disarmMachine').mockImplementation(preview.disarmMachine);

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const onRefreshAll = vi.fn();

    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines,
            actualHubMachineId: 'hub-1',
            effectiveLocalId: 'hub-1',
            expandedMachine: 'worker-1',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll,
          }),
        ),
      );
      await flush(10);
    });

    expect(container.textContent).toContain('注册 Passkey');
    expect(fetchSpy).not.toHaveBeenCalled();

    // Simulate enrolled Passkey + pending request
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({
      passkeyEnrolled: true,
      rpId: 'localhost',
      pendingRequests: [
        {
          requestId: 'arm_ui_1',
          machineId: 'worker-1',
          machineName: 'Worker Node',
          state: 'pending',
          expiresAt: Date.now() + 60_000,
          passkeyEnrolled: true,
        },
      ],
    });

    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines: [...machines],
            actualHubMachineId: 'hub-1',
            effectiveLocalId: 'hub-1',
            expandedMachine: 'worker-1',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll,
          }),
        ),
      );
      await flush(10);
    });

    expect(container.textContent).toContain('Passkey 已就绪');
    expect(container.textContent).toContain('Passkey 批准');
    expect(container.textContent).toContain('拒绝');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('refreshes arm status on orbit:arm-updated event and hides expired armed/pending entries', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;

    const machines = [
      {
        machineId: 'worker-1',
        displayName: 'Worker Node',
        role: 'worker',
        transportMode: 'remote_ws',
        status: 'online',
        hasCredentials: true,
        capabilities: [],
        resources: {},
        updatedAt: Date.now(),
      },
    ];
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    const getArmSpy = vi.spyOn(api, 'getArmStatus').mockResolvedValue({
      passkeyEnrolled: true,
      rpId: 'localhost',
      armedMachines: [{ machineId: 'worker-1', expiresAt: Date.now() - 1000 }],
      pendingRequests: [
        {
          requestId: 'arm_expired',
          machineId: 'worker-1',
          machineName: 'Worker Node',
          state: 'pending',
          expiresAt: Date.now() - 1000,
          passkeyEnrolled: true,
        },
      ],
    });

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines,
            actualHubMachineId: 'hub-1',
            effectiveLocalId: 'hub-1',
            expandedMachine: 'worker-1',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll: vi.fn(),
          }),
        ),
      );
      await flush(10);
    });

    expect(container.textContent).not.toContain('已提权');
    expect(container.textContent).not.toContain('Passkey 批准');
    expect(container.textContent).toContain('Passkey 提权');

    const callsBefore = getArmSpy.mock.calls.length;
    getArmSpy.mockResolvedValue({
      passkeyEnrolled: true,
      rpId: 'localhost',
      armedMachines: [{ machineId: 'worker-1', expiresAt: Date.now() + 120_000 }],
    });
    await act(async () => {
      window.dispatchEvent(new CustomEvent('orbit:arm-updated', { detail: { kind: 'arm.approved' } }));
      await flush(10);
    });

    expect(getArmSpy.mock.calls.length).toBeGreaterThan(callsBefore);
    expect(container.textContent).toContain('已提权');
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});
