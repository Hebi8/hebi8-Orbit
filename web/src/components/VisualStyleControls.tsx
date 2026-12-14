import { MoonIcon, SunIcon } from './Icons';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export function VisualStyleControls() {
  const theme = useWorkbenchStore((s) => s.theme);
  const iconStyle = useWorkbenchStore((s) => s.iconStyle);
  const buttonStyle = useWorkbenchStore((s) => s.buttonStyle);
  const { toggleTheme, setIconStyle, setButtonStyle } = useWorkbenchStore.getState();
  return (
    <div className="visual-styles">
      <div className="seg set-seg" role="group" aria-label="界面外观主题">
        <button type="button" className={theme === 'dark' ? 'on' : ''} aria-pressed={theme === 'dark'}
          onClick={() => theme !== 'dark' && toggleTheme()}><MoonIcon size={12} /> 深色</button>
        <button type="button" className={theme === 'light' ? 'on' : ''} aria-pressed={theme === 'light'}
          onClick={() => theme !== 'light' && toggleTheme()}><SunIcon size={12} /> 浅色</button>
      </div>
      <div className="seg set-seg" role="group" aria-label="图标风格">
        <button type="button" className={iconStyle === 'hairline' ? 'on' : ''} aria-pressed={iconStyle === 'hairline'}
          onClick={() => setIconStyle('hairline')}>细线</button>
        <button type="button" className={iconStyle === 'orbital' ? 'on' : ''} aria-pressed={iconStyle === 'orbital'}
          onClick={() => setIconStyle('orbital')}>轨道符</button>
      </div>
      <div className="seg set-seg" role="group" aria-label="按钮风格">
        <button type="button" className={buttonStyle === 'ghost-pill' ? 'on' : ''} aria-pressed={buttonStyle === 'ghost-pill'}
          onClick={() => setButtonStyle('ghost-pill')}>微光胶囊</button>
        <button type="button" className={buttonStyle === 'filament' ? 'on' : ''} aria-pressed={buttonStyle === 'filament'}
          onClick={() => setButtonStyle('filament')}>刻度底丝</button>
      </div>
    </div>
  );
}
