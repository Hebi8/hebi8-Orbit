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

  it('passes credentials: same-origin for arm challenge/verify and omits credentials for regular API calls', async () => {
    const fetchSpy = vi.fn(async () => new Response(JSON.stringify({ ok: true }), { status: 200 }));
    globalThis.fetch = fetchSpy;

    await api.getArmStatus();
    expect(fetchSpy).toHaveBeenLastCalledWith(
      '/api/v1/arm/status',
      expect.objectContaining({ credentials: 'omit' }),
    );

    await api.requestArmChallenge({ purpose: 'register' });
    expect(fetchSpy).toHaveBeenLastCalledWith(
      '/api/v1/arm/challenge',
      expect.objectContaining({ method: 'POST', credentials: 'same-origin' }),
    );

    await api.verifyArmPasskey({
      purpose: 'register',
      credential: { id: 'cred-1', response: { clientDataJSON: 'abc', attestationObject: 'def' } },
    });
    expect(fetchSpy).toHaveBeenLastCalledWith(
      '/api/v1/arm/verify',
      expect.objectContaining({ method: 'POST', credentials: 'same-origin' }),
    );
  });

  it('hands off Passkey enroll and arm actions to system browser in desktop shell mode without navigator.credentials', async () => {
    const origMygo = window.mygo;
    const origCredentials = navigator.credentials;
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;
    window.mygo = { call: vi.fn() };
    const credSpy = vi.fn(() => {
      throw new Error('navigator.credentials must not be called in WKWebView desktop shell');
    });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create: credSpy, get: credSpy },
    });

    const clickedHrefs = [];
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function () {
      clickedHrefs.push(this.getAttribute('href'));
    });

    try {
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
      const setupSpy = vi.spyOn(api, 'createArmSetupLink').mockResolvedValue({
        setupUrl: 'https://hub.example.ts.net/arm?setup=tok_123',
        expiresAt: Date.now() + 600_000,
      });
      const createReqSpy = vi.spyOn(api, 'createArmRequest').mockResolvedValue({
        requestId: 'arm_desk_1',
        pollToken: 'poll_1',
        machineId: 'worker-1',
        machineName: 'Worker Node',
        approveUrl: 'https://hub.example.ts.net/arm/arm_desk_1',
        expiresAt: Date.now() + 90_000,
      });
      const ceremonySpy = vi.spyOn(api, 'beginPasskeyCeremony');
      const getArmSpy = vi.spyOn(api, 'getArmStatus').mockResolvedValue({
        passkeyEnrolled: false,
        rpId: 'hub.example.ts.net',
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

      const enrollBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('注册 Passkey'));
      expect(enrollBtn).toBeTruthy();
      await act(async () => {
        enrollBtn.click();
        await flush(10);
      });
      expect(setupSpy).toHaveBeenCalledTimes(1);
      expect(clickedHrefs).toContain('https://hub.example.ts.net/arm?setup=tok_123');
      expect(ceremonySpy).not.toHaveBeenCalled();

      // Re-render enrolled with no pending request -> clicking Passkey 提权 creates request and opens approveUrl
      getArmSpy.mockResolvedValue({ passkeyEnrolled: true, rpId: 'hub.example.ts.net' });
      await act(async () => {
        window.dispatchEvent(new CustomEvent('orbit:arm-updated', { detail: { kind: 'arm.passkey_enrolled' } }));
        await flush(10);
      });
      const armBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('Passkey 提权'));
      expect(armBtn).toBeTruthy();
      await act(async () => {
        armBtn.click();
        await flush(10);
      });
      expect(createReqSpy).toHaveBeenCalledWith({ machineId: 'worker-1' });
      expect(clickedHrefs).toContain('https://hub.example.ts.net/arm/arm_desk_1');
      expect(ceremonySpy).not.toHaveBeenCalled();
      expect(credSpy).not.toHaveBeenCalled();
      expect(fetchSpy).not.toHaveBeenCalled();
    } finally {
      clickSpy.mockRestore();
      window.mygo = origMygo;
      Object.defineProperty(navigator, 'credentials', { configurable: true, value: origCredentials });
    }
  });

  it('allows desktop shell at http://127.0.0.1:4310 to enroll and approve using enrolled origin', async () => {
    const origMygo = window.mygo;
    const origLoc = window.location;
    window.mygo = { call: vi.fn() };
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: {
        ...origLoc,
        hostname: '127.0.0.1',
        origin: 'http://127.0.0.1:4310',
        href: 'http://127.0.0.1:4310/#/settings',
        search: '',
      },
    });
    const clickedHrefs = [];
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function () {
      clickedHrefs.push(this.getAttribute('href'));
    });

    try {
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
      const setupSpy = vi.spyOn(api, 'createArmSetupLink').mockResolvedValue({
        setupUrl: 'http://localhost:4310/arm?setup=tok_loop',
        expiresAt: Date.now() + 600_000,
      });
      const getArmSpy = vi.spyOn(api, 'getArmStatus').mockResolvedValue({
        passkeyEnrolled: false,
        rpId: 'localhost',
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

      const enrollBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('注册 Passkey'));
      expect(enrollBtn).toBeTruthy();
      expect(enrollBtn.disabled).toBe(false);
      await act(async () => {
        enrollBtn.click();
        await flush(10);
      });
      expect(setupSpy).toHaveBeenCalledTimes(1);
      expect(clickedHrefs).toContain('http://localhost:4310/arm?setup=tok_loop');

      // Enrolled with pending request: should open pending approveUrl (enrolled origin), not 127.0.0.1.
      getArmSpy.mockResolvedValue({
        passkeyEnrolled: true,
        rpId: 'localhost',
        origin: 'http://localhost:4310',
        pendingRequests: [
          {
            requestId: 'arm_loop_1',
            machineId: 'worker-1',
            machineName: 'Worker Node',
            state: 'pending',
            expiresAt: Date.now() + 60_000,
            passkeyEnrolled: true,
            rpId: 'localhost',
            approveUrl: 'http://localhost:4310/arm/arm_loop_1',
          },
        ],
      });
      await act(async () => {
        window.dispatchEvent(new CustomEvent('orbit:arm-updated', { detail: { kind: 'arm.requested' } }));
        await flush(10);
      });
      const approveBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('Passkey 批准'));
      expect(approveBtn).toBeTruthy();
      expect(approveBtn.disabled).toBe(false);
      await act(async () => {
        approveBtn.click();
        await flush(10);
      });
      expect(clickedHrefs).toContain('http://localhost:4310/arm/arm_loop_1');
    } finally {
      clickSpy.mockRestore();
      window.mygo = origMygo;
      Object.defineProperty(window, 'location', { configurable: true, value: origLoc });
    }
  });

  it('disables desktop handoff on raw LAN IP when pending approveUrl is empty or raw-IP', async () => {
    const origMygo = window.mygo;
    const origLoc = window.location;
    window.mygo = { call: vi.fn() };
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: {
        ...origLoc,
        hostname: '192.168.1.50',
        origin: 'http://192.168.1.50:4310',
        href: 'http://192.168.1.50:4310/#/settings',
        search: '',
      },
    });
    try {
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
      vi.spyOn(api, 'getArmStatus').mockResolvedValue({
        passkeyEnrolled: false,
        pendingRequests: [
          {
            requestId: 'arm_lan_1',
            machineId: 'worker-1',
            machineName: 'Worker Node',
            state: 'pending',
            expiresAt: Date.now() + 60_000,
            passkeyEnrolled: false,
            approveUrl: 'http://192.168.1.50:4310/arm/arm_lan_1',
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

      const approveBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('Passkey 批准'));
      expect(approveBtn).toBeTruthy();
      expect(approveBtn.disabled).toBe(true);
    } finally {
      window.mygo = origMygo;
      Object.defineProperty(window, 'location', { configurable: true, value: origLoc });
    }
  });
});
