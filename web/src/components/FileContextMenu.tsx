import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { Copy, Eye, FolderOpen } from 'lucide-react';
import type { IDEScheme } from '../generated/protocol';
import { ideLabel } from '../lib/ide';
import { IdeGlyph } from './Icons';

export interface FileContextMenuProps {
  x: number;
  y: number;
  scheme: IDEScheme;
  canPreview: boolean;
  canOpenInIDE: boolean;
  canRevealInFinder: boolean;
  sshHost?: string;
  onPreview: () => void;
  onOpenInIDE: () => void;
  onRevealInFinder: () => void;
  onCopyPath: () => void;
  onClose: () => void;
}

const MENU_WIDTH = 228;
const VIEWPORT_PAD = 8;

export function FileContextMenu({
  x, y, scheme, canPreview, canOpenInIDE, canRevealInFinder, sshHost,
  onPreview, onOpenInIDE, onRevealInFinder, onCopyPath, onClose,
}: FileContextMenuProps) {
  const menuRef = useRef<HTMLDivElement | null>(null);
  const [pos, setPos] = useState({ left: x, top: y });

  useLayoutEffect(() => {
    const vw = typeof window !== 'undefined' ? window.innerWidth : 1280;
    const vh = typeof window !== 'undefined' ? window.innerHeight : 800;
    const rect = menuRef.current?.getBoundingClientRect();
    setPos({
      left: Math.max(VIEWPORT_PAD, Math.min(x, vw - (rect?.width || MENU_WIDTH) - VIEWPORT_PAD)),
      top: Math.max(VIEWPORT_PAD, Math.min(y, vh - (rect?.height || 148) - VIEWPORT_PAD)),
    });
  }, [x, y, canRevealInFinder, canOpenInIDE]);

  useEffect(() => {
    const onDown = (e: MouseEvent) => {
      if (menuRef.current && !menuRef.current.contains(e.target as Node)) onClose();
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopImmediatePropagation();
        onClose();
      }
    };
    window.addEventListener('mousedown', onDown, true);
    window.addEventListener('keydown', onKey, true);
    window.addEventListener('scroll', onClose, true);
    window.addEventListener('blur', onClose);
    window.addEventListener('orbit:dismiss-popovers', onClose);
    return () => {
      window.removeEventListener('mousedown', onDown, true);
      window.removeEventListener('keydown', onKey, true);
      window.removeEventListener('scroll', onClose, true);
      window.removeEventListener('blur', onClose);
      window.removeEventListener('orbit:dismiss-popovers', onClose);
    };
  }, [onClose]);

  const ideName = ideLabel(scheme);
  return createPortal(
    <div
      ref={menuRef}
      className="ide-menu ide-menu-portal file-ctx-menu"
      style={{ position: 'fixed', left: pos.left, top: pos.top, width: MENU_WIDTH }}
      role="menu"
      aria-label="文件打开方式"
      onContextMenu={(e) => e.preventDefault()}
    >
      <button type="button" role="menuitem" className="ide-menu-item" disabled={!canPreview} onClick={() => { onClose(); onPreview(); }}>
        <Eye size={13} strokeWidth={1.7} />
        <span>在 Orbit 内预览</span>
      </button>
      {canOpenInIDE && (
        <button
          type="button"
          role="menuitem"
          className="ide-menu-item"
          title={sshHost ? `通过 SSH (${sshHost}) 打开工作区与文件` : undefined}
          onClick={() => { onClose(); onOpenInIDE(); }}
        >
          <IdeGlyph scheme={scheme} size={13} />
          <span className="ell">在 {ideName} 工作区中打开</span>
        </button>
      )}
      {canRevealInFinder && (
        <button type="button" role="menuitem" className="ide-menu-item" onClick={() => { onClose(); onRevealInFinder(); }}>
          <FolderOpen size={13} strokeWidth={1.7} />
          <span>在 Finder 中显示</span>
        </button>
      )}
      <div className="ide-menu-div" />
      <button type="button" role="menuitem" className="ide-menu-item" onClick={() => { onClose(); onCopyPath(); }}>
        <Copy size={13} strokeWidth={1.7} />
        <span>复制文件路径</span>
      </button>
    </div>,
    document.body,
  );
}
