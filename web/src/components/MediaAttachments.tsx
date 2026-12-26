import { useEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { useQuery } from '@tanstack/react-query';
import { Download, File as FileIcon, FileText, Film, ImagePlus, Music, X } from 'lucide-react';
import type { PromptAttachment } from '../generated/protocol';
import { api, errMsg } from '../lib/api';
import { formatAttachmentBytes, isImageAttachment, normalizeAttachmentMime } from '../lib/mediaUpload';
import { toast } from '../store/useWorkbenchStore';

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

  return (
    <>
      <span className={`media-chip ${isImage ? 'is-image' : 'is-file'}`} title={`${att.name} · ${formatAttachmentBytes(att.sizeBytes)}`}>
        {isImage ? (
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
                <ImagePlus size={12} strokeWidth={1.6} />
              </span>
            )}
          </button>
        ) : (
          <span className="media-chip-ico" aria-hidden="true">
            <AttachmentFileGlyph mimeType={att.mimeType} size={12.5} />
          </span>
        )}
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

function PromptAttachmentCard({ att }: { att: PromptAttachment }) {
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
  return (
    <div className={`prompt-media-list is-${align}`} aria-label="附件">
      {attachments.map((att) => (
        <PromptAttachmentCard key={`${att.sha256}:${att.name}`} att={att} />
      ))}
    </div>
  );
}
