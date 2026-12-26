export interface InlineRefTrigger {
  kind: 'at' | 'slash-ref';
  start: number;
  end: number;
  query: string;
}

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
