import { Archive, ArchiveRestore, Crown, Folder, FolderGit2, Laptop, Server } from 'lucide-react';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

const objects = { Archive, ArchiveRestore, Crown, Folder, FolderGit2, Laptop, Server };

type Props = { name: keyof typeof objects; size: number; className?: string };

export function WorkbenchIcon({ name, size, className }: Props) {
  const style = useWorkbenchStore((s) => s.iconStyle);
  const ObjectIcon = objects[name];
  if (style === 'hairline') {
    return <ObjectIcon className={className} size={size} strokeWidth={1.35} aria-hidden="true" />;
  }
  return (
    <svg className={`phase-glyph ${className ?? ''}`} aria-hidden="true" width={size} height={size} viewBox="0 0 20 20"
      stroke="currentColor" fill="none" strokeLinecap="round" strokeWidth="1.35">
      {name === 'Folder' || name === 'FolderGit2' ? (
        <path d="M2 5v10M6 7h12M6 13h8" />
      ) : name === 'Archive' || name === 'ArchiveRestore' ? (
        <>
          <path d="M2 15h16M5 18h10M10 2v10" />
          <path d={name === 'Archive' ? 'm6 8 4 4 4-4' : 'm6 6 4-4 4 4'} />
        </>
      ) : (
        <>
          <circle cx="10" cy="10" r="7.5" strokeDasharray={name === 'Server' ? '1.1 3.18' : undefined} />
          {name === 'Crown' && <circle cx="10" cy="10" r="4" />}
        </>
      )}
    </svg>
  );
}
