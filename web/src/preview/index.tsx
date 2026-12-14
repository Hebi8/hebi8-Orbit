import { useEffect, useRef, useState } from 'react';
import { ChevronDown, Orbit } from 'lucide-react';
import { VisualStyleControls } from '../components/VisualStyleControls';
import type { OrbitPhase } from '../lib/orbit';
import { navigate, paths, replaceHash } from '../lib/router';
import { selectOrbitPhase, useWorkbenchStore } from '../store/useWorkbenchStore';
import { installPreviewApi } from './api';
import { previewPhase, previewReview, routes } from './routes';
import { mainId } from './timelines';
import './preview.css';

const phases = [
  ['in-orbit', '在轨日常'], ['coasting', '弱网巡航 Coasting'], ['umbra', '夜间隔断 Umbra'],
] as const;

export function installPreview() {
  installPreviewApi();
  useWorkbenchStore.setState({
    review: previewReview(location.hash), previewPhase: previewPhase(location.search), hubLatency: 16,
  });
}

function setPhase(previewPhase: OrbitPhase) {
  const url = new URL(location.href);
  if (previewPhase === 'in-orbit') url.searchParams.delete('phase');
  else url.searchParams.set('phase', previewPhase);
  history.replaceState(null, '', url);
  useWorkbenchStore.setState({ previewPhase });
}

export function PreviewSwitcher() {
  const [open, setOpen] = useState(false);
  const [hash, setHash] = useState(location.hash || paths.home());
  const phase = useWorkbenchStore(selectOrbitPhase);
  const box = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const onRoute = () => {
      const current = location.hash || paths.home();
      setHash(current);
      useWorkbenchStore.setState({ review: previewReview(current) });
    };
    const off = useWorkbenchStore.subscribe((next, prev) => {
      if (prev.review && !next.review && previewReview(location.hash)) replaceHash(paths.session(mainId));
    });
    window.addEventListener('hashchange', onRoute);
    return () => {
      window.removeEventListener('hashchange', onRoute);
      off();
    };
  }, []);

  useEffect(() => {
    if (!open) return;
    const dismiss = (e: PointerEvent) => { if (!box.current?.contains(e.target as Node)) setOpen(false); };
    const escape = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing) {
        e.preventDefault();
        setOpen(false);
      }
    };
    document.addEventListener('pointerdown', dismiss);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', dismiss);
      document.removeEventListener('keydown', escape);
    };
  }, [open]);

  return (
    <div className="preview-switcher" ref={box}>
      {open && (
        <section className="preview-sheet" aria-label="预览控制">
          <div className="preview-routes">
            {routes.map(([label, target]) => (
              <button key={target} type="button" className="btn" aria-pressed={hash === target} onClick={() => {
                useWorkbenchStore.setState({ cmdkOpen: false, machinesOpen: false, boardOpen: false, review: previewReview(target) });
                navigate(target);
                setOpen(false);
              }}>{label}</button>
            ))}
          </div>
          <div className="preview-phases" role="group" aria-label="轨道状态">
            {phases.map(([id, label]) => (
              <button key={id} type="button" className="btn" aria-pressed={id === phase} onClick={() => setPhase(id)}>{label}</button>
            ))}
          </div>
          <VisualStyleControls />
        </section>
      )}
      <button type="button" className="preview-pill" aria-expanded={open} aria-label="预览切换" onClick={() => setOpen(!open)}>
        <Orbit size={13} /><span>预览</span><ChevronDown size={11} />
      </button>
    </div>
  );
}
