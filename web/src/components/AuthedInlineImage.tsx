import { useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { useQuery } from '@tanstack/react-query';
import { Download, X } from 'lucide-react';
import { api } from '../lib/api';

export function AuthedInlineImage({ sha256, name }: { sha256: string; name: string }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [zoom, setZoom] = useState(false);
  const svg = name.toLowerCase().endsWith('.svg');
  const image = useQuery({
    queryKey: ['blob-image', sha256, svg],
    queryFn: async () => {
      const file = await api.fetchBlob(sha256);
      // Markdown alt text may carry no filename. The Hub sends attachments as octet-stream,
      // so an SVG needs an image MIME type even when only its digest is known.
      const isSvg = svg || file.type === 'image/svg+xml' || (file.type === 'application/octet-stream' &&
        /<svg[\s/>]/.test(await file.slice(0, 1024).text()));
      // A download link can also be opened as a top-level document. Keep SVG URLs image-only.
      const download = file.type === 'application/octet-stream' ? file : file.slice(0, file.size, 'application/octet-stream');
      const urls = [URL.createObjectURL(download)];
      if (isSvg) urls.push(URL.createObjectURL(file.slice(0, file.size, 'image/svg+xml')));
      return urls;
    },
    networkMode: 'always',
    staleTime: 'static',
    retry: false,
  });
  const [downloadSrc, viewSrc = downloadSrc] = image.data ?? [];
  const open = () => dialog.current?.showModal();

  return (
    <span className="inline-media-box">
      {viewSrc ? (
        <button type="button" className="inline-media-open" onClick={open} aria-label={`查看原图 ${name}`}>
          <img src={viewSrc} alt={name} className="inline-media-img" loading="lazy" />
        </button>
      ) : (
        <span className="quiet">
          {image.isFetching ? '载入图片…' : <>暂未载入图片 <button type="button" className="lk" onClick={() => void image.refetch()}>重试</button></>}
        </span>
      )}
      <span className="inline-media-cap">
        <span className="mono ell">{name}</span>
        {downloadSrc && <>
          <button type="button" className="lk" onClick={open}>原图</button>
          <a className="lk" href={downloadSrc} download={name}>下载</a>
        </>}
      </span>
      {viewSrc && createPortal(
        <dialog
          ref={dialog}
          className="media-lightbox"
          aria-label={name}
          onClick={(e) => { if (e.target === e.currentTarget) dialog.current?.close(); }}
          onKeyDown={(e) => e.stopPropagation()}
          onClose={() => setZoom(false)}
        >
          <div className="media-toolbar">
            <span className="mono ell">{name}</span>
            <a className="btn" href={downloadSrc} download={name}><Download size={14} /> 下载</a>
            <button type="button" className="ib" aria-label="关闭原图" onClick={() => dialog.current?.close()}><X size={15} /></button>
          </div>
          <div className="media-scroll" onClick={(e) => { if (e.target === e.currentTarget) dialog.current?.close(); }}>
            <button type="button" aria-label="原始尺寸" aria-pressed={zoom} onClick={() => setZoom(!zoom)}>
              <img src={viewSrc} alt={name} />
            </button>
          </div>
        </dialog>,
        document.body,
      )}
    </span>
  );
}
