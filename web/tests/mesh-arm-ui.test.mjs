// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../src/lib/api';
import { formatMCPArgsInput, isValidMCPHttpUrl, parseMCPArgsInput } from '../src/lib/mcp';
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

describe('SettingsMachinesSection MachineMcpBlock UI', () => {
  let container;
  let root;
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    window.localStorage.clear();
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    globalThis.fetch = origFetch;
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('parses and formats MCP stdio arguments with spaces and quotes cleanly and rejects hostless URLs', () => {
    const parsed = parseMCPArgsInput('-y "blender mcp" --flag=\'a b\' plain');
    expect(parsed).toEqual(['-y', 'blender mcp', '--flag=a b', 'plain']);
    expect(parseMCPArgsInput(formatMCPArgsInput(parsed))).toEqual(parsed);
    expect(isValidMCPHttpUrl('https://mcp.example.com/rpc')).toBe(true);
    expect(isValidMCPHttpUrl('http://127.0.0.1:8090/mcp')).toBe(true);
    expect(isValidMCPHttpUrl('https://:443/mcp')).toBe(false);
    expect(isValidMCPHttpUrl('javascript:alert(1)')).toBe(false);
  });

  it('renders read-only MCP chips on worker cards and makes zero /mcps API calls', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;

    const getCatalogSpy = vi.spyOn(api, 'getMachineMCPCatalog');
    const machines = [
      {
        machineId: 'worker-1',
        displayName: 'Worker Node',
        role: 'worker',
        transportMode: 'remote_ws',
        status: 'online',
        hasCredentials: true,
        capabilities: [],
        runnerCapabilities: ['mcp_catalog_v1'],
        availableMcps: ['postgres-ro'],
        resources: {},
        updatedAt: Date.now(),
      },
    ];
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines,
            actualHubMachineId: 'hub-node',
            effectiveLocalId: 'hub-node',
            expandedMachine: 'worker-1',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll: vi.fn(),
          }),
        ),
      );
      await flush(15);
    });

    expect(container.textContent).toContain('按需 MCP（@mcp:）');
    expect(container.textContent).toContain('受限节点仅只读展示本机已启用项');
    expect(container.textContent).toContain('postgres-ro');
    expect(container.textContent).not.toContain('添加 / 粘贴 JSON');
    expect(getCatalogSpy).not.toHaveBeenCalled();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('supports toggle, JSON snippet import, masked secret edit, and 2-step delete without persisting secrets or calling window.confirm', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;
    const origConfirm = window.confirm;
    const confirmSpy = vi.fn(() => {
      throw new Error('window.confirm must never be used');
    });
    window.confirm = confirmSpy;

    try {
      const preview = createPreviewApi(Date.now(), false);
      const boot = await preview.bootstrap();
      const machines = boot.machines;

      vi.spyOn(api, 'listMachines').mockImplementation(async () => (await preview.bootstrap()).machines);
      vi.spyOn(api, 'getArmStatus').mockImplementation(preview.getArmStatus);
      vi.spyOn(api, 'getMachineMCPCatalog').mockImplementation(preview.getMachineMCPCatalog);
      vi.spyOn(api, 'upsertMachineMCP').mockImplementation(preview.upsertMachineMCP);
      vi.spyOn(api, 'importMachineMCPs').mockImplementation(preview.importMachineMCPs);
      vi.spyOn(api, 'deleteMachineMCP').mockImplementation(preview.deleteMachineMCP);

      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      qc.setQueryData(['bootstrap'], boot);
      qc.setQueryData(['machines'], machines);

      await act(async () => {
        root.render(
          createElement(
            QueryClientProvider,
            { client: qc },
            createElement(SettingsMachinesSection, {
              machines,
              actualHubMachineId: 'hub-node',
              effectiveLocalId: 'hub-node',
              expandedMachine: 'hub-node',
              onToggleMachine: () => {},
              onClearExpanded: () => {},
              onOpenPair: () => {},
              onRefreshAll: vi.fn(),
            }),
          ),
        );
        await flush(25);
      });

      // Loaded catalog displays both enabled and disabled entries, key counts, and zero secret values.
      expect(container.textContent).toContain('chrome-devtools');
      expect(container.textContent).toContain('postgres-ro');
      expect(container.textContent).toContain('docs-http');
      expect(container.textContent).toContain('ENV ×1');
      expect(container.textContent).toContain('HEADER ×1');
      expect(container.textContent).not.toContain('preview-placeholder-secret');
      expect(container.textContent).not.toContain('preview-token');

      // 1. Toggle disabled docs-http switch -> becomes enabled and updates bootstrap/machines cache immediately.
      const docsSwitch = container.querySelector('button[role="switch"][aria-label="启用 docs-http"]');
      expect(docsSwitch).toBeTruthy();
      expect(docsSwitch.getAttribute('aria-checked')).toBe('false');
      await act(async () => {
        docsSwitch.click();
        await flush(25);
      });
      expect(container.querySelector('button[role="switch"][aria-label="启用 docs-http"]')?.getAttribute('aria-checked')).toBe('true');
      const updatedBoot = qc.getQueryData(['bootstrap']);
      expect(updatedBoot.machines.find((m) => m.machineId === 'hub-node')?.availableMcps).toContain('docs-http');

      // 2. Open "+ 添加 / 粘贴 JSON" and import a README snippet containing a secret env value.
      const addBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('添加 / 粘贴 JSON'));
      expect(addBtn).toBeTruthy();
      await act(async () => {
        addBtn.click();
        await flush(10);
      });
      const ta = container.querySelector('textarea[aria-label="粘贴 MCP JSON"]');
      expect(ta).toBeTruthy();
      const secretVal = 'canary-ui-secret-999';
      const nativeTaSetter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
      await act(async () => {
        nativeTaSetter.call(ta, `"blender": { "command": "uvx", "args": ["blender-mcp"], "env": { "BLENDER_TOKEN": "${secretVal}" } },`);
        ta.dispatchEvent(new Event('input', { bubbles: true }));
        await flush(10);
      });
      const importBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('导入并保存'));
      expect(importBtn).toBeTruthy();
      await act(async () => {
        importBtn.click();
        await flush(25);
      });
      expect(container.textContent).toContain('blender');
      expect(container.textContent).not.toContain(secretVal);
      expect(JSON.stringify(window.localStorage)).not.toContain(secretVal);
      expect(container.querySelector('textarea[aria-label="粘贴 MCP JSON"]')).toBeNull();

      // 3. Edit postgres-ro via form: row switch is disabled while editing (preventing stale re-enable),
      // existing DATABASE_URL masked pill shown, add a password env var, preserve unchanged secret.
      const pgRow = container.querySelector('[data-mcp-server="postgres-ro"]');
      expect(pgRow).toBeTruthy();
      const editBtn = [...pgRow.querySelectorAll('button')].find((b) => b.textContent?.includes('编辑'));
      expect(editBtn).toBeTruthy();
      await act(async () => {
        editBtn.click();
        await flush(10);
      });
      const pgRowSwitch = container.querySelector('button[role="switch"][aria-label="启用 postgres-ro"]');
      expect(pgRowSwitch?.disabled).toBe(true);
      expect(container.textContent).toContain('DATABASE_URL');
      expect(container.textContent).toContain('••••••');
      const addVarBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('添加变量'));
      expect(addVarBtn).toBeTruthy();
      await act(async () => {
        addVarBtn.click();
        await flush(10);
      });
      const keyInput = container.querySelector('input[aria-label="环境变量名"]');
      const valInput = container.querySelector('input[aria-label="环境变量值"]');
      expect(keyInput).toBeTruthy();
      expect(valInput?.getAttribute('type')).toBe('password');
      const nativeInputSetter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
      const formSecret = 'canary-form-secret-888';
      await act(async () => {
        nativeInputSetter.call(keyInput, 'EXTRA_TOKEN');
        keyInput.dispatchEvent(new Event('input', { bubbles: true }));
        nativeInputSetter.call(valInput, formSecret);
        valInput.dispatchEvent(new Event('input', { bubbles: true }));
        await flush(10);
      });
      const editorEl = container.querySelector('[data-mcp-editor="edit"]');
      const saveBtn = [...editorEl.querySelectorAll('button')].find((b) => b.textContent?.trim() === '保存');
      expect(saveBtn).toBeTruthy();
      await act(async () => {
        saveBtn.click();
        await flush(25);
      });
      expect(container.querySelector('[data-mcp-server="postgres-ro"]')?.textContent).toContain('ENV ×2');
      expect(container.textContent).not.toContain(formSecret);
      expect(JSON.stringify(window.localStorage)).not.toContain(formSecret);

      // 4. Inline 2-step delete (first click shows 确认移除, second click deletes, zero window.confirm).
      const delBtn = container.querySelector('button[aria-label="移除 chrome-devtools"]');
      expect(delBtn).toBeTruthy();
      await act(async () => {
        delBtn.click();
        await flush(10);
      });
      const confirmBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('确认移除'));
      expect(confirmBtn).toBeTruthy();
      await act(async () => {
        confirmBtn.click();
        await flush(25);
      });
      expect(container.querySelector('[data-mcp-server="chrome-devtools"]')).toBeNull();
      expect(confirmSpy).not.toHaveBeenCalled();
      expect(fetchSpy).not.toHaveBeenCalled();
    } finally {
      window.confirm = origConfirm;
    }
  });

  it('falls back gracefully to read-only availableMcps when runner lacks mcp_catalog_v1 (501)', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;

    const machines = [
      {
        machineId: 'legacy-full',
        displayName: 'Legacy Full',
        role: 'full',
        transportMode: 'remote_ws',
        status: 'online',
        hasCredentials: true,
        capabilities: [],
        availableMcps: ['postgres-ro'],
        resources: {},
        updatedAt: Date.now(),
      },
    ];
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });
    vi.spyOn(api, 'getMachineMCPCatalog').mockRejectedValue(
      new ApiError(501, 'ERR_CAPABILITY_UNSUPPORTED', 'unsupported'),
    );

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines,
            actualHubMachineId: 'hub-node',
            effectiveLocalId: 'hub-node',
            expandedMachine: 'legacy-full',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll: vi.fn(),
          }),
        ),
      );
      await flush(25);
    });

    expect(container.textContent).toContain('暂不支持远程管理 mcp.json');
    expect(container.textContent).toContain('postgres-ro');
    expect(container.textContent).not.toContain('添加 / 粘贴 JSON');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('clears stdio secret draft rows when switching transport to HTTP/SSE and enforces strict preview import validation', async () => {
    const fetchSpy = vi.fn(() => {
      throw new Error('Unexpected live fetch in offline test');
    });
    globalThis.fetch = fetchSpy;

    const preview = createPreviewApi(Date.now(), false);
    const boot = await preview.bootstrap();
    const machines = boot.machines;

    // Preview import matches Runner atomic strict validation (rejects hostless URL, non-string args/env).
    await expect(
      preview.importMachineMCPs('hub-node', { rawJson: '{"no-host":{"type":"http","url":"https://:443/mcp"}}' }),
    ).rejects.toThrow();
    await expect(
      preview.importMachineMCPs('hub-node', { rawJson: '{"bad-args":{"command":"uvx","args":[123]}}' }),
    ).rejects.toThrow();
    await expect(
      preview.importMachineMCPs('hub-node', { rawJson: '{"bad-env":{"command":"uvx","env":{"PORT":8080}}}' }),
    ).rejects.toThrow();

    vi.spyOn(api, 'listMachines').mockImplementation(async () => (await preview.bootstrap()).machines);
    vi.spyOn(api, 'getArmStatus').mockImplementation(preview.getArmStatus);
    vi.spyOn(api, 'getMachineMCPCatalog').mockImplementation(preview.getMachineMCPCatalog);
    const upsertSpy = vi.spyOn(api, 'upsertMachineMCP').mockImplementation(preview.upsertMachineMCP);

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(SettingsMachinesSection, {
            machines,
            actualHubMachineId: 'hub-node',
            effectiveLocalId: 'hub-node',
            expandedMachine: 'hub-node',
            onToggleMachine: () => {},
            onClearExpanded: () => {},
            onOpenPair: () => {},
            onRefreshAll: vi.fn(),
          }),
        ),
      );
      await flush(25);
    });

    const addBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('添加 / 粘贴 JSON'));
    await act(async () => {
      addBtn.click();
      await flush(10);
    });
    const formTab = [...container.querySelectorAll('button')].find((b) => b.textContent?.trim() === '表单添加');
    await act(async () => {
      formTab.click();
      await flush(10);
    });

    const nativeInputSetter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
    const nameInput = container.querySelector('input[aria-label="MCP 名称"]');
    await act(async () => {
      nativeInputSetter.call(nameInput, 'remote-api');
      nameInput.dispatchEvent(new Event('input', { bubbles: true }));
      await flush(5);
    });

    // Add a stdio env secret draft, then switch transport to http -> draft MUST be cleared and NOT sent as setHeaders.
    const addVarBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('添加变量'));
    await act(async () => {
      addVarBtn.click();
      await flush(5);
    });
    const envKeyInput = container.querySelector('input[aria-label="环境变量名"]');
    const envValInput = container.querySelector('input[aria-label="环境变量值"]');
    await act(async () => {
      nativeInputSetter.call(envKeyInput, 'LOCAL_DB_PASSWORD');
      envKeyInput.dispatchEvent(new Event('input', { bubbles: true }));
      nativeInputSetter.call(envValInput, 'never-send-over-http');
      envValInput.dispatchEvent(new Event('input', { bubbles: true }));
      await flush(5);
    });

    const editor = container.querySelector('[data-mcp-editor="add"]');
    const httpBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'http');
    await act(async () => {
      httpBtn.click();
      await flush(10);
    });
    expect(container.querySelector('input[aria-label="Header 名"]')).toBeNull();

    const urlInput = container.querySelector('input[aria-label="服务 URL"]');
    await act(async () => {
      nativeInputSetter.call(urlInput, 'https://mcp.example.com/remote');
      urlInput.dispatchEvent(new Event('input', { bubbles: true }));
      await flush(5);
    });

    // Verify http -> sse preserves header drafts (same transport family).
    const addHdrBtn = [...container.querySelectorAll('button')].find((b) => b.textContent?.includes('添加 Header'));
    await act(async () => {
      addHdrBtn.click();
      await flush(5);
    });
    const hdrKeyInput = container.querySelector('input[aria-label="Header 名"]');
    const hdrValInput = container.querySelector('input[aria-label="Header 值"]');
    await act(async () => {
      nativeInputSetter.call(hdrKeyInput, 'X-API-Key');
      hdrKeyInput.dispatchEvent(new Event('input', { bubbles: true }));
      nativeInputSetter.call(hdrValInput, 'sse-hdr-token');
      hdrValInput.dispatchEvent(new Event('input', { bubbles: true }));
      await flush(5);
    });
    const sseBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'sse');
    await act(async () => {
      sseBtn.click();
      await flush(5);
    });
    expect(container.querySelector('input[aria-label="Header 名"]')?.value).toBe('X-API-Key');

    const saveBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent?.trim() === '保存');
    await act(async () => {
      saveBtn.click();
      await flush(25);
    });

    expect(upsertSpy).toHaveBeenCalledTimes(1);
    const [, savedName, savedReq] = upsertSpy.mock.calls[0];
    expect(savedName).toBe('remote-api');
    expect(savedReq.type).toBe('sse');
    expect(savedReq.setHeaders).toEqual({ 'X-API-Key': 'sse-hdr-token' });
    expect(savedReq.setHeaders).not.toHaveProperty('LOCAL_DB_PASSWORD');
    expect(savedReq.setEnv).toBeUndefined();
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});
