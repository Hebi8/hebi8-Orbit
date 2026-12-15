import type { TaskSourceKind } from '../generated/protocol';

export type WritableSourceKind = Exclude<TaskSourceKind, 'nmem'>;

export const sourceKinds = [
  { id: 'link', label: '链接', placeholder: 'https://…' },
  { id: 'file', label: '文件', placeholder: '目录内相对路径' },
  { id: 'h8s', label: 'h8s 决策', placeholder: 'note://… 或决策 ID' },
  { id: 'h8c', label: 'h8c 原片', placeholder: 'h8c://节点/会话#id消息号' },
] as const;

export function sourcePlaceholder(kind: WritableSourceKind) {
  return sourceKinds.find((option) => option.id === kind)!.placeholder;
}

export function validTaskSource(kind: TaskSourceKind, raw: string) {
  const ref = raw.trim();
  switch (kind) {
    case 'file':
    case 'link':
      return !!ref;
    case 'h8s':
      return /^(?:note:\/\/)?[^\s/?#]+$/.test(ref);
    case 'h8c':
      return /^h8c:\/\/[^\s/?#]+\/[^\s/?#]+#id[0-9]+$/.test(ref);
    default:
      return false;
  }
}
