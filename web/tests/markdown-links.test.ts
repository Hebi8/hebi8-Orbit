import assert from 'node:assert/strict';
import { test } from 'vitest';
import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import Markdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import {
  CODEX_OTHER_OPTION_VALUE,
  buildElicitationContent,
  createInitialElicitationDraft,
  parseElicitationPayload,
  summarizeElicitationAnswer,
  validateElicitationDraft,
} from '../src/lib/elicitation';
import {
  classifyFilePreviewKind,
  resolveWorkspaceRootForFile,
  shouldDefaultPreviewInOrbit,
} from '../src/lib/fileLinks';
import { buildFileIDEJump } from '../src/lib/ide';
import {
  classifyMdHref,
  findFootnoteTargetInContainer,
  isFootnoteHref,
  parseMdFileHref,
  resolveFootnoteTargetIds,
  safeMdUrlTransform,
} from '../src/lib/markdown.ts';

test('GFM Markdown pipeline renders tables, adjacent heading+list, h4, quotes, hr, checkboxes, ASCII & Chinese footnotes, unclosed fences, and blocks XSS', () => {
  assert.equal(classifyMdHref('#/t/tsk_123'), 'internal');
  assert.equal(classifyMdHref('https://example.com/docs'), 'external');
  assert.equal(classifyMdHref('#user-content-fn-1'), 'footnote');
  assert.equal(classifyMdHref('#user-content-fnref-note_1'), 'footnote');
  assert.equal(classifyMdHref('#user-content-fn-%E8%AF%B4%E6%98%8E'), 'footnote');
  assert.equal(classifyMdHref('#user-content-fnref-%E8%AF%B4%E6%98%8E'), 'footnote');
  assert.equal(classifyMdHref('#user-content-fn-说明'), 'footnote');
  assert.equal(isFootnoteHref('#fn-1'), true);
  assert.equal(isFootnoteHref('#user-content-fn-%E8%AF%B4%E6%98%8E'), true);
  assert.equal(classifyMdHref('#user-content-fn-%ZZ'), 'unsafe');
  assert.equal(classifyMdHref('#arbitrary-hash'), 'unsafe');
  assert.equal(classifyMdHref('javascript:alert(1)'), 'unsafe');
  assert.equal(classifyMdHref('data:text/html,<script>alert(1)</script>'), 'unsafe');
  assert.equal(safeMdUrlTransform('javascript:alert(1)', 'href'), '');
  assert.equal(safeMdUrlTransform('#/t/tsk_1', 'href'), '#/t/tsk_1');
  assert.equal(safeMdUrlTransform('#user-content-fn-1', 'href'), '#user-content-fn-1');
  assert.equal(
    safeMdUrlTransform('#user-content-fn-%E8%AF%B4%E6%98%8E', 'href'),
    '#user-content-fn-%E8%AF%B4%E6%98%8E',
  );
  assert.deepEqual(resolveFootnoteTargetIds('#user-content-fn-%E8%AF%B4%E6%98%8E'), [
    'user-content-fn-%E8%AF%B4%E6%98%8E',
    'user-content-fn-说明',
  ]);

  // Verify container target resolution finds both percent-encoded and decoded Chinese footnote IDs
  const encodedTarget = { id: 'user-content-fn-%E8%AF%B4%E6%98%8E' };
  const decodedTarget = { id: 'user-content-fn-说明' };
  assert.equal(
    findFootnoteTargetInContainer({ querySelectorAll: () => [encodedTarget] }, '#user-content-fn-%E8%AF%B4%E6%98%8E'),
    encodedTarget,
  );
  assert.equal(
    findFootnoteTargetInContainer({ querySelectorAll: () => [decodedTarget] }, '#user-content-fn-%E8%AF%B4%E6%98%8E'),
    decodedTarget,
  );
  assert.equal(
    findFootnoteTargetInContainer({ querySelectorAll: () => [encodedTarget] }, '#user-content-fn-%e8%af%b4%e6%98%8e'),
    encodedTarget,
  );

  const mdSample = [
    '#### 四级标题紧跟列表',
    '- 第一项 *斜体* 与 ~~删除线~~[^1] 以及中文脚注[^说明]',
    '  - 嵌套子项 `code`',
    '- [x] 已完成任务',
    '- [ ] 未完成任务',
    '',
    '> 引用块内容',
    '',
    '---',
    '',
    '| 列A | 列B |',
    '| --- | --- |',
    '| 值1 | 值2 |',
    '',
    '[^1]: 脚注说明内容',
    '[^说明]: 中文脚注详情',
    '',
    '<script>alert("xss")</script>',
    '',
    '```ts',
    'const streaming = true;',
  ].join('\n');

  const html = renderToStaticMarkup(
    React.createElement(Markdown, { remarkPlugins: [remarkGfm], urlTransform: safeMdUrlTransform }, mdSample),
  );

  assert.match(html, /<h4>四级标题紧跟列表<\/h4>/);
  assert.match(html, /<ul>/);
  assert.match(html, /<em>斜体<\/em>/);
  assert.match(html, /<del>删除线<\/del>/);
  assert.match(html, /type="checkbox"/);
  assert.match(html, /<blockquote>/);
  assert.match(html, /<hr\s*\/>/);
  assert.match(html, /<table>.*<th>列A<\/th>.*<td>值2<\/td>.*<\/table>/s);
  assert.match(html, /href="#user-content-fn-1"/);
  assert.match(html, /id="user-content-fn-1"/);
  assert.match(html, /href="#user-content-fnref-1"/);
  assert.match(html, /href="#user-content-fn-%E8%AF%B4%E6%98%8E"/i);
  assert.match(html, /href="#user-content-fnref-%E8%AF%B4%E6%98%8E"/i);
  assert.match(html, /<pre><code class="language-ts">const streaming = true;\n?<\/code><\/pre>/);
  assert.doesNotMatch(html, /<script>/i);
  assert.match(html, /&lt;script&gt;alert\(&quot;xss&quot;\)&lt;\/script&gt;/);
});

test('Markdown link classification & file path parsing support file://, absolute/relative paths, CJK decoding, mailto:, and strictly block XSS', () => {
  // 1. file:// URLs (with #L range, :line:col, localhost, CJK/spaces, and encoded #)
  assert.equal(classifyMdHref('file:///Users/orbit/now.md'), 'file');
  assert.equal(classifyMdHref('file:///Users/orbit/now.md#L105-L126'), 'file');
  assert.equal(classifyMdHref('file:///Users/orbit/now.md:105:12'), 'file');
  assert.equal(classifyMdHref('file://localhost/Users/orbit/now.md#L7'), 'file');
  assert.deepEqual(parseMdFileHref('file:///Users/orbit/now.md#L105-L126'), {
    path: '/Users/orbit/now.md',
    line: 105,
    endLine: 126,
    rawHref: 'file:///Users/orbit/now.md#L105-L126',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('file:///Users/orbit/now.md:105:12'), {
    path: '/Users/orbit/now.md',
    line: 105,
    column: 12,
    rawHref: 'file:///Users/orbit/now.md:105:12',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('file:///Users/orbit/%E6%96%87%E6%A1%A3/my%20notes.md#L8'), {
    path: '/Users/orbit/文档/my notes.md',
    line: 8,
    rawHref: 'file:///Users/orbit/%E6%96%87%E6%A1%A3/my%20notes.md#L8',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('file:///Users/orbit/c%23.md#L4'), {
    path: '/Users/orbit/c#.md',
    line: 4,
    rawHref: 'file:///Users/orbit/c%23.md#L4',
    isRelative: false,
  });

  // 2. Absolute POSIX & ~/ home-relative paths
  assert.equal(classifyMdHref('/home/orbit/repo/main.go:42'), 'file');
  assert.equal(classifyMdHref('~/notes/now.md#L12'), 'file');
  assert.deepEqual(parseMdFileHref('/home/orbit/repo/main.go:42'), {
    path: '/home/orbit/repo/main.go',
    line: 42,
    rawHref: '/home/orbit/repo/main.go:42',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('~/notes/now.md#L12'), {
    path: '~/notes/now.md',
    line: 12,
    rawHref: '~/notes/now.md#L12',
    isRelative: false,
  });

  // 3. Relative paths with and without baseDir normalization
  assert.equal(classifyMdHref('web/src/App.tsx'), 'file');
  assert.equal(classifyMdHref('web/src/App.tsx#L10-L20'), 'file');
  assert.equal(classifyMdHref('./foo.go#L12'), 'file');
  assert.equal(classifyMdHref('docs/README.md'), 'file');
  assert.equal(classifyMdHref('Segments.tsx'), 'file');
  assert.equal(classifyMdHref('now.md:105'), 'file');
  assert.equal(classifyMdHref('ux_polish.test.ts:105'), 'file');
  assert.equal(classifyMdHref('.env.local:5'), 'file');
  assert.deepEqual(parseMdFileHref('ux_polish.test.ts:105', '/home/orbit/repo/web/tests'), {
    path: '/home/orbit/repo/web/tests/ux_polish.test.ts',
    line: 105,
    rawHref: 'ux_polish.test.ts:105',
    isRelative: false,
  });

  assert.deepEqual(parseMdFileHref('web/src/App.tsx#L10-L20'), {
    path: 'web/src/App.tsx',
    line: 10,
    endLine: 20,
    rawHref: 'web/src/App.tsx#L10-L20',
    isRelative: true,
  });
  assert.deepEqual(parseMdFileHref('web/src/App.tsx#L10-L20', '/home/orbit/repo/'), {
    path: '/home/orbit/repo/web/src/App.tsx',
    line: 10,
    endLine: 20,
    rawHref: 'web/src/App.tsx#L10-L20',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('./foo.go#L12', '/home/orbit/repo'), {
    path: '/home/orbit/repo/foo.go',
    line: 12,
    rawHref: './foo.go#L12',
    isRelative: false,
  });
  assert.deepEqual(parseMdFileHref('../docs/README.md#overview', '/home/orbit/repo/web'), {
    path: '/home/orbit/repo/docs/README.md',
    rawHref: '../docs/README.md#overview',
    isRelative: false,
  });

  // 4. mailto: external links (including percent-decoded header injection & control-char checks)
  assert.equal(classifyMdHref('mailto:user@example.com'), 'external');
  assert.equal(classifyMdHref('mailto:user@example.com?subject=Orbit'), 'external');
  assert.equal(classifyMdHref('mailto:user@example.com?subject=Orbit%20Report&body=Line%201%0D%0ALine%202'), 'external');
  assert.equal(classifyMdHref('mailto:user@example.com?body=Hello%0AWorld'), 'external');
  assert.equal(classifyMdHref('mailto:'), 'unsafe');
  assert.equal(classifyMdHref('mailto:javascript:alert(1)'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user%0a@example.com'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user%00@example.com'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user@example.com?subject=Hi%0d%0aBcc:evil@example.com'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user@example.com?cc=a@example.com%0ab@example.com'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user@example.com?bcc=a@example.com%00'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user@example.com?sub%0aject=hi'), 'unsafe');
  assert.equal(classifyMdHref('mailto:user@example.com?body=Null%00Byte'), 'unsafe');
  assert.equal(parseMdFileHref('mailto:user@example.com'), null);
  assert.equal(parseMdFileHref('https://example.com/docs'), null);

  // 5. Strict XSS & unknown-scheme blocking
  for (const bad of [
    'javascript:alert(1)',
    'JAVASCRIPT:alert(1)',
    'java\tscript:alert(1)',
    'vbscript:msgbox(1)',
    'data:text/html,<script>alert(1)</script>',
    'blob:https://example.com/123',
    'ftp://example.com/file.txt',
    'tel:123456',
    'javascript:123',
    '//evil.example/payload.js',
    'file://evil.example/share/secret.txt',
    'file://',
    'file:///',
    'file:///tmp/bad%00.txt',
    'file:///tmp/bad%0a.txt',
  ]) {
    assert.equal(classifyMdHref(bad), 'unsafe', `expected ${JSON.stringify(bad)} to be unsafe`);
    assert.equal(parseMdFileHref(bad), null, `expected parseMdFileHref(${JSON.stringify(bad)}) to be null`);
    assert.equal(safeMdUrlTransform(bad, 'href'), '', `expected safeMdUrlTransform(${JSON.stringify(bad)}, 'href') to be empty`);
  }

  // 6. safeMdUrlTransform allows safe hrefs (file://, paths, mailto:) while restricting src strictly to https?://
  assert.equal(safeMdUrlTransform('file:///Users/orbit/now.md#L105-L126', 'href'), 'file:///Users/orbit/now.md#L105-L126');
  assert.equal(safeMdUrlTransform('web/src/App.tsx#L10-L20', 'href'), 'web/src/App.tsx#L10-L20');
  assert.equal(safeMdUrlTransform('mailto:user@example.com', 'href'), 'mailto:user@example.com');
  assert.equal(safeMdUrlTransform('https://example.com/pic.png', 'src'), 'https://example.com/pic.png');
  assert.equal(safeMdUrlTransform('file:///etc/passwd', 'src'), '');
  assert.equal(safeMdUrlTransform('mailto:user@example.com', 'src'), '');
  assert.equal(safeMdUrlTransform('web/src/pic.png', 'src'), '');
  assert.equal(safeMdUrlTransform('data:image/svg+xml,<svg/>', 'src'), '');

  // 7. End-to-end react-markdown output preserves file://, relative paths, mailto: and strips javascript:
  const mdLinks = [
    '[now.md](file:///Users/orbit/now.md#L105-L126)',
    '[`Md.tsx`](web/src/components/Md.tsx#L12)',
    '[Email](mailto:user@example.com)',
    '[XSS](javascript:alert(1))',
    '![Blocked](file:///etc/passwd)',
  ].join(' · ');
  const html = renderToStaticMarkup(
    React.createElement(
      Markdown,
      {
        remarkPlugins: [remarkGfm],
        urlTransform: safeMdUrlTransform,
        components: {
          img({ src, alt }) {
            return src ? React.createElement('img', { src, alt }) : null;
          },
        },
      },
      mdLinks,
    ),
  );
  assert.match(html, /href="file:\/\/\/Users\/orbit\/now\.md#L105-L126"/);
  assert.match(html, /href="web\/src\/components\/Md\.tsx#L12".*<code>Md\.tsx<\/code>/);
  assert.match(html, /href="mailto:user@example\.com"/);
  assert.doesNotMatch(html, /javascript:/i);
  assert.doesNotMatch(html, /src="file:/i);
});

test('file links classify preview defaults and attach workspace root + remoteAuthority', () => {
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/docs/spec.md'), true);
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/shot.png'), true);
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/src/main.ts'), false);
  assert.equal(classifyFilePreviewKind('/home/orbit/repo/Makefile'), 'code');

  assert.equal(
    resolveWorkspaceRootForFile({
      filePath: '/home/orbit/repo/packages/web/App.tsx',
      projectRoots: ['/home/orbit/repo', '/home/orbit/repo/packages/web'],
    }),
    '/home/orbit/repo/packages/web',
  );

  const sshJump = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/repo/src/app.ts',
    line: 12,
    column: 4,
    workspaceRoot: '/home/orbit/repo',
    machineId: 'aux-node',
    localMachineId: 'hub-node',
    machines: [],
    recommendedSshHost: 'aux-node',
  });
  assert.equal(sshJump?.mode, 'ssh');
  assert.equal(sshJump?.remoteAuthority, 'ssh-remote+aux-node');
  assert.equal(sshJump?.workspaceRoot, '/home/orbit/repo');
  assert.equal(sshJump?.column, 4);
});

test('elicitation pairs user_note, validates required/other fields, and summarizes answers', () => {
  const payload = {
    message: 'Codex needs your input to continue.',
    fields: [
      {
        name: 'q1',
        type: 'string',
        title: 'Choose target',
        required: true,
        options: [
          { value: 'opt_a', label: 'Option A' },
          { value: CODEX_OTHER_OPTION_VALUE, label: CODEX_OTHER_OPTION_VALUE },
        ],
      },
      {
        name: 'q1_note',
        type: 'string',
        title: 'Note',
        required: false,
        codexMeta: { role: 'user_note', questionId: 'q1' },
      },
    ],
  };
  const parsed = parseElicitationPayload(payload);
  assert.equal(parsed.questions.length, 1);
  assert.equal(parsed.questions[0].noteField?.name, 'q1_note');

  const draft = createInitialElicitationDraft(parsed.questions);
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, false);

  draft.values.q1 = CODEX_OTHER_OPTION_VALUE;
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, false);

  draft.values.q1_note = 'Custom path';
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, true);
  assert.deepEqual(buildElicitationContent(parsed.questions, draft), {
    q1: CODEX_OTHER_OPTION_VALUE,
    q1_note: 'Custom path',
  });

  const summary = summarizeElicitationAnswer({
    approvalId: 'apr_1',
    projectId: 'p1',
    taskId: 't1',
    attemptId: 'a1',
    kind: 'acp_elicitation',
    actionName: 'Choose target',
    targetEnv: 'hub-node:session',
    inputSha: 'sha',
    payload,
    payloadSha256: 'psha',
    options: [],
    requestedBy: 'agent',
    state: 'consumed_allowed',
    elicitation: { action: 'accept', content: { q1: CODEX_OTHER_OPTION_VALUE, q1_note: 'Custom path' } },
    expiresAt: 1,
    createdAt: 1,
  });
  assert.equal(summary.statusLabel, '已回答');
  assert.equal(summary.summary, 'Custom path');
});
