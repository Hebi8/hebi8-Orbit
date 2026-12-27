// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { Md } from '../src/components/Md';
import { sanitizeMermaidSvg } from '../src/components/MdMermaidBlock';
import { parseOrbitBlobUrl, safeMdUrlTransform } from '../src/lib/markdown';

const sha = '01aB'.repeat(16);
const origin = 'https://orbit.example.ts.net';

test.each(['/api/blobs/', '/api/v1/blobs/'])('recognizes only local digests under %s', (prefix) => {
  const path = prefix + sha;
  expect(parseOrbitBlobUrl(path)).toBe(sha.toLowerCase());
  expect(safeMdUrlTransform(path, 'src')).toBe(path);
  expect(parseOrbitBlobUrl(origin + path, origin)).toBe(sha.toLowerCase());
  for (const src of [
    'https://other.example.com' + path, origin + ':8443' + path,
    '//other.example.com' + path, 'https://bad host' + path, 'file://' + path, '/files/' + sha,
    path.slice(0, -1), path + 'f', path + '/image.png', prefix + 'g'.repeat(64), prefix + 'notes',
  ]) expect(parseOrbitBlobUrl(src, origin)).toBeNull();
  expect(parseOrbitBlobUrl(origin + path)).toBeNull();
  expect(safeMdUrlTransform(prefix + 'notes', 'src')).toBe('');
});

test.each(['application/octet-stream', 'image/svg+xml'])('Markdown separates SVG views from binary downloads for %s', async (type) => {
  const file = new Blob(['<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>'], { type });
  const load = vi.spyOn(api, 'fetchBlob').mockResolvedValue(file);
  const objectURL = vi.spyOn(URL, 'createObjectURL').mockImplementation((blob) => 'blob:' + blob.type);
  const qc = new QueryClient();
  const host = document.createElement('div');
  const root = createRoot(host);
  const source = [
    `![Diagram](/api/blobs/${sha})`,
    `![](${window.location.origin}/api/v1/blobs/${sha} "caption")`,
    `![](/api/v1/blobs/${sha})`,
    `![external](https://other.example.com/api/blobs/${sha})`,
  ].join('\n\n');
  try {
    await act(async () => root.render(h(QueryClientProvider, { client: qc }, h(Md, { text: source }))));
    await vi.waitFor(() => expect(host.querySelectorAll('.inline-media-img')).toHaveLength(3));
    expect(load).toHaveBeenCalledExactlyOnceWith(sha.toLowerCase());
    expect(objectURL).toHaveBeenCalledTimes(2);
    for (const [blob] of objectURL.mock.calls) {
      expect(await blob.text()).toBe(await file.text());
    }
    for (const scope of [host, document.body]) {
      const images = scope.querySelectorAll(scope === host ? '.inline-media-img' : '.media-lightbox img');
      const links = scope.querySelectorAll('a[download]');
      expect(images).toHaveLength(3);
      expect(links).toHaveLength(3);
      for (const el of images) expect(el.getAttribute('src')).toBe('blob:image/svg+xml');
      for (const link of links) expect(link.getAttribute('href')).toBe('blob:application/octet-stream');
    }
    expect([...host.querySelectorAll('.inline-media-img')].map((el) => el.alt)).toEqual([
      'Diagram', 'caption', sha.toLowerCase().slice(0, 12),
    ]);
    const external = host.querySelector('img[alt="external"]');
    expect(external.getAttribute('src')).toBe('https://other.example.com/api/blobs/' + sha);
    expect(external.getAttribute('loading')).toBe('lazy');
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    vi.restoreAllMocks();
  }
});

test.each([
  {
    name: 'flowchart',
    code: 'flowchart LR\n  A[Start] --> B[Done]',
  },
  {
    name: 'sequenceDiagram',
    code: 'sequenceDiagram\n  Alice->>Bob: Ping\n  Bob-->>Alice: Pong',
  },
  {
    name: 'classDiagram',
    code: 'classDiagram\n  class Animal {\n    +int age\n  }',
  },
])('renders mermaid $name into themed SVG without surfaceContext, toggles source, and copies raw code', async ({ code }) => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  const origClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: { writeText },
  });

  const host = document.createElement('div');
  const root = createRoot(host);
  const md = `Intro paragraph\n\n\`\`\`mermaid\n${code}\n\`\`\`\n\nOutro paragraph`;
  try {
    await act(async () => root.render(h(Md, { text: md })));
    await vi.waitFor(() => {
      const svg = host.querySelector('.md-mermaid-stage svg');
      expect(svg).not.toBeNull();
    });

    const svg = host.querySelector('.md-mermaid-stage svg');
    const styleAttr = svg.getAttribute('style') ?? '';
    expect(styleAttr).toContain('--bg:var(--mmd-bg)');
    expect(styleAttr).toContain('--fg:var(--mmd-fg)');
    expect(styleAttr).toContain('--accent:var(--mmd-accent)');
    expect(styleAttr).toContain('--surface:var(--mmd-surface)');
    expect(styleAttr).toContain('--border:var(--mmd-border)');
    // Verify sanitized output directly on real beautiful-mermaid SVG (happy-dom empties SVG <style> innerHTML on mount).
    const { renderMermaidSVG } = await import('beautiful-mermaid');
    const sanitized = sanitizeMermaidSvg(renderMermaidSVG(code, { font: 'inherit', transparent: true }));
    expect(sanitized).not.toBeNull();
    const styleMatch = sanitized.match(/<style>([\s\S]*?)<\/style>/);
    const styleCss = styleMatch?.[1] ?? '';
    expect(styleCss).not.toContain('@import');
    expect(styleCss).not.toContain('display=swap');
    expect(styleCss).not.toMatch(/(^|\n)\s*\.mono\s*\{/);
    expect(styleCss).not.toMatch(/(^|\n)\s*text\s*\{/);
    expect(styleCss).not.toMatch(/(^|\n)\s*svg\s*\{/);
    expect(styleCss).toContain('.md-mermaid-stage text {');
    expect(styleCss).toContain('.md-mermaid-stage svg {');
    if (code.startsWith('classDiagram')) {
      expect(styleCss).toContain('.md-mermaid-stage .mono {');
    }

    const buttons = [...host.querySelectorAll('.md-mermaid-block button')];
    const diagramBtn = buttons.find((b) => b.textContent?.trim() === '图形');
    const sourceBtn = buttons.find((b) => b.textContent?.trim() === '源码');
    const copyBtn = buttons.find((b) => b.classList.contains('md-code-copy'));
    expect(diagramBtn?.getAttribute('aria-pressed')).toBe('true');
    expect(sourceBtn?.getAttribute('aria-pressed')).toBe('false');
    expect(copyBtn).toBeDefined();

    await act(async () => {
      copyBtn.click();
    });
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(code));

    await act(async () => {
      sourceBtn.click();
    });
    expect(host.querySelector('.md-mermaid-stage')).toBeNull();
    expect(host.querySelector('.md-code-pre code')?.textContent).toBe(code);
    expect(sourceBtn?.getAttribute('aria-pressed')).toBe('true');

    await act(async () => {
      diagramBtn.click();
    });
    expect(host.querySelector('.md-mermaid-stage svg')).not.toBeNull();
  } finally {
    await act(async () => root.unmount());
    if (origClipboard) {
      Object.defineProperty(navigator, 'clipboard', origClipboard);
    } else {
      delete navigator.clipboard;
    }
    vi.restoreAllMocks();
  }
});

test('holds calm placeholder while streaming unclosed mermaid fence and renders SVG once closed', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const surfaceContext = {
    taskId: 'tsk_test',
    rootMessageId: 'msg_test',
    isBubble: true,
    streaming: true,
  };
  const partialMd = 'Drafting diagram:\n\n```mermaid\nflowchart TD\n  A[Init] --> B';
  const closedMd = `${partialMd}[Ready]\n\`\`\``;
  try {
    await act(async () => root.render(h(Md, { text: partialMd, surfaceContext })));
    expect(host.querySelector('.md-mermaid-stage svg')).toBeNull();
    expect(host.querySelector('.md-code-lang')?.textContent).toContain('mermaid · 生成中');

    await act(async () => root.render(h(Md, { text: closedMd, surfaceContext })));
    await vi.waitFor(() => {
      expect(host.querySelector('.md-mermaid-stage svg')).not.toBeNull();
    });
    expect(host.querySelector('.md-code-lang')?.textContent).toBe('mermaid');
  } finally {
    await act(async () => root.unmount());
  }
});

test.each([
  {
    name: 'unsupported pie diagram',
    code: 'pie title Pets\n  "Dogs" : 386\n  "Cats" : 85',
  },
  {
    name: 'unsupported gantt diagram',
    code: 'gantt\n  title Schedule\n  section Alpha\n  Task :a1, 2026-01-01, 10d',
  },
  {
    name: 'invalid syntax',
    code: 'not_a_mermaid_diagram $$$ ???',
  },
])('falls back cleanly to source pre block on $name without breaking surrounding prose', async ({ code }) => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const md = `Before block\n\n\`\`\`mermaid\n${code}\n\`\`\`\n\nAfter block`;
  try {
    await act(async () => root.render(h(Md, { text: md })));
    await vi.waitFor(() => {
      expect(host.querySelector('.md-code-pre code')?.textContent).toBe(code);
    });
    expect(host.querySelector('.md-mermaid-stage')).toBeNull();
    expect(host.querySelector('.md-mermaid-tab')).toBeNull();
    expect(host.querySelector('.md-code-copy')).not.toBeNull();
    expect(host.textContent).toContain('Before block');
    expect(host.textContent).toContain('After block');
  } finally {
    await act(async () => root.unmount());
  }
});

test('sanitizeMermaidSvg rejects unsafe markup while preserving escaped labels and scoping styles', () => {
  expect(sanitizeMermaidSvg('<div>not svg</div>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><script>alert(1)</script></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><foreignObject><b>x</b></foreignObject></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><iframe src="https://example.com"></iframe></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg onload="alert(1)"></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><a href="javascript:alert(1)">x</a></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><rect fill="url(javascript:alert(1))" /></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><path stroke="url(\'https://evil.example/a.svg#s\')" /></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><g filter="url(data:image/svg+xml,<svg/>)" /></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><path marker-end="url(javascript:alert(1))" /></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><rect clip-path="url(//evil.example/c)" /></svg>')).toBeNull();
  expect(sanitizeMermaidSvg('<svg><rect style="fill: url(https://evil.example/p#x)" /></svg>')).toBeNull();

  const safe = sanitizeMermaidSvg(
    '<svg viewBox="0 0 10 10"><style>@import url(\'https://fonts.googleapis.com/css2?family=Inter:wght@400;500&amp;display=swap\');\ntext { font-size: 12px; }\n.mono { font-family: monospace; }\nsvg { --_text: var(--fg); }\npath.a, line.b { stroke: currentColor; }</style><g data-label="url(https://example.com) onclick=foo &lt;script&gt;"><path marker-end="url(#arrowhead)" /><text>ok</text></g></svg>',
  );
  expect(safe).not.toBeNull();
  expect(safe).not.toContain('@import');
  expect(safe).not.toContain('display=swap');
  expect(safe).toContain('.md-mermaid-stage text {');
  expect(safe).toContain('.md-mermaid-stage .mono {');
  expect(safe).toContain('.md-mermaid-stage svg {');
  expect(safe).toContain('.md-mermaid-stage path.a, .md-mermaid-stage line.b {');
  expect(safe).toContain('marker-end="url(#arrowhead)"');
});
