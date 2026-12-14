import { MoonIcon, SunIcon } from './Icons';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export function VisualStyleControls() {
  const theme = useWorkbenchStore((s) => s.theme);
  const toggleTheme = useWorkbenchStore((s) => s.toggleTheme);
  return (
    <div className="visual-styles">
      <div className="seg set-seg" role="group" aria-label="界面外观主题">
        <button type="button" className={theme === 'dark' ? 'on' : ''} aria-pressed={theme === 'dark'}
          onClick={() => theme !== 'dark' && toggleTheme()}><MoonIcon size={12} /> 深色</button>
        <button type="button" className={theme === 'light' ? 'on' : ''} aria-pressed={theme === 'light'}
          onClick={() => theme !== 'light' && toggleTheme()}><SunIcon size={12} /> 浅色</button>
      </div>
    </div>
  );
}
