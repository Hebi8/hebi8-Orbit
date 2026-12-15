import type { BlobManifestItem } from '../generated/protocol';

const traces = Array.from({ length: 18 }, (_, i) =>
  `<path d="M-50 ${220 + i * 6} Q180 ${130 + i * 9} 440 ${204 + i * 4} T970 ${138 + i * 6}" />`).join('');
const stars = Array.from({ length: 64 }, (_, i) =>
  `<circle cx="${(i * 197 + 12) % 906}" cy="${(i * i * 41) % 192}" r="${i % 7 ? '.8' : '1.6'}"/>`).join('');

const image = `<svg xmlns="http://www.w3.org/2000/svg" width="912" height="312" viewBox="0 0 912 312">
<defs>
  <linearGradient id="sky" x2="1" y2="1"><stop stop-color="#131e2d"/><stop offset="1" stop-color="#304057"/></linearGradient>
  <linearGradient id="ice" x2=".45" y2="1"><stop stop-color="#edf3fb"/><stop offset="1" stop-color="#a8bdce"/></linearGradient>
</defs>
<rect width="912" height="312" fill="url(#sky)"/>
<g fill="#bfd2e3" opacity=".58">${stars}</g>
<circle cx="640" cy="147" r="95" fill="url(#ice)"/>
<g stroke="#c6d6e5" fill="none" stroke-opacity=".35"><circle cx="640" cy="147" r="114"/>
<ellipse cx="640" cy="147" rx="252" ry="61" transform="rotate(-16 640 147)"/></g>
<path d="M0 217 98 197 187 210 309 182 471 214 604 172 693 185 803 138 912 156V312H0" fill="#19273a"/>
<path d="M0 238 154 216 280 230 440 212 589 236 748 191 829 208 912 194V312H0" fill="#101925"/>
<g stroke="#8ba8c7" stroke-width=".8" opacity=".46" fill="none">${traces}</g>
<circle cx="782" cy="57" r="5" fill="#d9876c"/>
<g fill="#dde7f1"><text x="44" y="58" font-family="monospace" font-size="12" letter-spacing="3">ORBIT   /   FIELD STUDY  01</text>
<text x="42" y="125" font-family="Georgia, serif" font-size="56">Lunar Drift</text>
<text x="45" y="158" font-family="monospace" font-size="13" letter-spacing="2">ALBEDO   ·   UMBRA   ·   CORONA</text></g></svg>`;

const board = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>Lunar Drift</title>
<style>
*{box-sizing:border-box}body{margin:0;padding:4vw;color:#26364b;background:#f5f7fa;font:14px/1.6 system-ui}
header,footer{display:flex;justify-content:space-between;align-items:center;font:11px monospace;letter-spacing:2px}
h1{font:normal clamp(26px,5.4vw,82px)/1.1 Georgia,serif;margin:6vw 0 2vw}
svg{display:block;width:100%;height:auto}section{display:flex;gap:2vw;margin:3vw 0 5vw}
figure{margin:0;flex:1;font:11px monospace}i{display:block;height:8vh;margin-bottom:10px;background:var(--ink)}
footer{color:#60738c;border-top:1px solid #d6deea;padding-top:16px}
</style><header><span>ORBIT&nbsp; / &nbsp;STUDIO</span><span>01 — 04</span></header>
<h1>Light on the far side.</h1><p>月影、潮汐和极细的轨道线</p>${image}
<section>${['#10141C', '#88A4C3', '#CF7D66', '#8EC2B4'].map((ink) =>
  `<figure><i style="--ink:${ink}"></i>${ink}</figure>`).join('')}</section>
<footer><span>LUNAR DRIFT</span><span>FIELD NOTES</span></footer></html>`;

const notes = `# 移动中的工作台

从书桌走到列车上，当前段落、批注和图片都留在原处。网络恢复时，只补上刚刚错过的消息。

![lunar-swatches.png](/api/v1/blobs/d8f21d27972a65216ca3fae4d90df4f0b7f6c16bb3bf58cde41df20c8c1071a0)

## 观察记录

| 场景 | 页面表现 | 验收方法 |
| --- | --- | --- |
| 切换网络 | 刻度环变为虚线 | 检查已读位置和图片 |
| 再次打开文档 | 从本机读取 | 断网后切换到上一份文档 |
| 进入静默时段 | 输入区合上 | 确认草稿恢复后仍可编辑 |

## 下一轮

- [x] 在分屏里校对两侧的输入基线
- [x] 从行内图打开原尺寸预览
- [ ] 带到自然光下再看一次浅色主题

> 标记状态的颜色只出现在需要注意的位置。`;

// Generated 512 × 96 indexed PNG with the eight lunar palette swatches.
const swatches = Uint8Array.from(atob('iVBORw0KGgoAAAANSUhEUgAAAgAAAABgCAMAAABczTq7AAAAGFBMVEUWHSk1RWJseY6IpMOuuszn7fbPfWaOwrSvdYc0AAABFElEQVR42u3SQQGAMBDAsBsM5t8xIvok0ZCZaEVXdEc7eqI3OtEIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAACCCCAAAIIIIAAAggggAAC/CPAB33foB+L7B0BAAAAAElFTkSuQmCC'), (c) => c.charCodeAt(0));

export const media = [
  { path: 'lunar-drift.svg', sha256: '07d71bdc7495d9fb0be3cdf6178a7e26c6bce8021fab4db92a9bf47a02c38e73', content: new Blob([image], { type: 'image/svg+xml' }) },
  { path: 'lunar-study.html', sha256: 'c4744b5bb590cff75c12ee63e421bd76317f1e7b93f7236bab2029f5e4e00e32', content: new Blob([board], { type: 'text/html' }) },
  { path: 'roaming-notes.md', sha256: 'd8b6d61a4b90cc93340e2d544ea62718c75effdfdc54c78d063771900fb06d6c', content: new Blob([notes], { type: 'text/markdown' }) },
  { path: 'lunar-swatches.png', sha256: 'd8f21d27972a65216ca3fae4d90df4f0b7f6c16bb3bf58cde41df20c8c1071a0', content: new Blob([swatches], { type: 'image/png' }) },
  { path: 'studies/palette-notes.md', sha256: '00517d1ad997526de037ad7cf461ce3fae6aa2fef756fd546ee6bbe2ec9a6740', content: new Blob(['# 晨昏色板\n\n低潮时的海面偏灰蓝，日出后保留一点暖色作为标记。'], { type: 'text/markdown' }) },
];

export const blobs: BlobManifestItem[] = media.map(({ path, sha256, content }) => ({ path, sha256, size: content.size }));
export const artifactId = (i: number) => `blob:${blobs[i].sha256}:${blobs[i].path}`;
