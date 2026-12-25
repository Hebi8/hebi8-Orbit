import { StrictMode, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { App } from './App';
import { detectAndRememberDesktopShell } from './lib/api';
import { registerAppShell } from './lib/appShell';
import { isPreview } from './preview/mode';
import { applyLocaleToDocument, applyThemeToDocument, useWorkbenchStore } from './store/useWorkbenchStore';
import './index.css';

const { theme, orbitLocale } = useWorkbenchStore.getState();
applyThemeToDocument(theme);
applyLocaleToDocument(orbitLocale);
document.documentElement.toggleAttribute('data-desktop', detectAndRememberDesktopShell());

// On an offline cold start there is no transition for the browser to announce.
// Pause initial reads until the online event so failed retries cannot evict placeholders.
if (!isPreview && !navigator.onLine) {
  onlineManager.setOnline(false);
  useWorkbenchStore.setState({ hubLatency: null });
}

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      retry: 1,
      refetchOnWindowFocus: false,
      networkMode: isPreview ? 'always' : 'online',
    },
    mutations: { networkMode: isPreview ? 'always' : 'online' },
  },
});

// Keep image URLs valid across timeline remounts until the last cached observer expires.
queryClient.getQueryCache().subscribe(({ type, query }) => {
  if (type === 'removed' && query.queryKey[0] === 'blob-image' && Array.isArray(query.state.data)) {
    for (const url of query.state.data) URL.revokeObjectURL(url);
  }
});

function render(switcher?: ReactNode) {
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      <QueryClientProvider client={queryClient}>
        <App />
        {switcher}
      </QueryClientProvider>
    </StrictMode>,
  );
}

async function bypassStaleArmServiceWorker(): Promise<boolean> {
  if (isPreview || typeof window === 'undefined' || !/^\/arm(\/|$)/.test(window.location.pathname)) {
    return false;
  }
  const cleanPath = `${window.location.pathname}${window.location.search}`;
  if (window.location.hash) {
    try {
      window.history.replaceState(null, '', cleanPath);
    } catch {
      // Ignore history errors.
    }
  }
  if ('serviceWorker' in navigator) {
    try {
      const regs = await navigator.serviceWorker.getRegistrations();
      await Promise.all(regs.map((r) => r.unregister()));
    } catch {
      // Best-effort unregister; still try direct fetch below.
    }
  }
  try {
    const res = await fetch(cleanPath, { cache: 'no-store', credentials: 'same-origin' });
    const html = await res.text();
    if (res.ok && html.includes('btnEnroll')) {
      document.open();
      document.write(html);
      document.close();
      return true;
    }
  } catch {
    // Fall through to one-shot reload or plain-text error.
  }
  const key = `orbit.armSwBypass:${cleanPath}`;
  let alreadyTried = false;
  try {
    alreadyTried = sessionStorage.getItem(key) === '1';
    if (!alreadyTried) sessionStorage.setItem(key, '1');
  } catch {
    alreadyTried = true;
  }
  if (!alreadyTried) {
    window.location.replace(`${window.location.origin}${cleanPath}`);
    return true;
  }
  const root = document.getElementById('root');
  if (root) {
    root.textContent = '无法加载 Passkey 独立确认页，请刷新页面或清理站点缓存后重试。';
  }
  return true;
}

if (isPreview) {
  void import('./preview').then(({ installPreview, PreviewSwitcher }) => {
    installPreview();
    render(<PreviewSwitcher />);
  });
} else {
  void bypassStaleArmServiceWorker().then((handled) => {
    if (handled) return;
    render();
    registerAppShell();
  });
}
