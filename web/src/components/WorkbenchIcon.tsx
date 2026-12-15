export type WorkbenchIconName =
  | 'Archive'
  | 'ArchiveRestore'
  | 'Crown'
  | 'Folder'
  | 'FolderGit2'
  | 'Laptop'
  | 'Pipelines'
  | 'Server';

type Props = { name: WorkbenchIconName; size: number; className?: string };

export function WorkbenchIcon({ name, size, className }: Props) {
  return (
    <svg
      className={className ? `phase-glyph ${className}` : 'phase-glyph'}
      aria-hidden="true"
      width={size}
      height={size}
      viewBox="0 0 20 20"
      stroke="currentColor"
      fill="none"
      strokeLinecap="round"
      strokeWidth="1.35"
    >
      {name === 'Pipelines' ? (
        <path d="M6.3 10.65a4.2 4.2 0 1 1 4.15-3.56l-.9 5.82a4.2 4.2 0 1 0 4.15-3.56" />
      ) : name === 'Folder' || name === 'FolderGit2' ? (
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
