import { useMemo, useState } from 'react';
import { FileSpreadsheet, FileText, LayoutTemplate, MessageSquare, Paperclip, Presentation, Search } from 'lucide-react';
import type { GlobalArtifactView, ProjectView } from '../generated/protocol';
import { ChoiceMenu } from '../components/ChoiceMenu';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import { PageHeader } from '../components/PageHeader';
import { useGlobalArtifacts } from '../hooks/queries';
import { artifactFilterLabel, artifactShortLabel, isVirtualProject, relTime } from '../lib/format';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

const FILTER_KINDS = ['all', 'design', 'markdown', 'pptx', 'docx', 'spreadsheet', 'file'] as const;

export function ArtifactKindIcon({ kind, size = 14 }: { kind: string; size?: number }) {
  switch (kind) {
    case 'design':
      return <LayoutTemplate size={size} strokeWidth={1.6} />;
    case 'pptx':
      return <Presentation size={size} strokeWidth={1.6} />;
    case 'spreadsheet':
      return <FileSpreadsheet size={size} strokeWidth={1.6} />;
    case 'markdown':
    case 'docx':
      return <FileText size={size} strokeWidth={1.6} />;
    default:
      return <Paperclip size={size} strokeWidth={1.6} />;
  }
}

export function ArtifactsPage({ projects }: { projects: ProjectView[] }) {
  const q = useGlobalArtifacts(true);
  const openReview = useWorkbenchStore((s) => s.openReview);
  const [filter, setFilter] = useState<string>('all');
  const [projectId, setProjectId] = useState('');
  const [search, setSearch] = useState('');
  const needle = search.trim().toLowerCase();

  const items = useMemo(() => q.data ?? [], [q.data]);
  const presentKinds = useMemo(() => {
    const set = new Set(items.map((a) => a.kind));
    return FILTER_KINDS.filter((k) => k === 'all' || set.has(k));
  }, [items]);

  const projectOptions = useMemo(() => {
    const names = new Map(projects.filter((p) => !p.archived && !isVirtualProject(p.projectId))
      .map((p) => [p.projectId, p.displayName]));
    for (const item of items) {
      if (!names.has(item.projectId)) names.set(item.projectId, item.projectName || item.projectId);
    }
    return [{ id: '', label: '全部项目' }, ...Array.from(names, ([id, label]) => ({ id, label }))];
  }, [projects, items]);
  const visible = useMemo(
    () => items.filter((a) =>
      (!projectId || a.projectId === projectId) && (filter === 'all' || a.kind === filter) &&
      (!needle || a.title.toLowerCase().includes(needle) || a.locator.toLowerCase().includes(needle))),
    [items, filter, projectId, needle],
  );

  const openItem = (a: GlobalArtifactView) => {
    openReview('art', a.taskId, a.deliveryId, a.artifactId);
  };

  return (
    <main className="main">
      <PageHeader>
        <h1 className="ttl">Artifacts</h1>
      </PageHeader>
      <div className="page-scroll">
        <div className="page art-page">
          <div className="arch-toolbar art-toolbar">
            <ChoiceMenu
              label="按项目筛选"
              icon={<WorkbenchIcon name="Folder" size={12.5} className="muted" />}
              options={projectOptions}
              value={projectId}
              onChange={setProjectId}
            />
            <div className="arch-search-wrap">
              <Search size={13} strokeWidth={1.6} className="faint" />
              <input
                type="search"
                className="arch-search-in"
                placeholder="搜索标题或路径"
                aria-label="搜索标题或路径"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
              />
            </div>
          </div>
          {presentKinds.length > 1 && (
            <div className="art-filters" role="tablist" aria-label="类型筛选">
              {presentKinds.map((k) => (
                <button
                  key={k}
                  type="button"
                  role="tab"
                  aria-selected={filter === k}
                  className={`art-filter-btn ${filter === k ? 'active' : ''}`}
                  onClick={() => setFilter(k)}
                >
                  {artifactFilterLabel(k)}
                </button>
              ))}
            </div>
          )}

          {q.isLoading ? (
            <div className="empty">载入 Artifacts…</div>
          ) : items.length === 0 ? (
            <div className="quiet-alone">还没有归档的 Artifacts</div>
          ) : visible.length === 0 ? (
            <div className="quiet-alone">
              没有匹配的 Artifacts
              <button type="button" className="btn ghost sm" onClick={() => {
                setProjectId('');
                setSearch('');
                setFilter('all');
              }}>清除筛选</button>
            </div>
          ) : (
            <div className="art-lib-list">
              {visible.map((a) => (
                <button
                  type="button"
                  key={a.artifactId}
                  className="dlv-card"
                  onClick={() => openItem(a)}
                  title={`${a.title} · ${a.locator}`}
                >
                  <span className="dlv-ico">
                    <ArtifactKindIcon kind={a.kind} size={14} />
                  </span>
                  <div className="dlv-info">
                    <div className="dlv-title">{a.title}</div>
                    <div className="dlv-meta">
                      {a.projectName} · {a.taskTitle} · {relTime(a.updatedAt)}
                    </div>
                  </div>
                  {a.openAnnotations > 0 ? (
                    <span className="comment-count-badge">
                      <MessageSquare size={11} strokeWidth={1.7} />
                      {a.openAnnotations}
                    </span>
                  ) : (
                    <span className="dlv-kind-tag">{artifactShortLabel(a.kind)}</span>
                  )}
                </button>
              ))}
            </div>
          )}
        </div>
      </div>
    </main>
  );
}
