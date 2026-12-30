import { useContext, useEffect, useMemo, useState } from 'react';
import { QueryClientContext, useQuery } from '@tanstack/react-query';
import type { BootstrapResponse } from '../generated/protocol';
import { api } from '../lib/api';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import { PAIcon } from './Icons';

export const DEFAULT_COMPANION_NAME = 'Hebi8';

export interface CompanionIdentity {
  displayName: string;
  avatarSha256: string;
}

export function useCompanionIdentity(
  boot?: Pick<BootstrapResponse, 'companionSettings'> | null,
): CompanionIdentity {
  const stored = useWorkbenchStore((s) => s.companionSettings);
  const raw = stored ?? boot?.companionSettings ?? null;
  const displayName = raw?.displayName?.trim() || DEFAULT_COMPANION_NAME;
  const avatarSha256 = raw?.avatarSha256?.trim() || '';
  return useMemo(() => ({ displayName, avatarSha256 }), [displayName, avatarSha256]);
}

function CompanionAvatarImage({
  cleanSha,
  name,
  size,
  className,
}: {
  cleanSha: string;
  name: string;
  size: number;
  className?: string;
}) {
  const [imgUrl, setImgUrl] = useState<string>('');
  const [imgFailed, setImgFailed] = useState(false);

  const blobQ = useQuery({
    queryKey: ['blob-raw', cleanSha],
    queryFn: () => api.fetchBlob(cleanSha),
    enabled: Boolean(cleanSha),
    networkMode: 'always',
    staleTime: 'static',
    retry: false,
  });

  useEffect(() => {
    setImgFailed(false);
    if (!cleanSha || !blobQ.data || typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
      setImgUrl('');
      return;
    }
    const url = URL.createObjectURL(blobQ.data);
    setImgUrl(url);
    return () => {
      try {
        URL.revokeObjectURL(url);
      } catch {
        // ignore revoke errors in synthetic DOM environments
      }
    };
  }, [cleanSha, blobQ.data]);

  const cls = ['companion-avatar', imgUrl && !imgFailed ? 'is-img' : 'is-fallback', className]
    .filter(Boolean)
    .join(' ');

  if (imgUrl && !imgFailed) {
    return (
      <span className={cls} style={{ width: size, height: size }} data-companion-avatar="image">
        <img
          src={imgUrl}
          alt={name}
          className="companion-avatar-img"
          onError={() => setImgFailed(true)}
        />
      </span>
    );
  }

  return (
    <span className={cls} style={{ width: size, height: size }} data-companion-avatar="fallback" aria-hidden="true">
      <PAIcon size={size} />
    </span>
  );
}

export function CompanionAvatar({
  sha256,
  name = DEFAULT_COMPANION_NAME,
  size = 16,
  className,
}: {
  sha256?: string;
  name?: string;
  size?: number;
  className?: string;
}) {
  const cleanSha = sha256?.trim() || '';
  const queryClient = useContext(QueryClientContext);

  if (cleanSha && queryClient) {
    return (
      <CompanionAvatarImage
        cleanSha={cleanSha}
        name={name}
        size={size}
        className={className}
      />
    );
  }

  const cls = ['companion-avatar', 'is-fallback', className].filter(Boolean).join(' ');
  return (
    <span className={cls} style={{ width: size, height: size }} data-companion-avatar="fallback" aria-hidden="true">
      <PAIcon size={size} />
    </span>
  );
}
