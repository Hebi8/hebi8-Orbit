import { useCallback, useEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Download, File as FileIcon, FileText, Film, ImagePlus, Music, Pause, Play, X } from 'lucide-react';
import type { PromptAttachment } from '../generated/protocol';
import { api, errMsg } from '../lib/api';
import { formatAttachmentBytes, isImageAttachment, normalizeAttachmentMime } from '../lib/mediaUpload';
import { isPreview, previewEnabled } from '../preview/mode';
import { toast } from '../store/useWorkbenchStore';

export function isAudioAttachment(att: Pick<PromptAttachment, 'mimeType' | 'name'>): boolean {
  return normalizeAttachmentMime(att.mimeType, att.name).startsWith('audio/');
}

function canonicalAudioPlaybackMime(mimeType: string, name: string): string {
  const norm = normalizeAttachmentMime(mimeType, name);
  if (norm === 'audio/x-wav' || norm === 'audio/wave') return 'audio/wav';
  if (norm.startsWith('audio/')) return norm;
  return 'audio/wav';
}

function audioAttachmentLabel(name: string): string {
  return /^(voice[-_]|utterance)/i.test(name) ? '原声回放' : name;
}

function isPreviewRuntime(): boolean {
  return isPreview || (typeof window !== 'undefined' && previewEnabled(window.location.search));
}

interface ActiveAudioPlayback {
  stop: () => void;
}

let activeAudioPlayback: ActiveAudioPlayback | null = null;
let activePlayIntentSeq = 0;

function stopActiveAudioPlayback() {
  if (!activeAudioPlayback) return;
  const prev = activeAudioPlayback;
  activeAudioPlayback = null;
  prev.stop();
}

function claimActiveAudioPlayback(next: ActiveAudioPlayback) {
  if (activeAudioPlayback && activeAudioPlayback !== next) {
    const prev = activeAudioPlayback;
    activeAudioPlayback = null;
    prev.stop();
  }
  activeAudioPlayback = next;
}

function releaseActiveAudioPlayback(target: ActiveAudioPlayback) {
  if (activeAudioPlayback === target) {
    activeAudioPlayback = null;
  }
}

function useAttachmentBlob(sha256: string, enabled: boolean) {
  return useQuery({
    queryKey: ['blob-raw', sha256],
    queryFn: () => api.fetchBlob(sha256),
    enabled,
    networkMode: 'always',
    staleTime: 'static',
    retry: false,
  });
}

function useAttachmentObjectUrls(blob: Blob | undefined, mimeType: string, name: string) {
  const [urls, setUrls] = useState<{ viewUrl: string; downloadUrl: string }>({ viewUrl: '', downloadUrl: '' });
  useEffect(() => {
    if (!blob) {
      setUrls({ viewUrl: '', downloadUrl: '' });
      return;
    }
    const normMime = normalizeAttachmentMime(mimeType, name);
    const viewBlob = blob.type === normMime ? blob : blob.slice(0, blob.size, normMime);
    const downloadBlob =
      blob.type === 'application/octet-stream' ? blob : blob.slice(0, blob.size, 'application/octet-stream');
    const viewUrl = URL.createObjectURL(viewBlob);
    const downloadUrl = URL.createObjectURL(downloadBlob);
    setUrls({ viewUrl, downloadUrl });
    return () => {
      URL.revokeObjectURL(viewUrl);
      URL.revokeObjectURL(downloadUrl);
    };
  }, [blob, mimeType, name]);
  return urls;
}

function AttachmentFileGlyph({ mimeType, size = 13 }: { mimeType: string; size?: number }) {
  const m = mimeType.toLowerCase();
  if (m.startsWith('audio/')) return <Music size={size} strokeWidth={1.7} />;
  if (m.startsWith('video/')) return <Film size={size} strokeWidth={1.7} />;
  if (m.startsWith('text/') || m === 'application/pdf' || m === 'application/json') {
    return <FileText size={size} strokeWidth={1.7} />;
  }
  return <FileIcon size={size} strokeWidth={1.7} />;
}

function MediaLightbox({
  open,
  name,
  viewUrl,
  downloadUrl,
  onClose,
}: {
  open: boolean;
  name: string;
  viewUrl: string;
  downloadUrl: string;
  onClose: () => void;
}) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const [zoom, setZoom] = useState(false);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (open && !dialog.open) {
      if (typeof dialog.showModal === 'function') {
        dialog.showModal();
      } else {
        dialog.setAttribute('open', '');
      }
    } else if (!open && dialog.open) {
      if (typeof dialog.close === 'function') {
        dialog.close();
      } else {
        dialog.removeAttribute('open');
      }
    }
  }, [open]);

  if (!open || !viewUrl || typeof document === 'undefined') return null;

  return createPortal(
    <dialog
      ref={dialogRef}
      className="media-lightbox"
      aria-label={name}
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === 'Escape') {
          e.preventDefault();
          onClose();
        }
      }}
      onClose={() => {
        setZoom(false);
        onClose();
      }}
    >
      <div className="media-toolbar">
        <span className="mono ell">{name}</span>
        {downloadUrl && (
          <a className="btn" href={downloadUrl} download={name}>
            <Download size={14} /> 下载
          </a>
        )}
        <button type="button" className="ib" aria-label="关闭原图" onClick={onClose}>
          <X size={15} />
        </button>
      </div>
      <div
        className="media-scroll"
        onClick={(e) => {
          if (e.target === e.currentTarget) onClose();
        }}
      >
        <button type="button" aria-label="原始尺寸" aria-pressed={zoom} onClick={() => setZoom((z) => !z)}>
          <img src={viewUrl} alt={name} />
        </button>
      </div>
    </dialog>,
    document.body,
  );
}

/**
 * Desktop left-footer and mobile sheet multimedia upload trigger button.
 * Opens a multi-file picker; maintains exact `.ref-trigger` height (`23px`) so split dock stays level.
 */
export function MediaAttachButton({
  count = 0,
  uploading = false,
  disabled = false,
  prominent = false,
  onSelectFiles,
}: {
  count?: number;
  uploading?: boolean;
  disabled?: boolean;
  prominent?: boolean;
  onSelectFiles: (files: File[]) => void;
}) {
  const inputRef = useRef<HTMLInputElement | null>(null);

  return (
    <div className="relpos ref-anchor media-anchor">
      <input
        ref={inputRef}
        type="file"
        multiple
        className="sr-only-file-input"
        tabIndex={-1}
        aria-hidden="true"
        onChange={(e) => {
          const picked = e.target.files ? Array.from(e.target.files) : [];
          e.target.value = '';
          if (picked.length > 0) onSelectFiles(picked);
        }}
      />
      <button
        type="button"
        disabled={disabled}
        className={`ref-trigger media-trigger ${prominent ? 'prominent' : ''} ${count > 0 ? 'on' : ''}`}
        title="添加图片或文件（支持粘贴、拖拽或选取）"
        aria-label="添加媒体或文件"
        onClick={() => inputRef.current?.click()}
      >
        {uploading ? (
          <span className="spin media-spin" aria-hidden="true" />
        ) : (
          <ImagePlus size={12.5} strokeWidth={1.8} />
        )}
        <span className="ref-trigger-lbl">{count > 0 ? `媒体 ${count}` : '媒体'}</span>
        {count > 0 && <span className="ref-trigger-cnt">{count}</span>}
      </button>
    </div>
  );
}

function MediaDraftChipItem({
  att,
  onRemove,
}: {
  att: PromptAttachment;
  onRemove: (sha256: string) => void;
}) {
  const isImage = isImageAttachment(att);
  const blobQ = useAttachmentBlob(att.sha256, isImage);
  const { viewUrl, downloadUrl } = useAttachmentObjectUrls(blobQ.data, att.mimeType, att.name);
  const [lightboxOpen, setLightboxOpen] = useState(false);

  if (isImage) {
    return (
      <>
        <span
          className="media-chip is-image is-image-tile"
          title={`${att.name} · ${formatAttachmentBytes(att.sizeBytes)}`}
        >
          <button
            type="button"
            className="media-chip-preview"
            aria-label={`预览 ${att.name}`}
            onClick={() => viewUrl && setLightboxOpen(true)}
          >
            {viewUrl ? (
              <img src={viewUrl} alt={att.name} className="media-chip-thumb" />
            ) : (
              <span className="media-chip-thumb-ph" aria-hidden="true">
                <ImagePlus size={18} strokeWidth={1.5} />
              </span>
            )}
          </button>
          <button
            type="button"
            className="media-chip-rm"
            aria-label={`移除附件 ${att.name}`}
            onClick={() => onRemove(att.sha256)}
          >
            <X size={11} strokeWidth={2} />
          </button>
        </span>
        <MediaLightbox
          open={lightboxOpen}
          name={att.name}
          viewUrl={viewUrl}
          downloadUrl={downloadUrl}
          onClose={() => setLightboxOpen(false)}
        />
      </>
    );
  }

  return (
    <span className="media-chip is-file" title={`${att.name} · ${formatAttachmentBytes(att.sizeBytes)}`}>
      <span className="media-chip-ico" aria-hidden="true">
        <AttachmentFileGlyph mimeType={att.mimeType} size={12.5} />
      </span>
      <span className="media-chip-meta">
        <span className="media-chip-name ell">{att.name}</span>
        {att.sizeBytes > 0 && <span className="media-chip-size mono">{formatAttachmentBytes(att.sizeBytes)}</span>}
      </span>
      <button
        type="button"
        className="media-chip-rm"
        aria-label={`移除附件 ${att.name}`}
        onClick={() => onRemove(att.sha256)}
      >
        <X size={11} strokeWidth={1.8} />
      </button>
    </span>
  );
}

/** Removable draft attachment strip rendered above the Composer textarea. */
export function MediaDraftChips({
  attachments,
  uploadingNames = [],
  onRemove,
}: {
  attachments: readonly PromptAttachment[];
  uploadingNames?: readonly string[];
  onRemove: (sha256: string) => void;
}) {
  if (attachments.length === 0 && uploadingNames.length === 0) return null;

  return (
    <div className="media-chips" aria-label="待发送的媒体与文件">
      {attachments.map((att) => (
        <MediaDraftChipItem key={att.sha256} att={att} onRemove={onRemove} />
      ))}
      {uploadingNames.map((name, idx) => (
        <span key={`up-${idx}-${name}`} className="media-chip is-uploading">
          <span className="spin media-spin" aria-hidden="true" />
          <span className="media-chip-name ell">{name}</span>
        </span>
      ))}
    </div>
  );
}

function PromptAudioAttachmentCard({ att }: { att: PromptAttachment }) {
  const queryClient = useQueryClient();
  const blobQ = useAttachmentBlob(att.sha256, false);
  const [loading, setLoading] = useState(false);
  const [playing, setPlaying] = useState(false);
  const mountedRef = useRef(true);
  const playRequestIdRef = useRef(0);
  const playbackRef = useRef<ActiveAudioPlayback | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      playRequestIdRef.current += 1;
      playbackRef.current?.stop();
    };
  }, []);

  useEffect(() => {
    return () => {
      playRequestIdRef.current += 1;
      playbackRef.current?.stop();
      setLoading(false);
    };
  }, [att.sha256]);

  const startSimulatedPreviewPlayback = useCallback(() => {
    let cleaned = false;
    let timerId: ReturnType<typeof setTimeout> | null = null;
    const handle: ActiveAudioPlayback = {
      stop: () => {
        if (cleaned) return;
        cleaned = true;
        if (timerId !== null) {
          clearTimeout(timerId);
          timerId = null;
        }
        releaseActiveAudioPlayback(handle);
        if (playbackRef.current === handle) {
          playbackRef.current = null;
        }
        if (mountedRef.current) {
          setPlaying(false);
        }
      },
    };
    playbackRef.current = handle;
    claimActiveAudioPlayback(handle);
    setPlaying(true);
    timerId = setTimeout(() => {
      handle.stop();
    }, 600);
  }, []);

  const startBlobPlayback = useCallback(
    (blob: Blob, previewMode: boolean) => {
      const playMime = canonicalAudioPlaybackMime(att.mimeType, att.name);
      const audioBlob = blob.type === playMime ? blob : blob.slice(0, blob.size, playMime);
      const objectUrl = URL.createObjectURL(audioBlob);
      let audio: HTMLAudioElement;
      try {
        audio = new Audio(objectUrl);
      } catch (err) {
        URL.revokeObjectURL(objectUrl);
        if (previewMode) {
          startSimulatedPreviewPlayback();
          return;
        }
        toast(errMsg(err), 'err');
        return;
      }

      let cleaned = false;
      let handle: ActiveAudioPlayback;

      const onStopEvent = () => {
        handle.stop();
      };
      const onErrorEvent = () => {
        if (cleaned) return;
        handle.stop();
        if (!previewMode) {
          toast(`无法播放 ${att.name}`, 'err');
        }
      };

      handle = {
        stop: () => {
          if (cleaned) return;
          cleaned = true;
          audio.removeEventListener('ended', onStopEvent);
          audio.removeEventListener('pause', onStopEvent);
          audio.removeEventListener('error', onErrorEvent);
          try {
            audio.pause();
          } catch {
            // ignore pause failures during teardown
          }
          URL.revokeObjectURL(objectUrl);
          releaseActiveAudioPlayback(handle);
          if (playbackRef.current === handle) {
            playbackRef.current = null;
          }
          if (mountedRef.current) {
            setPlaying(false);
          }
        },
      };

      audio.addEventListener('ended', onStopEvent);
      audio.addEventListener('pause', onStopEvent);
      audio.addEventListener('error', onErrorEvent);

      playbackRef.current = handle;
      claimActiveAudioPlayback(handle);
      setPlaying(true);

      try {
        const playResult = audio.play();
        if (playResult && typeof playResult.catch === 'function') {
          playResult.catch((err) => {
            if (cleaned) return;
            handle.stop();
            if (previewMode) {
              startSimulatedPreviewPlayback();
              return;
            }
            toast(errMsg(err), 'err');
          });
        }
      } catch (err) {
        handle.stop();
        if (previewMode) {
          startSimulatedPreviewPlayback();
          return;
        }
        toast(errMsg(err), 'err');
      }
    },
    [att.mimeType, att.name, startSimulatedPreviewPlayback],
  );

  const handleTogglePlay = async () => {
    if (playing) {
      playRequestIdRef.current += 1;
      playbackRef.current?.stop();
      return;
    }
    if (loading) return;

    const previewMode = isPreviewRuntime();
    const requestId = ++playRequestIdRef.current;
    const intent = ++activePlayIntentSeq;
    stopActiveAudioPlayback();

    const cached = blobQ.data ?? queryClient.getQueryData<Blob>(['blob-raw', att.sha256]);
    if (cached) {
      startBlobPlayback(cached, previewMode);
      return;
    }

    setLoading(true);
    try {
      const blob = await queryClient.fetchQuery({
        queryKey: ['blob-raw', att.sha256],
        queryFn: () => api.fetchBlob(att.sha256),
        networkMode: 'always',
        staleTime: 'static',
        retry: false,
      });
      if (!mountedRef.current || requestId !== playRequestIdRef.current) {
        return;
      }
      setLoading(false);
      if (intent !== activePlayIntentSeq) {
        return;
      }
      startBlobPlayback(blob, previewMode);
    } catch (err) {
      if (!mountedRef.current || requestId !== playRequestIdRef.current) {
        return;
      }
      setLoading(false);
      if (intent !== activePlayIntentSeq) {
        return;
      }
      if (previewMode) {
        startSimulatedPreviewPlayback();
        return;
      }
      toast(errMsg(err), 'err');
    }
  };

  const label = audioAttachmentLabel(att.name);
  const sizeLabel = att.sizeBytes > 0 ? formatAttachmentBytes(att.sizeBytes) : '';

  return (
    <div
      className="prompt-media-file"
      data-audio-attachment="true"
      style={{
        padding: '0 4px 0 8px',
        gap: '4px',
        cursor: 'default',
        ...(playing
          ? {
              borderColor: 'var(--accent-line)',
              background: 'var(--accent-bg)',
              color: 'var(--fg)',
            }
          : undefined),
      }}
    >
      <button
        type="button"
        data-testid="prompt-audio-replay"
        aria-label={playing ? `暂停回放 ${att.name}` : `回放原声 ${att.name}`}
        aria-pressed={playing}
        title={playing ? `暂停回放 ${att.name}` : `回放原声 ${att.name}`}
        disabled={loading}
        onClick={() => {
          void handleTogglePlay();
        }}
        style={{
          display: 'inline-flex',
          alignItems: 'center',
          gap: '6px',
          minWidth: 0,
          height: '100%',
          padding: '0 3px 0 0',
          color: 'inherit',
        }}
      >
        {loading ? (
          <span className="spin media-spin" aria-hidden="true" />
        ) : playing ? (
          <Pause size={12.5} strokeWidth={1.8} style={{ color: 'var(--accent)', flex: 'none' }} aria-hidden="true" />
        ) : (
          <Play size={12.5} strokeWidth={1.8} style={{ color: 'var(--accent)', flex: 'none' }} aria-hidden="true" />
        )}
        <span className="prompt-media-file-name ell">{label}</span>
        {sizeLabel && <span className="prompt-media-file-size mono">{sizeLabel}</span>}
      </button>
      <button
        type="button"
        aria-label={`下载 ${att.name}`}
        title={`下载 ${att.name}${sizeLabel ? ` (${sizeLabel})` : ''}`}
        onClick={() => {
          void api.downloadBlob(att.sha256, att.name).catch((e) => toast(errMsg(e), 'err'));
        }}
        style={{
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'center',
          width: '20px',
          height: '20px',
          borderRadius: '5px',
          color: 'var(--faint)',
          flex: 'none',
        }}
      >
        <Download size={11.5} strokeWidth={1.7} aria-hidden="true" />
      </button>
    </div>
  );
}

function PromptAttachmentCard({ att }: { att: PromptAttachment }) {
  if (isAudioAttachment(att)) {
    return <PromptAudioAttachmentCard att={att} />;
  }
  return <PromptNonAudioAttachmentCard att={att} />;
}

function PromptNonAudioAttachmentCard({ att }: { att: PromptAttachment }) {
  const isImage = isImageAttachment(att);
  const blobQ = useAttachmentBlob(att.sha256, isImage);
  const { viewUrl, downloadUrl } = useAttachmentObjectUrls(blobQ.data, att.mimeType, att.name);
  const [lightboxOpen, setLightboxOpen] = useState(false);

  if (isImage) {
    return (
      <>
        <button
          type="button"
          className="prompt-media-thumb-btn"
          title={`${att.name} (${formatAttachmentBytes(att.sizeBytes)}) · 点击查看大图`}
          aria-label={`查看原图 ${att.name}`}
          onClick={() => viewUrl && setLightboxOpen(true)}
        >
          {viewUrl ? (
            <img src={viewUrl} alt={att.name} className="prompt-media-thumb" loading="lazy" />
          ) : (
            <span className="prompt-media-thumb-fallback">
              {blobQ.isFetching ? <span className="spin" /> : <ImagePlus size={14} strokeWidth={1.6} />}
              <span className="ell">{att.name}</span>
            </span>
          )}
        </button>
        <MediaLightbox
          open={lightboxOpen}
          name={att.name}
          viewUrl={viewUrl}
          downloadUrl={downloadUrl}
          onClose={() => setLightboxOpen(false)}
        />
      </>
    );
  }

  return (
    <button
      type="button"
      className="prompt-media-file"
      title={`下载 ${att.name} (${formatAttachmentBytes(att.sizeBytes)})`}
      onClick={() => {
        void api.downloadBlob(att.sha256, att.name).catch((e) => toast(errMsg(e), 'err'));
      }}
    >
      <AttachmentFileGlyph mimeType={att.mimeType} size={13} />
      <span className="prompt-media-file-name ell">{att.name}</span>
      {att.sizeBytes > 0 && <span className="prompt-media-file-size mono">{formatAttachmentBytes(att.sizeBytes)}</span>}
      <Download size={11.5} strokeWidth={1.7} className="faint" aria-hidden="true" />
    </button>
  );
}

/** Renders sent or queued prompt attachments inside human `.it.u` and `.qb` bubbles. */
export function PromptAttachmentList({
  attachments,
  align = 'end',
}: {
  attachments: readonly PromptAttachment[];
  align?: 'start' | 'end';
}) {
  if (!attachments || attachments.length === 0) return null;
  const images = attachments.filter((att) => isImageAttachment(att));
  const others = attachments.filter((att) => !isImageAttachment(att));
  return (
    <div className={`prompt-media-list is-${align}`} aria-label="附件">
      {images.length > 0 && (
        <div
          className={`prompt-media-images ${images.length >= 2 ? 'is-grid' : 'is-single'}`}
          data-image-count={images.length}
        >
          {images.map((att) => (
            <PromptAttachmentCard key={`${att.sha256}:${att.name}`} att={att} />
          ))}
        </div>
      )}
      {others.length > 0 && (
        <div className={`prompt-media-files is-${align}`}>
          {others.map((att) => (
            <PromptAttachmentCard key={`${att.sha256}:${att.name}`} att={att} />
          ))}
        </div>
      )}
    </div>
  );
}
