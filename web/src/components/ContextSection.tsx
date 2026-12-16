import type { ReactNode } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';

export function ContextSection({
  secKey,
  title,
  count,
  collapsed,
  onToggle,
  action,
  children,
}: {
  secKey: string;
  title: string;
  count?: number;
  collapsed: boolean;
  onToggle: (key: string) => void;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className={`fsec ${collapsed ? 'is-collapsed' : ''}`}>
      <div className="fsec-hd-row">
        <button
          type="button"
          className="fsec-toggle"
          aria-expanded={!collapsed}
          onClick={() => onToggle(secKey)}
        >
          {collapsed ? (
            <ChevronRight size={12} strokeWidth={1.8} className="fsec-chev" aria-hidden="true" />
          ) : (
            <ChevronDown size={12} strokeWidth={1.8} className="fsec-chev" aria-hidden="true" />
          )}
          <span>{title}</span>
          {count !== undefined && <span className="fsec-cnt">{count}</span>}
        </button>
        {action}
      </div>
      {!collapsed && <div className="fsec-body">{children}</div>}
    </div>
  );
}
