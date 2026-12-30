import { Component, lazy, Suspense, useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, X } from 'lucide-react';
import type { Hebi8MainResponse } from './generated/protocol';
import { AddProjectModal } from './components/AddProjectModal';
import { CommandPalette } from './components/CommandPalette';
import { DeviceRoleIcon } from './components/DeviceRoleIcon';
import { FilePreviewModal } from './components/FilePreviewModal';
import { BrandMark, BrandWordmark } from './components/Icons';
import { MachinesPopover } from './components/MachinesPopover';
import { MobileTabs } from './components/MobileTabs';
import { Sidebar } from './components/Sidebar';
import { TrymentClock } from './components/TrymentClock';
import { useCoordinatedDesktopUpdate } from './hooks/useCoordinatedDesktopUpdate';
import { useCurfew } from './hooks/useCurfew';
import { useHubLatency } from './hooks/useHubLatency';
import { WorkspaceReady, useBootstrap } from './hooks/queries';
import { useRealtimeSync } from './hooks/useRealtimeSync';
import {
  ApiError,
  api,
  canOpenHostSetup,
  errMsg,
  getHubOrigin,
  hasDesktopBridge,
  isDesktopShell,
  openDesktopSetup,
  saveBootSnapshot,
  setStoredClientToken,
  setStoredDevToken,
} from './lib/api';
import { recheckAppShell } from './lib/appShell';
import { cleanMachineName, hasUrgentSession, isVirtualProject } from './lib/format';
import {
  isDesktopRemoteViewerOnly,
  isValidIDEScheme,
  readDesktopLocalMachineIdMeta,
  resolveEffectiveLocalMachineId,
  resolveStoredOrServerLocalMachineId,
} from './lib/ide';
import { hasPendingPreferredIDEWrite } from './lib/idePreference';
import { useImeGuard } from './lib/ime';
import { navigate, parseHash, paths, replaceHash, useRoute, type Route } from './lib/router';
import { isSafeMigrationOrigin, resolveHebi8NavMark } from './lib/v41';
import { ArchivedPage } from './pages/ArchivedPage';
import { ArtifactsPage } from './pages/ArtifactsPage';
import { HomePage } from './pages/HomePage';
import { NewThreadPage } from './pages/NewThreadPage';
import { OnboardingPage } from './pages/OnboardingPage';
import { PAPage } from './pages/PAPage';
import { PipelinesPage } from './pages/PipelinesPage';
import { ProjectPage } from './pages/ProjectPage';
import { ProjectsListPage } from './pages/ProjectsListPage';
import { SettingsPage } from './pages/SettingsPage';
import { SurfaceWindowPage } from './pages/SurfaceWindowPage';
import { SessionPage } from './session/SessionPage';
import { applyLocaleToDocument, applyThemeToDocument, toast, useWorkbenchStore } from './store/useWorkbenchStore';
import { isPreview } from './preview/mode';

function makeReviewOverlay() {
  return lazy(() => {
    // WebKit remembers failed module URLs. Vite adds the hashed preload link on first open.
    const previous = document.head
      .querySelector('link[rel="modulepreload"][href^="/assets/ReviewOverlay-"]')?.getAttribute('href');
    const chunk: Promise<typeof import('./windows/ReviewOverlay')> = previous
      ? import(/* @vite-ignore */ `${previous}?retry=${Date.now()}`)
      : import('./windows/ReviewOverlay');
    return chunk.then((m) => ({ default: m.ReviewOverlay })).catch((err) => {
      // React.lazy also caches rejections, so the next open needs a fresh wrapper.
      ReviewOverlay = makeReviewOverlay();
      throw err;
    });
  });
}

let ReviewOverlay = makeReviewOverlay();

class ReviewOverlayErrorBoundary extends Component<{ children: ReactNode }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  componentDidCatch() {
    useWorkbenchStore.getState().closeReview();
    recheckAppShell();
    toast('载入审阅视图失败，请检查连接或刷新页面', 'err', {
      label: '刷新',
      onClick: () => window.location.reload(),
    });
  }

  render() {
    return this.state.failed ? null : this.props.children;
  }
}

function useDesktopDownloads() {
  useEffect(() => {
    if (isPreview || !isDesktopShell()) return;
    const onDownload = (event: Event) => {
      const { phase, name, path, error } = (event as CustomEvent<{
        phase: 'done' | 'error'; name: string; path: string; error: string;
      }>).detail;
      if (phase === 'error') {
        toast(`下载失败：${error}`, 'err');
        return;
      }
      toast(`已下载 ${name}`, 'info', !hasDesktopBridge() ? undefined : {
        label: '在文件夹中显示',
        onClick: () => void api.revealDesktopDownload(path).catch((err) => toast(errMsg(err), 'err')),
      });
    };
    window.addEventListener('orbit:desktop-download', onDownload);
    return () => window.removeEventListener('orbit:desktop-download', onDownload);
  }, []);
}

function Toast() {
  const t = useWorkbenchStore((s) => s.toast);
  const clearToast = useWorkbenchStore((s) => s.clearToast);
  if (!t) return null;
  return (
    <div className={`toast ${t.tone === 'err' ? 'err' : ''}`} role="status" key={t.id}>
      <span>{t.text}</span>
      {t.action && (
        <button
          type="button"
          className="toast-act"
          onClick={() => {
            t.action?.onClick();
            clearToast(t.id);
          }}
        >
          {t.action.label}
        </button>
      )}
    </div>
  );
}

/** Esc walks back one layer at a time: ⌘K → popover → file preview → settings modal → review overlay → child/worker drill → mobile dock. */
function useGlobalKeys(onCloseSettings: () => void) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const s = useWorkbenchStore.getState();
      const route = parseHash(window.location.hash);
      const mod = e.metaKey || e.ctrlKey;
      if (mod && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        s.setCmdkOpen(!s.cmdkOpen);
        return;
      }
      if (mod && !e.shiftKey && !e.altKey && e.key === ',') {
        e.preventDefault();
        if (s.settingsModal.open || route.name === 'settings') {
          onCloseSettings();
        } else {
          s.openSettings();
        }
        return;
      }
      if (mod && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 'n') {
        e.preventDefault();
        s.setCmdkOpen(false);
        navigate(paths.newThread());
        return;
      }
      if (mod && e.key === '\\') {
        e.preventDefault();
        s.toggleSidebar();
        return;
      }
      if (e.key !== 'Escape' || e.isComposing || e.defaultPrevented) return;
      if (s.cmdkOpen) {
        s.setCmdkOpen(false);
      } else if (s.machinesOpen) {
        s.setMachinesOpen(false);
      } else if (s.filePreview) {
        s.closeFilePreview();
      } else if (s.settingsModal.open || route.name === 'settings') {
        onCloseSettings();
      } else if (s.review) {
        s.closeReview();
      } else if (route.name === 'session' && route.childId) {
        navigate(paths.session(route.taskId));
      } else if (route.name === 'session' && route.worker) {
        navigate(paths.session(route.taskId));
      } else if (s.mobileDockOpen) {
        s.setMobileDockOpen(false);
      } else if (s.mobileNavOpen) {
        s.setMobileNavOpen(false);
      } else {
        return;
      }
      e.preventDefault();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [onCloseSettings]);
}

function BootError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const isUnauth = error instanceof ApiError && error.status === 401;
  const [pairCode, setPairCode] = useState('');
  const [deviceName, setDeviceName] = useState('');
  const [pairing, setPairing] = useState(false);
  const [pairErr, setPairErr] = useState('');
  const [showManual, setShowManual] = useState(!isUnauth);
  const [token, setToken] = useState('');
  const canSwitchHost = canOpenHostSetup();
  const ime = useImeGuard();

  const submitPair = async () => {
    const trimmed = pairCode.trim();
    if (!trimmed || pairing) return;
    setPairing(true);
    setPairErr('');
    try {
      const res = await api.pairClient(trimmed, deviceName);
      setStoredClientToken(res.clientToken);
      setStoredDevToken('');
      toast(`已配对并登录到 ${res.workspaceName || 'Hebi8/Orbit'}`);
      onRetry();
    } catch (e) {
      setPairErr(errMsg(e));
    } finally {
      setPairing(false);
    }
  };

  return (
    <div className="auth-gate">
      <div className="auth-gate-card">
        <div className="brand" style={{ padding: 0, marginBottom: 14 }}>
          <BrandMark />
          <BrandWordmark />
        </div>

        {isUnauth ? (
          <>
            <h1 className="auth-gate-title">配对访问此网络</h1>
            <p className="muted" style={{ fontSize: 12.5, margin: '0 0 14px', lineHeight: 1.55 }}>
              输入目标网络的 8 位配对码即可保留登录态访问。配对后本浏览器仅作为已登录客户端设备，不会注册为执行主机。
            </p>
            <div className="auth-gate-form">
              <input
                type="text"
                className="field mono auth-code-in"
                value={pairCode}
                onChange={(e) => setPairCode(e.target.value.toUpperCase())}
                {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter') void submitPair();
                }}
                placeholder="输入配对码（如 XXXX-XXXX）"
                autoComplete="off"
                spellCheck={false}
                autoFocus
              />
              <input
                type="text"
                className="field"
                value={deviceName}
                onChange={(e) => setDeviceName(e.target.value)}
                {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter') void submitPair();
                }}
                placeholder="设备名称（可选，如 MacBook Chrome）"
                autoComplete="off"
              />
              {pairErr && <div className="bad-t" style={{ fontSize: 12 }}>{pairErr}</div>}
              <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 4 }}>
                <button
                  type="button"
                  className="btn pri"
                  style={{ flex: 1 }}
                  disabled={!pairCode.trim() || pairing}
                  onClick={() => void submitPair()}
                >
                  {pairing ? '验证配对码…' : '配对并进入'}
                </button>
                {canSwitchHost && (
                  <button type="button" className="btn ghost" onClick={() => openDesktopSetup()}>
                    切换网络
                  </button>
                )}
              </div>
            </div>
            <div className="auth-gate-tip">
              在目标主机运行 <code className="mono">h8o pair --client</code> 或在「设置 → 机器与 Agent → 添加机器」获取配对码。
            </div>
            <div style={{ marginTop: 12 }}>
              <button type="button" className="lk faint" style={{ fontSize: 11.5 }} onClick={() => setShowManual((v) => !v)}>
                {showManual ? '收起手动令牌' : '已有访问令牌？手动输入'}
              </button>
            </div>
          </>
        ) : (
          <>
            <p style={{ margin: '0 0 8px' }}>连接失败：{errMsg(error)}</p>
            <div style={{ display: 'flex', gap: 8, marginBottom: 12 }}>
              <button type="button" className="btn pri sm" onClick={onRetry}>重试</button>
              {canSwitchHost && (
                <button type="button" className="btn ghost sm" onClick={() => openDesktopSetup()}>
                  切换网络
                </button>
              )}
            </div>
          </>
        )}

        {showManual && (
          <div style={{ display: 'flex', gap: 6, marginTop: 10 }}>
            <input
              type="password"
              className="field"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              {...ime.compositionProps}
              onKeyDown={(e) => {
                if (ime.isImeEnter(e)) return;
                if (e.key === 'Enter' && token.trim()) {
                  const trimmed = token.trim();
                  if (trimmed.startsWith('ock_')) {
                    setStoredClientToken(trimmed);
                    setStoredDevToken('');
                  } else {
                    setStoredClientToken('');
                    setStoredDevToken(trimmed);
                  }
                  onRetry();
                }
              }}
              placeholder="输入 ock_ 或 devToken"
              autoComplete="off"
            />
            <button
              type="button"
              className="btn ghost"
              onClick={() => {
                const trimmed = token.trim();
                if (trimmed.startsWith('ock_')) {
                  setStoredClientToken(trimmed);
                  setStoredDevToken('');
                } else if (trimmed) {
                  setStoredClientToken('');
                  setStoredDevToken(trimmed);
                }
                onRetry();
              }}
            >
              登录
            </button>
          </div>
        )}
      </div>
    </div>
  );
}

const handoffClaims = new Map<string, ReturnType<typeof api.claimAuthHandoff>>();

function AuthHandoffScreen({ code }: { code: string }) {
  const [error, setError] = useState('');
  const setLocalMachineId = useWorkbenchStore((s) => s.setLocalMachineId);

  useEffect(() => {
    let cancelled = false;
    let p = handoffClaims.get(code);
    if (!p) {
      p = api.claimAuthHandoff(code);
      handoffClaims.set(code, p);
    }
    void p
      .then((res) => {
        if (cancelled) return;
        setStoredClientToken(res.clientToken);
        const metaLocal = readDesktopLocalMachineIdMeta();
        if (metaLocal) {
          setLocalMachineId(metaLocal, 'auto');
        } else if (res.machineId && !isDesktopRemoteViewerOnly()) {
          setLocalMachineId(res.machineId, 'auto');
        }
        replaceHash(paths.home());
      })
      .catch((e) => {
        handoffClaims.delete(code);
        if (!cancelled) setError(errMsg(e));
      });
    return () => {
      cancelled = true;
    };
  }, [code, setLocalMachineId]);

  if (error) {
    return (
      <div className="empty" style={{ maxWidth: 420, margin: '20vh auto 0' }}>
        <p className="bad-t">登录链接已失效：{error}</p>
        <button type="button" className="btn pri" onClick={() => replaceHash(paths.home())}>
          返回首页
        </button>
      </div>
    );
  }
  return <div className="empty" style={{ marginTop: '30vh' }}>正在进入工作台…</div>;
}

function JoinHintScreen({ code, scope }: { code: string; scope?: string }) {
  const flag = scope === 'client' ? ' --no-runner' : scope === 'runner' ? ' --runner-only' : '';
  const cmd = `h8o join ${getHubOrigin()} ${code}${flag}`;
  return (
    <div className="empty" style={{ maxWidth: 480, margin: '18vh auto 0', textAlign: 'left' }}>
      <div className="brand" style={{ padding: 0, marginBottom: 14 }}>
        <BrandMark />
        <BrandWordmark />
      </div>
      <p style={{ marginBottom: 10 }}>在要加入的机器终端运行这条命令，或粘贴到桌面端「配对加入其他网络」：</p>
      <div className="pair-cmd-box">
        <code className="mono ell">{cmd}</code>
        <button
          type="button"
          className="btn ghost sm"
          onClick={() => {
            void navigator.clipboard.writeText(cmd).then(() => toast('已复制命令')).catch(() => {});
          }}
        >
          复制
        </button>
      </div>
    </div>
  );
}

function useMobileKeyboardState() {
  useEffect(() => {
    if (typeof window === 'undefined') return;
    const vv = window.visualViewport;
    if (!vv) return;
    let maxHeight = Math.max(window.innerHeight, vv.height);
    const update = () => {
      if (window.innerWidth > 767) {
        document.documentElement.removeAttribute('data-mobile-kb');
        maxHeight = Math.max(window.innerHeight, vv.height);
        return;
      }
      if (vv.height > maxHeight) maxHeight = vv.height;
      const baseline = Math.max(window.innerHeight, maxHeight);
      const kbOpen = baseline - vv.height > 110;
      document.documentElement.toggleAttribute('data-mobile-kb', kbOpen);
    };
    const onOrientation = () => {
      maxHeight = 0;
      update();
    };
    vv.addEventListener('resize', update);
    window.addEventListener('orientationchange', onOrientation);
    update();
    return () => {
      vv.removeEventListener('resize', update);
      window.removeEventListener('orientationchange', onOrientation);
      document.documentElement.removeAttribute('data-mobile-kb');
    };
  }, []);
}

export function App() {
  const qc = useQueryClient();
  const theme = useWorkbenchStore((s) => s.theme);
  const orbitLocale = useWorkbenchStore((s) => s.orbitLocale);
  const collapsed = useWorkbenchStore((s) => s.sidebarCollapsed);
  const mobileNavOpen = useWorkbenchStore((s) => s.mobileNavOpen);
  const setMobileNavOpen = useWorkbenchStore((s) => s.setMobileNavOpen);
  const cmdkOpen = useWorkbenchStore((s) => s.cmdkOpen);
  const machinesOpen = useWorkbenchStore((s) => s.machinesOpen);
  const settingsModal = useWorkbenchStore((s) => s.settingsModal);
  const reviewOpen = useWorkbenchStore((s) => s.review !== null);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const hubMigration = useWorkbenchStore((s) => s.hubMigration);
  const setHubMigration = useWorkbenchStore((s) => s.setHubMigration);
  const route = useRoute();
  const [addProjectOpen, setAddProjectOpen] = useState(false);

  const isStandaloneRoute =
    route.name === 'auth' ||
    route.name === 'join' ||
    route.name === 'onboarding' ||
    route.name === 'surface';
  const lastNonSettingsRouteRef = useRef<Route>(
    route.name !== 'settings' && !isStandaloneRoute ? route : { name: 'home' },
  );
  const lastNonSettingsHashRef = useRef<string>(
    route.name !== 'settings' && !isStandaloneRoute
      ? (typeof window !== 'undefined' && window.location.hash ? window.location.hash : paths.home())
      : paths.home(),
  );
  if (route.name !== 'settings' && !isStandaloneRoute) {
    lastNonSettingsRouteRef.current = route;
    if (typeof window !== 'undefined') {
      lastNonSettingsHashRef.current = window.location.hash || paths.home();
    }
  }
  const backgroundRoute = route.name === 'settings' ? lastNonSettingsRouteRef.current : route;

  const closeSettingsOverlay = useCallback(() => {
    useWorkbenchStore.getState().closeSettings();
    if (typeof window !== 'undefined' && parseHash(window.location.hash).name === 'settings') {
      replaceHash(lastNonSettingsHashRef.current || paths.home());
    }
  }, []);

  const settingsOpen = settingsModal.open || route.name === 'settings';
  const settingsReturnFocusRef = useRef<HTMLElement | null>(null);
  const prevSettingsOpenRef = useRef<boolean>(false);
  if (settingsOpen && !prevSettingsOpenRef.current && typeof document !== 'undefined') {
    const active = document.activeElement;
    if (active instanceof HTMLElement && !active.closest('.settings-modal-layer')) {
      settingsReturnFocusRef.current = active;
    }
  }
  useEffect(() => {
    const wasOpen = prevSettingsOpenRef.current;
    prevSettingsOpenRef.current = settingsOpen;
    if (wasOpen && !settingsOpen) {
      const target = settingsReturnFocusRef.current;
      settingsReturnFocusRef.current = null;
      const st = useWorkbenchStore.getState();
      if (target && target.isConnected && !st.cmdkOpen && !st.machinesOpen && !st.filePreview && !st.review) {
        try {
          target.focus({ preventScroll: true });
        } catch {
          // ignore unfocusable element
        }
      }
    }
  }, [settingsOpen]);

  const prevRouteRef = useRef<{ name: Route['name']; hash: string }>({
    name: route.name,
    hash: typeof window !== 'undefined' ? window.location.hash : '',
  });
  useEffect(() => {
    const curHash = typeof window !== 'undefined' ? window.location.hash : '';
    const store = useWorkbenchStore.getState();
    if (route.name === 'settings') {
      const cur = store.settingsModal;
      if (
        !cur.open ||
        cur.section !== route.section ||
        cur.machineId !== route.machineId ||
        Boolean(cur.check) !== Boolean(route.check)
      ) {
        store.openSettings({
          section: route.section,
          machineId: route.machineId,
          check: route.check,
        });
      }
    } else if (
      prevRouteRef.current.name === 'settings' ||
      (prevRouteRef.current.hash !== curHash && store.settingsModal.open)
    ) {
      store.closeSettings();
    }
    prevRouteRef.current = { name: route.name, hash: curHash };
  }, [route]);

  const isPublicRoute = route.name === 'auth' || route.name === 'join';
  const [readDenied, setReadDenied] = useState<ApiError>();
  const bootQ = useBootstrap(!isPublicRoute && !readDenied, () => setReadDenied(undefined));
  const unauthorized = !!readDenied || (bootQ.error instanceof ApiError && bootQ.error.status === 401);
  // Parallel session reads can reject the credential before bootstrap finishes.
  useEffect(() => qc.getQueryCache().subscribe((event) => {
    if (event.type !== 'updated' || event.action.type !== 'error') return;
    const error = event.action.error;
    if (error instanceof ApiError && error.status === 401 &&
        ['hebi8-main', 'task-timeline', 'project-tasks'].includes(String(event.query.queryKey[0]))) {
      // Bootstrap owns the desktop's one-shot credential renewal.
      void qc.cancelQueries({ predicate: (q) => q.queryKey[0] !== 'bootstrap' });
      saveBootSnapshot(null);
      setReadDenied(error);
    }
  }), [qc]);
  useEffect(() => {
    if (bootQ.failureCount > 0 && bootQ.isPlaceholderData) useWorkbenchStore.getState().setWSStatus('reconnecting');
  }, [bootQ.failureCount, bootQ.isPlaceholderData]);
  const confirmedBoot = isPublicRoute || bootQ.isPlaceholderData || unauthorized ? undefined : bootQ.data;
  useRealtimeSync(confirmedBoot?.snapshotSeq);
  useDesktopDownloads();
  useCoordinatedDesktopUpdate();
  useGlobalKeys(closeSettingsOverlay);
  useMobileKeyboardState();

  useCurfew();
  useHubLatency(!!confirmedBoot);

  useEffect(() => applyThemeToDocument(theme), [theme]);
  useEffect(() => applyLocaleToDocument(orbitLocale), [orbitLocale]);
  useEffect(() => {
    if (bootQ.data?.voiceSettings) {
      useWorkbenchStore.getState().setVoiceSettings(bootQ.data.voiceSettings);
    }
  }, [bootQ.data?.voiceSettings]);
  useEffect(() => {
    if (bootQ.data?.companionSettings) {
      useWorkbenchStore.getState().setCompanionSettings(bootQ.data.companionSettings);
    }
  }, [bootQ.data?.companionSettings]);
  useEffect(() => {
    const closeNav = () => setMobileNavOpen(false);
    window.addEventListener('hashchange', closeNav);
    return () => window.removeEventListener('hashchange', closeNav);
  }, [setMobileNavOpen]);
  useEffect(() => {
    if (route.name === 'project' && !isVirtualProject(route.projectId)) {
      useWorkbenchStore.getState().setLastNewEnv(route.projectId);
    }
  }, [route]);

  const boot = bootQ.data;
  const storedLocalMachineId = useWorkbenchStore((s) => s.localMachineId);
  const localMachineIdSource = useWorkbenchStore((s) => s.localMachineIdSource);
  const setLocalMachineId = useWorkbenchStore((s) => s.setLocalMachineId);
  const setPreferredIDE = useWorkbenchStore((s) => s.setPreferredIDE);
  const failoverBannerDismissedKey = useWorkbenchStore((s) => s.failoverBannerDismissedKey);
  const dismissFailoverBanner = useWorkbenchStore((s) => s.dismissFailoverBanner);
  const [desktopViewerOnly, setDesktopViewerOnly] = useState(() => isDesktopRemoteViewerOnly());
  const [desktopRunnerId, setDesktopRunnerId] = useState(() => readDesktopLocalMachineIdMeta());

  // Hydrate desktop local machine identity from gateway-injected meta or desktop bridge
  // when localStorage does not yet record one (e.g. Tailscale origin on a local mac-node).
  // Authoritative viewer-only remote profiles clear stale auto-inferred IDs without overriding explicit claims.
  useEffect(() => {
    if (isPreview) return;
    const { localMachineId, localMachineIdSource: src } = useWorkbenchStore.getState();
    if (isDesktopRemoteViewerOnly()) {
      setDesktopViewerOnly(true);
      setDesktopRunnerId('');
      if (localMachineId && src !== 'explicit') {
        setLocalMachineId('', 'auto');
      }
      return;
    }
    const metaId = readDesktopLocalMachineIdMeta();
    if (metaId) {
      setDesktopViewerOnly(false);
      setDesktopRunnerId(metaId);
      if (!(src === 'explicit' && localMachineId) && metaId !== localMachineId) {
        setLocalMachineId(metaId, 'auto');
      }
      return;
    }
    if (localMachineId || !hasDesktopBridge()) return;
    let cancelled = false;
    void api
      .getDesktopUpdateStatus()
      .then((status) => {
        if (cancelled) return;
        const cur = useWorkbenchStore.getState();
        if (status.localRunnerId === '') {
          setDesktopViewerOnly(true);
          setDesktopRunnerId('');
          if (cur.localMachineId && cur.localMachineIdSource !== 'explicit') {
            setLocalMachineId('', 'auto');
          }
          return;
        }
        const runnerId = status.localRunnerId?.trim();
        if (runnerId) {
          setDesktopViewerOnly(false);
          setDesktopRunnerId(runnerId);
          if (!(cur.localMachineIdSource === 'explicit' && cur.localMachineId) && cur.localMachineId !== runnerId) {
            setLocalMachineId(runnerId, 'auto');
          }
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [setLocalMachineId]);

  // Auto-hydrate current client device identity from server-authenticated bootstrap
  // without ever overriding an explicit user claim, a desktop-injected Runner identity, or a remote viewer-only desktop profile.
  const serverCurrentMachineId = confirmedBoot?.setup?.currentMachineId;
  useEffect(() => {
    if (!serverCurrentMachineId || desktopViewerOnly || isDesktopRemoteViewerOnly()) return;
    if (desktopRunnerId || readDesktopLocalMachineIdMeta()) return;
    const { localMachineId, localMachineIdSource: src } = useWorkbenchStore.getState();
    if (src === 'explicit' && localMachineId) return;
    if (serverCurrentMachineId !== localMachineId) {
      setLocalMachineId(serverCurrentMachineId, 'auto');
    }
  }, [serverCurrentMachineId, desktopViewerOnly, desktopRunnerId, setLocalMachineId]);

  // Sync global preferred IDE from confirmed Hub bootstrap without clobbering in-flight local picks.
  const serverPreferredIDE = confirmedBoot?.setup?.preferredIde;
  useEffect(() => {
    if (!isValidIDEScheme(serverPreferredIDE)) return;
    if (hasPendingPreferredIDEWrite()) return;
    if (serverPreferredIDE !== useWorkbenchStore.getState().preferredIDE) {
      setPreferredIDE(serverPreferredIDE);
    }
  }, [serverPreferredIDE, setPreferredIDE]);

  // Auto-guide first-time workspaces through local agent discovery & setup onboarding.
  useEffect(() => {
    if (confirmedBoot?.setup?.needsOnboarding && route.name === 'home') {
      replaceHash(paths.onboarding());
    }
  }, [confirmedBoot?.setup?.needsOnboarding, route.name]);

  if (route.name === 'auth') {
    return <AuthHandoffScreen code={route.code} />;
  }
  if (route.name === 'join') {
    return <JoinHintScreen code={route.code} scope={route.scope} />;
  }

  if (!boot || unauthorized) {
    if (readDenied || bootQ.isError) return <BootError error={readDenied ?? bootQ.error} onRetry={() => {
      setReadDenied(undefined);
      void bootQ.refetch();
    }} />;
    return <div className="empty" style={{ marginTop: '30vh' }}>连接中…</div>;
  }

  if (route.name === 'onboarding') {
    return (
      <>
        <OnboardingPage boot={boot} />
        <Toast />
      </>
    );
  }

  if (route.name === 'surface') {
    return (
      <WorkspaceReady.Provider value={!!confirmedBoot}>
        <SurfaceWindowPage boot={boot} taskId={route.taskId} surfaceRef={route.surfaceRef} />
        <Toast />
      </WorkspaceReady.Provider>
    );
  }

  let page;
  switch (backgroundRoute.name) {
    case 'pa':
      page = <PAPage boot={boot} threadId={backgroundRoute.threadId} />;
      break;
    case 'artifacts':
      page = <ArtifactsPage projects={boot.projects} />;
      break;
    case 'pipelines':
      page = <PipelinesPage boot={boot} view={backgroundRoute.view} />;
      break;
    case 'archived':
      page = <ArchivedPage boot={boot} />;
      break;
    case 'new':
      page = (
        <NewThreadPage
          boot={boot}
          mode={backgroundRoute.mode}
          projectId={backgroundRoute.projectId}
          initialMachineId={backgroundRoute.machineId}
          initialAdapter={backgroundRoute.adapter}
          onAddProject={() => setAddProjectOpen(true)}
        />
      );
      break;
    case 'project':
      page = <ProjectPage key={backgroundRoute.projectId} boot={boot} projectId={backgroundRoute.projectId} tab={backgroundRoute.tab} />;
      break;
    case 'projects':
      page = <ProjectsListPage boot={boot} />;
      break;
    case 'session':
      page = (
        <SessionPage
          key={backgroundRoute.taskId}
          boot={boot}
          taskId={backgroundRoute.taskId}
          worker={backgroundRoute.worker}
          childId={backgroundRoute.childId}
        />
      );
      break;
    default:
      page = <HomePage boot={boot} />;
  }

  const effectiveSettingsSection = route.name === 'settings' ? route.section : settingsModal.section;
  const effectiveSettingsMachineId = route.name === 'settings' ? route.machineId : settingsModal.machineId;
  const effectiveSettingsCheck = Boolean(route.name === 'settings' ? route.check : settingsModal.check) && !!confirmedBoot;

  const primaryDutyId = boot.setup?.dutyPriority?.[0] ?? '';
  const activeDutyId = boot.setup?.activeDutyMachineId ?? '';
  const primaryMachine = primaryDutyId ? boot.machines.find((m) => m.machineId === primaryDutyId) : undefined;
  const activeDutyMachine = activeDutyId ? boot.machines.find((m) => m.machineId === activeDutyId) : undefined;
  const isFailoverActive =
    boot.setup?.hubHost?.mode !== 'pure_hub' &&
    !!primaryDutyId &&
    !!activeDutyId &&
    primaryDutyId !== activeDutyId &&
    (!primaryMachine || primaryMachine.status !== 'online');
  const failoverKey = isFailoverActive ? `${primaryDutyId}->${activeDutyId}` : '';
  const showFailoverBanner = isFailoverActive && failoverBannerDismissedKey !== failoverKey;
  const effectiveLocalId = resolveEffectiveLocalMachineId(
    boot.machines,
    resolveStoredOrServerLocalMachineId({
      storedLocalId: storedLocalMachineId,
      storedLocalSource: localMachineIdSource,
      serverCurrentMachineId: boot.setup?.currentMachineId,
      desktopViewerOnly,
    }),
    boot.setup?.currentMachineId,
  );
  const primaryName = primaryMachine ? primaryMachine.displayAlias || cleanMachineName(primaryMachine) : primaryDutyId;
  const dutyName = activeDutyMachine ? activeDutyMachine.displayAlias || cleanMachineName(activeDutyMachine) : activeDutyId;
  const cachedHebi8Task = qc.getQueryData<Hebi8MainResponse>(['hebi8-main'])?.task;
  const hebi8NavMark = resolveHebi8NavMark(boot, seenTasks, {
    hebi8MainTask: cachedHebi8Task,
    isViewingHebi8: backgroundRoute.name === 'pa',
  });
  const showMigrationBanner =
    !!hubMigration &&
    isSafeMigrationOrigin(hubMigration.newHubUrl) &&
    typeof window !== 'undefined' &&
    getHubOrigin() !== hubMigration.newHubUrl.replace(/\/+$/, '');
  const migratedTargetUrl = showMigrationBanner
    ? `${hubMigration.newHubUrl.replace(/\/+$/, '')}/${window.location.hash || '#/'}`
    : '';
  const mainHebi8Id = cachedHebi8Task?.taskId || boot.hebi8MainTaskId;
  const isHistoricalPAThread =
    backgroundRoute.name === 'pa' && !!backgroundRoute.threadId && !!mainHebi8Id && backgroundRoute.threadId !== mainHebi8Id;
  const isMobileSubpage =
    backgroundRoute.name === 'session' ||
    backgroundRoute.name === 'project' ||
    backgroundRoute.name === 'projects' ||
    backgroundRoute.name === 'pipelines' ||
    backgroundRoute.name === 'archived' ||
    isHistoricalPAThread;

  return (
    <WorkspaceReady.Provider value={!!confirmedBoot}>
      <div
        className={`app ${collapsed ? 'side-collapsed' : ''} ${isMobileSubpage ? 'is-mobile-subpage' : ''} ${mobileNavOpen ? 'mobile-nav-open' : ''}`}
        inert={settingsOpen}
        aria-hidden={settingsOpen || undefined}
      >
        {mobileNavOpen && (
          <div
            className="mobile-nav-scrim only-mobile"
            aria-hidden="true"
            onClick={() => setMobileNavOpen(false)}
          />
        )}
        <Sidebar boot={boot} route={backgroundRoute} onAddProject={() => setAddProjectOpen(true)} />
        <div className="app-stage">
          <TrymentClock />
          {showMigrationBanner && (
            <div className="route-banner window-drag is-info" role="status">
              <div className="route-banner-left">
                <span className="ell">
                  <strong>主控已切换</strong> ·{' '}
                  {isDesktopShell()
                    ? `客户端正在自动切换至 ${hubMigration.targetMachineId || hubMigration.newHubUrl}`
                    : `新主节点地址 ${hubMigration.newHubUrl}`}
                </span>
              </div>
              <div className="route-banner-acts">
                {!isDesktopShell() && migratedTargetUrl && (
                  <a className="route-banner-link" href={migratedTargetUrl}>
                    <span>前往新主控</span>
                    <ArrowUpRight size={12} strokeWidth={1.8} />
                  </a>
                )}
                <button
                  type="button"
                  className="ib route-banner-close"
                  title="关闭提示"
                  aria-label="关闭提示"
                  onClick={() => setHubMigration(null)}
                >
                  <X size={13} strokeWidth={1.8} />
                </button>
              </div>
            </div>
          )}
          {showFailoverBanner && (
            <div className="route-banner window-drag is-warn" role="status">
              <div className="route-banner-left">
                {activeDutyMachine && (
                  <DeviceRoleIcon
                    machine={activeDutyMachine}
                    isActiveDuty
                    isCurrentDevice={activeDutyMachine.machineId === effectiveLocalId}
                    size={13.5}
                  />
                )}
                <span className="ell">
                  <strong>{primaryName} 当前离线</strong> · 已由 {dutyName} 自动接管主控
                </span>
              </div>
              <div className="route-banner-acts">
                {!settingsOpen && (
                  <button
                    type="button"
                    className="route-banner-link no-mobile"
                    onClick={() => useWorkbenchStore.getState().openSettings({ section: 'network' })}
                  >
                    查看网络
                  </button>
                )}
                <button
                  type="button"
                  className="ib route-banner-close"
                  title="关闭提示"
                  aria-label="关闭提示"
                  onClick={() => dismissFailoverBanner(failoverKey)}
                >
                  <X size={13} strokeWidth={1.8} />
                </button>
              </div>
            </div>
          )}
          {page}
        </div>
        <MobileTabs
          boot={boot}
          route={backgroundRoute}
          hasUrgent={hasUrgentSession(boot.openInboxItems, boot.activeTasks, seenTasks)}
          hebi8Mark={hebi8NavMark}
        />
      </div>
      {settingsOpen && (
        <SettingsPage
          boot={boot}
          initialMachineId={effectiveSettingsMachineId}
          section={effectiveSettingsSection}
          check={effectiveSettingsCheck}
          onClose={closeSettingsOverlay}
        />
      )}
      {reviewOpen && (
        <ReviewOverlayErrorBoundary>
          <Suspense fallback={null}><ReviewOverlay boot={boot} /></Suspense>
        </ReviewOverlayErrorBoundary>
      )}
      <FilePreviewModal boot={boot} />
      {cmdkOpen && <CommandPalette boot={boot} />}
      {machinesOpen && (
        <MachinesPopover
          machines={boot.machines}
          hubHost={boot.setup?.hubHost}
          defaultWorkspaceName={boot.workspaceName}
          dutyPriority={boot.setup?.dutyPriority}
          activeDutyMachineId={boot.setup?.activeDutyMachineId}
          currentMachineId={boot.setup?.currentMachineId}
        />
      )}
      <AddProjectModal
        open={addProjectOpen}
        machines={boot.machines}
        defaultMachineId={boot.setup?.currentMachineId}
        activeDutyMachineId={boot.setup?.activeDutyMachineId}
        currentMachineId={boot.setup?.currentMachineId}
        onClose={() => setAddProjectOpen(false)}
      />
      <Toast />
    </WorkspaceReady.Provider>
  );
}
