import type { BoardMemberCursor } from '../generated/protocol';

export interface InlineRefTrigger {
  kind: 'at' | 'slash-ref';
  start: number;
  end: number;
  query: string;
}

export type BoardMentionParseResult =
  | { kind: 'match'; target: string; body: string }
  | { kind: 'error'; error: string }
  | null;

/**
 * Detects an active inline conversation reference trigger ending at `caret`:
 * - `/ref <query>` (after start-of-input or whitespace)
 * - `@<query>` (after start-of-input or whitespace; ignores emails like `user@example.com`)
 */
export function detectInlineRefTrigger(text: string, caret: number): InlineRefTrigger | null {
  const clamped = Math.max(0, Math.min(caret, text.length));
  const before = text.slice(0, clamped);

  const slashRef = /(?:^|\s)(\/ref[ \t]+([^\n]*))$/.exec(before);
  if (slashRef) {
    const token = slashRef[1];
    const query = (slashRef[2] ?? '').trim();
    return { kind: 'slash-ref', start: clamped - token.length, end: clamped, query };
  }

  const atMatch = /(?:^|\s)(@([^\s@\n]*))$/.exec(before);
  if (atMatch) {
    const token = atMatch[1];
    const query = atMatch[2] ?? '';
    return { kind: 'at', start: clamped - token.length, end: clamped, query };
  }

  return null;
}

/**
 * Removes the matched `@<query>` or `/ref <query>` token cleanly without leaving doubled spaces.
 */
export function stripInlineRefToken(
  text: string,
  start: number,
  end: number,
): { text: string; caret: number } {
  let left = text.slice(0, start);
  let right = text.slice(end);
  if (left.endsWith(' ') && right.startsWith(' ')) {
    right = right.slice(1);
  } else if (left === '' && right.startsWith(' ')) {
    right = right.slice(1);
  } else if (right === '' && left.endsWith(' ') && !left.endsWith('\n')) {
    left = left.slice(0, -1);
  }
  return { text: left + right, caret: left.length };
}

/**
 * Replaces an `@<query>` token with `@<token> ` for board member mentions.
 */
export function replaceInlineMemberMention(
  text: string,
  start: number,
  end: number,
  memberToken: string,
): { text: string; caret: number } {
  const left = text.slice(0, start);
  let right = text.slice(end);
  if (right.startsWith(' ')) right = right.slice(1);
  const inserted = `@${memberToken} `;
  return { text: left + inserted + right, caret: left.length + inserted.length };
}

/**
 * Picks an unambiguous single-token mention identifier for a board member: falls back to
 * `workerTaskId` whenever `memberName` contains whitespace or collides with another member.
 */
export function memberMentionToken(
  member: BoardMemberCursor,
  members: readonly BoardMemberCursor[],
): string {
  const name = member.memberName.trim();
  const workerId = (member.workerTaskId || '').trim();
  const ambiguousOrSpaced =
    !name ||
    /\s/.test(name) ||
    members.filter((m) => m.memberName.trim().toLowerCase() === name.toLowerCase()).length > 1;
  return (ambiguousOrSpaced && workerId) || name || workerId;
}

/**
 * Resolves a leading `@<token> <body>` against active board members (`workerTaskId` or single-token
 * `memberName`). Unrecognized `@...` tokens (such as `@types/react`) return `null` so normal prompts
 * pass through unchanged.
 */
export function parseBoardMention(
  text: string,
  members: readonly BoardMemberCursor[],
): BoardMentionParseResult {
  const trimmed = text.trim();
  if (!trimmed.startsWith('@') || members.length === 0) return null;
  const m = /^@(\S+)(?:\s+([\s\S]*))?$/.exec(trimmed);
  if (!m) return null;
  const rawToken = m[1];
  const tokenLower = rawToken.toLowerCase();
  const body = (m[2] ?? '').trim();

  const matched = new Map<string, string>();
  for (const item of members) {
    const workerId = (item.workerTaskId || '').trim();
    const name = item.memberName.trim();
    const hit =
      (workerId && workerId.toLowerCase() === tokenLower) ||
      (name && !/\s/.test(name) && name.toLowerCase() === tokenLower);
    if (hit) {
      const key = workerId ? `child:${workerId}` : `native:${name.toLowerCase()}`;
      matched.set(key, workerId || name);
    }
  }

  if (matched.size === 0) return null;
  if (matched.size > 1) {
    return { kind: 'error', error: `存在多个同名协作成员「${rawToken}」，请使用 @taskId 精确指定` };
  }
  if (!body) {
    return { kind: 'error', error: `请在 @${rawToken} 后输入要发给协作成员的正文` };
  }
  return { kind: 'match', target: [...matched.values()][0], body };
}
