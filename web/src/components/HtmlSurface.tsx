import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  Check,
  Code2,
  Copy,
  CornerDownLeft,
  ExternalLink,
  Eye,
  Maximize2,
  Minimize2,
  PanelRight,
  Play,
  X,
} from 'lucide-react';
import { copyTextToClipboard } from '../lib/clipboard';
import {
  SURFACE_AUTO_HEIGHT_MAX,
  SURFACE_MAX_ERRORS,
  SURFACE_TOP_HEIGHT_MAX,
  SURFACE_TOP_HEIGHT_MIN,
  buildSurfacePopoutUrl,
  buildSurfaceSrcDoc,
  clampSurfaceTopHeight,
  htmlSurfaceStore,
  makeSurfaceKey,
  parseSurfaceGuestMessage,
  readHostSurfaceThemeVars,
  useHtmlSurfaceSnapshot,
  type OrbitHtmlFenceMeta,
  type SurfaceLayoutMode,
  type SurfaceMessageOrder,
} from '../lib/htmlSurface';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';

export type SurfaceViewMode = 'preview' | 'source';

export function openSurfacePopoutWindow(params: {
  taskId: string;
  rootMessageId: string;
  blockId: string;
  surfaceKey: string;
}): boolean {
  const url = buildSurfacePopoutUrl(params.taskId, params.rootMessageId, params.blockId);
  const winName = `orbit-surface-${params.taskId}-${params.blockId}`.replace(/[^A-Za-z0-9_-]/g, '_').slice(0, 64);
  const opened = window.open(url, winName, 'width=960,height=720,resizable=yes');
  if (!opened) {
    toast('弹出窗口被拦截，已保留在当前视图', 'err');
    return false;
  }
  htmlSurfaceStore.markWindowOpened(params.taskId, params.surfaceKey, true);
  try {
    opened.focus?.();
  } catch {
    // ignore cross-context focus errors
  }
  return true;
}

function HtmlSurfacePreviewIframe({
  taskId,
  surfaceKey,
  title,
  code,
  layoutMode,
  explicitHeight,
  onHeightChange,
}: {
  taskId: string;
  surfaceKey: string;
  title: string;
  code: string;
  layoutMode: SurfaceLayoutMode;
  explicitHeight?: number;
  onHeightChange?: (height: number) => void;
}) {
  const theme = useWorkbenchStore((s) => s.theme);
  const themeRef = useRef(theme);
  themeRef.current = theme;

  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const [measuredHeight, setMeasuredHeight] = useState<number>(() => {
    if (explicitHeight !== undefined) return clampSurfaceTopHeight(explicitHeight, SURFACE_TOP_HEIGHT_MAX);
    const saved = htmlSurfaceStore.getSnapshot().lastHeightByKey[surfaceKey];
    return saved !== undefined ? clampSurfaceTopHeight(saved, SURFACE_AUTO_HEIGHT_MAX) : 260;
  });
  const [errors, setErrors] = useState<string[]>([]);

  useEffect(() => {
    setErrors([]);
  }, [surfaceKey, code]);

  // Build srcDoc strictly when this preview instance mounts or surface identity/code/layoutMode changes.
  // Because this component unmounts while viewing Source and remounts on Preview, returning to Preview
  // always reads the latest state without reloading the iframe during ordinary setState() calls.
  const srcDoc = useMemo(() => {
    const initialMode = themeRef.current;
    return buildSurfaceSrcDoc({
      code,
      mode: initialMode,
      vars: readHostSurfaceThemeVars(initialMode),
      initialState: htmlSurfaceStore.getState(surfaceKey),
      layoutMode,
    });
  }, [code, layoutMode, surfaceKey]);

  const pushTheme = useCallback((nextTheme: typeof theme) => {
    const win = iframeRef.current?.contentWindow;
    if (!win) return;
    try {
      win.postMessage(
        {
          type: 'orbit-surface:theme',
          mode: nextTheme,
          vars: readHostSurfaceThemeVars(nextTheme),
        },
        '*',
      );
    } catch {
      // ignore detached iframe postMessage errors
    }
  }, []);

  useEffect(() => {
    pushTheme(theme);
  }, [theme, pushTheme]);

  useEffect(() => {
    return htmlSurfaceStore.subscribeExternalState(surfaceKey, (nextState) => {
      const win = iframeRef.current?.contentWindow;
      if (!win) return;
      try {
        win.postMessage({ type: 'orbit-surface:state', state: nextState }, '*');
      } catch {
        // ignore detached iframe errors
      }
    });
  }, [surfaceKey]);

  useEffect(() => {
    const onMessage = (event: MessageEvent) => {
      const win = iframeRef.current?.contentWindow;
      if (!win || event.source !== win) return;
      const parsed = parseSurfaceGuestMessage(event.data);
      if (!parsed) return;
      switch (parsed.type) {
        case 'orbit-surface:height': {
          if (layoutMode !== 'top' || explicitHeight !== undefined) return;
          const clamped = clampSurfaceTopHeight(parsed.height, SURFACE_AUTO_HEIGHT_MAX);
          setMeasuredHeight(clamped);
          htmlSurfaceStore.setLastHeight(surfaceKey, clamped);
          onHeightChange?.(clamped);
          break;
        }
        case 'orbit-surface:state': {
          htmlSurfaceStore.setState(surfaceKey, parsed.state);
          break;
        }
        case 'orbit-surface:selection': {
          if (parsed.hasState) {
            htmlSurfaceStore.setState(surfaceKey, parsed.state);
          }
          htmlSurfaceStore.setSelection({
            taskId,
            surfaceKey,
            title,
            label: parsed.label,
            text: parsed.text,
          });
          break;
        }
        case 'orbit-surface:error': {
          setErrors((prev) => (prev.length >= SURFACE_MAX_ERRORS ? prev : [...prev, parsed.message]));
          break;
        }
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [layoutMode, explicitHeight, surfaceKey, taskId, title, onHeightChange]);

  const effectiveTopHeight =
    explicitHeight !== undefined
      ? clampSurfaceTopHeight(explicitHeight, SURFACE_TOP_HEIGHT_MAX)
      : clampSurfaceTopHeight(measuredHeight, SURFACE_AUTO_HEIGHT_MAX);

  return (
    <div className={`html-surface-viewport is-${layoutMode}`}>
      <iframe
        ref={iframeRef}
        className="html-surface-iframe"
        sandbox="allow-scripts"
        referrerPolicy="no-referrer"
        title={title}
        srcDoc={srcDoc}
        style={
          layoutMode === 'top'
            ? { height: `${effectiveTopHeight}px`, minHeight: `${SURFACE_TOP_HEIGHT_MIN}px` }
            : undefined
        }
        onLoad={() => pushTheme(themeRef.current)}
      />
      {errors.length > 0 && (
        <details className="html-surface-errors">
          <summary>画布运行警告 · {errors.length} 条</summary>
          <ul>
            {errors.map((err, i) => (
              <li key={i} className="mono">
                {err}
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}

export function HtmlSurfaceFrame({
  taskId,
  surfaceKey,
  title,
  code,
  layoutMode,
  explicitHeight,
  viewMode = 'preview',
  onHeightChange,
}: {
  taskId: string;
  surfaceKey: string;
  title: string;
  code: string;
  layoutMode: SurfaceLayoutMode;
  explicitHeight?: number;
  viewMode?: SurfaceViewMode;
  onHeightChange?: (height: number) => void;
}) {
  const [copyState, setCopyState] = useState<'idle' | 'copied' | 'failed'>('idle');
  const copyTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current);
    };
  }, []);

  const handleCopySource = useCallback(() => {
    void copyTextToClipboard(code).then((ok) => {
      setCopyState(ok ? 'copied' : 'failed');
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current);
      copyTimerRef.current = window.setTimeout(() => {
        copyTimerRef.current = null;
        setCopyState('idle');
      }, ok ? 1500 : 2200);
    });
  }, [code]);

  if (viewMode === 'source') {
    const label = copyState === 'copied' ? '已复制' : copyState === 'failed' ? '复制失败' : '复制源码';
    return (
      <div className={`html-surface-src-wrap is-${layoutMode}`}>
        <div className="html-surface-src-bar">
          <span className="faint mono">orbit-html</span>
          <button type="button" className="md-code-copy" onClick={handleCopySource}>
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
        <pre className="html-surface-src mono">
          <code>{code}</code>
        </pre>
      </div>
    );
  }

  return (
    <HtmlSurfacePreviewIframe
      taskId={taskId}
      surfaceKey={surfaceKey}
      title={title}
      code={code}
      layoutMode={layoutMode}
      explicitHeight={explicitHeight}
      onHeightChange={onHeightChange}
    />
  );
}

export interface HtmlSurfaceBlockProps {
  taskId: string;
  rootMessageId: string;
  eventIds?: readonly string[];
  meta: OrbitHtmlFenceMeta;
  code: string;
  closed: boolean;
  isBubble: boolean;
  streaming: boolean;
  isLatestTurn?: boolean;
  isEdited?: boolean;
  order?: SurfaceMessageOrder;
}

/**
 * Renders a fenced `orbit-html` block inside projected assistant prose (`MsgSegmentRow` / `BusReplyRow`).
 * Enforces streaming closure safety, single-live-iframe slot discipline, Say-bubble geometry preservation,
 * offscreen hibernation for historical turns, and 6-gate non-intrusive right-stage auto-open.
 */
export function HtmlSurfaceBlock({
  taskId,
  rootMessageId,
  eventIds,
  meta,
  code,
  closed,
  isBubble,
  streaming,
  isLatestTurn = true,
  isEdited = false,
  order,
}: HtmlSurfaceBlockProps) {
  const snap = useHtmlSurfaceSnapshot();
  const surfaceKey = useMemo(
    () => makeSurfaceKey(taskId, rootMessageId, meta.blockId),
    [taskId, rootMessageId, meta.blockId],
  );
  const isWaitingClose = streaming && !closed;

  const [viewMode, setViewMode] = useState<SurfaceViewMode>('preview');
  const [inlineExpanded, setInlineExpanded] = useState(false);
  const [manuallyActivated, setManuallyActivated] = useState(false);
  const [inViewport, setInViewport] = useState(true);
  const [initialReadyKey, setInitialReadyKey] = useState<string | null>(null);
  const cardRef = useRef<HTMLDivElement | null>(null);
  const orderSeq = order?.seq;
  const orderCreatedAt = order?.createdAt;
  const orderOrdinal = order?.ordinal;

  const regInput = useMemo(
    () => ({
      taskId,
      rootMessageId,
      blockId: meta.blockId,
      explicitId: meta.explicitId,
      title: meta.title,
      preferredSlot: meta.slot,
      height: meta.height,
      code,
      order:
        orderSeq !== undefined || orderCreatedAt !== undefined || orderOrdinal !== undefined
          ? { seq: orderSeq, createdAt: orderCreatedAt, ordinal: orderOrdinal }
          : undefined,
    }),
    [
      taskId,
      rootMessageId,
      meta.blockId,
      meta.explicitId,
      meta.title,
      meta.slot,
      meta.height,
      code,
      orderSeq,
      orderCreatedAt,
      orderOrdinal,
    ],
  );

  useLayoutEffect(() => {
    if (isWaitingClose) return;
    htmlSurfaceStore.registerSurface(regInput);
    setInitialReadyKey(surfaceKey);
  }, [isWaitingClose, regInput, surfaceKey]);

  // Evaluate 6-gate auto-open AT MOST ONCE when a closed `slot="right"` surface becomes ready.
  useEffect(() => {
    if (isWaitingClose || meta.slot !== 'right') return;
    htmlSurfaceStore.tryAutoOpenRightStage({
      taskId,
      surfaceKey,
      preferredSlot: meta.slot,
      rootMessageId,
      eventIds,
      isEdited,
    });
  }, [isWaitingClose, meta.slot, taskId, surfaceKey, rootMessageId, eventIds, isEdited]);

  const isOpenInWindow = Boolean(snap.windowOpenKeys[surfaceKey]);
  const isActiveInRight =
    snap.rightStageByTask[taskId] === surfaceKey && !snap.rightSlotOccupiedByTask[taskId];
  const isReclaimedInline = Boolean(snap.reclaimedInlineKeys[surfaceKey]);
  const isLatestTopSurface =
    isLatestTurn || !snap.latestTopKeyByTask[taskId] || snap.latestTopKeyByTask[taskId] === surfaceKey;

  const wantsInlineFrame =
    !isWaitingClose &&
    !isOpenInWindow &&
    !isActiveInRight &&
    (isBubble || meta.slot === 'right' ? inlineExpanded || isReclaimedInline : true);

  // Hibernate older historical `top` iframes outside viewport to avoid multi-WebView bloat.
  useEffect(() => {
    if (!wantsInlineFrame || isLatestTopSurface || manuallyActivated) {
      setInViewport(true);
      return;
    }
    if (typeof IntersectionObserver !== 'function') {
      setInViewport(true);
      return;
    }
    const el = cardRef.current;
    if (!el) return;
    const io = new IntersectionObserver(
      (entries) => {
        const entry = entries[0];
        if (entry) setInViewport(entry.isIntersecting);
      },
      { rootMargin: '220px 0px' },
    );
    io.observe(el);
    return () => io.disconnect();
  }, [wantsInlineFrame, isLatestTopSurface, manuallyActivated]);

  const openRight = useCallback(() => {
    setInlineExpanded(false);
    // Re-register from props on demand so an LRU-evicted inline block opens immediately in right stage.
    htmlSurfaceStore.registerSurface(regInput);
    htmlSurfaceStore.openInRightStage(taskId, surfaceKey, { manual: true });
  }, [regInput, taskId, surfaceKey]);

  const openWindow = useCallback(() => {
    htmlSurfaceStore.registerSurface(regInput);
    openSurfacePopoutWindow({
      taskId,
      rootMessageId,
      blockId: meta.blockId,
      surfaceKey,
    });
  }, [regInput, taskId, rootMessageId, meta.blockId, surfaceKey]);

  const reclaimHere = useCallback(() => {
    setInlineExpanded(true);
    setManuallyActivated(true);
    htmlSurfaceStore.reclaimToInline(taskId, surfaceKey);
  }, [taskId, surfaceKey]);

  const focusRightStage = useCallback(() => {
    const stageEl = document.querySelector<HTMLElement>('.html-surface-stage');
    stageEl?.scrollIntoView?.({ behavior: 'smooth', block: 'nearest' });
    stageEl?.focus?.();
  }, []);

  if (isWaitingClose) {
    return (
      <div className="html-surface-placeholder" data-surface-state="streaming" data-filament="true" role="status">
        <span className="spin" aria-hidden="true" />
        <span className="ell">正在生成交互画布 · {meta.title}…</span>
      </div>
    );
  }

  // Slot occupied in Right Split Stage: show quiet inline filament anchor (single live iframe invariant).
  if (isActiveInRight) {
    return (
      <div className="html-surface-anchor" data-surface-key={surfaceKey} data-surface-slot="right" data-filament="true">
        <span className="html-surface-anchor-ico" aria-hidden="true">
          <PanelRight size={13} strokeWidth={1.6} />
        </span>
        <span className="html-surface-anchor-lbl ell">正在右侧交互 · {meta.title}</span>
        <div className="html-surface-anchor-acts">
          <button type="button" className="html-surface-btn is-link" onClick={focusRightStage}>
            聚焦右侧
          </button>
          <button type="button" className="html-surface-btn is-link" onClick={reclaimHere}>
            收回此处
          </button>
        </div>
      </div>
    );
  }

  // Slot occupied in Pop-out Window: show quiet inline filament anchor (single live iframe invariant).
  if (isOpenInWindow) {
    return (
      <div className="html-surface-anchor" data-surface-key={surfaceKey} data-surface-slot="window" data-filament="true">
        <span className="html-surface-anchor-ico" aria-hidden="true">
          <ExternalLink size={12.5} strokeWidth={1.6} />
        </span>
        <span className="html-surface-anchor-lbl ell">已在独立窗口打开 · {meta.title}</span>
        <div className="html-surface-anchor-acts">
          <button type="button" className="html-surface-btn is-link" onClick={openRight}>
            切回右侧
          </button>
          <button type="button" className="html-surface-btn is-link" onClick={reclaimHere}>
            收回此处
          </button>
        </div>
      </div>
    );
  }

  // Frameless inline filament launcher for narrow Say bubbles and compact card for collapsed slot="right".
  if (!wantsInlineFrame) {
    const linkCls = isBubble ? ' is-link' : '';
    return (
      <div
        className={`html-surface-launcher ${isBubble ? 'is-bubble' : 'is-right-card'}`}
        data-surface-key={surfaceKey}
        data-surface-slot={meta.slot}
        data-filament={isBubble ? 'true' : undefined}
      >
        <div className="html-surface-launcher-head">
          <span className="html-surface-anchor-ico" aria-hidden="true">
            <PanelRight size={13} strokeWidth={1.6} />
          </span>
          <span className="html-surface-title ell" title={meta.title}>
            {meta.title}
          </span>
          {meta.explicitId && meta.explicitId !== meta.title && (
            <span className="html-surface-id mono faint">{meta.explicitId}</span>
          )}
        </div>
        <div className="html-surface-launcher-acts">
          <button type="button" className={`html-surface-btn is-primary${linkCls}`} onClick={openRight}>
            <PanelRight size={12} strokeWidth={1.7} />
            <span>{isBubble ? '在右侧交互' : '在右侧打开'}</span>
          </button>
          <button
            type="button"
            className={`html-surface-btn${linkCls}`}
            onClick={() => {
              setViewMode('preview');
              setInlineExpanded(true);
              setManuallyActivated(true);
            }}
          >
            <Maximize2 size={11.5} strokeWidth={1.7} />
            <span>内嵌展开</span>
          </button>
          <button type="button" className={`html-surface-btn${linkCls}`} onClick={openWindow}>
            <ExternalLink size={11.5} strokeWidth={1.7} />
            <span>弹出窗口</span>
          </button>
          {!isBubble && (
            <button
              type="button"
              className="html-surface-btn"
              onClick={() => {
                setViewMode('source');
                setInlineExpanded(true);
                setManuallyActivated(true);
              }}
            >
              <Code2 size={11.5} strokeWidth={1.7} />
              <span>源码</span>
            </button>
          )}
        </div>
      </div>
    );
  }

  const isInitialReady = initialReadyKey === surfaceKey || Boolean(snap.records[surfaceKey]);
  const hibernated = !isLatestTopSurface && !manuallyActivated && !inViewport && viewMode === 'preview';
  const savedHeight = snap.lastHeightByKey[surfaceKey] ?? meta.height;
  const hasSavedState = snap.states[surfaceKey] !== undefined && snap.states[surfaceKey] !== null;

  return (
    <div
      ref={cardRef}
      className={`html-surface-card ${isBubble ? 'is-in-bubble' : ''}`}
      data-surface-key={surfaceKey}
      data-surface-slot="top"
      data-hibernated={hibernated ? 'true' : undefined}
    >
      <div className="html-surface-hd">
        <div className="html-surface-hd-left">
          <span className="html-surface-anchor-ico" aria-hidden="true">
            <PanelRight size={13} strokeWidth={1.6} />
          </span>
          <span className="html-surface-title ell" title={meta.title}>
            {meta.title}
          </span>
          {meta.explicitId && meta.explicitId !== meta.title && (
            <span className="html-surface-id mono faint">{meta.explicitId}</span>
          )}
        </div>
        <div className="html-surface-hd-acts">
          <div className="html-surface-seg" role="group" aria-label="画布视图切换">
            <button
              type="button"
              className={viewMode === 'preview' ? 'on' : ''}
              aria-pressed={viewMode === 'preview'}
              onClick={() => setViewMode('preview')}
            >
              <Eye size={11.5} strokeWidth={1.7} />
              <span>预览</span>
            </button>
            <button
              type="button"
              className={viewMode === 'source' ? 'on' : ''}
              aria-pressed={viewMode === 'source'}
              onClick={() => setViewMode('source')}
            >
              <Code2 size={11.5} strokeWidth={1.7} />
              <span>源码</span>
            </button>
          </div>
          <button
            type="button"
            className="html-surface-btn"
            title="在右侧交互分栏打开"
            onClick={openRight}
          >
            <PanelRight size={12} strokeWidth={1.7} />
            <span>右侧交互</span>
          </button>
          <button
            type="button"
            className="html-surface-btn"
            title="在独立窗口中打开"
            onClick={openWindow}
          >
            <ExternalLink size={11.5} strokeWidth={1.7} />
            <span>弹出窗口</span>
          </button>
          {(isBubble || meta.slot === 'right') && (
            <button
              type="button"
              className="html-surface-icon-btn"
              title="收起内嵌画布"
              aria-label="收起内嵌画布"
              onClick={() => {
                setInlineExpanded(false);
                htmlSurfaceStore.clearReclaimedInline(surfaceKey);
              }}
            >
              <Minimize2 size={12} strokeWidth={1.7} />
            </button>
          )}
        </div>
      </div>

      {hibernated ? (
        <div
          className="html-surface-hibernated"
          style={savedHeight ? { minHeight: `${Math.min(180, Math.max(84, Math.round(savedHeight * 0.45)))}px` } : undefined}
        >
          <div className="html-surface-hibernated-info">
            <span>历史画布已休眠以节省内存</span>
            {hasSavedState && <span className="faint">· 已保留交互状态</span>}
          </div>
          <div className="html-surface-launcher-acts">
            <button
              type="button"
              className="html-surface-btn is-primary"
              onClick={() => setManuallyActivated(true)}
            >
              <Play size={11.5} strokeWidth={1.8} />
              <span>激活画布</span>
            </button>
            <button type="button" className="html-surface-btn" onClick={openRight}>
              <PanelRight size={12} strokeWidth={1.7} />
              <span>右侧交互</span>
            </button>
          </div>
        </div>
      ) : viewMode === 'source' || isInitialReady ? (
        <HtmlSurfaceFrame
          taskId={taskId}
          surfaceKey={surfaceKey}
          title={meta.title}
          code={code}
          layoutMode="top"
          explicitHeight={meta.height}
          viewMode={viewMode}
        />
      ) : null}
    </div>
  );
}

/**
 * Right Split / Dock Interactive Stage shared by `SessionPage` and `PAPage` (`Hebi8MainView`).
 */
export function HtmlSurfaceStage({
  taskId,
  surfaceKey,
  width,
  variant = 'split',
  onClose,
}: {
  taskId: string;
  surfaceKey: string;
  width?: number;
  variant?: 'split' | 'dock';
  onClose: () => void;
}) {
  const snap = useHtmlSurfaceSnapshot();
  const record = snap.records[surfaceKey];
  const [viewMode, setViewMode] = useState<SurfaceViewMode>('preview');

  useEffect(() => {
    setViewMode('preview');
  }, [surfaceKey]);

  const title = record?.title || 'HTML 画布';

  const handleReclaimInline = () => {
    htmlSurfaceStore.reclaimToInline(taskId, surfaceKey);
  };

  const handlePopout = () => {
    if (!record) return;
    openSurfacePopoutWindow({
      taskId: record.taskId,
      rootMessageId: record.rootMessageId,
      blockId: record.blockId,
      surfaceKey: record.surfaceKey,
    });
  };

  const rootClass =
    variant === 'dock'
      ? 'h8-drawer html-surface-stage is-dock'
      : 'sub-drawer html-surface-stage is-split';

  return (
    <aside
      className={rootClass}
      style={variant === 'split' && width ? { width } : undefined}
      tabIndex={-1}
      aria-label={`右侧交互画布 · ${title}`}
      data-surface-stage-key={surfaceKey}
    >
      <div className="sub-hd html-surface-stage-hd">
        <div className="html-surface-hd-left">
          <span className="html-surface-anchor-ico" aria-hidden="true">
            <PanelRight size={13.5} strokeWidth={1.65} />
          </span>
          <span className="html-surface-stage-ttl ell" title={title}>
            {title}
          </span>
          {record?.explicitId && record.explicitId !== title && (
            <span className="html-surface-id mono faint">{record.explicitId}</span>
          )}
        </div>
        <div className="sub-hd-acts">
          <div className="html-surface-seg" role="group" aria-label="画布视图切换">
            <button
              type="button"
              className={viewMode === 'preview' ? 'on' : ''}
              aria-pressed={viewMode === 'preview'}
              onClick={() => setViewMode('preview')}
            >
              预览
            </button>
            <button
              type="button"
              className={viewMode === 'source' ? 'on' : ''}
              aria-pressed={viewMode === 'source'}
              onClick={() => setViewMode('source')}
            >
              源码
            </button>
          </div>
          <button
            type="button"
            className="sub-hd-icon-btn"
            title="收回至对话正文"
            aria-label="收回至对话正文"
            onClick={handleReclaimInline}
          >
            <CornerDownLeft size={13.5} strokeWidth={1.7} />
          </button>
          <button
            type="button"
            className="sub-hd-icon-btn"
            title="在独立窗口中打开"
            aria-label="弹出独立窗口"
            disabled={!record}
            onClick={handlePopout}
          >
            <ExternalLink size={13.5} strokeWidth={1.7} />
          </button>
          <button
            type="button"
            className="sub-hd-icon-btn"
            title="关闭右侧交互画布 (Esc)"
            aria-label="关闭右侧交互画布"
            onClick={onClose}
          >
            <X size={14} strokeWidth={1.75} />
          </button>
        </div>
      </div>

      <div className="html-surface-stage-body">
        {record ? (
          <HtmlSurfaceFrame
            taskId={record.taskId}
            surfaceKey={record.surfaceKey}
            title={record.title}
            code={record.code}
            layoutMode="stage"
            viewMode={viewMode}
          />
        ) : (
          <div className="empty">等待画布内容就绪…</div>
        )}
      </div>
    </aside>
  );
}

/**
 * Subtle Lunar Umbra selection handoff bar rendered above `Composer` via `topSlot(appendDraft)`.
 * Never steals focus until the user explicitly clicks `[带入对话]`.
 */
export function HtmlSurfaceSelectionBar({
  taskId,
  appendDraft,
}: {
  taskId: string;
  appendDraft?: (text: string) => void;
}) {
  const snap = useHtmlSurfaceSnapshot();
  const selection = snap.selectionByTask[taskId];
  if (!selection) return null;

  return (
    <div className="html-surface-sel-wrap">
      <div className="html-surface-sel-bar" role="region" aria-label="画布选定内容">
        <span className="html-surface-sel-ico" aria-hidden="true">
          <PanelRight size={12.5} strokeWidth={1.7} />
        </span>
        <span className="html-surface-sel-text ell" title={`${selection.title} · ${selection.label}`}>
          <span className="html-surface-sel-title">{selection.title}</span>
          <span className="html-surface-sel-sep" aria-hidden="true">
            ·
          </span>
          <span className="html-surface-sel-label">{selection.label}</span>
        </span>
        <button
          type="button"
          className="html-surface-sel-apply"
          disabled={!appendDraft}
          onClick={() => {
            if (!appendDraft) return;
            appendDraft(selection.text);
            htmlSurfaceStore.clearSelection(taskId);
          }}
        >
          带入对话
        </button>
        <button
          type="button"
          className="ib html-surface-sel-dismiss"
          title="忽略选定内容"
          aria-label="关闭画布选定提示"
          onClick={() => htmlSurfaceStore.clearSelection(taskId)}
        >
          <X size={12.5} strokeWidth={1.8} />
        </button>
      </div>
    </div>
  );
}
