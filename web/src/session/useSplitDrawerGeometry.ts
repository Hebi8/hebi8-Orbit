import {
  createElement,
  useCallback,
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import { workspaceKey } from '../preview/mode';

const SUB_DRAWER_WIDTH_KEY = workspaceKey('orbit.subDrawerWidth');
export const SUB_DRAWER_MIN = 340;
const SUB_DRAWER_NARROW_MIN = 260;
const SUB_DRAWER_MAIN_MIN = 280;
export const SUB_DRAWER_MAX = 680;
const SUB_DRAWER_DEFAULT = 440;

function measureNaturalDockHeight(cwrap: HTMLElement | null): number {
  if (!cwrap) return 0;
  const cs = getComputedStyle(cwrap);
  const padBorder =
    (parseFloat(cs.paddingTop) || 0) +
    (parseFloat(cs.paddingBottom) || 0) +
    (parseFloat(cs.borderTopWidth) || 0) +
    (parseFloat(cs.borderBottomWidth) || 0);
  let total = padBorder;
  for (const child of Array.from(cwrap.children) as HTMLElement[]) {
    if (child.classList.contains('composer') && !child.classList.contains('rest-rail')) {
      const bcs = getComputedStyle(child);
      const boxPadBorder =
        (parseFloat(bcs.paddingTop) || 0) +
        (parseFloat(bcs.paddingBottom) || 0) +
        (parseFloat(bcs.borderTopWidth) || 0) +
        (parseFloat(bcs.borderBottomWidth) || 0);
      const gap = parseFloat(bcs.rowGap) || 0;
      let kidsH = 0;
      let visCount = 0;
      for (const k of Array.from(child.children) as HTMLElement[]) {
        const kh = k.getBoundingClientRect().height;
        if (kh > 0) {
          const kcs = getComputedStyle(k);
          // Floating command menus do not contribute to the dock's flex layout.
          if (kcs.position === 'absolute' || kcs.position === 'fixed') continue;
          const marginExtra = k.classList.contains('composer-meta-bar')
            ? parseFloat(kcs.marginBottom) || 0
            : (parseFloat(kcs.marginTop) || 0) + (parseFloat(kcs.marginBottom) || 0);
          kidsH += kh + marginExtra;
          visCount += 1;
        }
      }
      total += boxPadBorder + kidsH + Math.max(0, visCount - 1) * gap;
    } else {
      const ch = child.getBoundingClientRect().height;
      if (ch > 0) {
        const ccs = getComputedStyle(child);
        total += ch + (parseFloat(ccs.marginTop) || 0) + (parseFloat(ccs.marginBottom) || 0);
      }
    }
  }
  return Math.ceil(total);
}

function hasSavedDrawerWidth(): boolean {
  try {
    const raw = localStorage.getItem(SUB_DRAWER_WIDTH_KEY);
    if (raw == null || raw.trim() === '') return false;
    const n = Number(raw);
    return Number.isFinite(n) && n >= SUB_DRAWER_NARROW_MIN;
  } catch {
    return false;
  }
}

function readDrawerWidth(): number {
  try {
    const raw = localStorage.getItem(SUB_DRAWER_WIDTH_KEY);
    if (raw == null || raw.trim() === '') return SUB_DRAWER_DEFAULT;
    const n = Number(raw);
    if (Number.isFinite(n) && n >= SUB_DRAWER_NARROW_MIN) {
      return Math.min(SUB_DRAWER_MAX, Math.max(SUB_DRAWER_MIN, Math.round(n)));
    }
  } catch {
    // ignore storage errors
  }
  return SUB_DRAWER_DEFAULT;
}

function writeDrawerWidth(w: number) {
  try {
    localStorage.setItem(SUB_DRAWER_WIDTH_KEY, String(Math.round(w)));
  } catch {
    // ignore storage errors
  }
}

export interface SplitResizeHandleProps {
  ariaLabel: string;
  isSurfaceSash?: boolean;
  effectiveDrawerWidth: number;
  draggingSash: boolean;
  onPointerDown: (e: ReactPointerEvent<HTMLDivElement>) => void;
  onPointerMove: (e: ReactPointerEvent<HTMLDivElement>) => void;
  onPointerUp: (e: ReactPointerEvent<HTMLDivElement>) => void;
  onPointerCancel: () => void;
  onKeyDown: (e: ReactKeyboardEvent<HTMLDivElement>) => void;
}

export function SplitResizeHandle({
  ariaLabel,
  isSurfaceSash = false,
  effectiveDrawerWidth,
  draggingSash,
  onPointerDown,
  onPointerMove,
  onPointerUp,
  onPointerCancel,
  onKeyDown,
}: SplitResizeHandleProps) {
  return createElement('div', {
    role: 'separator',
    'aria-orientation': 'vertical',
    'aria-label': ariaLabel,
    'aria-valuemin': SUB_DRAWER_MIN,
    'aria-valuemax': SUB_DRAWER_MAX,
    'aria-valuenow': effectiveDrawerWidth,
    tabIndex: 0,
    className: `sub-resize-handle ${isSurfaceSash ? 'is-surface-sash' : ''} no-mobile ${draggingSash ? 'is-dragging' : ''}`,
    title: '拖拽调整分屏宽度',
    onPointerDown,
    onPointerMove,
    onPointerUp,
    onPointerCancel,
    onKeyDown,
  });
}

/**
 * Shared split-drawer geometry hook for SessionPage and PAPage:
 * - Persists and clamps drawer width (340–680px, adapting smoothly on narrow viewports)
 * - Syncs `--orbit-drawer-w` on `.app-stage` so TrymenT parallax tracks live sash drags
 * - Syncs `--composer-dock-h` to max natural height across main & child Composers (Δtop=0, Δheight=0)
 */
export function useSplitDrawerGeometry({
  rightSplitOpen,
  equalHeightDockOpen,
  stageKey,
  syncKey,
  resting,
}: {
  rightSplitOpen: boolean;
  equalHeightDockOpen: boolean;
  stageKey: string;
  syncKey: string;
  resting: boolean;
}) {
  const [drawerWidth, setDrawerWidth] = useState<number>(readDrawerWidth);
  const [hasExplicitDrawerWidth, setHasExplicitDrawerWidth] = useState<boolean>(hasSavedDrawerWidth);
  const [stageWidth, setStageWidth] = useState<number>(0);
  const [draggingSash, setDraggingSash] = useState(false);

  const sessRef = useRef<HTMLDivElement | null>(null);
  const [sessEl, setSessEl] = useState<HTMLDivElement | null>(null);
  const setSessNode = useCallback((node: HTMLDivElement | null) => {
    sessRef.current = node;
    setSessEl(node);
  }, []);
  const drawerWidthRef = useRef(drawerWidth);
  drawerWidthRef.current = drawerWidth;

  useLayoutEffect(() => {
    const root = sessEl;
    if (!root) return;
    const update = () => {
      const w = Math.round(root.getBoundingClientRect().width);
      if (w > 0) setStageWidth(w);
    };
    update();
    const ro = new ResizeObserver(update);
    ro.observe(root);
    return () => ro.disconnect();
  }, [sessEl, stageKey, rightSplitOpen]);

  const clampDrawerWidth = useCallback(
    (rawW: number, curStageW = stageWidth || (sessRef.current?.getBoundingClientRect().width ?? 0)) => {
      const maxAllowed =
        curStageW > 0
          ? Math.min(SUB_DRAWER_MAX, Math.max(SUB_DRAWER_NARROW_MIN, curStageW - SUB_DRAWER_MAIN_MIN))
          : SUB_DRAWER_MAX;
      const minDrawer = Math.min(SUB_DRAWER_MIN, maxAllowed);
      return Math.round(Math.min(maxAllowed, Math.max(minDrawer, rawW)));
    },
    [stageWidth],
  );

  const effectiveDrawerWidth =
    !hasExplicitDrawerWidth && stageWidth > 0 && stageWidth < 900
      ? clampDrawerWidth(Math.min(drawerWidth, Math.max(SUB_DRAWER_MIN, Math.floor(stageWidth * 0.5))), stageWidth)
      : clampDrawerWidth(drawerWidth, stageWidth);

  useLayoutEffect(() => {
    const stageEl = sessEl?.closest('.app-stage') as HTMLElement | null;
    if (!stageEl || !rightSplitOpen) return;
    stageEl.style.setProperty('--orbit-drawer-w', `${effectiveDrawerWidth}px`);
    return () => {
      stageEl.style.removeProperty('--orbit-drawer-w');
    };
  }, [sessEl, rightSplitOpen, effectiveDrawerWidth]);

  useLayoutEffect(() => {
    const root = sessEl;
    if (!root || !equalHeightDockOpen) return;

    let rafId = 0;
    const observed = new Set<Element>();
    const ro = new ResizeObserver(() => scheduleSync());

    const attachTargets = () => {
      const selectors = [
        '.session-main-col .cwrap',
        '.session-main-col .composer',
        '.session-main-col .composer > *',
        '.sub-drawer .cwrap',
        '.sub-drawer .composer',
        '.sub-drawer .composer > *',
      ];
      for (const el of root.querySelectorAll(selectors.join(', '))) {
        if (!observed.has(el)) {
          observed.add(el);
          ro.observe(el);
        }
      }
    };

    const sync = () => {
      attachTargets();
      const mainDock = root.querySelector('.session-main-col .cwrap') as HTMLElement | null;
      const childDock = root.querySelector('.sub-drawer .cwrap') as HTMLElement | null;
      const mainH = measureNaturalDockHeight(mainDock);
      const childH = measureNaturalDockHeight(childDock);
      const nextVal = `${Math.max(resting ? 0 : 113, mainH, childH)}px`;
      if (root.style.getPropertyValue('--composer-dock-h') !== nextVal) {
        root.style.setProperty('--composer-dock-h', nextVal);
      }
    };

    const scheduleSync = () => {
      if (rafId) cancelAnimationFrame(rafId);
      rafId = requestAnimationFrame(() => {
        rafId = 0;
        sync();
      });
    };

    sync();
    scheduleSync();
    const mo = new MutationObserver(() => {
      attachTargets();
      scheduleSync();
    });
    mo.observe(root, { childList: true, subtree: true, attributes: true, attributeFilter: ['style', 'class'] });

    return () => {
      if (rafId) cancelAnimationFrame(rafId);
      mo.disconnect();
      ro.disconnect();
      root.style.removeProperty('--composer-dock-h');
    };
  }, [sessEl, equalHeightDockOpen, syncKey, resting]);

  const onPointerDown = useCallback((e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    setDraggingSash(true);
  }, []);

  const onPointerMove = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (!e.currentTarget.hasPointerCapture(e.pointerId)) return;
      const rect = sessRef.current?.getBoundingClientRect();
      if (!rect) return;
      const next = clampDrawerWidth(rect.right - e.clientX, rect.width);
      setHasExplicitDrawerWidth(true);
      setDrawerWidth(next);
      drawerWidthRef.current = next;
    },
    [clampDrawerWidth],
  );

  const onPointerUp = useCallback((e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId);
    }
    setDraggingSash(false);
    writeDrawerWidth(drawerWidthRef.current);
  }, []);

  const onPointerCancel = useCallback(() => setDraggingSash(false), []);

  const onKeyDown = useCallback(
    (e: ReactKeyboardEvent<HTMLDivElement>) => {
      const delta = e.key === 'ArrowLeft' ? 24 : e.key === 'ArrowRight' ? -24 : 0;
      if (delta === 0) return;
      e.preventDefault();
      const next = clampDrawerWidth(effectiveDrawerWidth + delta);
      setHasExplicitDrawerWidth(true);
      setDrawerWidth(next);
      drawerWidthRef.current = next;
      writeDrawerWidth(next);
    },
    [clampDrawerWidth, effectiveDrawerWidth],
  );

  return {
    setSessNode,
    effectiveDrawerWidth,
    handleProps: {
      effectiveDrawerWidth,
      draggingSash,
      onPointerDown,
      onPointerMove,
      onPointerUp,
      onPointerCancel,
      onKeyDown,
    },
  };
}
