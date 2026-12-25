import { useEffect, useMemo, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { useQuery } from '@tanstack/react-query';
import {
  ArrowLeft, Check, Code2, Copy, Download, FileText, FolderOpen,
  Image as ImageIcon, Maximize2, Minimize2, X, ZoomIn, ZoomOut,
} from 'lucide-react';
import type { BootstrapResponse, IDEScheme } from '../generated/protocol';
import { api, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { copyTextToClipboard } from '../lib/clipboard';
import { classifyFilePreviewKind, dirnamePosix, fileBaseName, formatLineSuffix } from '../lib/fileLinks';
import { buildFileIDEJump, getCustomSshAlias, ideLabel, resolveClientLocalMachineId } from '../lib/ide';
import { openInIDE } from '../lib/ideLaunch';
import { toast, useWorkbenchStore, type FilePreviewState } from '../store/useWorkbenchStore';
import { IdeGlyph } from './Icons';
import { Md, MdLinkProvider } from './Md';

function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return '';
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

function looksBinary(bytes: Uint8Array): boolean {
  const limit = Math.min(bytes.length, 4096);
  for (let i = 0; i < limit; i++) if (bytes[i] === 0) return true;
  return false;
}

const ZOOM_STEPS = [0.25, 0.5, 0.75, 1, 1.25, 1.5, 2, 3, 4];

export function FilePreviewModal({ boot }: { boot: BootstrapResponse }) {
  const preview = useWorkbenchStore((s) => s.filePreview);
  const openFilePreview = useWorkbenchStore((s) => s.openFilePreview);
  const closeFilePreview = useWorkbenchStore((s) => s.closeFilePreview);
  const preferredIDE = useWorkbenchStore((s) => s.preferredIDE);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const sshAliasRev = useWorkbenchStore((s) => s.sshAliasRev);

  const [history, setHistory] = useState<FilePreviewState[]>([]);
  const prevRef = useRef<FilePreviewState | null>(null);
  const [mdMode, setMdMode] = useState<'rendered' | 'source'>('rendered');
  const [zoomMode, setZoomMode] = useState<'fit' | number>('fit');
  const [imgDims, setImgDims] = useState<{ w: number; h: number } | null>(null);
  const [copiedBody, setCopiedBody] = useState(false);
  const codeLineRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    const prev = prevRef.current;
    if (!preview) setHistory([]);
    else if (prev && prev.path !== preview.path) setHistory((h) => [...h.slice(-15), prev]);
    prevRef.current = preview;
    setMdMode('rendered');
    setZoomMode('fit');
    setImgDims(null);
    setCopiedBody(false);
  }, [preview]);

  const kind = preview ? classifyFilePreviewKind(preview.path) : 'text';
  const fileQ = useQuery({
    queryKey: ['file-preview', preview?.path ?? '', preview?.taskId ?? '', preview?.attemptId ?? '', preview?.machineId ?? ''],
    enabled: !!preview,
    retry: false,
    staleTime: 10_000,
    queryFn: async () => {
      if (!preview) throw new Error('missing preview');
      const res = await api.fetchFileForPreview({
        path: preview.path,
        taskId: preview.taskId,
        attemptId: preview.attemptId,
        machineId: preview.machineId,
      });
      const downloadBlob = res.blob.slice(0, res.blob.size, 'application/octet-stream');
      if (classifyFilePreviewKind(preview.path) === 'image') {
        const isSvg = preview.path.toLowerCase().endsWith('.svg') || res.contentType.includes('svg');
        return {
          kind: 'image' as const,
          sizeBytes: res.blob.size,
          viewBlob: isSvg ? res.blob.slice(0, res.blob.size, 'image/svg+xml') : res.blob,
          downloadBlob,
          text: '',
          isBinary: false,
        };
      }
      const buf = new Uint8Array(await res.blob.arrayBuffer());
      const binary = looksBinary(buf);
      return {
        kind: classifyFilePreviewKind(preview.path),
        sizeBytes: res.blob.size,
        viewBlob: null as Blob | null,
        downloadBlob,
        text: binary ? '' : new TextDecoder('utf-8', { fatal: false }).decode(buf),
        isBinary: binary,
      };
    },
  });

  const [objectUrls, setObjectUrls] = useState({ viewUrl: '', downloadUrl: '' });
  useEffect(() => {
    const viewUrl = fileQ.data?.viewBlob ? URL.createObjectURL(fileQ.data.viewBlob) : '';
    const downloadUrl = fileQ.data?.downloadBlob ? URL.createObjectURL(fileQ.data.downloadBlob) : '';
    setObjectUrls({ viewUrl, downloadUrl });
    return () => {
      if (viewUrl) URL.revokeObjectURL(viewUrl);
      if (downloadUrl) URL.revokeObjectURL(downloadUrl);
    };
  }, [fileQ.data?.viewBlob, fileQ.data?.downloadBlob]);

  useEffect(() => {
    if ((kind === 'code' || kind === 'text' || mdMode === 'source') && preview?.line && codeLineRef.current) {
      codeLineRef.current.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }
  }, [kind, mdMode, preview?.line, fileQ.data?.text]);

  const effectiveLocalId = resolveClientLocalMachineId({
    machines: boot.machines,
    storedLocalId,
    hubCurrentMachineId: boot.setup?.currentMachineId,
  });
  const scheme: IDEScheme = preferredIDE || preview?.ideScheme || 'vscode';
  const customAlias = useMemo(() => {
    void sshAliasRev;
    return preview?.machineId ? getCustomSshAlias(preview.machineId) : '';
  }, [preview?.machineId, sshAliasRev]);

  const ideJump = useMemo(() => {
    if (!preview) return null;
    return buildFileIDEJump({
      scheme,
      path: preview.path,
      line: preview.line,
      column: preview.column,
      workspaceRoot: preview.workspaceRoot,
      projectRoots: preview.projectRoots,
      machineId: preview.machineId,
      localMachineId: effectiveLocalId,
      hubCurrentMachineId: boot.setup?.currentMachineId,
      machines: boot.machines,
      recommendedSshHost: preview.recommendedSshHost,
      customSshHost: customAlias,
    });
  }, [preview, scheme, effectiveLocalId, boot.setup?.currentMachineId, boot.machines, customAlias]);

  if (!preview) return null;

  const shortName = fileBaseName(preview.path);
  const lineSuffix = formatLineSuffix(preview.line, preview.endLine, preview.column);
  const copyTarget = `${preview.path}${lineSuffix}`;
  const isLocalMachine = !preview.machineId || (effectiveLocalId !== '' && effectiveLocalId === preview.machineId);
  const canReveal = isDesktopShell() && hasDesktopBridge() && isLocalMachine && preview.path.startsWith('/');
  const ideName = ideLabel(scheme);
  const resolvedPreviewPath =
    !preview.path.startsWith('/') && !preview.path.startsWith('~/') && preview.workspaceRoot
      ? `${preview.workspaceRoot.replace(/\/+$/, '')}/${preview.path.replace(/^\/+/, '')}`
      : preview.path;
  const mdBaseDir = dirnamePosix(resolvedPreviewPath);

  const handleBack = () => {
    if (history.length === 0) return;
    const prev = history[history.length - 1];
    setHistory((h) => h.slice(0, -1));
    prevRef.current = prev;
    openFilePreview(prev);
  };

  const stepZoom = (delta: number) => {
    setZoomMode((cur) => {
      const val = cur === 'fit' ? 1 : cur;
      const idx = ZOOM_STEPS.findIndex((z) => z >= val - 0.001);
      const base = idx >= 0 ? idx : ZOOM_STEPS.indexOf(1);
      return ZOOM_STEPS[Math.max(0, Math.min(ZOOM_STEPS.length - 1, base + delta))];
    });
  };

  const renderSourceLines = (text: string) => {
    const hlStart = preview.line ?? 0;
    const hlEnd = preview.endLine && preview.endLine >= hlStart ? preview.endLine : hlStart;
    return (
      <div className="fp-code-wrap mono">
        {text.split('\n').map((ln, idx) => {
          const lineNo = idx + 1;
          const highlighted = hlStart > 0 && lineNo >= hlStart && lineNo <= hlEnd;
          return (
            <div key={lineNo} ref={lineNo === hlStart ? codeLineRef : undefined} className={`fp-code-line ${highlighted ? 'is-hl' : ''}`}>
              <span className="fp-ln">{lineNo}</span>
              <span className="fp-lt">{ln || ' '}</span>
            </div>
          );
        })}
      </div>
    );
  };

  return createPortal(
    <div className="rev-layer fp-layer" role="presentation">
      <div className="rev-scrim" onClick={closeFilePreview} />
      <section className="fp-dialog" role="dialog" aria-modal="true" aria-label={`预览 ${shortName}`} data-file-preview="true">
        <header className="fp-hd">
          <div className="fp-hd-left">
            {history.length > 0 && (
              <button type="button" className="ib" title="返回上一文件" aria-label="返回上一文件" onClick={handleBack}>
                <ArrowLeft size={14} strokeWidth={1.7} />
              </button>
            )}
            {kind === 'image' ? <ImageIcon size={14} strokeWidth={1.7} className="faint" /> : kind === 'markdown' ? <FileText size={14} strokeWidth={1.7} className="faint" /> : <Code2 size={14} strokeWidth={1.7} className="faint" />}
            <span className="fp-name ell" title={copyTarget}>
              {shortName}
              {lineSuffix && <span className="mono faint">{lineSuffix}</span>}
            </span>
            <span className="fp-path mono ell no-mobile" title={preview.path}>{preview.path}</span>
          </div>

          <div className="fp-hd-acts">
            {kind === 'markdown' && (
              <div className="seg" role="group" aria-label="Markdown 视图模式">
                <button type="button" className={mdMode === 'rendered' ? 'on' : ''} onClick={() => setMdMode('rendered')}>渲染</button>
                <button type="button" className={mdMode === 'source' ? 'on' : ''} onClick={() => setMdMode('source')}>源码</button>
              </div>
            )}
            {kind === 'image' && (
              <div className="fp-zoom-bar" role="group" aria-label="图片缩放">
                <button type="button" className="ib" title="缩小" aria-label="缩小" onClick={() => stepZoom(-1)}><ZoomOut size={13.5} strokeWidth={1.7} /></button>
                <button type="button" className="fp-zoom-lbl mono" onClick={() => setZoomMode((z) => (z === 'fit' ? 1 : 'fit'))}>
                  {zoomMode === 'fit' ? '适应' : `${Math.round(zoomMode * 100)}%`}
                </button>
                <button type="button" className="ib" title="放大" aria-label="放大" onClick={() => stepZoom(1)}><ZoomIn size={13.5} strokeWidth={1.7} /></button>
                <button type="button" className="ib" aria-label={zoomMode === 'fit' ? '原始尺寸' : '适应窗口'} onClick={() => setZoomMode((z) => (z === 'fit' ? 1 : 'fit'))}>
                  {zoomMode === 'fit' ? <Maximize2 size={13} strokeWidth={1.7} /> : <Minimize2 size={13} strokeWidth={1.7} />}
                </button>
              </div>
            )}
            {ideJump && (
              <button
                type="button"
                className="btn ghost sm"
                title={ideJump.mode === 'ssh' ? `在 ${ideName} 工作区中打开 (SSH · ${ideJump.sshHost || ideJump.targetMachine})` : `在 ${ideName} 工作区中打开`}
                onClick={() => {
                  openInIDE(ideJump);
                  toast(ideJump.mode === 'ssh' ? `已在 ${ideName} 工作区打开 ${shortName}（SSH · ${ideJump.sshHost || ideJump.targetMachine}）` : `已在 ${ideName} 工作区打开 ${shortName}`);
                }}
              >
                <IdeGlyph scheme={scheme} size={13} />
                <span className="no-mobile">{ideName}</span>
              </button>
            )}
            {canReveal && (
              <button type="button" className="ib" title="在 Finder 中显示" aria-label="在 Finder 中显示" onClick={() => { void api.revealDesktopLocalPath(preview.path).catch((err) => toast(errMsg(err), 'err')); }}>
                <FolderOpen size={14} strokeWidth={1.7} />
              </button>
            )}
            <button
              type="button"
              className="ib"
              title={`复制路径：${copyTarget}`}
              aria-label="复制文件路径"
              onClick={() => {
                void copyTextToClipboard(copyTarget).then((ok) => toast(ok ? `已复制路径：${copyTarget}` : '复制路径失败', ok ? 'info' : 'err'));
              }}
            >
              <Copy size={13.5} strokeWidth={1.7} />
            </button>
            {objectUrls.downloadUrl && (
              <a className="ib" href={objectUrls.downloadUrl} download={shortName} title={`下载 ${shortName}`} aria-label={`下载 ${shortName}`}>
                <Download size={14} strokeWidth={1.7} />
              </a>
            )}
            <button type="button" className="ib" title="关闭预览 (Esc)" aria-label="关闭预览" onClick={closeFilePreview}>
              <X size={14.5} strokeWidth={1.7} />
            </button>
          </div>
        </header>

        <div className="fp-body">
          {fileQ.isLoading ? (
            <div className="fp-empty"><span className="spin" /><span>正在载入 {shortName}…</span></div>
          ) : fileQ.isError ? (
            <div className="fp-empty">
              <span className="bad-t">无法预览：{errMsg(fileQ.error)}</span>
              <div style={{ display: 'flex', gap: 8, marginTop: 10 }}>
                <button type="button" className="btn ghost sm" onClick={() => void fileQ.refetch()}>重试</button>
                {ideJump && <button type="button" className="btn pri sm" onClick={() => openInIDE(ideJump)}>在 {ideName} 中打开</button>}
              </div>
            </div>
          ) : fileQ.data?.kind === 'image' && objectUrls.viewUrl ? (
            <div
              className={`fp-img-stage ${zoomMode === 'fit' ? 'is-fit' : 'is-zoomed'}`}
              onWheel={(e) => { if (e.metaKey || e.ctrlKey) { e.preventDefault(); stepZoom(e.deltaY < 0 ? 1 : -1); } }}
            >
              <img
                src={objectUrls.viewUrl}
                alt={shortName}
                className="fp-img"
                style={zoomMode === 'fit' ? undefined : { width: imgDims ? `${Math.round(imgDims.w * zoomMode)}px` : `${Math.round(zoomMode * 100)}%`, maxWidth: 'none', maxHeight: 'none' }}
                onLoad={(e) => { if (e.currentTarget.naturalWidth > 0) setImgDims({ w: e.currentTarget.naturalWidth, h: e.currentTarget.naturalHeight }); }}
                onClick={() => setZoomMode((z) => (z === 'fit' ? 1 : 'fit'))}
              />
            </div>
          ) : fileQ.data?.isBinary ? (
            <div className="fp-empty">
              <span>二进制文件（{formatBytes(fileQ.data.sizeBytes)}），暂不支持文本预览</span>
              <div style={{ display: 'flex', gap: 8, marginTop: 10 }}>
                {ideJump && <button type="button" className="btn pri sm" onClick={() => openInIDE(ideJump)}>在 {ideName} 中打开</button>}
                {objectUrls.downloadUrl && <a className="btn ghost sm" href={objectUrls.downloadUrl} download={shortName}>下载文件</a>}
              </div>
            </div>
          ) : kind === 'markdown' && mdMode === 'rendered' ? (
            <div className="fp-md-scroll">
              <article className="doc-paper fp-doc-paper">
                <MdLinkProvider
                  taskId={preview.taskId}
                  attemptId={preview.attemptId}
                  machineId={preview.machineId}
                  baseDir={mdBaseDir}
                  worktreePath={null}
                  workspaceRoot={preview.workspaceRoot}
                  projectRoots={preview.projectRoots}
                  machines={boot.machines}
                  hubCurrentMachineId={boot.setup?.currentMachineId}
                  ideScheme={preview.ideScheme}
                  recommendedSshHost={preview.recommendedSshHost}
                >
                  <Md text={fileQ.data?.text ?? ''} resolveLocalImages />
                </MdLinkProvider>
              </article>
            </div>
          ) : (
            <div className="fp-code-scroll">
              <div className="fp-code-bar">
                <span className="faint mono">{(fileQ.data?.text ?? '').split('\n').length} 行 · {formatBytes(fileQ.data?.sizeBytes ?? 0)}</span>
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => {
                    void copyTextToClipboard(fileQ.data?.text ?? '').then((ok) => {
                      if (ok) { setCopiedBody(true); window.setTimeout(() => setCopiedBody(false), 1500); }
                    });
                  }}
                >
                  {copiedBody ? <Check size={12} strokeWidth={2} /> : <Copy size={12} strokeWidth={1.7} />}
                  <span>{copiedBody ? '已复制' : '复制全文'}</span>
                </button>
              </div>
              {renderSourceLines(fileQ.data?.text ?? '')}
            </div>
          )}
        </div>

        {(imgDims || (fileQ.data && fileQ.data.sizeBytes > 0)) && (
          <footer className="fp-ft mono faint">
            <span>{shortName}</span>
            {imgDims && <span>{imgDims.w} × {imgDims.h}</span>}
            {fileQ.data && fileQ.data.sizeBytes > 0 && <span>{formatBytes(fileQ.data.sizeBytes)}</span>}
          </footer>
        )}
      </section>
    </div>,
    document.body,
  );
}
