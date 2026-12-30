import { Fragment, useState, type ReactNode } from 'react';
import { ArrowLeft, ChevronDown, PanelLeftOpen, Search } from 'lucide-react';
import { deriveFreshnessState, formatRelativeAge, useBrowserOnline, useSnapshotSummary } from '../lib/freshness';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export interface PageHeaderCrumb {
  label: string;
  title?: string;
  onClick?: () => void;
}

/**
 * Single-line merged breadcrumb for PageHeader first row (e.g. `父会话 / 子会话`).
 * Replaces stacked `.parent-crumb-bar` on full child-session pages.
 */
export function HeaderBreadcrumb({
  items,
  trail,
}: {
  items: readonly PageHeaderCrumb[];
  trail?: ReactNode;
}) {
  if (items.length === 0) return null;
  return (
    <nav className="page-hd-crumb" aria-label="页面路径">
      {items.map((item, idx) => {
        const isLast = idx === items.length - 1;
        return (
          <Fragment key={`${idx}:${item.label}`}>
            {idx > 0 && (
              <span className="topbar-crumb-sep" aria-hidden="true">
                /
              </span>
            )}
            {isLast || !item.onClick ? (
              <span
                className={isLast ? 'topbar-title' : 'topbar-crumb-parent'}
                title={item.title ?? item.label}
              >
                {item.label}
              </span>
            ) : (
              <button
                type="button"
                className="topbar-crumb-parent"
                title={item.title ?? item.label}
                onClick={item.onClick}
              >
                {item.label}
              </button>
            )}
          </Fragment>
        );
      })}
      {trail}
    </nav>
  );
}

function SyncStatusHint() {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const wsReplaying = useWorkbenchStore((s) => s.wsReplaying);
  const wsWakeVerifying = useWorkbenchStore((s) => s.wsWakeVerifying);
  const reconcilePendingCount = useWorkbenchStore((s) => s.reconcilePendingCount);
  const hubLatency = useWorkbenchStore((s) => s.hubLatency);
  const browserOnline = useBrowserOnline();
  const snapshot = useSnapshotSummary();
  const freshness = deriveFreshnessState({
    browserOnline,
    hubLatency,
    wsStatus,
    wsReplaying,
    wsWakeVerifying,
    reconcilePendingCount,
    ...snapshot,
  });
  if (freshness.kind === 'verified') return null;
  const label =
    freshness.kind === 'verifying'
      ? '同步核验中…'
      : freshness.savedAt !== null
        ? `离线快照 · ${formatRelativeAge(freshness.savedAt)}`
        : '离线只读';
  return (
    <span className={`sync-status-hint is-${freshness.kind}`} role="status" aria-live="polite" title={label}>
      {label}
    </span>
  );
}

export interface PageHeaderProps {
  children?: ReactNode;
  /** Optional first-row single-line breadcrumb (used e.g. for `parent / child` on full child-session pages). */
  breadcrumb?: readonly PageHeaderCrumb[];
  /** Optional inline trailing node rendered directly after the final breadcrumb segment. */
  titleTrail?: ReactNode;
  /** Optional second-line metadata rendered beneath the breadcrumb inside `.topbar-left`. */
  subtitle?: ReactNode;
  /** Optional zero-layout-shift Telegram-style typing status rendered inline inside `.topbar-meta`. */
  typingStatus?: string | null;
  /** Optional mobile stack-navigation back action (`< 768px`). */
  mobileBack?: { label?: string; onClick: () => void };
  /** Omit the mobile slide-over drawer trigger when a sub-view manages its own leading back control. */
  hideMobileNav?: boolean;
  right?: ReactNode;
  /** When true, omits the default top-right ⌘K/Search button (shortcut remains active globally). */
  hideCmdK?: boolean;
  className?: string;
}

/** Top hairline header shared by pages (expand-sidebar affordance when collapsed + optional single-line breadcrumb). */
export function PageHeader({
  children,
  breadcrumb,
  titleTrail,
  subtitle,
  typingStatus,
  mobileBack,
  hideMobileNav = false,
  right,
  hideCmdK = false,
  className,
}: PageHeaderProps) {
  const collapsed = useWorkbenchStore((s) => s.sidebarCollapsed);
  const toggleSidebar = useWorkbenchStore((s) => s.toggleSidebar);
  const setMobileNavOpen = useWorkbenchStore((s) => s.setMobileNavOpen);
  const setCmdk = useWorkbenchStore((s) => s.setCmdkOpen);
  const [mobileMetaOpen, setMobileMetaOpen] = useState(false);

  const hasBreadcrumb = !!breadcrumb && breadcrumb.length > 0;
  const hasMetaLine = Boolean(subtitle || typingStatus);
  const headerClass = `thead window-drag ${hasMetaLine ? 'thead-session' : ''} ${hasMetaLine && mobileMetaOpen ? 'is-mobile-meta-open' : ''} ${className ?? ''}`.trim();
  const combinedTrail = (
    <>
      {titleTrail}
      {hasMetaLine && (
        <button
          type="button"
          className={`ib only-mobile topbar-meta-toggle ${mobileMetaOpen ? 'open' : ''}`}
          title={mobileMetaOpen ? '收起会话信息' : '展开会话信息'}
          aria-label={mobileMetaOpen ? '收起会话信息' : '展开会话信息'}
          aria-expanded={mobileMetaOpen}
          onClick={() => setMobileMetaOpen((v) => !v)}
        >
          <ChevronDown size={13} strokeWidth={1.75} />
        </button>
      )}
      <SyncStatusHint />
    </>
  );

  return (
    <header className={headerClass}>
      {mobileBack && (
        <button
          type="button"
          className="ib only-mobile mobile-back-btn"
          title={mobileBack.label ?? '返回'}
          aria-label={mobileBack.label ?? '返回'}
          onClick={mobileBack.onClick}
        >
          <ArrowLeft size={16} strokeWidth={1.75} />
        </button>
      )}
      {!hideMobileNav && (
        <button
          type="button"
          className="ib only-mobile mobile-nav-btn"
          title="项目与会话导航"
          aria-label="打开导航抽屉"
          onClick={() => setMobileNavOpen(true)}
        >
          <PanelLeftOpen size={15} strokeWidth={1.65} />
        </button>
      )}
      {collapsed && (
        <button type="button" className="ib no-mobile" title="展开侧栏 (⌘\)" aria-label="展开侧栏" onClick={toggleSidebar}>
          <PanelLeftOpen size={14} strokeWidth={1.6} />
        </button>
      )}
      {hasBreadcrumb ? (
        hasMetaLine ? (
          <div className="topbar-left">
            <div className="topbar-title-row">
              <HeaderBreadcrumb items={breadcrumb} trail={combinedTrail} />
            </div>
            <div className="topbar-meta">
              {typingStatus && (
                <>
                  <span className="topbar-typing" data-topbar-typing="true" aria-hidden="true">
                    <span className="say-typing-dots">
                      <span />
                      <span />
                      <span />
                    </span>
                    <span className="topbar-typing-lbl">{typingStatus}</span>
                  </span>
                  {subtitle && <span className="topbar-meta-dot">·</span>}
                </>
              )}
              {subtitle}
            </div>
          </div>
        ) : (
          <HeaderBreadcrumb items={breadcrumb} trail={combinedTrail} />
        )
      ) : (
        <div className="page-header-title-wrap" style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: '1 1 auto' }}>
          {children}
          <SyncStatusHint />
        </div>
      )}
      <div className="hact">
        {right}
        {!hideCmdK && (
          <button type="button" className="hb" title="全局快唤 (⌘K)" aria-label="全局快唤" onClick={() => setCmdk(true)}>
            <Search size={13} strokeWidth={1.6} className="only-mobile" />
            <span className="kbd no-mobile" style={{ border: 0 }}>
              ⌘K
            </span>
          </button>
        )}
      </div>
    </header>
  );
}
