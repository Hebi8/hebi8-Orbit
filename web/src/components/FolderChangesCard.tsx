import { useContext, useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, Download } from 'lucide-react';
import type { FolderChangesSummary, IDEScheme } from '../generated/protocol';
import { api, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { copyTextToClipboard } from '../lib/clipboard';
import { fileBaseName, resolveWorkspaceRootForFile, shouldDefaultPreviewInOrbit } from '../lib/fileLinks';
import { buildFileIDEJump, getCustomSshAlias, ideLabel, resolveClientLocalMachineId } from '../lib/ide';
import { openInIDE } from '../lib/ideLaunch';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { FileContextMenu } from './FileContextMenu';
import { MdLinkContext } from './Md';
import { WorkbenchIcon } from './WorkbenchIcon';

/**
 * Full-width (100%), airy plain-folder in-place change strip (no shadow Git, no gray fill, no "收进 Artifacts"):
 * - Header: `[chevron] [folder] 已修改 N 个文件       +A −D`
 * - Expandable 27px file rows with status letter (`A`/`M`/`D`), line delta, and direct download icon.
 */
export function FolderChangesCard({
  taskId,
  attemptId,
  changes,
}: {
  taskId: string;
  attemptId: string;
  changes: FolderChangesSummary;
}) {
  const ctx = useContext(MdLinkContext);
  const preferredIDE = useWorkbenchStore((s) => s.preferredIDE);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const sshAliasRev = useWorkbenchStore((s) => s.sshAliasRev);
  const openFilePreview = useWorkbenchStore((s) => s.openFilePreview);
  const collapsed = useWorkbenchStore((s) => Boolean(s.folderChangesCollapsed[taskId]));
  const setFolderChangesCollapsed = useWorkbenchStore((s) => s.setFolderChangesCollapsed);
  const open = !collapsed;
  const [downloadingPath, setDownloadingPath] = useState('');
  const [ctxMenu, setCtxMenu] = useState<{ x: number; y: number; relPath: string } | null>(null);

  const files = changes.files ?? [];
  const machines = ctx.machines ?? [];
  const scheme: IDEScheme = preferredIDE || ctx.ideScheme || 'vscode';
  const effectiveLocalId = resolveClientLocalMachineId({
    machines,
    storedLocalId: storedLocalId || ctx.localMachineId,
    hubCurrentMachineId: ctx.hubCurrentMachineId,
  });
  const customAlias = useMemo(() => {
    void sshAliasRev;
    return ctx.machineId ? getCustomSshAlias(ctx.machineId) : '';
  }, [ctx.machineId, sshAliasRev]);

  if (files.length === 0) return null;

  const resolveForRow = (relPath: string) => {
    const base = (ctx.worktreePath || ctx.workspaceRoot || '').replace(/\/+$/, '');
    const fullPath = base ? `${base}/${relPath.replace(/^\/+/, '')}` : relPath;
    const workspaceRoot = resolveWorkspaceRootForFile({
      filePath: fullPath,
      worktreePath: ctx.worktreePath,
      workspaceRoot: ctx.workspaceRoot,
      projectRoots: ctx.projectRoots,
    });
    const jump = fullPath.startsWith('/')
      ? buildFileIDEJump({
          scheme,
          path: fullPath,
          worktreePath: ctx.worktreePath,
          workspaceRoot,
          projectRoots: ctx.projectRoots,
          machineId: ctx.machineId,
          localMachineId: effectiveLocalId,
          hubCurrentMachineId: ctx.hubCurrentMachineId,
          machines,
          recommendedSshHost: ctx.recommendedSshHost,
          customSshHost: customAlias,
        })
      : null;
    const isLocalMachine = !ctx.machineId || (effectiveLocalId !== '' && effectiveLocalId === ctx.machineId);
    const canReveal = isDesktopShell() && hasDesktopBridge() && isLocalMachine && fullPath.startsWith('/');
    return { fullPath, workspaceRoot, jump, canReveal };
  };

  const handleOpenPreview = (relPath: string) => {
    const { fullPath, workspaceRoot } = resolveForRow(relPath);
    openFilePreview({
      path: fullPath,
      taskId,
      attemptId,
      machineId: ctx.machineId,
      workspaceRoot,
      projectRoots: ctx.projectRoots ? [...ctx.projectRoots] : undefined,
      ideScheme: ctx.ideScheme,
      recommendedSshHost: ctx.recommendedSshHost,
    });
  };

  const handleOpenIDE = (relPath: string) => {
    const { jump } = resolveForRow(relPath);
    if (!jump) return;
    openInIDE(jump);
    const ideName = ideLabel(scheme);
    const shortName = fileBaseName(relPath);
    toast(jump.mode === 'ssh' ? `已在 ${ideName} 工作区打开 ${shortName}（SSH · ${jump.sshHost || jump.targetMachine}）` : `已在 ${ideName} 工作区打开 ${shortName}`);
  };

  const handleRowClick = (relPath: string) => {
    if (shouldDefaultPreviewInOrbit(relPath)) return handleOpenPreview(relPath);
    if (resolveForRow(relPath).jump) return handleOpenIDE(relPath);
    handleOpenPreview(relPath);
  };

  const handleDownload = async (relPath: string) => {
    setDownloadingPath(relPath);
    try {
      await api.downloadTaskFolderFile(taskId, relPath, attemptId);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setDownloadingPath('');
    }
  };

  const activeMenuInfo = ctxMenu ? resolveForRow(ctxMenu.relPath) : null;

  return (
    <div className="it">
      <div className="fc-card">
        <button
          type="button"
          className="fc-hd"
          onClick={() => setFolderChangesCollapsed(taskId, open)}
          aria-expanded={open}
        >
          {open ? <ChevronDown size={13} strokeWidth={1.8} className="muted" /> : <ChevronRight size={13} strokeWidth={1.8} className="muted" />}
          <WorkbenchIcon name="Folder" size={12.5} className="muted" />
          <span className="fc-title">已修改 {files.length} 个文件</span>
          {(changes.totalAdds > 0 || changes.totalDels > 0) && (
            <span className="fc-delta mono">
              {changes.totalAdds > 0 && <span className="add">+{changes.totalAdds}</span>}
              {changes.totalDels > 0 && <span className="del">−{changes.totalDels}</span>}
            </span>
          )}
        </button>

        {open && (
          <div className="fc-list">
            {(changes.concurrentSharedDir || changes.concurrentNotice) && (
              <div className="fc-row" style={{ color: 'var(--warn)', fontSize: 11.5 }}>
                <span className="ell">{changes.concurrentNotice || '共享目录存在并发运行，以下变更可能包含同期其他会话的修改'}</span>
              </div>
            )}
            {files.map((f) => {
              const tag = f.kind === 'add' ? 'A' : f.kind === 'del' ? 'D' : 'M';
              const interactive = f.kind !== 'del';
              return (
                <div
                  className={`fc-row ${interactive ? 'is-interactive' : ''}`}
                  key={f.path}
                  onContextMenu={
                    interactive
                      ? (e) => {
                          e.preventDefault();
                          e.stopPropagation();
                          setCtxMenu({ x: e.clientX, y: e.clientY, relPath: f.path });
                        }
                      : undefined
                  }
                >
                  <span className={`fc-k mono k-${f.kind}`}>{tag}</span>
                  {interactive ? (
                    <button
                      type="button"
                      className="fc-path fc-path-btn mono ell"
                      title={
                        shouldDefaultPreviewInOrbit(f.path)
                          ? `在 Orbit 内预览 ${f.path} · 右键选择打开方式`
                          : `在 ${ideLabel(scheme)} 工作区打开 ${f.path} · 右键选择打开方式`
                      }
                      onClick={() => handleRowClick(f.path)}
                    >
                      {f.path}
                    </button>
                  ) : (
                    <span className="fc-path mono ell" title={f.path}>
                      {f.path}
                    </span>
                  )}
                  <span className="fc-stat mono">
                    {f.insertions > 0 && <span className="add">+{f.insertions}</span>}
                    {f.deletions > 0 && <span className="del">−{f.deletions}</span>}
                  </span>
                  {interactive ? (
                    <button
                      type="button"
                      className="fc-dl"
                      title={`下载 ${f.path}`}
                      aria-label={`下载 ${f.path}`}
                      disabled={downloadingPath === f.path}
                      onClick={() => void handleDownload(f.path)}
                    >
                      <Download size={12} strokeWidth={1.7} />
                    </button>
                  ) : (
                    <span className="fc-dl-ph" />
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
      {ctxMenu && activeMenuInfo && (
        <FileContextMenu
          x={ctxMenu.x}
          y={ctxMenu.y}
          scheme={scheme}
          canPreview
          canOpenInIDE={!!activeMenuInfo.jump}
          canRevealInFinder={activeMenuInfo.canReveal}
          sshHost={activeMenuInfo.jump?.mode === 'ssh' ? activeMenuInfo.jump.sshHost || activeMenuInfo.jump.targetMachine : undefined}
          onPreview={() => handleOpenPreview(ctxMenu.relPath)}
          onOpenInIDE={() => handleOpenIDE(ctxMenu.relPath)}
          onRevealInFinder={() => { void api.revealDesktopLocalPath(activeMenuInfo.fullPath).catch((err) => toast(errMsg(err), 'err')); }}
          onCopyPath={() => {
            void copyTextToClipboard(activeMenuInfo.fullPath).then((ok) => toast(ok ? `已复制路径：${activeMenuInfo.fullPath}` : '复制路径失败', ok ? 'info' : 'err'));
          }}
          onClose={() => setCtxMenu(null)}
        />
      )}
    </div>
  );
}
