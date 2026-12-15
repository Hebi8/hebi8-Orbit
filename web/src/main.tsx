import { StrictMode, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { App } from './App';
import { detectAndRememberDesktopShell } from './lib/api';
import { isPreview } from './preview/mode';
import { applyThemeToDocument, useWorkbenchStore } from './store/useWorkbenchStore';
import './index.css';

const { theme } = useWorkbenchStore.getState();
applyThemeToDocument(theme);
document.documentElement.toggleAttribute('data-desktop', detectAndRememberDesktopShell());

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

if (isPreview) {
  void import('./preview').then(({ installPreview, PreviewSwitcher }) => {
    installPreview();
    render(<PreviewSwitcher />);
  });
} else {
  render();
}
