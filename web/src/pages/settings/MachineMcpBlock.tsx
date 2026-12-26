import { useCallback, useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Pencil, Plus, RefreshCw, Trash2, X } from 'lucide-react';
import type {
  BootstrapResponse,
  MachineMCPCatalogResponse,
  MachineMCPServerView,
  MachineMCPTransport,
  MachineView,
  UpsertMachineMCPRequest,
} from '../../generated/protocol';
import { useMachineMCPCatalog } from '../../hooks/queries';
import { ApiError, api, errMsg } from '../../lib/api';
import { useImeGuard } from '../../lib/ime';
import {
  MAX_IMPORT_MCP_JSON_BYTES,
  formatMCPArgsInput,
  isValidMCPHttpUrl,
  isValidMCPName,
  normalizeMCPNames,
  parseMCPArgsInput,
  summarizeMCPServer,
} from '../../lib/mcp';
import { toast } from '../../store/useWorkbenchStore';

interface SecretDraftRow {
  id: number;
  key: string;
  value: string;
}

export interface MachineMcpBlockProps {
  machine: MachineView;
  isWorker: boolean;
}

function isSecretFamilyCompatible(a: MachineMCPTransport | null, b: MachineMCPTransport): boolean {
  if (!a) return false;
  return (a === 'stdio') === (b === 'stdio');
}

export function MachineMcpBlock({ machine, isWorker }: MachineMcpBlockProps) {
  const qc = useQueryClient();
  const ime = useImeGuard();

  const online = machine.status === 'online';
  const hasCapsList = (machine.runnerCapabilities ?? []).length > 0;
  const supportsCatalog = !hasCapsList || (machine.runnerCapabilities ?? []).includes('mcp_catalog_v1');
  const queryEnabled = !isWorker && online && supportsCatalog;

  const catalogQ = useMachineMCPCatalog(machine.machineId, queryEnabled);

  const [panelMode, setPanelMode] = useState<'closed' | 'add' | 'edit'>('closed');
  const [addTab, setAddTab] = useState<'json' | 'form'>('json');
  const [editingName, setEditingName] = useState('');
  const [editingOriginType, setEditingOriginType] = useState<MachineMCPTransport | null>(null);
  const [existingSecretKeys, setExistingSecretKeys] = useState<string[]>([]);
  const [deletedSecretKeys, setDeletedSecretKeys] = useState<string[]>([]);

  // Form & JSON states are strictly ephemeral in-memory state (never persisted to localStorage).
  const [rawJson, setRawJson] = useState('');
  const [nameDraft, setNameDraft] = useState('');
  const [typeDraft, setTypeDraft] = useState<MachineMCPTransport>('stdio');
  const [enabledDraft, setEnabledDraft] = useState(true);
  const [commandDraft, setCommandDraft] = useState('');
  const [argsDraft, setArgsDraft] = useState('');
  const [urlDraft, setUrlDraft] = useState('');
  const [secretRows, setSecretRows] = useState<SecretDraftRow[]>([]);
  const [nextSecretRowId, setNextSecretRowId] = useState(1);

  const [formError, setFormError] = useState('');
  const [saving, setSaving] = useState(false);
  const [busyName, setBusyName] = useState<string | null>(null);
  const [confirmDeleteName, setConfirmDeleteName] = useState<string | null>(null);

  const clearEphemeralEditor = useCallback(() => {
    setPanelMode('closed');
    setEditingName('');
    setEditingOriginType(null);
    setExistingSecretKeys([]);
    setDeletedSecretKeys([]);
    setRawJson('');
    setNameDraft('');
    setTypeDraft('stdio');
    setEnabledDraft(true);
    setCommandDraft('');
    setArgsDraft('');
    setUrlDraft('');
    setSecretRows([]);
    setFormError('');
  }, []);

  // Wipe ephemeral secret/JSON state when switching machines or unmounting.
  useEffect(() => {
    clearEphemeralEditor();
    setConfirmDeleteName(null);
    return () => {
      setRawJson('');
      setSecretRows([]);
    };
  }, [machine.machineId, clearEphemeralEditor]);

  // Dismiss inline 2-step delete confirmation on outside click or Escape.
  useEffect(() => {
    if (!confirmDeleteName) return;
    const onDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement | null;
      if (target?.closest('[data-mcp-delete-confirm]')) return;
      setConfirmDeleteName(null);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setConfirmDeleteName(null);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [confirmDeleteName]);

  const applyCatalogUpdate = useCallback(
    (next: MachineMCPCatalogResponse) => {
      qc.setQueryData<MachineMCPCatalogResponse>(['machine-mcps', machine.machineId], next);
      const nextAvail = normalizeMCPNames(next.availableMcps);
      qc.setQueryData<MachineView[]>(['machines'], (prev) =>
        prev
          ? prev.map((item) =>
              item.machineId === machine.machineId ? { ...item, availableMcps: nextAvail } : item,
            )
          : prev,
      );
      qc.setQueryData<BootstrapResponse>(['bootstrap'], (prev) =>
        prev
          ? {
              ...prev,
              machines: prev.machines.map((item) =>
                item.machineId === machine.machineId ? { ...item, availableMcps: nextAvail } : item,
              ),
            }
          : prev,
      );
      void qc.invalidateQueries({ queryKey: ['machines'] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    [qc, machine.machineId],
  );

  const fallbackMcps = useMemo(() => normalizeMCPNames(machine.availableMcps), [machine.availableMcps]);

  const isUnsupportedErr =
    catalogQ.error instanceof ApiError &&
    (catalogQ.error.status === 501 || catalogQ.error.code === 'ERR_CAPABILITY_UNSUPPORTED');
  const isOfflineErr =
    catalogQ.error instanceof ApiError &&
    (catalogQ.error.status === 503 || catalogQ.error.code === 'ERR_MACHINE_OFFLINE');

  const readOnlyState = isWorker
    ? { attr: 'worker', note: '受限节点仅只读展示本机已启用项' }
    : !online || isOfflineErr
      ? { attr: 'unavailable', note: '设备离线，仅只读展示上次同步的已启用项' }
      : !supportsCatalog || isUnsupportedErr
        ? { attr: 'unavailable', note: '当前 Runner 版本暂不支持远程管理 mcp.json，仅只读展示已启用项' }
        : null;

  if (readOnlyState) {
    return (
      <div className="mcp-block" data-mcp-readonly={readOnlyState.attr}>
        <div className="ag-block-hd">
          <div className="ag-block-title-wrap">
            <span className="ag-block-lbl">按需 MCP（@mcp:）</span>
            <span className="ag-sub-note">{readOnlyState.note}</span>
          </div>
        </div>
        <div className="mcp-ro-chips">
          {fallbackMcps.length === 0 ? (
            <span className="faint" style={{ fontSize: 12 }}>
              未配置可选 MCP
            </span>
          ) : (
            fallbackMcps.map((name) => (
              <span className="mcp-ro-chip mono" key={name}>
                {name}
              </span>
            ))
          )}
        </div>
      </div>
    );
  }

  const catalog = catalogQ.data;
  const servers = catalog?.servers ?? [];

  const openAddPanel = () => {
    setConfirmDeleteName(null);
    if (panelMode === 'add') {
      clearEphemeralEditor();
      return;
    }
    clearEphemeralEditor();
    setPanelMode('add');
    setAddTab('json');
  };

  const openEditPanel = (srv: MachineMCPServerView) => {
    setConfirmDeleteName(null);
    if (panelMode === 'edit' && editingName === srv.name) {
      clearEphemeralEditor();
      return;
    }
    clearEphemeralEditor();
    setPanelMode('edit');
    setAddTab('form');
    setEditingName(srv.name);
    setEditingOriginType(srv.type);
    setNameDraft(srv.name);
    setTypeDraft(srv.type);
    setEnabledDraft(srv.enabled);
    setCommandDraft(srv.command ?? '');
    setArgsDraft(formatMCPArgsInput(srv.args));
    setUrlDraft(srv.url ?? '');
    setExistingSecretKeys(srv.type === 'stdio' ? [...(srv.envKeys ?? [])] : [...(srv.headerKeys ?? [])]);
    setDeletedSecretKeys([]);
  };

  const handleToggleEnabled = async (srv: MachineMCPServerView) => {
    if (busyName || saving) return;
    setBusyName(srv.name);
    try {
      const req: UpsertMachineMCPRequest = {
        type: srv.type,
        enabled: !srv.enabled,
        ...(srv.type === 'stdio'
          ? { command: srv.command ?? '', args: srv.args ?? [] }
          : { url: srv.url ?? '' }),
      };
      const updated = await api.upsertMachineMCP(machine.machineId, srv.name, req);
      applyCatalogUpdate(updated);
      if (panelMode === 'edit' && editingName === srv.name) {
        setEnabledDraft(req.enabled);
      }
      toast(req.enabled ? `已启用 ${srv.name}` : `已停用 ${srv.name}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusyName(null);
    }
  };

  const handleDelete = async (name: string) => {
    if (busyName || saving) return;
    setBusyName(name);
    setConfirmDeleteName(null);
    try {
      const updated = await api.deleteMachineMCP(machine.machineId, name);
      applyCatalogUpdate(updated);
      if (panelMode === 'edit' && editingName === name) {
        clearEphemeralEditor();
      }
      toast(`已移除 ${name}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusyName(null);
    }
  };

  const handleImportJson = async () => {
    if (saving) return;
    const text = rawJson.trim();
    if (!text) {
      setFormError('请先粘贴 MCP JSON 配置');
      return;
    }
    const byteLen = new TextEncoder().encode(rawJson).length;
    if (byteLen > MAX_IMPORT_MCP_JSON_BYTES) {
      setFormError(`JSON 内容不能超过 ${Math.floor(MAX_IMPORT_MCP_JSON_BYTES / 1024)} KiB`);
      return;
    }
    setSaving(true);
    setFormError('');
    try {
      const updated = await api.importMachineMCPs(machine.machineId, { rawJson });
      applyCatalogUpdate(updated);
      clearEphemeralEditor();
      toast('已导入 MCP 配置');
    } catch (e) {
      setFormError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  const handleSaveForm = async () => {
    if (saving) return;
    const targetName = panelMode === 'edit' ? editingName : nameDraft.trim();
    if (!isValidMCPName(targetName)) {
      setFormError('名称仅支持字母、数字、.、_、-，且不能使用保留名 orbit');
      return;
    }

    const secretOverlay: Record<string, string> = {};
    for (const row of secretRows) {
      const k = row.key.trim();
      if (!k && row.value === '') continue;
      if (!k) {
        setFormError(typeDraft === 'stdio' ? '请填写环境变量名称' : '请填写 Header 名称');
        return;
      }
      secretOverlay[k] = row.value;
    }

    const keepSecretDeletes =
      panelMode === 'edit' && isSecretFamilyCompatible(editingOriginType, typeDraft)
        ? deletedSecretKeys
        : [];

    let req: UpsertMachineMCPRequest;
    if (typeDraft === 'stdio') {
      const cmd = commandDraft.trim();
      if (!cmd) {
        setFormError('请填写启动命令（如 uvx 或 npx）');
        return;
      }
      const parsedArgs = parseMCPArgsInput(argsDraft);
      req = {
        type: 'stdio',
        enabled: enabledDraft,
        command: cmd,
        ...(parsedArgs.length > 0 ? { args: parsedArgs } : {}),
        ...(Object.keys(secretOverlay).length > 0 ? { setEnv: secretOverlay } : {}),
        ...(keepSecretDeletes.length > 0 ? { deleteEnvKeys: keepSecretDeletes } : {}),
      };
    } else {
      const cleanUrl = urlDraft.trim();
      if (!isValidMCPHttpUrl(cleanUrl)) {
        setFormError('请填写有效的 http:// 或 https:// 地址');
        return;
      }
      req = {
        type: typeDraft,
        enabled: enabledDraft,
        url: cleanUrl,
        ...(Object.keys(secretOverlay).length > 0 ? { setHeaders: secretOverlay } : {}),
        ...(keepSecretDeletes.length > 0 ? { deleteHeaderKeys: keepSecretDeletes } : {}),
      };
    }

    setSaving(true);
    setFormError('');
    try {
      const updated = await api.upsertMachineMCP(machine.machineId, targetName, req);
      applyCatalogUpdate(updated);
      clearEphemeralEditor();
      toast(panelMode === 'edit' ? `已更新 ${targetName}` : `已添加 ${targetName}`);
    } catch (e) {
      setFormError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  const handleSelectTransport = (next: MachineMCPTransport) => {
    if (!isSecretFamilyCompatible(typeDraft, next)) {
      setSecretRows([]);
      setDeletedSecretKeys([]);
    }
    setTypeDraft(next);
    setFormError('');
  };

  const addSecretRow = () => {
    const id = nextSecretRowId;
    setNextSecretRowId(id + 1);
    setSecretRows((rows) => [...rows, { id, key: '', value: '' }]);
  };

  const compatibleExistingKeys =
    panelMode === 'edit' && isSecretFamilyCompatible(editingOriginType, typeDraft)
      ? existingSecretKeys.filter((k) => !deletedSecretKeys.includes(k))
      : [];

  return (
    <div className="mcp-block" data-mcp-block={machine.machineId}>
      <div className="ag-block-hd">
        <div className="ag-block-title-wrap">
          <span className="ag-block-lbl">按需 MCP（@mcp:）</span>
          {catalog?.configPath && (
            <span className="ag-sub-note mono" title={catalog.configPath}>
              {catalog.configPath}
            </span>
          )}
        </div>
        <div className="ag-block-acts">
          <button
            type="button"
            className="btn ghost sm"
            onClick={openAddPanel}
          >
            <Plus size={12} strokeWidth={1.8} /> 添加 / 粘贴 JSON
          </button>
        </div>
      </div>

      {catalogQ.isPending && !catalog ? (
        <div className="faint" style={{ fontSize: 12, padding: '2px 2px' }}>
          正在读取本机 mcp.json…
        </div>
      ) : catalogQ.isError && !catalog ? (
        <div className="mcp-err-bar">
          <span className="bad-t" style={{ fontSize: 11.5 }}>
            {errMsg(catalogQ.error)}
          </span>
          <button
            type="button"
            className="btn ghost sm"
            onClick={() => void catalogQ.refetch()}
          >
            <RefreshCw size={11} strokeWidth={1.7} /> 重试
          </button>
        </div>
      ) : servers.length === 0 ? (
        <div className="faint" style={{ fontSize: 12, padding: '2px 2px' }}>
          未配置可选 MCP · 仅在会话中输入 <code className="mono">@mcp:</code> 时按需挂载
        </div>
      ) : (
        <div className="mcp-list">
          {servers.map((srv) => {
            const summary = summarizeMCPServer(srv);
            const envCount = srv.envKeys?.length ?? 0;
            const headerCount = srv.headerKeys?.length ?? 0;
            const isEditing = panelMode === 'edit' && editingName === srv.name;
            const isBusy = busyName === srv.name;
            return (
              <div
                key={srv.name}
                data-mcp-server={srv.name}
                className={`mcp-row ${srv.enabled ? '' : 'is-disabled'}`}
              >
                <div className="mcp-row-main">
                  <div className="mcp-row-top">
                    <span className="mcp-row-name mono ell">{srv.name}</span>
                    <span className="mcp-tag mono">{srv.type}</span>
                    {envCount > 0 && <span className="mcp-tag mono">ENV ×{envCount}</span>}
                    {headerCount > 0 && <span className="mcp-tag mono">HEADER ×{headerCount}</span>}
                  </div>
                  {summary && (
                    <div className="mcp-row-sub mono ell" title={summary}>
                      {summary}
                    </div>
                  )}
                </div>
                <div className="mcp-row-acts">
                  <button
                    type="button"
                    role="switch"
                    aria-checked={srv.enabled}
                    aria-label={`启用 ${srv.name}`}
                    className={`set-switch sm ${srv.enabled ? 'on' : ''}`}
                    disabled={isBusy || saving || isEditing}
                    onClick={() => void handleToggleEnabled(srv)}
                  >
                    <span className="set-switch-thumb" />
                  </button>
                  <button
                    type="button"
                    className={`btn ghost sm ${isEditing ? 'is-active' : ''}`}
                    disabled={isBusy || saving}
                    onClick={() => openEditPanel(srv)}
                  >
                    <Pencil size={11} strokeWidth={1.7} /> 编辑
                  </button>
                  {confirmDeleteName === srv.name ? (
                    <button
                      type="button"
                      data-mcp-delete-confirm="1"
                      className="btn sm set-mach-rm-confirm"
                      disabled={isBusy || saving}
                      onClick={() => void handleDelete(srv.name)}
                    >
                      <Trash2 size={11.5} strokeWidth={1.8} /> 确认移除
                    </button>
                  ) : (
                    <button
                      type="button"
                      data-mcp-delete-confirm="1"
                      className="ib mcp-del-btn"
                      aria-label={`移除 ${srv.name}`}
                      title={`移除 ${srv.name}`}
                      disabled={isBusy || saving}
                      onClick={() => setConfirmDeleteName(srv.name)}
                    >
                      <Trash2 size={12.5} strokeWidth={1.7} />
                    </button>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}

      {panelMode !== 'closed' && (
        <div className="mcp-editor" data-mcp-editor={panelMode}>
          <div className="mcp-editor-hd">
            {panelMode === 'add' ? (
              <div className="role-seg">
                <button
                  type="button"
                  className={addTab === 'json' ? 'on' : ''}
                  onClick={() => {
                    setAddTab('json');
                    setFormError('');
                  }}
                >
                  粘贴 JSON
                </button>
                <button
                  type="button"
                  className={addTab === 'form' ? 'on' : ''}
                  onClick={() => {
                    setAddTab('form');
                    setFormError('');
                  }}
                >
                  表单添加
                </button>
              </div>
            ) : (
              <span className="mcp-editor-title mono">编辑 · {editingName}</span>
            )}
            <button
              type="button"
              className="ib"
              aria-label="关闭 MCP 编辑器"
              onClick={clearEphemeralEditor}
            >
              <X size={13} strokeWidth={1.7} />
            </button>
          </div>

          {panelMode === 'add' && addTab === 'json' ? (
            <div className="mcp-editor-body">
              <textarea
                className="field mono mcp-json-ta"
                rows={6}
                aria-label="粘贴 MCP JSON"
                autoComplete="off"
                spellCheck={false}
                placeholder={'{\n  "mcpServers": {\n    "blender": { "command": "uvx", "args": ["blender-mcp"] }\n  }\n}\n或直接粘贴 "blender": { "command": "uvx", "args": ["blender-mcp"] }'}
                value={rawJson}
                disabled={saving}
                onChange={(e) => {
                  setRawJson(e.target.value);
                  if (formError) setFormError('');
                }}
              />
              <div className="faint" style={{ fontSize: 11 }}>
                仅写入目标机器本地 <code className="mono">mcp.json</code>（0600），密钥不会存入 Hub 或浏览器本地存储
              </div>
              {formError && <div className="bad-t" style={{ fontSize: 11.5 }}>{formError}</div>}
              <div className="mcp-editor-ft">
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={saving || !rawJson.trim()}
                  onClick={() => void handleImportJson()}
                >
                  {saving ? '导入中…' : '导入并保存'}
                </button>
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={saving}
                  onClick={clearEphemeralEditor}
                >
                  取消
                </button>
              </div>
            </div>
          ) : (
            <div className="mcp-editor-body">
              <div className="mcp-form-row">
                <label className="mcp-field-lbl muted" htmlFor={`mcp-name-${machine.machineId}`}>
                  名称
                </label>
                <input
                  id={`mcp-name-${machine.machineId}`}
                  className="field mono"
                  style={{ maxWidth: 220 }}
                  aria-label="MCP 名称"
                  placeholder="例如 blender 或 postgres-ro"
                  value={nameDraft}
                  disabled={saving || panelMode === 'edit'}
                  autoComplete="off"
                  spellCheck={false}
                  onChange={(e) => {
                    setNameDraft(e.target.value);
                    if (formError) setFormError('');
                  }}
                  {...ime.compositionProps}
                />
                <div className="role-seg" style={{ marginLeft: 'auto' }}>
                  {(['stdio', 'http', 'sse'] as const).map((t) => (
                    <button
                      key={t}
                      type="button"
                      className={typeDraft === t ? 'on' : ''}
                      disabled={saving}
                      onClick={() => handleSelectTransport(t)}
                    >
                      {t}
                    </button>
                  ))}
                </div>
              </div>

              {typeDraft === 'stdio' ? (
                <>
                  <div className="mcp-form-row">
                    <label className="mcp-field-lbl muted" htmlFor={`mcp-cmd-${machine.machineId}`}>
                      命令
                    </label>
                    <input
                      id={`mcp-cmd-${machine.machineId}`}
                      className="field mono"
                      aria-label="命令"
                      placeholder="例如 uvx、npx 或 /usr/local/bin/server"
                      value={commandDraft}
                      disabled={saving}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => {
                        setCommandDraft(e.target.value);
                        if (formError) setFormError('');
                      }}
                      {...ime.compositionProps}
                    />
                  </div>
                  <div className="mcp-form-row">
                    <label className="mcp-field-lbl muted" htmlFor={`mcp-args-${machine.machineId}`}>
                      参数
                    </label>
                    <input
                      id={`mcp-args-${machine.machineId}`}
                      className="field mono"
                      aria-label="参数"
                      placeholder="空格分隔，含空格参数请用引号，如 -y blender-mcp"
                      value={argsDraft}
                      disabled={saving}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => setArgsDraft(e.target.value)}
                      {...ime.compositionProps}
                    />
                  </div>
                </>
              ) : (
                <div className="mcp-form-row">
                  <label className="mcp-field-lbl muted" htmlFor={`mcp-url-${machine.machineId}`}>
                    URL
                  </label>
                  <input
                    id={`mcp-url-${machine.machineId}`}
                    className="field mono"
                    aria-label="服务 URL"
                    placeholder="https://mcp.example.com/mcp"
                    value={urlDraft}
                    disabled={saving}
                    autoComplete="off"
                    spellCheck={false}
                    onChange={(e) => {
                      setUrlDraft(e.target.value);
                      if (formError) setFormError('');
                    }}
                    {...ime.compositionProps}
                  />
                </div>
              )}

              <div className="mcp-secrets-sec">
                <div className="mcp-secrets-hd">
                  <span className="muted" style={{ fontSize: 11.5 }}>
                    {typeDraft === 'stdio' ? '环境变量（仅写入，不回显明文）' : '请求头（仅写入，不回显明文）'}
                  </span>
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={saving}
                    onClick={addSecretRow}
                  >
                    <Plus size={11} strokeWidth={1.8} /> {typeDraft === 'stdio' ? '添加变量' : '添加 Header'}
                  </button>
                </div>

                {panelMode === 'edit' &&
                  editingOriginType &&
                  !isSecretFamilyCompatible(editingOriginType, typeDraft) &&
                  existingSecretKeys.length > 0 && (
                    <div className="faint" style={{ fontSize: 11 }}>
                      切换传输类型后，保存时将清除原类型的已存密钥
                    </div>
                  )}

                {compatibleExistingKeys.length > 0 && (
                  <div className="mcp-secret-pills">
                    {compatibleExistingKeys.map((key) => (
                      <span className="mcp-secret-pill mono" key={key}>
                        <span>{key}</span>
                        <span className="faint">••••••</span>
                        <button
                          type="button"
                          aria-label={`移除密钥 ${key}`}
                          disabled={saving}
                          onClick={() => setDeletedSecretKeys((prev) => [...prev, key])}
                        >
                          ×
                        </button>
                      </span>
                    ))}
                  </div>
                )}

                {panelMode === 'edit' &&
                  isSecretFamilyCompatible(editingOriginType, typeDraft) &&
                  deletedSecretKeys.length > 0 && (
                    <div className="faint" style={{ fontSize: 11, display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                      <span>保存时将删除：{deletedSecretKeys.join(', ')}</span>
                      <button
                        type="button"
                        className="btn ghost sm"
                        style={{ height: 20, padding: '0 6px', fontSize: 10.5 }}
                        onClick={() => setDeletedSecretKeys([])}
                      >
                        撤销
                      </button>
                    </div>
                  )}

                {secretRows.map((row) => (
                  <div className="mcp-secret-input-row" key={row.id}>
                    <input
                      className="field mono"
                      style={{ flex: '0 1 170px' }}
                      placeholder={typeDraft === 'stdio' ? 'KEY' : 'Header-Name'}
                      aria-label={typeDraft === 'stdio' ? '环境变量名' : 'Header 名'}
                      value={row.key}
                      disabled={saving}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => {
                        const val = e.target.value;
                        setSecretRows((rows) => rows.map((r) => (r.id === row.id ? { ...r, key: val } : r)));
                      }}
                    />
                    <input
                      type="password"
                      className="field mono"
                      style={{ flex: '1 1 180px' }}
                      placeholder="VALUE（仅写入，不回显）"
                      aria-label={typeDraft === 'stdio' ? '环境变量值' : 'Header 值'}
                      value={row.value}
                      disabled={saving}
                      autoComplete="off"
                      spellCheck={false}
                      onChange={(e) => {
                        const val = e.target.value;
                        setSecretRows((rows) => rows.map((r) => (r.id === row.id ? { ...r, value: val } : r)));
                      }}
                    />
                    <button
                      type="button"
                      className="ib"
                      aria-label="移除该行"
                      disabled={saving}
                      onClick={() => setSecretRows((rows) => rows.filter((r) => r.id !== row.id))}
                    >
                      <X size={12} strokeWidth={1.7} />
                    </button>
                  </div>
                ))}
              </div>

              {formError && <div className="bad-t" style={{ fontSize: 11.5 }}>{formError}</div>}

              <div className="mcp-editor-ft">
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={saving}
                  onClick={() => void handleSaveForm()}
                >
                  {saving ? '保存中…' : '保存'}
                </button>
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={saving}
                  onClick={clearEphemeralEditor}
                >
                  取消
                </button>
                <label className="mcp-enable-check muted" style={{ marginLeft: 'auto' }}>
                  <input
                    type="checkbox"
                    checked={enabledDraft}
                    disabled={saving}
                    onChange={(e) => setEnabledDraft(e.target.checked)}
                  />
                  <span>启用</span>
                </label>
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
