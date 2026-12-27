/// <reference types="vitest/config" />
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

const DEFAULT_HUB_HTTP_URL = 'http://127.0.0.1:4310';

function expandHomeDir(raw: string, homeDir: string): string {
  if (raw === '~') return homeDir;
  if (raw.startsWith('~/')) return path.join(homeDir, raw.slice(2));
  return raw;
}

function isLoopbackHostPrefix(lower: string): boolean {
  if (
    lower.startsWith('localhost') ||
    lower.startsWith('0.0.0.0') ||
    lower.startsWith('[::]') ||
    lower.startsWith('[::1]') ||
    lower.startsWith(':::')
  ) {
    return true;
  }
  const m = /^127\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?:[:/]|$)/.exec(lower);
  if (!m) return false;
  return Number(m[1]) <= 255 && Number(m[2]) <= 255 && Number(m[3]) <= 255;
}

function normalizeHttpOrigin(raw: string, defaultScheme?: 'http' | 'https'): string | null {
  let trimmed = raw.trim();
  if (!trimmed) return null;
  if (trimmed.startsWith(':')) {
    trimmed = `http://127.0.0.1${trimmed}`;
  } else if (!/^[a-zA-Z][a-zA-Z0-9+.-]*:\/\//.test(trimmed)) {
    const scheme = defaultScheme ?? (isLoopbackHostPrefix(trimmed.toLowerCase()) ? 'http' : 'https');
    trimmed = `${scheme}://${trimmed}`;
  }
  if (trimmed.startsWith('http://:::')) {
    trimmed = `http://127.0.0.1:${trimmed.slice('http://:::'.length)}`;
  }
  try {
    const u = new URL(trimmed);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
    if (u.hostname === '0.0.0.0' || u.hostname === '::' || u.hostname === '[::]') {
      u.hostname = '127.0.0.1';
    }
    return `${u.protocol}//${u.host}`;
  } catch {
    return null;
  }
}

function parseHubYamlListenAddr(content: string): string {
  for (const rawLine of content.split(/\r?\n/)) {
    const trimmed = rawLine.trim();
    if (!trimmed || trimmed.startsWith('#')) continue;
    const m = /^listenAddr\s*:\s*(.+)$/.exec(trimmed);
    if (!m) continue;
    let val = m[1].trim();
    if (!val) return '';
    if ((val.startsWith('"') && val.includes('"', 1)) || (val.startsWith("'") && val.includes("'", 1))) {
      const q = val[0];
      const end = val.indexOf(q, 1);
      val = val.slice(1, end).trim();
    } else {
      const commentIdx = val.indexOf('#');
      if (commentIdx >= 0) val = val.slice(0, commentIdx).trim();
    }
    return val;
  }
  return '';
}

export function resolveDevHubProxyTargets(opts?: {
  env?: Record<string, string | undefined>;
  homeDir?: string;
}): { httpTarget: string; wsTarget: string } {
  const env = opts?.env ?? process.env;
  const homeDir = opts?.homeDir ?? os.homedir();

  let httpTarget: string | null = null;
  const envHubUrl = env.ORBIT_HUB_URL?.trim();
  if (envHubUrl) {
    httpTarget = normalizeHttpOrigin(envHubUrl);
  }
  if (!httpTarget) {
    try {
      const cfgDir = env.ORBIT_CONFIG_DIR?.trim()
        ? expandHomeDir(env.ORBIT_CONFIG_DIR.trim(), homeDir)
        : path.join(homeDir, '.config', 'hebi8-orbit');
      const hubYamlPath = path.join(cfgDir, 'hub.yaml');
      if (fs.existsSync(hubYamlPath)) {
        const listenAddr = parseHubYamlListenAddr(fs.readFileSync(hubYamlPath, 'utf8'));
        if (listenAddr) {
          httpTarget = normalizeHttpOrigin(listenAddr, 'http');
        }
      }
    } catch {
      // Fall back to default local Hub address.
    }
  }
  const resolvedHttp = httpTarget ?? DEFAULT_HUB_HTTP_URL;
  const resolvedWs = resolvedHttp.startsWith('https://')
    ? `wss://${resolvedHttp.slice('https://'.length)}`
    : `ws://${resolvedHttp.slice('http://'.length)}`;
  return { httpTarget: resolvedHttp, wsTarget: resolvedWs };
}

function prefetchReviewShell(): Plugin {
  return {
    name: 'orbit-prefetch-review-shell',
    transformIndexHtml: {
      order: 'post',
      handler(_html, ctx) {
        if (!ctx.bundle) return [];
        return Object.values(ctx.bundle)
          .filter((item) => item.type === 'chunk' && item.name === 'ReviewOverlay')
          .map((chunk) => ({
            tag: 'link',
            attrs: { rel: 'prefetch', as: 'script', crossorigin: '', href: `/${chunk.fileName}` },
            injectTo: 'head' as const,
          }));
      },
    },
  };
}

const { httpTarget, wsTarget } = resolveDevHubProxyTargets();

export default defineConfig({
  plugins: [react(), tailwindcss(), prefetchReviewShell()],
  test: {
    css: {
      include: [/\?raw$/],
    },
  },
  server: {
    port: 5173,
    proxy: {
      '/api': httpTarget,
      '/ws': {
        target: wsTarget,
        ws: true,
      },
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes('node_modules')) return undefined;
          // Keep static review dependencies in the same retryable chunk. WebKit caches
          // failures per module URL. Grammars, themes, and Mermaid/ELK stay lazy dynamic imports.
          if (/shiki|react-diff-view|diff-match-patch|gitdiff-parser|beautiful-mermaid|elkjs|entities/.test(id)) return undefined;
          return 'vendor';
        },
      },
    },
  },
});
