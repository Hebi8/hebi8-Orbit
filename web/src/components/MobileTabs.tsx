import { Layers, LayoutGrid, Plus } from 'lucide-react';
import type { BootstrapResponse } from '../generated/protocol';
import type { SessionMark } from '../lib/format';
import { navigate, paths, type Route } from '../lib/router';
import { CompanionAvatar, useCompanionIdentity } from './CompanionIdentity';
import { StatusMark } from './StatusMark';

/** < 768px: fixed 4-tab bar (总览 / Companion / 产物 / 新建), aligned with v4.1 mobile spec. */
export function MobileTabs({
  boot,
  route,
  hasUrgent,
  hebi8Mark,
}: {
  boot?: BootstrapResponse;
  route: Route;
  hasUrgent: boolean;
  hebi8Mark?: SessionMark;
}) {
  const companion = useCompanionIdentity(boot);
  const tab =
    route.name === 'home'
      ? 'home'
      : route.name === 'pa'
        ? 'pa'
        : route.name === 'artifacts'
          ? 'artifacts'
          : route.name === 'new'
            ? 'new'
            : '';
  const visibleHebi8Mark: SessionMark =
    !hebi8Mark || (tab === 'pa' && hebi8Mark === 'ready') ? null : hebi8Mark;

  return (
    <nav className="mtabs" aria-label="主导航">
      <button
        type="button"
        className={tab === 'home' ? 'on' : ''}
        aria-current={tab === 'home' ? 'page' : undefined}
        onClick={() => navigate(paths.home())}
      >
        <LayoutGrid size={17} strokeWidth={1.6} />
        总览
        {hasUrgent && <span className="mdot" aria-label="有待处理会话" />}
      </button>
      <button
        type="button"
        className={tab === 'pa' ? 'on' : ''}
        aria-current={tab === 'pa' ? 'page' : undefined}
        onClick={() => navigate(paths.hebi8())}
      >
        <CompanionAvatar sha256={companion.avatarSha256} name={companion.displayName} size={17} />
        <span className="ell">{companion.displayName}</span>
        {visibleHebi8Mark && (
          <span className="mtab-mark">
            <StatusMark mark={visibleHebi8Mark} />
          </span>
        )}
      </button>
      <button
        type="button"
        className={tab === 'artifacts' ? 'on' : ''}
        aria-current={tab === 'artifacts' ? 'page' : undefined}
        onClick={() => navigate(paths.artifacts())}
      >
        <Layers size={17} strokeWidth={1.6} />
        产物
      </button>
      <button
        type="button"
        className={tab === 'new' ? 'on' : ''}
        aria-current={tab === 'new' ? 'page' : undefined}
        onClick={() => navigate(paths.newThread())}
      >
        <Plus size={17} strokeWidth={1.6} />
        新建
      </button>
    </nav>
  );
}
