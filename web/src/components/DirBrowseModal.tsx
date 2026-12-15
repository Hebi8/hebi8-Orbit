import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowUp, Check, ChevronRight, GitBranch, Pencil, X } from 'lucide-react';
import { WorkbenchIcon } from './WorkbenchIcon';
import type { BootstrapResponse, DirEntryView, ListDirsResponse, MachineView, ProjectPartKind } from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import { activeBrowseRoot, browseRoots, candidateBrowseRoot } from '../lib/browseRoots';
import { paths } from '../lib/router';
import { selectOrbitPhase, useResting, useWorkbenchStore } from '../store/useWorkbenchStore';
import { cleanMachineName } from '../lib/format';
import { createImeGuardController, useImeGuard } from '../lib/ime';
import { DeviceRoleIcon } from './DeviceRoleIcon';

export interface CodexDirSelection {
  machineId: string;
  absPath: string;
  isGit: boolean;
  branch?: string;
  entryName?: string;
}

interface OutsideRoot {
  machineId: string;
  rawPath: string;
  code: 'ERR_PATH_OUTSIDE_ROOT';
  localLimit: boolean;
}

interface CrumbItem {
  label: string;
  path: string;
}

function formatBrowseError(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.code) {
      case 'ERR_PATH_OUTSIDE_ROOT':
        return '路径超出该设备允许访问的根目录范围';
      case 'ERR_DIR_NOT_FOUND':
        return '目录不存在，请检查路径是否正确';
      case 'ERR_NOT_A_DIRECTORY':
        return '该路径不是目录，请选择文件夹';
      case 'ERR_PERMISSION_DENIED':
        return '无权访问该目录';
      case 'ERR_MACHINE_OFFLINE':
        return '目标设备当前离线，无法浏览目录';
      default:
        break;
    }
  }
  return errMsg(err);
}

function formatDisplayPath(fullPath: string, homePath: string): string {
  const windows = /^[a-z]:[\\/]|^\\\\/i.test(fullPath);
  const path = windows ? fullPath.replaceAll('\\', '/') : fullPath;
  const home = (windows ? homePath.replaceAll('\\', '/') : homePath).replace(/\/+$/, '');
  const prefix = path.slice(0, home.length);
  if (home && (windows ? prefix.toLowerCase() === home.toLowerCase() : prefix === home)) {
    const rest = path.slice(home.length);
    if (!rest || rest.startsWith('/')) return '~' + rest;
  }
  return path;
}

function buildBreadcrumbs(curPath: string, homePath: string): CrumbItem[] {
  const path = formatDisplayPath(curPath, homePath);
  const root = path.match(/^(?:~|[a-z]:\/|\/\/[^/]+\/[^/]+|\/)/i)![0];
  const crumbs = [{ label: root, path: root }];
  let target = root;
  for (const segment of path.slice(root.length).split('/').filter(Boolean)) {
    target = target.replace(/\/$/, '') + '/' + segment;
    crumbs.push({ label: segment, path: target });
  }
  return crumbs;
}

/**
 * Shared Codex-style cross-machine directory browser:
 * - Defaults to `~` (home directory) on normal machines and seamlessly lands on allowed root for restricted workers.
 * - Single-row clickable breadcrumb bar that switches in-place to an editable path input with structured error feedback.
 * - Single source of truth (`curPath` + `focusIdx`) ensuring 100% consistency between mouse single-click, double-click,
 *   `›` enter button, and keyboard navigation (`↑`/`↓`/`Enter`/`Backspace`).
 * - Never intercepts `Enter` when focus is on Confirm / Cancel / other interactive buttons.
 */
export function CodexDirBrowser({
  machines,
  machineId,
  onMachineChange,
  initialPath,
  activeDutyMachineId,
  currentMachineId,
  confirmLabel,
  cancelLabel,
  submitting = false,
  keyboardActive = true,
  onSelectionChange,
  onConfirm,
  onCancel,
}: {
  machines: MachineView[];
  machineId: string;
  onMachineChange: (mid: string) => void;
  initialPath?: string;
  activeDutyMachineId?: string;
  currentMachineId?: string;
  confirmLabel: string;
  cancelLabel?: string;
  submitting?: boolean;
  keyboardActive?: boolean;
  onSelectionChange?: (sel: CodexDirSelection | null) => void;
  onConfirm: (sel: CodexDirSelection) => Promise<void> | void;
  onCancel?: () => void;
}) {
  const eligible = useMemo(
    () => machines.filter((m) => m.transportMode !== 'ssh_outbound' && m.status === 'online'),
    [machines],
  );

  const qc = useQueryClient();
  const resting = useResting();
  const [denied, setDenied] = useState<OutsideRoot | null>(null);
  const [authorizing, setAuthorizing] = useState(false);
  const [curPath, setCurPath] = useState('');
  const [homePath, setHomePath] = useState('');
  const [parentPath, setParentPath] = useState('');
  const [curIsGit, setCurIsGit] = useState(false);
  const [curBranch, setCurBranch] = useState<string | undefined>(undefined);
  const [entries, setEntries] = useState<DirEntryView[]>([]);
  const [focusIdx, setFocusIdx] = useState(-1);
  const [editingPath, setEditingPath] = useState(false);
  const [pathDraft, setPathDraft] = useState('');
  const [loadedMachineId, setLoadedMachineId] = useState('');
  const [loading, setLoading] = useState(false);
  const [validating, setValidating] = useState(false);
  const [error, setError] = useState('');

  const reqSeqRef = useRef(0);
  const validateSeqRef = useRef(0);
  const activeMachineRef = useRef(machineId);
  activeMachineRef.current = machineId;
  const initialMachineRef = useRef(machineId);
  const listRef = useRef<HTMLDivElement | null>(null);
  const pathInputRef = useRef<HTMLInputElement | null>(null);
  const lastClickRef = useRef<{ path: string; at: number }>({ path: '', at: 0 });
  const lastEnteredRef = useRef<{ path: string; at: number }>({ path: '', at: 0 });
  const ime = useImeGuard();

  const machine = eligible.find((m) => m.machineId === machineId);
  const windows = machine?.os === 'windows' || /^[a-z]:[\\/]|^\\\\/i.test(homePath);
  const roots = browseRoots(machine?.allowedRoots, homePath, windows);
  const activeRoot = activeBrowseRoot(roots, curPath, homePath, windows);
  const candidate = denied ? candidateBrowseRoot(denied.rawPath, homePath, windows) : '';

  const cancelPending = useCallback(() => {
    reqSeqRef.current++;
    validateSeqRef.current++;
    setLoading(false);
    setValidating(false);
    setAuthorizing(false);
    setDenied(null);
    setError('');
  }, []);

  useLayoutEffect(() => () => {
    reqSeqRef.current++;
    validateSeqRef.current++;
  }, [machineId, initialPath]);

  const showListing = useCallback((res: ListDirsResponse, isGit = false, branch?: string) => {
    setCurPath(res.path);
    setHomePath(res.homePath);
    setParentPath(res.parentPath ?? '');
    setCurIsGit(isGit);
    setCurBranch(branch);
    setEntries(res.entries);
    setFocusIdx(-1);
    setEditingPath(false);
    setPathDraft(formatDisplayPath(res.path, res.homePath));
    setLoadedMachineId(res.machineId);
    lastClickRef.current = { path: '', at: 0 };
    if (listRef.current) listRef.current.scrollTop = 0;
  }, []);

  const reportFailure = useCallback((mid: string, rawPath: string, e: unknown, localLimit = false) => {
    if (rawPath && e instanceof ApiError && e.code === 'ERR_PATH_OUTSIDE_ROOT') {
      setDenied({ machineId: mid, rawPath, code: e.code, localLimit });
      setPathDraft(rawPath);
      setEditingPath(true);
    } else {
      setError(formatBrowseError(e));
    }
  }, []);

  const loadDir = useCallback(
    async (
      mid: string,
      targetPath?: string,
      opts?: { knownIsGit?: boolean; knownBranch?: string; initial?: boolean; afterGrant?: boolean },
    ) => {
      if (!mid) return;
      cancelPending();
      const seq = reqSeqRef.current;
      const current = () => seq === reqSeqRef.current && activeMachineRef.current === mid;
      setLoading(true);
      try {
        const res = await api.listMachineDirs(mid, targetPath);
        if (current()) showListing(res, opts?.knownIsGit, opts?.knownBranch);
      } catch (e) {
        if (!current()) return;
        // A missing initial directory can fall back to the default. Keep denied paths editable.
        if (opts?.initial && !(e instanceof ApiError && e.code === 'ERR_PATH_OUTSIDE_ROOT')) {
          try {
            const fallback = await api.listMachineDirs(mid);
            if (!current()) return;
            showListing(fallback);
          } catch {
            if (!current()) return;
          }
        }
        reportFailure(mid, targetPath ?? '', e, opts?.afterGrant);
      } finally {
        if (current()) setLoading(false);
      }
    },
    [cancelPending, reportFailure, showListing],
  );

  useEffect(() => {
    if (!machineId) return;
    setCurPath('');
    setHomePath('');
    setParentPath('');
    setCurIsGit(false);
    setCurBranch(undefined);
    setEntries([]);
    setFocusIdx(-1);
    setEditingPath(false);
    setLoadedMachineId('');
    lastEnteredRef.current = { path: '', at: 0 };
    if (machineId !== initialMachineRef.current) initialMachineRef.current = '';
    if (initialPath && machineId === initialMachineRef.current) {
      void loadDir(machineId, initialPath, { initial: true });
    } else {
      void loadDir(machineId);
    }
  }, [machineId, initialPath, loadDir]);

  const authorize = async () => {
    if (!denied || !candidate || resting || authorizing || denied.localLimit) return;
    const { machineId: mid, rawPath } = denied;
    const seq = ++reqSeqRef.current;
    const current = () => seq === reqSeqRef.current && activeMachineRef.current === mid;
    setAuthorizing(true);
    setError('');
    try {
      // PATCH replaces the entire list, so merge against a fresh read, never the opening snapshot.
      const latest = (await api.listMachines()).find((m) => m.machineId === mid);
      if (!current() || selectOrbitPhase(useWorkbenchStore.getState()) === 'umbra') return;
      if (!latest || latest.status !== 'online') {
        setError('目标设备当前离线，无法修改目录白名单');
        return;
      }
      const allowedRoots = browseRoots(latest.allowedRoots, homePath, windows, candidate);
      const updated = await api.updateMachine(mid, { allowedRoots });
      if (!current()) return;
      qc.setQueryData(['machines'], updated.machines);
      qc.setQueryData<BootstrapResponse>(['bootstrap'], (prev) =>
        prev && { ...prev, machines: updated.machines });
      await loadDir(mid, rawPath, { afterGrant: true });
    } catch (e) {
      if (current()) setError(formatBrowseError(e));
    } finally {
      if (current()) setAuthorizing(false);
    }
  };

  // Focus & select path input when entering edit mode
  useEffect(() => {
    if (editingPath) {
      const frame = requestAnimationFrame(() => {
        pathInputRef.current?.focus();
        pathInputRef.current?.select();
      });
      return () => cancelAnimationFrame(frame);
    }
  }, [editingPath]);

  // Keep keyboard-focused row scrolled into view (and sync focus when navigating within the list)
  useEffect(() => {
    if (focusIdx < 0) return;
    const row = listRef.current?.querySelector<HTMLElement>(`[data-cdx-idx="${focusIdx}"]`);
    if (!row) return;
    row.scrollIntoView({ block: 'nearest' });
    row.querySelector<HTMLButtonElement>('.cdx-row-main')?.focus({ preventScroll: true });
  }, [focusIdx]);

  const focusedEntry = focusIdx >= 0 && focusIdx < entries.length ? entries[focusIdx] : null;
  const effectivePath = (focusedEntry ? focusedEntry.path : curPath).trim();
  const effectiveIsGit = focusedEntry ? focusedEntry.isGitRepo : curIsGit;
  const effectiveBranch = focusedEntry ? focusedEntry.branch : curBranch;
  const effectiveEntryName = focusedEntry
    ? focusedEntry.name
    : effectivePath.split(windows ? /[\\/]/ : '/').filter(Boolean).pop() || '';

  // Notify parent whenever canonical selection changes
  useEffect(() => {
    if (!onSelectionChange) return;
    if (!machineId || loadedMachineId !== machineId || !effectivePath) {
      onSelectionChange(null);
      return;
    }
    onSelectionChange({
      machineId,
      absPath: effectivePath,
      isGit: effectiveIsGit,
      branch: effectiveBranch,
      entryName: effectiveEntryName,
    });
  }, [
    onSelectionChange,
    machineId,
    loadedMachineId,
    effectivePath,
    effectiveIsGit,
    effectiveBranch,
    effectiveEntryName,
  ]);

  const enterDirectory = useCallback(
    async (targetPath: string, knownIsGit = false, knownBranch?: string) => {
      if (!machineId || !targetPath) return;
      const now = Date.now();
      if (lastEnteredRef.current.path === targetPath && now - lastEnteredRef.current.at < 450) {
        return;
      }
      lastEnteredRef.current = { path: targetPath, at: now };
      await loadDir(machineId, targetPath, { knownIsGit, knownBranch });
    },
    [machineId, loadDir],
  );

  const startEditPath = () => {
    if (!machineId || loading) return;
    cancelPending();
    setEditingPath(true);
    setPathDraft(curPath ? formatDisplayPath(curPath, homePath) : roots[0]);
  };

  const applyTypedPath = useCallback(async () => {
    if (!machineId || authorizing || denied || loading || validating) return;
    const raw = pathDraft.trim();
    if (!raw) {
      setEditingPath(false);
      setError('');
      return;
    }
    await loadDir(machineId, raw);
  }, [machineId, pathDraft, loadDir, authorizing, denied, loading, validating]);

  const handleConfirm = async () => {
    if (!machineId || submitting || validating || loading || authorizing || denied || resting) return;
    if (!editingPath && loadedMachineId !== machineId) return;
    const raw = editingPath ? pathDraft.trim() : effectivePath;
    if (!raw) {
      setError('请输入有效的目录路径');
      return;
    }
    const seq = ++reqSeqRef.current;
    const vSeq = ++validateSeqRef.current;
    const current = () => seq === reqSeqRef.current && vSeq === validateSeqRef.current && activeMachineRef.current === machineId;
    setError('');
    setValidating(true);
    try {
      if (editingPath) {
        const res = await api.listMachineDirs(machineId, raw);
        if (!current()) return;
        showListing(res);
        if (selectOrbitPhase(useWorkbenchStore.getState()) === 'umbra') return;
        await onConfirm({ machineId, absPath: res.path, isGit: false, entryName: res.path.split(windows ? /[\\/]/ : '/').filter(Boolean).pop() });
      } else {
        await onConfirm({ machineId, absPath: raw, isGit: effectiveIsGit, branch: effectiveBranch, entryName: effectiveEntryName });
      }
    } catch (e) {
      if (current()) reportFailure(machineId, raw, e);
    } finally {
      if (current()) setValidating(false);
    }
  };

  // Keep latest values in refs for the keyboard listener so we never stale-close or re-bind on every keystroke.
  const entriesRef = useRef(entries);
  entriesRef.current = entries;
  const focusIdxRef = useRef(focusIdx);
  focusIdxRef.current = focusIdx;
  const parentPathRef = useRef(parentPath);
  parentPathRef.current = parentPath;
  const editingPathRef = useRef(editingPath);
  editingPathRef.current = editingPath;
  const enterDirRef = useRef(enterDirectory);
  enterDirRef.current = enterDirectory;
  const confirmRef = useRef(handleConfirm);
  confirmRef.current = handleConfirm;
  const cancelRef = useRef(onCancel);
  cancelRef.current = onCancel;

  useEffect(() => {
    if (!keyboardActive) return;
    const winIme = createImeGuardController();
    const onCompStart = () => winIme.onCompositionStart();
    const onCompEnd = () => winIme.onCompositionEnd();
    const onKeyUp = () => winIme.onKeyUp();
    const onInput = (e: Event) => winIme.onInput(e);
    const onKeyDown = (e: KeyboardEvent) => {
      if (winIme.isImeKeyEvent(e)) return;
      const activeEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      const targetEl = e.target instanceof HTMLElement ? e.target : activeEl;

      const inFormField =
        (activeEl && /^(INPUT|TEXTAREA|SELECT)$/.test(activeEl.tagName)) ||
        (targetEl && /^(INPUT|TEXTAREA|SELECT)$/.test(targetEl.tagName));
      if (inFormField) return;

      if (e.key === 'Escape') {
        if (e.defaultPrevented) return;
        if (editingPathRef.current) {
          e.preventDefault();
          e.stopPropagation();
          cancelPending();
          setEditingPath(false);
          return;
        }
        if (cancelRef.current) {
          e.preventDefault();
          e.stopPropagation();
          cancelRef.current();
        }
        return;
      }

      // CRITICAL: If focus is on any non-row button (Confirm, Cancel, Up, Crumb, Edit, Machine tab, Close, etc.),
      // NEVER intercept Enter so button activation works natively.
      const focusedBtn = targetEl?.closest('button') || activeEl?.closest('button');
      const isRowMainBtn = !!focusedBtn?.classList.contains('cdx-row-main');
      if (e.key === 'Enter' && focusedBtn && !isRowMainBtn) {
        return;
      }

      if (e.key === 'ArrowDown') {
        const list = entriesRef.current;
        if (list.length === 0) return;
        e.preventDefault();
        setFocusIdx((prev) => (prev < 0 ? 0 : (prev + 1) % list.length));
        return;
      }
      if (e.key === 'ArrowUp') {
        const list = entriesRef.current;
        if (list.length === 0) return;
        e.preventDefault();
        setFocusIdx((prev) => (prev <= 0 ? list.length - 1 : prev - 1));
        return;
      }
      if (e.key === 'ArrowRight') {
        const idx = focusIdxRef.current;
        const item = idx >= 0 ? entriesRef.current[idx] : undefined;
        if (item) {
          e.preventDefault();
          void enterDirRef.current(item.path, item.isGitRepo, item.branch);
        }
        return;
      }
      if (e.key === 'Enter') {
        const idx = focusIdxRef.current;
        const item = idx >= 0 ? entriesRef.current[idx] : undefined;
        if (item) {
          e.preventDefault();
          void enterDirRef.current(item.path, item.isGitRepo, item.branch);
        } else if (!focusedBtn) {
          e.preventDefault();
          void confirmRef.current();
        }
        return;
      }
      if (e.key === 'Backspace' || e.key === 'ArrowLeft') {
        if (parentPathRef.current) {
          e.preventDefault();
          void enterDirRef.current(parentPathRef.current, false, undefined);
        }
      }
    };
    window.addEventListener('compositionstart', onCompStart, true);
    window.addEventListener('compositionend', onCompEnd, true);
    window.addEventListener('keyup', onKeyUp, true);
    window.addEventListener('input', onInput, true);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('compositionstart', onCompStart, true);
      window.removeEventListener('compositionend', onCompEnd, true);
      window.removeEventListener('keyup', onKeyUp, true);
      window.removeEventListener('input', onInput, true);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [keyboardActive, cancelPending]);

  if (eligible.length === 0) {
    return <div className="muted">当前没有在线的设备，请先启动或连接一台设备。</div>;
  }

  const crumbs = curPath ? buildBreadcrumbs(curPath, homePath) : [{ path: roots[0], label: roots[0] }];
  const displayTarget = effectivePath ? formatDisplayPath(effectivePath, homePath) : roots[0];
  const canSubmit =
    !resting && !authorizing && !denied &&
    !submitting &&
    !validating &&
    !loading &&
    !!machineId &&
    (editingPath ? !!pathDraft.trim() : loadedMachineId === machineId && !!effectivePath);

  const handleRowClick = (entry: DirEntryView, idx: number) => {
    const now = Date.now();
    const prev = lastClickRef.current;
    if (prev.path === entry.path && now - prev.at <= 380) {
      lastClickRef.current = { path: '', at: 0 };
      void enterDirectory(entry.path, entry.isGitRepo, entry.branch);
      return;
    }
    lastClickRef.current = { path: entry.path, at: now };
    cancelPending();
    setFocusIdx(idx);
    setEditingPath(false);
  };

  return (
    <div className="dir-picker">
      {eligible.length > 1 && (
        <div className="dir-mach-tabs" role="tablist" aria-label="选择设备">
          {eligible.map((m) => (
            <button
              key={m.machineId}
              type="button"
              role="tab"
              aria-selected={machineId === m.machineId}
              className={`dir-mach-tab ${machineId === m.machineId ? 'on' : ''}`}
              onClick={() => {
                if (m.machineId !== machineId) {
                  cancelPending();
                  onMachineChange(m.machineId);
                }
              }}
            >
              <DeviceRoleIcon
                machine={m}
                isActiveDuty={m.machineId === activeDutyMachineId}
                isCurrentDevice={m.machineId === currentMachineId}
                size={13}
              />
              <span className="ell">{m.displayAlias || cleanMachineName(m)}</span>
            </button>
          ))}
        </div>
      )}

      {roots.length > 1 && (
        <div className="cdx-roots" role="group" aria-label="切换根目录">
          {roots.map((root) => (
            <button
              type="button"
              className="cdx-root mono"
              key={root}
              aria-pressed={root === activeRoot}
              onClick={() => void loadDir(machineId, root)}
            >
              {formatDisplayPath(root, homePath) === '~' ? '~' : root}
            </button>
          ))}
        </div>
      )}

      <div className="cdx-dir-box">
        <div className="cdx-nav">
          <button
            type="button"
            className="cdx-up-btn"
            disabled={!parentPath || loading}
            title="返回上级目录 (Backspace)"
            aria-label="返回上级目录"
            onClick={() => parentPath && void enterDirectory(parentPath)}
          >
            <ArrowUp size={13} strokeWidth={1.8} />
          </button>

          {editingPath ? (
            <>
              <input
                ref={pathInputRef}
                className="cdx-path-in mono"
                value={pathDraft}
                placeholder="输入或粘贴路径后回车，例如 ~/dev"
                aria-label="目录路径"
                onChange={(e) => {
                  cancelPending();
                  setPathDraft(e.target.value);
                }}
                {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter') {
                    e.preventDefault();
                    e.stopPropagation();
                    void applyTypedPath();
                  } else if (e.key === 'Escape') {
                    e.preventDefault();
                    e.stopPropagation();
                    cancelPending();
                    setEditingPath(false);
                    setPathDraft(curPath ? formatDisplayPath(curPath, homePath) : roots[0]);
                  }
                }}
              />
              <button
                type="button"
                className="cdx-edit-btn"
                title="前往该路径 (Enter)"
                aria-label="前往该路径"
                disabled={loading || validating || authorizing || !!denied}
                onClick={() => void applyTypedPath()}
              >
                <Check size={13} strokeWidth={2} />
              </button>
            </>
          ) : (
            <>
              <div
                className="cdx-crumbs"
                title="点击路径段跳回上级，点击空白或右侧铅笔编辑路径"
                onClick={(e) => {
                  if (e.target === e.currentTarget) startEditPath();
                }}
              >
                {crumbs.map((c, idx) => (
                  <span className="cdx-crumb-seg" key={`${c.path}-${idx}`}>
                    {idx > 0 && !crumbs[idx - 1].label.endsWith('/') && <span className="cdx-crumb-sep">/</span>}
                    <button
                      type="button"
                      className={`cdx-crumb ${idx === crumbs.length - 1 ? 'is-cur' : ''}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        if (idx === crumbs.length - 1) {
                          startEditPath();
                        } else {
                          void enterDirectory(c.path);
                        }
                      }}
                    >
                      {c.label}
                    </button>
                  </span>
                ))}
              </div>
              <button
                type="button"
                className="cdx-edit-btn"
                title="手动输入或粘贴路径"
                aria-label="编辑路径"
                onClick={startEditPath}
              >
                <Pencil size={12} strokeWidth={1.7} />
              </button>
            </>
          )}
        </div>

        {denied && (
          <div className="cdx-grant" role="status">
            {denied.localLimit ? (
              <>
                <span>该设备的 Runner 本地配置仍限制访问此目录。</span>
                <a className="lk" href={paths.settings(denied.machineId)} onClick={onCancel}>机器设置</a>
              </>
            ) : candidate ? (
              <>
                <span>将把此目录加入 {machine?.displayAlias || machine?.displayName || machineId} 的访问白名单。</span>
                <button type="button" className="btn pri sm" disabled={resting || authorizing} onClick={() => void authorize()}>
                  {authorizing ? '正在授权…' : <>允许访问 {candidate} 并继续</>}
                </button>
              </>
            ) : (
              <span>路径超出允许范围，请先输入具体目录的绝对路径。</span>
            )}
          </div>
        )}
        {error && (
          <div className="cdx-err" role="alert">
            {error}
          </div>
        )}

        <div className="cdx-list" ref={listRef} role="listbox" aria-label="目录列表">
          {loading ? (
            <div className="cdx-empty">正在读取目录…</div>
          ) : !curPath ? (
            <div className="cdx-empty">请选择目录</div>
          ) : entries.length === 0 ? (
            <div className="cdx-empty">
              当前目录无下级子目录 · 将直接采用 <span className="mono">{formatDisplayPath(curPath, homePath)}</span>
            </div>
          ) : (
            entries.map((entry, idx) => {
              const isAct = idx === focusIdx;
              return (
                <div
                  key={entry.path}
                  className={`cdx-row ${isAct ? 'active' : ''}`}
                  role="option"
                  aria-selected={isAct}
                  data-cdx-idx={idx}
                >
                  <button
                    type="button"
                    className="cdx-row-main"
                    onFocus={() => setFocusIdx(idx)}
                    onClick={() => handleRowClick(entry, idx)}
                    onDoubleClick={(e) => {
                      e.stopPropagation();
                      void enterDirectory(entry.path, entry.isGitRepo, entry.branch);
                    }}
                  >
                    <span className="cdx-row-ico" aria-hidden="true">
                      {entry.isGitRepo ? (
                        <GitBranch size={13} strokeWidth={1.75} className="ok-t" />
                      ) : (
                        <WorkbenchIcon name="Folder" size={13} />
                      )}
                    </span>
                    <span className="cdx-name">{entry.name}</span>
                    {entry.isGitRepo && entry.branch && (
                      <span className="git-zsh mono">{entry.branch}</span>
                    )}
                  </button>
                  <button
                    type="button"
                    className="cdx-enter-btn"
                    title={`进入 ${entry.name}`}
                    aria-label={`进入 ${entry.name}`}
                    onClick={(e) => {
                      e.stopPropagation();
                      void enterDirectory(entry.path, entry.isGitRepo, entry.branch);
                    }}
                  >
                    <ChevronRight size={13} strokeWidth={1.8} />
                  </button>
                </div>
              );
            })
          )}
        </div>

        <div className="cdx-foot">
          <span className="cdx-foot-path" title={effectivePath || curPath}>
            {editingPath ? pathDraft : displayTarget}
          </span>
          <span className="no-mobile">↑↓ 选择 · Enter 进入 · ⌫ 上级</span>
        </div>
      </div>

      <div className="cdx-actions">
        {cancelLabel && onCancel && (
          <button type="button" className="btn ghost sm" onClick={onCancel}>
            {cancelLabel}
          </button>
        )}
        <button
          type="button"
          className="btn pri sm"
          data-cdx-confirm="1"
          disabled={!canSubmit}
          onClick={() => void handleConfirm()}
        >
          {submitting || validating ? '保存中…' : confirmLabel}
        </button>
      </div>
    </div>
  );
}

interface DirBrowseModalProps {
  open: boolean;
  title?: string;
  confirmLabel?: string;
  machines: MachineView[];
  defaultMachineId?: string;
  initialPath?: string;
  activeDutyMachineId?: string;
  currentMachineId?: string;
  extraFieldLabel?: string;
  extraFieldPlaceholder?: string;
  showPartKindToggle?: boolean;
  onConfirm: (sel: {
    machineId: string;
    absPath: string;
    isGit: boolean;
    extraValue?: string;
    partKind?: ProjectPartKind;
  }) => Promise<void>;
  onClose: () => void;
}

/**
 * Reusable Codex-style cross-machine directory browser modal.
 * Shared across "+ 添加组成部分", "+ 添加位置", and "编辑目录位置".
 */
export function DirBrowseModal(props: DirBrowseModalProps) {
  if (!props.open) return null;
  return <DirBrowseModalContent {...props} />;
}

function DirBrowseModalContent({
  title = '选择设备目录',
  confirmLabel = '选择此目录',
  machines,
  defaultMachineId,
  initialPath,
  activeDutyMachineId,
  currentMachineId,
  extraFieldLabel,
  extraFieldPlaceholder,
  showPartKindToggle = false,
  onConfirm,
  onClose,
}: DirBrowseModalProps) {
  const eligible = useMemo(
    () => machines.filter((m) => m.transportMode !== 'ssh_outbound' && m.status === 'online'),
    [machines],
  );
  const [machineId, setMachineId] = useState(() => {
    if (defaultMachineId && eligible.some((m) => m.machineId === defaultMachineId)) {
      return defaultMachineId;
    }
    return eligible[0]?.machineId ?? '';
  });
  const [extraVal, setExtraVal] = useState('');
  const [partKind, setPartKind] = useState<ProjectPartKind>('folder');
  const [partKindPinned, setPartKindPinned] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  const handleSelectionChange = useCallback(
    (sel: CodexDirSelection | null) => {
      if (!showPartKindToggle || !sel || partKindPinned) return;
      setPartKind(sel.isGit ? 'git' : 'folder');
    },
    [showPartKindToggle, partKindPinned],
  );

  return (
    <div className="modal-scrim" onClick={onClose}>
      <section className="modal-card proj-modal" role="dialog" aria-label={title} onClick={(e) => e.stopPropagation()}>
        <div className="modal-hd">
          <h3>{title}</h3>
          <button type="button" className="ib" onClick={onClose} aria-label="关闭">
            <X size={15} strokeWidth={1.7} />
          </button>
        </div>
        <div className="modal-body">
          {(extraFieldLabel || showPartKindToggle) && (
            <div className={`cdx-meta-grid ${showPartKindToggle ? 'has-kind' : ''}`}>
              {extraFieldLabel && (
                <div className="cdx-meta-field">
                  <label className="cdx-meta-lbl">{extraFieldLabel}</label>
                  <input
                    className="field"
                    value={extraVal}
                    placeholder={extraFieldPlaceholder}
                    onChange={(e) => setExtraVal(e.target.value)}
                  />
                </div>
              )}
              {showPartKindToggle && (
                <div className="cdx-meta-field">
                  <span className="cdx-meta-lbl">目录类型</span>
                  <div className="role-seg" role="radiogroup" aria-label="目录类型">
                    <button
                      type="button"
                      role="radio"
                      aria-checked={partKind === 'git'}
                      className={partKind === 'git' ? 'on' : ''}
                      onClick={() => {
                        setPartKind('git');
                        setPartKindPinned(true);
                      }}
                    >
                      Git 仓库
                    </button>
                    <button
                      type="button"
                      role="radio"
                      aria-checked={partKind === 'folder'}
                      className={partKind === 'folder' ? 'on' : ''}
                      onClick={() => {
                        setPartKind('folder');
                        setPartKindPinned(true);
                      }}
                    >
                      普通目录
                    </button>
                  </div>
                </div>
              )}
            </div>
          )}

          <CodexDirBrowser
            machines={machines}
            machineId={machineId}
            onMachineChange={setMachineId}
            initialPath={initialPath}
            activeDutyMachineId={activeDutyMachineId}
            currentMachineId={currentMachineId}
            confirmLabel={confirmLabel}
            cancelLabel="取消"
            submitting={submitting}
            keyboardActive
            onSelectionChange={handleSelectionChange}
            onCancel={onClose}
            onConfirm={async (sel) => {
              setSubmitting(true);
              try {
                await onConfirm({
                  machineId: sel.machineId,
                  absPath: sel.absPath,
                  isGit: sel.isGit,
                  extraValue: extraVal.trim() || undefined,
                  partKind: showPartKindToggle ? (partKindPinned ? partKind : sel.isGit ? 'git' : undefined) : undefined,
                });
                onClose();
              } finally {
                setSubmitting(false);
              }
            }}
          />
        </div>
      </section>
    </div>
  );
}
