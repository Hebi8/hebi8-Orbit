import type { OrbitPhase } from '../lib/orbit';
import { parseHash, paths, pipelineViews } from '../lib/router';
import type { ReviewState } from '../store/useWorkbenchStore';
import { artifactId } from './media';
import { deliveryId, lateDeliveryId, mainId } from './timelines';

export const routes = [
  ['总览', paths.home()],
  ['主会话', paths.session(mainId)],
  ['主+子分屏', paths.session(mainId, undefined, 'cache')],
  ['普通目录', paths.session('field')],
  ['Source Review', paths.session(mainId) + '?review=code'],
  ['Artifacts', paths.artifacts()],
  ...pipelineViews.map(([view, label]) => ['管道 · ' + label, paths.pipelines(view)] as const),
  ['已归档', paths.archived()],
  ['Hebi8', paths.hebi8()],
  ['新建', paths.newThread('project', 'orbit')],
  ['设置', paths.settings()],
  ['项目设置', paths.project('orbit', 'settings')],
] as const;

export function previewReview(hash: string): ReviewState | null {
  const route = parseHash(hash);
  if (route.name !== 'session' || route.taskId !== mainId) return null;
  const kind = new URLSearchParams(hash.split('?')[1]).get('review');
  if (kind === 'code') return { tab: 'code', taskId: mainId, deliveryId };
  if (kind === 'late') return { tab: 'code', taskId: mainId, deliveryId: lateDeliveryId };
  if (kind === 'html' || kind === 'doc') {
    return { tab: 'art', taskId: mainId, deliveryId, artifactId: artifactId(kind === 'html' ? 1 : 2) };
  }
  return null;
}

export function previewPhase(search: string): OrbitPhase {
  const phase = new URLSearchParams(search).get('phase');
  return phase === 'umbra' || phase === 'coasting' ? phase : 'in-orbit';
}
