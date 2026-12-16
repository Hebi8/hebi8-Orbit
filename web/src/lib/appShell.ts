import { isPreview } from '../preview/mode';
import { toast } from '../store/useWorkbenchStore';

export function registerAppShell() {
  if (isPreview || !['http:', 'https:'].includes(window.location.protocol) || !('serviceWorker' in navigator)) return;
  navigator.serviceWorker.addEventListener('message', ({ data }) => {
    if (data?.type === 'ORBIT_SHELL_UPDATED') {
      toast('工作台界面已更新', 'info', { label: '刷新', onClick: () => window.location.reload() });
    }
  });
  // A WebView without worker storage can still load the app directly.
  void navigator.serviceWorker.register('/sw.js').catch(() => {});
}
