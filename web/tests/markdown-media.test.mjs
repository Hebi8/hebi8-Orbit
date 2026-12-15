// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { Md } from '../src/components/Md';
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
