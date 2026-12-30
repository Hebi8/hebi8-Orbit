// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { QueryClient } from '@tanstack/react-query';
import { api, ApiError } from '../src/lib/api';
import { formatMCPArgsInput, isValidMCPHttpUrl, parseMCPArgsInput } from '../src/lib/mcp';
import { createPreviewApi } from '../src/preview/api';
import {
  clickEl,
  findButton,
  forbidLiveFetch,
  makeWorkerMachine,
  renderMachinesSection,
  setInputValue,
} from './support/machinesSection.mjs';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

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
    const fetchSpy = forbidLiveFetch();
    const getCatalogSpy = vi.spyOn(api, 'getMachineMCPCatalog');
    const machines = [
      makeWorkerMachine({ runnerCapabilities: ['mcp_catalog_v1'], availableMcps: ['postgres-ro'] }),
    ];
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });

    await renderMachinesSection({
      container,
      root,
      machines,
      actualHubMachineId: 'hub-node',
      expandedMachine: 'worker-1',
      waitMs: 15,
    });

    expect(container.textContent).toContain('按需 MCP（@mcp:）');
    expect(container.textContent).toContain('仅执行机器只读展示本机已启用项');
    expect(container.textContent).toContain('postgres-ro');
    expect(container.textContent).not.toContain('添加 / 粘贴 JSON');
    expect(getCatalogSpy).not.toHaveBeenCalled();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('supports toggle, JSON snippet import, masked secret edit, and 2-step delete without persisting secrets or calling window.confirm', async () => {
    const fetchSpy = forbidLiveFetch();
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

      await renderMachinesSection({
        container,
        root,
        qc,
        machines,
        actualHubMachineId: 'hub-node',
        expandedMachine: 'hub-node',
        waitMs: 25,
      });

      expect(container.textContent).toContain('chrome-devtools');
      expect(container.textContent).toContain('postgres-ro');
      expect(container.textContent).toContain('docs-http');
      expect(container.textContent).toContain('ENV ×1');
      expect(container.textContent).toContain('HEADER ×1');
      expect(container.textContent).not.toContain('preview-placeholder-secret');
      expect(container.textContent).not.toContain('preview-token');

      const docsSwitch = container.querySelector('button[role="switch"][aria-label="启用 docs-http"]');
      expect(docsSwitch?.getAttribute('aria-checked')).toBe('false');
      await clickEl(docsSwitch, 25);
      expect(container.querySelector('button[role="switch"][aria-label="启用 docs-http"]')?.getAttribute('aria-checked')).toBe('true');
      expect(qc.getQueryData(['bootstrap']).machines.find((m) => m.machineId === 'hub-node')?.availableMcps).toContain('docs-http');

      await clickEl(findButton(container, '添加 / 粘贴 JSON'));
      const ta = container.querySelector('textarea[aria-label="粘贴 MCP JSON"]');
      const secretVal = 'canary-ui-secret-999';
      await setInputValue(ta, `"blender": { "command": "uvx", "args": ["blender-mcp"], "env": { "BLENDER_TOKEN": "${secretVal}" } },`, 10);
      await clickEl(findButton(container, '导入并保存'), 25);
      expect(container.textContent).toContain('blender');
      expect(container.textContent).not.toContain(secretVal);
      expect(JSON.stringify(window.localStorage)).not.toContain(secretVal);
      expect(container.querySelector('textarea[aria-label="粘贴 MCP JSON"]')).toBeNull();

      const pgRow = container.querySelector('[data-mcp-server="postgres-ro"]');
      await clickEl(findButton(pgRow, '编辑'));
      expect(container.querySelector('button[role="switch"][aria-label="启用 postgres-ro"]')?.disabled).toBe(true);
      expect(container.textContent).toContain('DATABASE_URL');
      expect(container.textContent).toContain('••••••');
      await clickEl(findButton(container, '添加变量'));
      const keyInput = container.querySelector('input[aria-label="环境变量名"]');
      const valInput = container.querySelector('input[aria-label="环境变量值"]');
      expect(valInput?.getAttribute('type')).toBe('password');
      const formSecret = 'canary-form-secret-888';
      await setInputValue(keyInput, 'EXTRA_TOKEN');
      await setInputValue(valInput, formSecret, 10);
      await clickEl(findButton(container.querySelector('[data-mcp-editor="edit"]'), '保存', true), 25);
      expect(container.querySelector('[data-mcp-server="postgres-ro"]')?.textContent).toContain('ENV ×2');
      expect(container.textContent).not.toContain(formSecret);
      expect(JSON.stringify(window.localStorage)).not.toContain(formSecret);

      await clickEl(container.querySelector('button[aria-label="移除 chrome-devtools"]'));
      await clickEl(findButton(container, '确认移除'), 25);
      expect(container.querySelector('[data-mcp-server="chrome-devtools"]')).toBeNull();
      expect(confirmSpy).not.toHaveBeenCalled();
      expect(fetchSpy).not.toHaveBeenCalled();
    } finally {
      window.confirm = origConfirm;
    }
  });

  it('falls back gracefully to read-only availableMcps when runner lacks mcp_catalog_v1 (501)', async () => {
    const fetchSpy = forbidLiveFetch();
    const machines = [
      makeWorkerMachine({
        machineId: 'legacy-full',
        displayName: 'Legacy Full',
        role: 'full',
        availableMcps: ['postgres-ro'],
      }),
    ];
    vi.spyOn(api, 'listMachines').mockResolvedValue(machines);
    vi.spyOn(api, 'getArmStatus').mockResolvedValue({ passkeyEnrolled: false, rpId: 'localhost' });
    vi.spyOn(api, 'getMachineMCPCatalog').mockRejectedValue(
      new ApiError(501, 'ERR_CAPABILITY_UNSUPPORTED', 'unsupported'),
    );

    await renderMachinesSection({
      container,
      root,
      machines,
      actualHubMachineId: 'hub-node',
      expandedMachine: 'legacy-full',
      waitMs: 25,
    });

    expect(container.textContent).toContain('暂不支持远程管理 mcp.json');
    expect(container.textContent).toContain('postgres-ro');
    expect(container.textContent).not.toContain('添加 / 粘贴 JSON');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('clears stdio secret draft rows when switching transport to HTTP/SSE and enforces strict preview import validation', async () => {
    const fetchSpy = forbidLiveFetch();
    const preview = createPreviewApi(Date.now(), false);
    const boot = await preview.bootstrap();
    const machines = boot.machines;

    for (const badJson of [
      '{"no-host":{"type":"http","url":"https://:443/mcp"}}',
      '{"bad-args":{"command":"uvx","args":[123]}}',
      '{"bad-env":{"command":"uvx","env":{"PORT":8080}}}',
    ]) {
      await expect(preview.importMachineMCPs('hub-node', { rawJson: badJson })).rejects.toThrow();
    }

    vi.spyOn(api, 'listMachines').mockImplementation(async () => (await preview.bootstrap()).machines);
    vi.spyOn(api, 'getArmStatus').mockImplementation(preview.getArmStatus);
    vi.spyOn(api, 'getMachineMCPCatalog').mockImplementation(preview.getMachineMCPCatalog);
    const upsertSpy = vi.spyOn(api, 'upsertMachineMCP').mockImplementation(preview.upsertMachineMCP);

    await renderMachinesSection({
      container,
      root,
      machines,
      actualHubMachineId: 'hub-node',
      expandedMachine: 'hub-node',
      waitMs: 25,
    });

    await clickEl(findButton(container, '添加 / 粘贴 JSON'));
    await clickEl(findButton(container, '表单添加', true));
    await setInputValue(container.querySelector('input[aria-label="MCP 名称"]'), 'remote-api');

    await clickEl(findButton(container, '添加变量'), 5);
    await setInputValue(container.querySelector('input[aria-label="环境变量名"]'), 'LOCAL_DB_PASSWORD');
    await setInputValue(container.querySelector('input[aria-label="环境变量值"]'), 'never-send-over-http');

    const editor = container.querySelector('[data-mcp-editor="add"]');
    await clickEl(findButton(editor, 'http', true));
    expect(container.querySelector('input[aria-label="Header 名"]')).toBeNull();

    await setInputValue(container.querySelector('input[aria-label="服务 URL"]'), 'https://mcp.example.com/remote');
    await clickEl(findButton(container, '添加 Header'), 5);
    await setInputValue(container.querySelector('input[aria-label="Header 名"]'), 'X-API-Key');
    await setInputValue(container.querySelector('input[aria-label="Header 值"]'), 'sse-hdr-token');
    await clickEl(findButton(editor, 'sse', true), 5);
    expect(container.querySelector('input[aria-label="Header 名"]')?.value).toBe('X-API-Key');

    await clickEl(findButton(editor, '保存', true), 25);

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
