import {
  createContext,
  isValidElement,
  memo,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import { useQuery } from '@tanstack/react-query';
import { AlertCircle, Check, Copy } from 'lucide-react';
import Markdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import type { IDEScheme, MachineView } from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { api, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { copyTextToClipboard } from '../lib/clipboard';
import {
  classifyFilePreviewKind,
  fileBaseName,
  formatLineSuffix,
  resolveWorkspaceRootForFile,
  shouldDefaultPreviewInOrbit,
} from '../lib/fileLinks';
import {
  buildFileIDEJump,
  getCustomSshAlias,
  ideLabel,
  resolveClientLocalMachineId,
} from '../lib/ide';
import { openInIDE } from '../lib/ideLaunch';
import {
  isFenceClosedInSource,
  parseOrbitHtmlInfo,
  scanOrbitHtmlFences,
  type ScannedOrbitHtmlFence,
} from '../lib/htmlSurface';
import {
  parseOrbitUiFenceInfo,
  parseOrbitUiFlowBody,
  remarkOrbitUiInline,
  scanOrbitUiFences,
  stripStreamingIncompleteOrbitUiTail,
  type OrbitUiInlineSpec,
  type ScannedOrbitUiFence,
} from '../lib/orbitUi';
import {
  classifyMdHref,
  findFootnoteTargetInContainer,
  parseMdFileHref,
  parseOrbitBlobUrl,
  safeMdPreviewUrlTransform,
  safeMdUrlTransform,
} from '../lib/markdown';
import { navigate } from '../lib/router';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { AuthedInlineImage } from './AuthedInlineImage';
import { FileContextMenu } from './FileContextMenu';
import { HtmlSurfaceBlock } from './HtmlSurface';
import { MdMermaidBlock } from './MdMermaidBlock';
import { OrbitUiFlow, OrbitUiInline } from './OrbitUi';

export {
  classifyMdHref,
  isFootnoteHref,
  parseMdFileHref,
  parseOrbitBlobUrl,
  type MdHrefKind,
  type ParsedMdFileHref,
} from '../lib/markdown';

export interface MdLinkContextValue {
  taskId?: string;
  attemptId?: string;
  machineId?: string;
  baseDir?: string | null;
  worktreePath?: string | null;
  workspaceRoot?: string | null;
  projectRoots?: readonly string[];
  machines?: MachineView[];
  localMachineId?: string;
  hubCurrentMachineId?: string;
  ideScheme?: IDEScheme;
  recommendedSshHost?: string;
}

export const MdLinkContext = createContext<MdLinkContextValue>({});

const EMPTY_MACHINES: MachineView[] = [];

export function MdLinkProvider(props: MdLinkContextValue & { children: ReactNode }) {
  const {
    taskId, attemptId, machineId, baseDir, worktreePath, workspaceRoot, projectRoots,
    machines, localMachineId, hubCurrentMachineId, ideScheme, recommendedSshHost, children,
  } = props;
  const hasTaskId = 'taskId' in props;
  const hasAttemptId = 'attemptId' in props;
  const hasMachineId = 'machineId' in props;
  const hasBaseDir = 'baseDir' in props;
  const hasWorktreePath = 'worktreePath' in props;
  const hasWorkspaceRoot = 'workspaceRoot' in props;
  const hasProjectRoots = 'projectRoots' in props;
  const hasMachines = 'machines' in props;
  const hasLocalMachineId = 'localMachineId' in props;
  const hasHubCurrentMachineId = 'hubCurrentMachineId' in props;
  const hasIdeScheme = 'ideScheme' in props;
  const hasRecommendedSsh = 'recommendedSshHost' in props;

  const parent = useContext(MdLinkContext);
  const value = useMemo<MdLinkContextValue>(() => {
    const resolvedMachineId = hasMachineId ? machineId || undefined : parent.machineId;
    const machineChanged = resolvedMachineId !== parent.machineId;
    return {
      taskId: hasTaskId ? taskId || undefined : parent.taskId,
      attemptId: hasAttemptId ? attemptId || undefined : parent.attemptId,
      machineId: resolvedMachineId,
      baseDir: hasBaseDir ? baseDir || undefined : machineChanged ? undefined : parent.baseDir,
      worktreePath: hasWorktreePath ? worktreePath || undefined : machineChanged ? undefined : parent.worktreePath,
      workspaceRoot: hasWorkspaceRoot ? workspaceRoot || undefined : machineChanged ? undefined : parent.workspaceRoot,
      projectRoots: hasProjectRoots ? projectRoots : machineChanged ? undefined : parent.projectRoots,
      machines: hasMachines ? machines : parent.machines,
      localMachineId: hasLocalMachineId ? localMachineId : parent.localMachineId,
      hubCurrentMachineId: hasHubCurrentMachineId ? hubCurrentMachineId : parent.hubCurrentMachineId,
      ideScheme: hasIdeScheme ? ideScheme : parent.ideScheme,
      recommendedSshHost: hasRecommendedSsh ? recommendedSshHost || undefined : machineChanged ? undefined : parent.recommendedSshHost,
    };
  }, [
    hasTaskId, hasAttemptId, hasMachineId, hasBaseDir, hasWorktreePath, hasWorkspaceRoot, hasProjectRoots,
    hasMachines, hasLocalMachineId, hasHubCurrentMachineId, hasIdeScheme, hasRecommendedSsh,
    taskId, attemptId, machineId, baseDir, worktreePath, workspaceRoot, projectRoots,
    machines, localMachineId, hubCurrentMachineId, ideScheme, recommendedSshHost,
    parent.taskId, parent.attemptId, parent.machineId, parent.baseDir, parent.worktreePath, parent.workspaceRoot,
    parent.projectRoots, parent.machines, parent.localMachineId, parent.hubCurrentMachineId, parent.ideScheme, parent.recommendedSshHost,
  ]);

  return <MdLinkContext.Provider value={value}>{children}</MdLinkContext.Provider>;
}

function AuthedMdLocalImage({ rawSrc, alt, title }: { rawSrc: string; alt?: string; title?: string }) {
  const ctx = useContext(MdLinkContext);
  const openFilePreview = useWorkbenchStore((s) => s.openFilePreview);
  const relBaseDir = ctx.baseDir ?? ctx.worktreePath;
  const parsed = useMemo(() => parseMdFileHref(rawSrc, relBaseDir), [rawSrc, relBaseDir]);
  const targetPath = parsed?.path ?? '';
  const canLoad = !!targetPath && (!parsed?.isRelative || !!ctx.taskId) && (!!ctx.taskId || !!ctx.machineId || isPreview);

  const imgQ = useQuery({
    queryKey: ['md-local-image', targetPath, ctx.taskId ?? '', ctx.attemptId ?? '', ctx.machineId ?? ''],
    enabled: canLoad,
    retry: false,
    staleTime: 60_000,
    queryFn: async () => {
      const res = await api.fetchFileForPreview({ path: targetPath, taskId: ctx.taskId, attemptId: ctx.attemptId, machineId: ctx.machineId });
      const isSvg = targetPath.toLowerCase().endsWith('.svg') || res.contentType.includes('svg');
      return isSvg ? res.blob.slice(0, res.blob.size, 'image/svg+xml') : res.blob;
    },
  });

  const [imgUrl, setImgUrl] = useState('');
  useEffect(() => {
    const blob = imgQ.data;
    if (!blob) { setImgUrl(''); return; }
    const url = URL.createObjectURL(blob);
    setImgUrl(url);
    return () => URL.revokeObjectURL(url);
  }, [imgQ.data]);

  const label = alt || title || fileBaseName(targetPath || rawSrc);
  if (!canLoad) return <span className="quiet">{label}</span>;
  const workspaceRoot = resolveWorkspaceRootForFile({
    filePath: targetPath, worktreePath: ctx.worktreePath, workspaceRoot: ctx.workspaceRoot, projectRoots: ctx.projectRoots,
  });
  if (imgUrl) {
    return (
      <button
        type="button"
        className="inline-media-open md-local-img-btn"
        title={`点击预览 ${label}`}
        onClick={() => openFilePreview({
          path: targetPath, taskId: ctx.taskId, attemptId: ctx.attemptId, machineId: ctx.machineId,
          workspaceRoot, projectRoots: ctx.projectRoots ? [...ctx.projectRoots] : undefined,
          ideScheme: ctx.ideScheme, recommendedSshHost: ctx.recommendedSshHost,
        })}
      >
        <img src={imgUrl} alt={label} title={title} className="inline-media-img" loading="lazy" />
      </button>
    );
  }
  return <span className="quiet">{imgQ.isLoading ? `载入图片 ${label}…` : label}</span>;
}

function MdFileLink({ id, rawHref, children }: { id?: string; rawHref: string; children?: ReactNode }) {
  const ctx = useContext(MdLinkContext);
  const preferredIDE = useWorkbenchStore((s) => s.preferredIDE);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const sshAliasRev = useWorkbenchStore((s) => s.sshAliasRev);
  const openFilePreview = useWorkbenchStore((s) => s.openFilePreview);
  const [menuPos, setMenuPos] = useState<{ x: number; y: number } | null>(null);

  const relBaseDir = ctx.baseDir ?? ctx.worktreePath;
  const parsed = useMemo(() => parseMdFileHref(rawHref, relBaseDir), [rawHref, relBaseDir]);
  const machines = ctx.machines ?? EMPTY_MACHINES;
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

  const workspaceRoot = useMemo(
    () => parsed ? resolveWorkspaceRootForFile({
      filePath: parsed.path, worktreePath: ctx.worktreePath, workspaceRoot: ctx.workspaceRoot, projectRoots: ctx.projectRoots,
    }) : undefined,
    [parsed, ctx.worktreePath, ctx.workspaceRoot, ctx.projectRoots],
  );

  const jump = useMemo(() => {
    if (!parsed || parsed.isRelative) return null;
    return buildFileIDEJump({
      scheme, path: parsed.path, line: parsed.line, column: parsed.column,
      worktreePath: ctx.worktreePath, workspaceRoot, projectRoots: ctx.projectRoots,
      machineId: ctx.machineId, localMachineId: effectiveLocalId, hubCurrentMachineId: ctx.hubCurrentMachineId, machines,
      recommendedSshHost: ctx.recommendedSshHost, customSshHost: customAlias,
    });
  }, [parsed, scheme, ctx.worktreePath, workspaceRoot, ctx.projectRoots, ctx.machineId, effectiveLocalId, ctx.hubCurrentMachineId, machines, ctx.recommendedSshHost, customAlias]);

  if (!parsed) return <>{children}</>;

  const lineSuffix = formatLineSuffix(parsed.line, parsed.endLine, parsed.column);
  const copyTarget = `${parsed.path}${lineSuffix}`;
  const shortName = fileBaseName(parsed.path);
  const ideName = ideLabel(scheme);
  const canPreview = (!parsed.isRelative || !!ctx.taskId) && (!!ctx.taskId || !!ctx.machineId || isPreview);
  const defaultPreview = canPreview && shouldDefaultPreviewInOrbit(parsed.path);
  const isLocalMachine = !ctx.machineId || (effectiveLocalId !== '' && effectiveLocalId === ctx.machineId);
  const canRevealInFinder = isDesktopShell() && hasDesktopBridge() && isLocalMachine && parsed.path.startsWith('/');

  const triggerPreview = () => openFilePreview({
    path: parsed.path, line: parsed.line, endLine: parsed.endLine, column: parsed.column,
    taskId: ctx.taskId, attemptId: ctx.attemptId, machineId: ctx.machineId,
    workspaceRoot, projectRoots: ctx.projectRoots ? [...ctx.projectRoots] : undefined,
    ideScheme: ctx.ideScheme, recommendedSshHost: ctx.recommendedSshHost,
  });
  const triggerOpenIDE = () => {
    if (!jump) return;
    openInIDE(jump);
    const shortLoc = parsed.line ? `${shortName}:${parsed.line}` : shortName;
    toast(jump.mode === 'ssh' ? `已在 ${ideName} 工作区打开 ${shortLoc}（SSH · ${jump.sshHost || jump.targetMachine}）` : `已在 ${ideName} 工作区打开 ${shortLoc}`);
  };
  const triggerReveal = () => { void api.revealDesktopLocalPath(parsed.path).catch((err) => toast(errMsg(err), 'err')); };
  const triggerCopy = () => {
    void copyTextToClipboard(copyTarget).then((ok) => toast(ok ? `已复制路径：${copyTarget}` : '复制路径失败', ok ? 'info' : 'err'));
  };

  const title = defaultPreview
    ? `在 Orbit 内预览 ${parsed.path}${lineSuffix} · 右键选择打开方式`
    : jump
      ? jump.mode === 'ssh'
        ? `在 ${ideName} 工作区打开 ${jump.resolvedPath}${lineSuffix} · SSH · ${jump.sshHost || jump.targetMachine} · 右键选择打开方式`
        : `在 ${ideName} 工作区打开 ${jump.resolvedPath}${lineSuffix} · 右键选择打开方式`
      : `点击复制路径 ${copyTarget}`;

  return (
    <>
      <a
        id={id}
        href={jump?.uri ?? rawHref}
        className="md-link md-file-link"
        title={title}
        onClick={(e) => {
          e.preventDefault();
          if (e.altKey) return triggerCopy();
          if (defaultPreview) return triggerPreview();
          if (jump) return triggerOpenIDE();
          if (canPreview) return triggerPreview();
          triggerCopy();
        }}
        onContextMenu={(e) => {
          e.preventDefault();
          e.stopPropagation();
          setMenuPos({ x: e.clientX, y: e.clientY });
        }}
      >
        {children}
      </a>
      {menuPos && (
        <FileContextMenu
          x={menuPos.x}
          y={menuPos.y}
          scheme={scheme}
          canPreview={canPreview}
          canOpenInIDE={!!jump}
          canRevealInFinder={canRevealInFinder}
          sshHost={jump?.mode === 'ssh' ? jump.sshHost || jump.targetMachine : undefined}
          onPreview={triggerPreview}
          onOpenInIDE={triggerOpenIDE}
          onRevealInFinder={triggerReveal}
          onCopyPath={triggerCopy}
          onClose={() => setMenuPos(null)}
        />
      )}
    </>
  );
}

function extractNodeText(node: ReactNode): string {
  if (typeof node === 'string') return node;
  if (typeof node === 'number') return String(node);
  if (Array.isArray(node)) return node.map(extractNodeText).join('');
  if (isValidElement<{ children?: ReactNode }>(node)) {
    return extractNodeText(node.props.children);
  }
  return '';
}

function extractCodeLang(children: ReactNode): string {
  if (isValidElement<{ className?: string }>(children)) {
    const m = /(?:^|\s)language-([^\s]+)/.exec(children.props.className ?? '');
    if (m?.[1]) return m[1];
  }
  return '';
}

type CopyState = 'idle' | 'copied' | 'failed';

function MdCodeBlock({ children }: { children?: ReactNode }) {
  const [copyState, setCopyState] = useState<CopyState>('idle');
  const timerRef = useRef<number | null>(null);
  const lang = extractCodeLang(children);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
    };
  }, []);

  const handleCopy = useCallback(() => {
    const raw = extractNodeText(children).replace(/\n$/, '');
    void copyTextToClipboard(raw).then((ok) => {
      setCopyState(ok ? 'copied' : 'failed');
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        setCopyState('idle');
      }, ok ? 1500 : 2200);
    });
  }, [children]);

  const label = copyState === 'copied' ? '已复制' : copyState === 'failed' ? '复制失败' : '复制';

  return (
    <div className="md-codeblock">
      <div className="md-code-hd">
        <span className="md-code-lang">{lang || 'code'}</span>
        <button
          type="button"
          className={`md-code-copy ${copyState === 'copied' ? 'is-copied' : copyState === 'failed' ? 'is-failed' : ''}`}
          title={copyState === 'idle' ? '复制代码' : label}
          aria-label={copyState === 'idle' ? '复制代码' : label}
          onClick={handleCopy}
        >
          {copyState === 'copied' ? (
            <Check size={11.5} strokeWidth={2} />
          ) : copyState === 'failed' ? (
            <AlertCircle size={11.5} strokeWidth={1.8} />
          ) : (
            <Copy size={11.5} strokeWidth={1.7} />
          )}
          <span>{label}</span>
        </button>
      </div>
      <pre className="md-code-pre">{children}</pre>
    </div>
  );
}

export interface MdSurfaceContext {
  taskId: string;
  rootMessageId: string;
  eventIds?: readonly string[];
  isBubble: boolean;
  streaming: boolean;
  isLatestTurn?: boolean;
  isEdited?: boolean;
  orderSeq?: number;
  createdAt?: number;
}

interface MdRenderContextValue {
  src: string;
  streaming: boolean;
  fences: readonly ScannedOrbitHtmlFence[];
  uiFences: readonly ScannedOrbitUiFence[];
  surfaceContext?: MdSurfaceContext;
}

const MdRenderContext = createContext<MdRenderContextValue | null>(null);
const EMPTY_FENCES: readonly ScannedOrbitHtmlFence[] = [];
const EMPTY_UI_FENCES: readonly ScannedOrbitUiFence[] = [];

interface HastCodeNodeLike {
  type?: string;
  tagName?: string;
  data?: { meta?: unknown };
  position?: {
    start?: { line?: number; offset?: number };
    end?: { line?: number; offset?: number };
  };
}

function findHastCodeChild(node: unknown): HastCodeNodeLike | undefined {
  const children = (node as { children?: unknown[] } | undefined)?.children;
  if (!Array.isArray(children)) return undefined;
  return children.find(
    (c): c is HastCodeNodeLike =>
      Boolean(c && typeof c === 'object' && (c as HastCodeNodeLike).type === 'element' && (c as HastCodeNodeLike).tagName === 'code'),
  );
}

function MdPreBlock({ node, children }: { node?: unknown; children?: ReactNode }) {
  const renderCtx = useContext(MdRenderContext);
  const lang = extractCodeLang(children).toLowerCase();

  if (lang === 'mermaid') {
    const codeNode = findHastCodeChild(node);
    const rawCode = extractNodeText(children).replace(/\n$/, '');
    const streaming = Boolean(renderCtx?.streaming);
    const closed =
      !streaming ||
      isFenceClosedInSource(
        renderCtx?.src ?? '',
        codeNode?.position?.start?.offset,
        codeNode?.position?.end?.offset,
      );
    return <MdMermaidBlock code={rawCode} closed={closed} streaming={streaming} />;
  }

  if (lang === 'orbit-html' && renderCtx?.surfaceContext?.taskId && renderCtx.surfaceContext.rootMessageId) {
    const codeNode = findHastCodeChild(node);
    const startLine = codeNode?.position?.start?.line;
    const matched =
      startLine !== undefined
        ? renderCtx.fences.find((f) => f.startLine === startLine)
        : undefined;
    const rawCode = matched ? matched.code : extractNodeText(children).replace(/\n$/, '');
    const meta = matched
      ? matched.meta
      : parseOrbitHtmlInfo(typeof codeNode?.data?.meta === 'string' ? codeNode.data.meta : '', startLine ?? 0);
    const closed = matched
      ? matched.closed
      : isFenceClosedInSource(renderCtx.src, codeNode?.position?.start?.offset, codeNode?.position?.end?.offset);

    const order =
      renderCtx.surfaceContext.orderSeq !== undefined ||
      renderCtx.surfaceContext.createdAt !== undefined ||
      matched?.ordinal !== undefined
        ? {
            seq: renderCtx.surfaceContext.orderSeq,
            createdAt: renderCtx.surfaceContext.createdAt,
            ordinal: matched?.ordinal ?? 0,
          }
        : undefined;

    return (
      <HtmlSurfaceBlock
        taskId={renderCtx.surfaceContext.taskId}
        rootMessageId={renderCtx.surfaceContext.rootMessageId}
        eventIds={renderCtx.surfaceContext.eventIds}
        meta={meta}
        code={rawCode}
        closed={closed}
        isBubble={renderCtx.surfaceContext.isBubble}
        streaming={renderCtx.surfaceContext.streaming}
        isLatestTurn={renderCtx.surfaceContext.isLatestTurn}
        isEdited={renderCtx.surfaceContext.isEdited}
        order={order}
      />
    );
  }

  if (lang === 'orbit-ui' && renderCtx?.surfaceContext?.taskId && renderCtx.surfaceContext.rootMessageId) {
    const codeNode = findHastCodeChild(node);
    const startLine = codeNode?.position?.start?.line;
    const matched =
      startLine !== undefined
        ? renderCtx.uiFences.find((f) => f.startLine === startLine)
        : undefined;
    const rawBody = matched ? matched.body : extractNodeText(children).replace(/\n$/, '');
    const ordinal = matched?.ordinal ?? 0;
    const meta = matched
      ? matched.meta
      : parseOrbitUiFenceInfo(typeof codeNode?.data?.meta === 'string' ? codeNode.data.meta : '', ordinal);
    const parsed = parseOrbitUiFlowBody(
      rawBody,
      meta.mode,
      renderCtx.surfaceContext.streaming,
      ordinal,
      meta.explicitMode,
    );
    if (!renderCtx.surfaceContext.streaming && parsed.items.length === 0) {
      return <MdCodeBlock>{children}</MdCodeBlock>;
    }
    const order =
      renderCtx.surfaceContext.orderSeq !== undefined ||
      renderCtx.surfaceContext.createdAt !== undefined ||
      matched?.ordinal !== undefined
        ? {
            seq: renderCtx.surfaceContext.orderSeq,
            createdAt: renderCtx.surfaceContext.createdAt,
            ordinal,
          }
        : undefined;
    return (
      <OrbitUiFlow
        taskId={renderCtx.surfaceContext.taskId}
        rootMessageId={renderCtx.surfaceContext.rootMessageId}
        blockId={meta.blockId}
        groupId={meta.groupId}
        defaultMode={meta.mode}
        items={parsed.items}
        streaming={renderCtx.surfaceContext.streaming}
        hasPendingTail={parsed.hasPendingTail}
        order={order}
      />
    );
  }

  return <MdCodeBlock>{children}</MdCodeBlock>;
}

function MdInlineUiSpan({ rawSpec }: { rawSpec: string }) {
  const renderCtx = useContext(MdRenderContext);
  const spec = useMemo<OrbitUiInlineSpec | null>(() => {
    try {
      return JSON.parse(rawSpec) as OrbitUiInlineSpec;
    } catch {
      return null;
    }
  }, [rawSpec]);
  if (!spec || !renderCtx?.surfaceContext?.taskId || !renderCtx.surfaceContext.rootMessageId) {
    return null;
  }
  const order =
    renderCtx.surfaceContext.orderSeq !== undefined || renderCtx.surfaceContext.createdAt !== undefined
      ? {
          seq: renderCtx.surfaceContext.orderSeq,
          createdAt: renderCtx.surfaceContext.createdAt,
        }
      : undefined;
  return (
    <OrbitUiInline
      taskId={renderCtx.surfaceContext.taskId}
      rootMessageId={renderCtx.surfaceContext.rootMessageId}
      spec={spec}
      order={order}
    />
  );
}

const REMARK_PLUGINS = [remarkGfm];
const REMARK_PLUGINS_ORBIT_UI = [remarkGfm, remarkOrbitUiInline];

const MD_COMPONENTS: Components = {
  a({ href, children, id, ...rest }) {
    const kind = classifyMdHref(href);
    const safeHref = typeof href === 'string' ? href.trim() : '';
    if (kind === 'internal') {
      return (
        <a
          id={id}
          href={safeHref}
          className="md-link"
          onClick={(e) => {
            e.preventDefault();
            navigate(safeHref);
          }}
        >
          {children}
        </a>
      );
    }
    if (kind === 'footnote') {
      const dataProps: Record<string, unknown> = {};
      for (const [k, v] of Object.entries(rest)) {
        if (k.startsWith('data-') || k.startsWith('aria-')) {
          dataProps[k] = v;
        }
      }
      return (
        <a
          id={id}
          href={safeHref}
          className="md-link md-fn-link"
          {...dataProps}
          onClick={(e) => {
            e.preventDefault();
            const scope = e.currentTarget.closest('.md');
            const target = findFootnoteTargetInContainer<HTMLElement>(scope, safeHref);
            target?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
          }}
        >
          {children}
        </a>
      );
    }
    if (kind === 'external') {
      const isMailto = /^mailto:/i.test(safeHref);
      return (
        <a
          id={id}
          href={safeHref}
          className="md-link"
          {...(isMailto ? { rel: 'noopener noreferrer' } : { target: '_blank', rel: 'noopener noreferrer' })}
        >
          {children}
        </a>
      );
    }
    if (kind === 'file') {
      return (
        <MdFileLink id={id} rawHref={safeHref}>
          {children}
        </MdFileLink>
      );
    }
    return <>{children}</>;
  },
  img({ src, alt, title }) {
    if (!src || typeof src !== 'string') return alt ? <span>{alt}</span> : null;
    const sha256 = parseOrbitBlobUrl(src, typeof window !== 'undefined' ? window.location.origin : undefined);
    if (sha256) return <AuthedInlineImage sha256={sha256} name={alt || title || sha256.slice(0, 12)} />;
    if (/^https?:\/\//i.test(src)) return <img src={src} alt={alt ?? ''} title={title} loading="lazy" />;
    const parsed = parseMdFileHref(src);
    if (parsed && classifyFilePreviewKind(parsed.path) === 'image') {
      return <AuthedMdLocalImage rawSrc={src} alt={alt} title={title} />;
    }
    return alt ? <span>{alt}</span> : null;
  },
  pre({ node, children }) {
    return <MdPreBlock node={node}>{children}</MdPreBlock>;
  },
  span({ node: _node, children, ...rest }) {
    const rawSpec = (rest as Record<string, unknown>)['data-orbit-ui-inline'];
    if (typeof rawSpec === 'string') {
      return <MdInlineUiSpan rawSpec={rawSpec} />;
    }
    return <span {...rest}>{children}</span>;
  },
  table({ children }) {
    return (
      <div className="md-table-wrap">
        <table>{children}</table>
      </div>
    );
  },
  input({ type, checked }) {
    if (type !== 'checkbox') return null;
    return <input type="checkbox" className="md-task-chk" checked={Boolean(checked)} readOnly disabled />;
  },
};

/** Full GFM Markdown renderer with strict XSS safety (no raw HTML parsing) and low-stimulus code/table chrome. */
export const Md = memo(function Md({
  text,
  className,
  resolveLocalImages = false,
  surfaceContext,
}: {
  text: string;
  className?: string;
  resolveLocalImages?: boolean;
  surfaceContext?: MdSurfaceContext;
}) {
  const src = text ?? '';
  const hasSurfaceCtx = Boolean(surfaceContext?.taskId && surfaceContext.rootMessageId);
  const processedSrc = useMemo(
    () => (hasSurfaceCtx && surfaceContext?.streaming && src.includes('{{') ? stripStreamingIncompleteOrbitUiTail(src) : src),
    [hasSurfaceCtx, surfaceContext?.streaming, src],
  );
  const fences = useMemo(
    () => (hasSurfaceCtx && processedSrc.includes('orbit-html') ? scanOrbitHtmlFences(processedSrc) : EMPTY_FENCES),
    [hasSurfaceCtx, processedSrc],
  );
  const uiFences = useMemo(
    () => (hasSurfaceCtx && processedSrc.includes('orbit-ui') ? scanOrbitUiFences(processedSrc) : EMPTY_UI_FENCES),
    [hasSurfaceCtx, processedSrc],
  );
  const streaming = Boolean(surfaceContext?.streaming);
  const renderCtx = useMemo<MdRenderContextValue>(
    () => ({ src: processedSrc, streaming, fences, uiFences, surfaceContext: hasSurfaceCtx ? surfaceContext : undefined }),
    [processedSrc, streaming, fences, uiFences, hasSurfaceCtx, surfaceContext],
  );
  const remarkPlugins =
    hasSurfaceCtx && processedSrc.includes('{{ui:') ? REMARK_PLUGINS_ORBIT_UI : REMARK_PLUGINS;

  return (
    <MdRenderContext.Provider value={renderCtx}>
      <div className={`md ${className ?? ''}`.trim()}>
        <Markdown
          remarkPlugins={remarkPlugins}
          components={MD_COMPONENTS}
          urlTransform={resolveLocalImages ? safeMdPreviewUrlTransform : safeMdUrlTransform}
        >
          {processedSrc}
        </Markdown>
      </div>
    </MdRenderContext.Provider>
  );
});
