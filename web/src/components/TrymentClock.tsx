import { memo, useLayoutEffect, useRef } from 'react';
import { selectOrbitPhase, useWorkbenchStore } from '../store/useWorkbenchStore';

const minutes = Array.from({ length: 60 }, (_, i) => i);
const roman = [...'ⅫⅠⅡⅢⅣⅤⅥⅦⅧⅨⅩⅪ'];
const greek = [...'ΑΒΓΔΕΖΗΘΙΚΛΜΝΞΟΠΡΣΤΥΦΧΨΩ⊕'].reverse();
const months = ['JanuarY', 'FebruarY', 'MarcH', 'ApriL', 'MaY', 'JunE', 'JulY', 'AugusT', 'SeptembeR', 'OctobeR', 'NovembeR', 'DecembeR'];
const labels = { 'in-orbit': 'ORBITAL EPOCH', coasting: 'INERTIAL COAST', umbra: 'UMBRA REST' };

function glyphs(symbols: string[], radius: number) {
  return symbols.map((symbol, i) => (
    <text key={symbol} x="300" y={300 - radius} transform={`rotate(${i * 360 / symbols.length} 300 300)`}>
      {symbol}
    </text>
  ));
}

// Continue through the hour boundary without interpolating backwards a full turn.
function rotate(ring: SVGGElement, angle: number, animate: boolean) {
  const previous = Number(ring.dataset.angle);
  if (Number.isFinite(previous)) angle += 360 * Math.round((previous - angle) / 360);
  ring.dataset.angle = String(angle);
  ring.style.transitionDuration = animate ? '' : '0s';
  ring.style.transform = `rotate(${angle}deg)`;
}

export const TrymentClock = memo(function TrymentClock() {
  const phase = useWorkbenchStore(selectOrbitPhase);
  const resting = phase === 'umbra';
  const inner = useRef<SVGGElement>(null);
  const outer = useRef<SVGGElement>(null);
  const date = useRef<HTMLSpanElement>(null);

  useLayoutEffect(() => {
    let timer: number;
    const sync = (animate: boolean) => {
      clearTimeout(timer);
      if (document.hidden) return;
      const now = new Date();
      const m = now.getMinutes();
      const day = `${months[now.getMonth()]} ${now.getDate()}, ${now.getFullYear()}`;
      if (date.current!.textContent !== day) date.current!.textContent = day;
      if (!resting || !inner.current!.style.transform) {
        rotate(inner.current!, 270 - (now.getHours() % 12 * 30 + m * 0.5), animate);
        rotate(outer.current!, 270 + (m * 6 + now.getSeconds() * 0.1), animate);
      }
      const midnight = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1);
      const delay = resting ? midnight.getTime() - now.getTime() : 1000 - now.getMilliseconds();
      timer = window.setTimeout(() => sync(true), delay);
    };
    const resume = () => sync(false);
    resume();
    document.addEventListener('visibilitychange', resume);
    return () => {
      clearTimeout(timer);
      document.removeEventListener('visibilitychange', resume);
    };
  }, [resting]);

  return (
    <div className="tryment" aria-hidden="true" data-phase={phase}>
      <svg className="tryment-stage" viewBox="0 0 600 600" fill="none">
        <circle cx="300" cy="300" r="282" stroke="currentColor" strokeOpacity=".17" strokeWidth=".9"
          strokeDasharray={phase === 'coasting' ? '4 6' : undefined} />
        <g stroke="currentColor" strokeOpacity=".22">
          {minutes.map((i) => (
            <line key={i} x1="582" y1="300" x2={i % 5 ? 576 : 571} y2="300" strokeWidth={i % 5 ? 0.65 : 1}
              transform={`rotate(${i * 6} 300 300)`} />
          ))}
        </g>
        <g className="tryment-ring" ref={outer} fontSize="20" fillOpacity=".26">{glyphs(greek, 247)}</g>
        <circle cx="300" cy="300" r="218" stroke="currentColor" strokeOpacity=".22" />
        <circle cx="300" cy="300" r="203" stroke="currentColor" strokeOpacity=".18" strokeWidth=".9" />
        <g stroke="currentColor" strokeOpacity=".16" strokeWidth=".7">
          {minutes.map((i) => (
            <line key={i} x1="503" y1="300" x2="518" y2="300" transform={`rotate(${i * 6} 300 300)`} />
          ))}
        </g>
        <g fill="currentColor" fillOpacity=".25">
          {minutes.filter((i) => i % 5 === 0 && i !== 30).map((i) => (
            <polygon key={i} points="503,300 510.5,296.7 518,300 510.5,303.3" transform={`rotate(${i * 6} 300 300)`} />
          ))}
        </g>
        <g className="tryment-ring" ref={inner} fontSize="28" fillOpacity=".30">{glyphs(roman, 164)}</g>
        <polygon points="77,300 90,293.5 103,300 90,306.5" fill="var(--corona)" fillOpacity=".78" />
      </svg>
      <div className="tryment-date mono">
        <span>{labels[phase]}</span>
        <span ref={date} />
      </div>
    </div>
  );
});
