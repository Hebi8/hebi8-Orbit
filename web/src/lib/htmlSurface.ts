export {
  DEFAULT_SURFACE_TITLE, SURFACE_AUTO_HEIGHT_MAX, SURFACE_CHANNEL_NAME, SURFACE_CSP_CONTENT,
  SURFACE_MAX_ENTRIES, SURFACE_MAX_ERRORS, SURFACE_MAX_ERROR_CHARS, SURFACE_MAX_LABEL_CHARS,
  SURFACE_MAX_SELECTION_TEXT_CHARS, SURFACE_MAX_STATE_BYTES, SURFACE_MIN_AUTO_OPEN_WIDTH,
  SURFACE_STORAGE_KEY_BASE, SURFACE_TOP_HEIGHT_MAX, SURFACE_TOP_HEIGHT_MIN,
  clampSurfaceTopHeight, compareSurfaceOrder, encodeSurfaceRef, makeNamedSurfaceIndexKey,
  makeSurfaceKey, makeSurfaceRef, parseSurfaceRef, surfaceKeyFromRoute, utf8ByteLength,
  type BuildSurfaceSrcDocOptions, type ForegroundGateSnapshot, type OrbitHtmlFenceMeta,
  type ScannedOrbitHtmlFence, type SurfaceGuestMessage, type SurfaceLayoutMode,
  type SurfaceMessageOrder, type SurfacePreferredSlot, type SurfaceRecord,
  type SurfaceSelectionCandidate, type SurfaceSlot, type SurfaceStoreSnapshot,
} from './htmlSurface/types';

export {
  isFenceClosedInSource, parseOrbitHtmlInfo, scanOrbitHtmlFences,
} from './htmlSurface/fenceParser';

export {
  buildSurfacePopoutUrl, buildSurfaceSrcDoc, parseSurfaceGuestMessage, readHostSurfaceThemeVars,
} from './htmlSurface/srcdoc';

export {
  htmlSurfaceStore, stampLiveHtmlSurfaceEvent, useActiveRightSurface,
  useHtmlSurfaceSnapshot, useManualRightOpenSeq,
} from './htmlSurface/store';
