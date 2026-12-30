import { useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';
import {
  Check,
  ChevronRight,
  Copy,
  Eye,
  FilePen,
  FileText,
  GitBranch,
  Globe,
  Search,
  Terminal,
  Wrench,
} from 'lucide-react';
import type { IDEScheme, MachineView } from '../generated/protocol';
import { FileContextMenu } from '../components/FileContextMenu';
import { Md, MdLinkContext, type MdLinkContextValue } from '../components/Md';
import { api, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { copyTextToClipboard } from '../lib/clipboard';
import {
  fileBaseName,
  formatLineSuffix,
  normalizePosixDir,
  resolveWorkspaceRootForFile,
} from '../lib/fileLinks';
import type { TurnTokenMeta } from '../lib/format';
import {
  buildFileIDEJump,
  getCustomSshAlias,
  ideLabel,
  resolveClientLocalMachineId,
} from '../lib/ide';
import { openInIDE } from '../lib/ideLaunch';
import { parseMdFileHref } from '../lib/markdown';
import {
  groupReadSteps,
  inferToolStepKind,
  resolveToolStepLocations,
  type Segment,
  type ToolLocation,
  type ToolStep,
  type ToolStepKind,
  type WorkItem,
} from '../lib/segments';
import { latestThoughtParagraph } from '../lib/thoughtPreview';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';

const EMPTY_MACHINES: MachineView[] = [];

function elapsed(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

/** Shared concise summary text for both ProcessGroup and Hebi8RunInspector headers. */
export function formatProcessSummary(thoughtCount: number, stepCount: number, hasItems = true): string {
  if (thoughtCount > 0 && stepCount > 0) return `思考 · ${stepCount} 步`;
  if (stepCount > 0) return `${stepCount} 步操作`;
  if (thoughtCount > 0) return '已思考';
  return hasItems ? '进展' : '';
}

function ToolKindIcon({ kind }: { kind: ToolStepKind }) {
  const props = { size: 13, strokeWidth: 1.65, 'aria-hidden': true as const };
  switch (kind) {
    case 'read':
      return <FileText {...props} />;
    case 'edit':
      return <FilePen {...props} />;
    case 'execute':
      return <Terminal {...props} />;
    case 'search':
      return <Search {...props} />;
    case 'fetch':
      return <Globe {...props} />;
    case 'collab':
      return <GitBranch {...props} />;
    default:
      return <Wrench {...props} />;
  }
}

function stripWorkspacePrefix(filePath: string, ctx: MdLinkContextValue): string {
  const clean = filePath.trim();
  if (!clean) return '';
  const roots = [ctx.worktreePath, ctx.workspaceRoot, ctx.baseDir]
    .map((r) => normalizePosixDir(r))
    .filter(Boolean)
    .sort((a, b) => b.length - a.length);
  for (const root of roots) {
    if (root === '/') continue;
    const prefix = `${root}/`;
    if (clean.startsWith(prefix)) {
      const rel = clean.slice(prefix.length);
      if (rel) return rel;
    }
  }
  return clean;
}

function formatLocationLabel(loc: ToolLocation, ctx: MdLinkContextValue): string {
  const displayPath = stripWorkspacePrefix(loc.path, ctx);
  if (!loc.line) return displayPath;
  if (loc.endLine && loc.endLine > loc.line) return `${displayPath}:L${loc.line}-${loc.endLine}`;
  return `${displayPath}:L${loc.line}`;
}

interface ResolvedFileAction {
  path: string;
  line?: number;
  endLine?: number;
  column?: number;
  displayLabel: string;
  copyTarget: string;
  scheme: IDEScheme;
  canOpenInIDE: boolean;
  canRevealInFinder: boolean;
  sshHost?: string;
  triggerPreview: () => void;
  triggerOpenIDE: () => void;
  triggerReveal: () => void;
  triggerCopy: () => void;
}

function useFileLocationAction(loc: ToolLocation | undefined): ResolvedFileAction | null {
  const ctx = useContext(MdLinkContext);
  const preferredIDE = useWorkbenchStore((s) => s.preferredIDE);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const sshAliasRev = useWorkbenchStore((s) => s.sshAliasRev);

  const relBaseDir = ctx.baseDir ?? ctx.worktreePath ?? ctx.workspaceRoot;
  const parsed = useMemo(() => (loc ? parseMdFileHref(loc.path, relBaseDir) : null), [loc, relBaseDir]);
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
    () =>
      parsed
        ? resolveWorkspaceRootForFile({
            filePath: parsed.path,
            worktreePath: ctx.worktreePath,
            workspaceRoot: ctx.workspaceRoot,
            projectRoots: ctx.projectRoots,
          })
        : undefined,
    [parsed, ctx.worktreePath, ctx.workspaceRoot, ctx.projectRoots],
  );

  const line = loc?.line ?? parsed?.line;
  const endLine = loc?.endLine ?? parsed?.endLine;
  const column = parsed?.column;

  const jump = useMemo(() => {
    if (!parsed || parsed.isRelative) return null;
    return buildFileIDEJump({
      scheme,
      path: parsed.path,
      line,
      column,
      worktreePath: ctx.worktreePath,
      workspaceRoot,
      projectRoots: ctx.projectRoots,
      machineId: ctx.machineId,
      localMachineId: effectiveLocalId,
      hubCurrentMachineId: ctx.hubCurrentMachineId,
      machines,
      recommendedSshHost: ctx.recommendedSshHost,
      customSshHost: customAlias,
    });
  }, [
    parsed,
    scheme,
    line,
    column,
    ctx.worktreePath,
    workspaceRoot,
    ctx.projectRoots,
    ctx.machineId,
    effectiveLocalId,
    ctx.hubCurrentMachineId,
    machines,
    ctx.recommendedSshHost,
    customAlias,
  ]);

  if (!loc || !parsed) return null;

  const lineSuffix = formatLineSuffix(line, endLine, column);
  const copyTarget = `${parsed.path}${lineSuffix}`;
  const shortName = fileBaseName(parsed.path);
  const ideName = ideLabel(scheme);
  const isLocalMachine = !ctx.machineId || (effectiveLocalId !== '' && effectiveLocalId === ctx.machineId);
  const canRevealInFinder = isDesktopShell() && hasDesktopBridge() && isLocalMachine && parsed.path.startsWith('/');
  const displayLabel = formatLocationLabel({ path: parsed.path, line, endLine }, ctx);

  return {
    path: parsed.path,
    line,
    endLine,
    column,
    displayLabel,
    copyTarget,
    scheme,
    canOpenInIDE: Boolean(jump),
    canRevealInFinder,
    sshHost: jump?.mode === 'ssh' ? jump.sshHost || jump.targetMachine : undefined,
    triggerPreview: () => {
      useWorkbenchStore.getState().openFilePreview({
        path: parsed.path,
        ...(line !== undefined ? { line } : {}),
        ...(endLine !== undefined ? { endLine } : {}),
        ...(column !== undefined ? { column } : {}),
        taskId: ctx.taskId,
        attemptId: ctx.attemptId,
        machineId: ctx.machineId,
        workspaceRoot,
        projectRoots: ctx.projectRoots ? [...ctx.projectRoots] : undefined,
        ideScheme: ctx.ideScheme,
        recommendedSshHost: ctx.recommendedSshHost,
      });
    },
    triggerOpenIDE: () => {
      if (!jump) return;
      openInIDE(jump);
      const shortLoc = line ? `${shortName}:${line}` : shortName;
      toast(
        jump.mode === 'ssh'
          ? `已在 ${ideName} 工作区打开 ${shortLoc}（SSH · ${jump.sshHost || jump.targetMachine}）`
          : `已在 ${ideName} 工作区打开 ${shortLoc}`,
      );
    },
    triggerReveal: () => {
      void api.revealDesktopLocalPath(parsed.path).catch((err) => toast(errMsg(err), 'err'));
    },
    triggerCopy: () => {
      void copyTextToClipboard(copyTarget).then((ok) =>
        toast(ok ? `已复制路径：${copyTarget}` : '复制路径失败', ok ? 'info' : 'err'),
      );
    },
  };
}

function ProcCopyButton({ text, label = '复制' }: { text: string; label?: string }) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
    };
  }, []);

  const onCopy = useCallback(() => {
    void copyTextToClipboard(text).then((ok) => {
      if (!ok) return;
      setCopied(true);
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        setCopied(false);
      }, 1400);
    });
  }, [text]);

  return (
    <button
      type="button"
      className={`proc-detail-act${copied ? ' is-copied' : ''}`}
      aria-label={copied ? '已复制' : label}
      onClick={onCopy}
    >
      {copied ? <Check size={11} strokeWidth={2} aria-hidden="true" /> : <Copy size={11} strokeWidth={1.7} aria-hidden="true" />}
      <span>{copied ? '已复制' : label}</span>
    </button>
  );
}

function ProcDiffLines({ diff }: { diff: string }) {
  const lines = useMemo(() => diff.split('\n'), [diff]);
  return (
    <div className="proc-diff mono" role="region" aria-label="代码差异">
      {lines.map((line, idx) => {
        let cls = 'proc-diff-ln';
        if (line.startsWith('@@')) cls += ' is-hunk';
        else if (line.startsWith('+++ ') || line.startsWith('--- ')) cls += ' is-meta';
        else if (line.startsWith('+')) cls += ' is-add';
        else if (line.startsWith('-')) cls += ' is-del';
        return (
          <div key={idx} className={cls}>
            {line || ' '}
          </div>
        );
      })}
    </div>
  );
}

function ReadGroupFileItem({ step }: { step: ToolStep }) {
  const locations = useMemo(() => resolveToolStepLocations(step), [step]);
  const primaryLoc = locations[0];
  const fileAction = useFileLocationAction(primaryLoc);
  const [menuPos, setMenuPos] = useState<{ x: number; y: number } | null>(null);

  if (!fileAction) {
    return (
      <li className="proc-read-file-static" title={step.title}>
        <span className="ell">{step.title}</span>
      </li>
    );
  }

  return (
    <li>
      <button
        type="button"
        className="proc-read-file-btn"
        title={`预览 ${fileAction.copyTarget} · 右键选择打开方式`}
        onClick={fileAction.triggerPreview}
        onContextMenu={(e) => {
          e.preventDefault();
          e.stopPropagation();
          setMenuPos({ x: e.clientX, y: e.clientY });
        }}
      >
        <span className="ell mono">{fileAction.displayLabel}</span>
      </button>
      {menuPos && (
        <FileContextMenu
          x={menuPos.x}
          y={menuPos.y}
          scheme={fileAction.scheme}
          canPreview
          canOpenInIDE={fileAction.canOpenInIDE}
          canRevealInFinder={fileAction.canRevealInFinder}
          sshHost={fileAction.sshHost}
          onPreview={fileAction.triggerPreview}
          onOpenInIDE={fileAction.triggerOpenIDE}
          onRevealInFinder={fileAction.triggerReveal}
          onCopyPath={fileAction.triggerCopy}
          onClose={() => setMenuPos(null)}
        />
      )}
    </li>
  );
}

function ToolStepRow({
  step,
  expanded,
  onToggle,
}: {
  step: ToolStep;
  expanded: boolean;
  onToggle: () => void;
}) {
  const kind = inferToolStepKind(step);
  const locations = useMemo(() => resolveToolStepLocations(step), [step]);
  const primaryLoc = locations[0];
  const fileAction = useFileLocationAction(kind === 'read' || kind === 'edit' ? primaryLoc : undefined);
  const [menuPos, setMenuPos] = useState<{ x: number; y: number } | null>(null);

  const isRunning = step.status === 'in_progress';
  const showNonZeroExit = kind === 'execute' && step.exitCode !== undefined && step.exitCode !== 0;

  // Determine whether this row expands an inline detail panel vs triggers direct file preview vs stays static.
  let canExpand = false;
  if (kind === 'read') {
    canExpand = step.status === 'failed' && Boolean(step.output);
  } else if (kind === 'edit') {
    canExpand = Boolean(step.diff || step.output || step.args);
  } else if (kind === 'execute') {
    const cmd = step.command ?? '';
    canExpand = Boolean(step.output || cmd.includes('\n') || cmd.length > 80 || step.args);
  } else {
    canExpand = Boolean(step.args || step.output || step.diff);
  }

  const splitReadErrorToggle = kind === 'read' && canExpand && Boolean(fileAction);
  const directFilePreview = !canExpand && Boolean(fileAction);
  const isInteractive = !splitReadErrorToggle && (canExpand || directFilePreview);

  let displayText = step.title;
  let isMonoLabel = false;
  if (kind === 'execute') {
    displayText = step.command || step.title;
    isMonoLabel = true;
  } else if ((kind === 'read' || kind === 'edit') && fileAction) {
    displayText = fileAction.displayLabel;
    isMonoLabel = true;
  }

  const diffStats = step.diffStats;
  const hasDiffStats = Boolean(diffStats && (diffStats.added > 0 || diffStats.removed > 0));

  const rowInner = (
    <>
      <span className="proc-step-ico">
        <ToolKindIcon kind={kind} />
      </span>
      <span className={`proc-step-tg ell${isMonoLabel ? ' mono' : ''}`}>{displayText}</span>
      {(hasDiffStats || showNonZeroExit || isRunning || canExpand) && (
        <span className="proc-step-trail">
          {hasDiffStats && diffStats && (
            <span className="proc-diff-stats mono" aria-label={`新增 ${diffStats.added} 行，删除 ${diffStats.removed} 行`}>
              {diffStats.added > 0 && <span className="add">+{diffStats.added}</span>}
              {diffStats.removed > 0 && <span className="del">−{diffStats.removed}</span>}
            </span>
          )}
          {showNonZeroExit && (
            <span className="proc-exit-tag mono">exit {step.exitCode}</span>
          )}
          {isRunning && <span className="spin" aria-label="运行中" />}
          {canExpand && (
            <span className={`proc-chev${expanded ? ' proc-row-open' : ''}`} aria-hidden="true">
              <ChevronRight size={12} strokeWidth={1.7} />
            </span>
          )}
        </span>
      )}
    </>
  );

  const handleContextMenu = fileAction
    ? (e: React.MouseEvent) => {
        e.preventDefault();
        e.stopPropagation();
        setMenuPos({ x: e.clientX, y: e.clientY });
      }
    : undefined;

  const copyPayload =
    kind === 'edit'
      ? step.diff || step.output || step.args || ''
      : kind === 'execute'
        ? step.output || step.command || ''
        : step.output || step.args || '';

  return (
    <li className="proc-step-item" data-tool-kind={kind}>
      {splitReadErrorToggle && fileAction ? (
        <div className="proc-step proc-step-split">
          <button
            type="button"
            className="proc-step-main-btn proc-step-file"
            title={`预览 ${fileAction.copyTarget} · 右键选择打开方式`}
            onClick={fileAction.triggerPreview}
            onContextMenu={handleContextMenu}
          >
            <span className="proc-step-ico">
              <ToolKindIcon kind={kind} />
            </span>
            <span className={`proc-step-tg ell${isMonoLabel ? ' mono' : ''}`}>{displayText}</span>
          </button>
          <button
            type="button"
            className="proc-step-trail-btn"
            aria-expanded={expanded}
            aria-label={expanded ? '收起读取详情' : '展开读取详情'}
            title={expanded ? '收起读取详情' : '展开读取详情'}
            onClick={onToggle}
          >
            <span className={`proc-chev${expanded ? ' proc-row-open' : ''}`} aria-hidden="true">
              <ChevronRight size={12} strokeWidth={1.7} />
            </span>
          </button>
        </div>
      ) : isInteractive ? (
        <button
          type="button"
          className={`proc-step proc-step-button${directFilePreview ? ' proc-step-file' : ''}`}
          title={
            directFilePreview && fileAction
              ? `预览 ${fileAction.copyTarget} · 右键选择打开方式`
              : step.command || step.title
          }
          aria-expanded={canExpand ? expanded : undefined}
          onClick={canExpand ? onToggle : fileAction?.triggerPreview}
          onContextMenu={handleContextMenu}
        >
          {rowInner}
        </button>
      ) : (
        <div className="proc-step" title={step.command || step.title} onContextMenu={handleContextMenu}>
          {rowInner}
        </div>
      )}

      {canExpand && expanded && (
        <div className={`proc-detail-panel${kind === 'execute' ? ' is-term' : ''}`} data-tool-detail={kind}>
          {(fileAction || copyPayload) && (
            <div className="proc-detail-bar">
              {fileAction ? (
                <button
                  type="button"
                  className="proc-detail-act"
                  onClick={fileAction.triggerPreview}
                >
                  <Eye size={11} strokeWidth={1.7} aria-hidden="true" />
                  <span>预览文件</span>
                </button>
              ) : (
                <span className="proc-detail-kind mono">
                  {kind === 'execute' ? 'terminal' : kind}
                </span>
              )}
              {copyPayload && <ProcCopyButton text={copyPayload} />}
            </div>
          )}

          {kind === 'execute' && step.command && (step.command.includes('\n') || step.command.length > 80 || step.command !== step.title) && (
            <pre className="proc-detail-cmd mono">$ {step.command}</pre>
          )}

          {step.diff && <ProcDiffLines diff={step.diff} />}

          {step.args && (
            <pre className="proc-detail-pre mono">{step.args}</pre>
          )}

          {step.output && (
            <pre className="proc-detail-pre mono">{step.output}</pre>
          )}
        </div>
      )}

      {menuPos && fileAction && (
        <FileContextMenu
          x={menuPos.x}
          y={menuPos.y}
          scheme={fileAction.scheme}
          canPreview
          canOpenInIDE={fileAction.canOpenInIDE}
          canRevealInFinder={fileAction.canRevealInFinder}
          sshHost={fileAction.sshHost}
          onPreview={fileAction.triggerPreview}
          onOpenInIDE={fileAction.triggerOpenIDE}
          onRevealInFinder={fileAction.triggerReveal}
          onCopyPath={fileAction.triggerCopy}
          onClose={() => setMenuPos(null)}
        />
      )}
    </li>
  );
}

export function ProcessStepsList({
  items,
  tokenMeta,
  resetKey,
  open = true,
  className,
}: {
  items: readonly WorkItem[];
  tokenMeta?: TurnTokenMeta | null;
  resetKey?: string;
  open?: boolean;
  className?: string;
}) {
  const [openReads, setOpenReads] = useState<string[]>([]);
  const [openSteps, setOpenSteps] = useState<string[]>([]);

  useEffect(() => {
    if (resetKey === undefined) return;
    setOpenReads([]);
    setOpenSteps([]);
  }, [resetKey]);

  const rows = useMemo(() => (open ? groupReadSteps([...items]) : []), [open, items]);

  if (!open) return null;

  const toggleStep = (id: string) => {
    setOpenSteps((old) => (old.includes(id) ? old.filter((k) => k !== id) : [...old, id]));
  };

  const content = (
    <>
      <ul className="proc-steps">
        {rows.map((row) => {
          if (row.kind === 'read_group') {
            const expanded = openReads.includes(row.key);
            return (
              <li key={row.key} className="proc-read-group" data-tool-kind="read">
                <button
                  type="button"
                  className="proc-step proc-step-button"
                  aria-expanded={expanded}
                  onClick={() =>
                    setOpenReads((old) => (expanded ? old.filter((key) => key !== row.key) : [...old, row.key]))
                  }
                >
                  <span className="proc-step-ico">
                    <ToolKindIcon kind="read" />
                  </span>
                  <span className="proc-step-tg ell">已读 {row.steps.length} 个文件</span>
                  <span className="proc-step-trail">
                    <span className={`proc-chev${expanded ? ' proc-row-open' : ''}`} aria-hidden="true">
                      <ChevronRight size={12} strokeWidth={1.7} />
                    </span>
                  </span>
                </button>
                {expanded && (
                  <ul className="proc-read-files">
                    {row.steps.map((step) => (
                      <ReadGroupFileItem key={step.id} step={step} />
                    ))}
                  </ul>
                )}
              </li>
            );
          }
          if (row.kind === 'progress') {
            return (
              <li
                key={row.key}
                className="proc-progress"
                data-event-id={row.eventIds?.[0]}
                data-event-ids={row.eventIds?.join(' ')}
              >
                <Md text={row.text} className="proc-md" />
              </li>
            );
          }
          if (row.kind === 'thought') {
            return (
              <li key={row.key} className="proc-thought">
                <Md text={row.text} className="proc-md" />
              </li>
            );
          }
          return (
            <ToolStepRow
              key={row.key}
              step={row.step}
              expanded={openSteps.includes(row.step.id)}
              onToggle={() => toggleStep(row.step.id)}
            />
          );
        })}
      </ul>
      {tokenMeta && (
        <div
          className={`proc-token-meta mono${tokenMeta.isAnomaly ? ' is-anomaly' : ''}`}
          data-token-usage=""
          title={tokenMeta.title}
        >
          {tokenMeta.text}
        </div>
      )}
    </>
  );

  return className ? <div className={className}>{content}</div> : content;
}

export function ProcessGroup({
  segment,
  live,
  tokenMeta,
}: {
  segment: Extract<Segment, { kind: 'work' }>;
  live: boolean;
  tokenMeta?: TurnTokenMeta | null;
}) {
  const [open, setOpen] = useState(false);
  const [prevLive, setPrevLive] = useState(live);
  if (prevLive !== live) {
    setPrevLive(live);
    if (prevLive && !live) {
      setOpen(false);
    }
  }
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [live]);

  const thoughts = useMemo(() => segment.items.filter((item) => item.kind === 'thought'), [segment.items]);
  const steps = useMemo(
    () =>
      segment.items
        .filter((item): item is Extract<(typeof segment.items)[number], { kind: 'tool' }> => item.kind === 'tool')
        .map((item) => item.step),
    [segment.items],
  );
  const preview = useMemo(() => {
    for (let i = thoughts.length - 1; i >= 0; i--) {
      const valid = latestThoughtParagraph(thoughts[i].text);
      if (valid) return valid;
    }
    return null;
  }, [thoughts]);
  const activeStep = [...steps].reverse().find((step) => step.status === 'in_progress' || step.status === 'pending');
  const summary = formatProcessSummary(thoughts.length, steps.length, segment.items.length > 0);
  const duration = elapsed((live ? now : segment.endedAt) - segment.startedAt);
  const showCollapsedAnomaly = Boolean(tokenMeta?.isAnomaly && !open);

  return (
    <div className={`it proc-details ${open ? 'is-open' : ''}`}>
      <button type="button" className="proc-summary" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        <span className="proc-heading">
          {live ? (
            <>
              <span className="spin proc-live-spin" aria-hidden="true" />
              <span className="proc-status ell">{activeStep ? activeStep.title : '思考中…'}</span>
              <span className="proc-trail">
                {showCollapsedAnomaly && tokenMeta && (
                  <span
                    className="proc-reset-meta mono"
                    data-token-usage=""
                    title={tokenMeta.title}
                  >
                    {tokenMeta.text}
                  </span>
                )}
                <span className="proc-timer mono">{duration}</span>
                <span className="proc-chev" aria-hidden="true">
                  <ChevronRight size={12} strokeWidth={1.7} />
                </span>
              </span>
            </>
          ) : (
            <>
              <span className="proc-status ell">{summary}</span>
              <span className="proc-trail">
                {showCollapsedAnomaly && tokenMeta && (
                  <span
                    className="proc-reset-meta mono"
                    data-token-usage=""
                    title={tokenMeta.title}
                  >
                    {tokenMeta.text}
                  </span>
                )}
                {segment.endedAt > segment.startedAt && <span className="proc-timer mono">{duration}</span>}
                <span className="proc-chev" aria-hidden="true">
                  <ChevronRight size={12} strokeWidth={1.7} />
                </span>
              </span>
            </>
          )}
        </span>
        {live && !open && preview && <span className="proc-preview">{preview}</span>}
      </button>
      <ProcessStepsList items={segment.items} tokenMeta={tokenMeta} open={open} className="proc-body" />
    </div>
  );
}
