const STARTER = "I'm thinking through how to approach this.";

function stripStarter(raw: string): string {
  const text = raw.trim();
  const lower = text.toLowerCase();
  if (STARTER.toLowerCase().startsWith(lower)) return '';
  if (lower.startsWith(STARTER.toLowerCase())) return text.slice(STARTER.length).trim();
  return text;
}

/** Split ACP chunks at blank lines, suppressing both complete and partial agy starters. */
export function thoughtParagraphs(raw: string): string[] {
  return raw.split(/\r?\n(?:[ \t]*\r?\n)+/).map(stripStarter).filter(Boolean);
}

function cleanLine(raw: string): string {
  return raw.trim()
    .replace(/^(?:#{1,6}\s*|>\s*|[-*+]\s+|\d+[.)]\s+)/, '')
    .replace(/!?\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/\*\*|__|~~|`/g, '')
    .replace(/(?<!\w)[*_](?=\S)|(?<=\S)[*_](?!\w)/g, '')
    .trim();
}

/** Return clean visible prose; skip incomplete heading fragments during streaming. */
export function validThoughtParagraph(raw: string): string | null {
  const text = stripStarter(raw).replace(/<!--[\s\S]*?(?:-->|$)/g, '').trim();
  if (!text) return null;
  const lines = text.split(/\r?\n/).filter((line) => {
    const trimmed = line.trim();
    if (!trimmed || /^#{1,6}\s*$/.test(trimmed)) return false;
    if (/^\*\*[^\n]*$/.test(trimmed) && (trimmed.match(/\*\*/g)?.length ?? 0) % 2 === 1) return false;
    return true;
  }).map(cleanLine).filter(Boolean);
  return lines.length ? lines.join('\n') : null;
}

export function latestThoughtParagraph(raw: string): string | null {
  const paragraphs = thoughtParagraphs(raw);
  for (let i = paragraphs.length - 1; i >= 0; i--) {
    const valid = validThoughtParagraph(paragraphs[i]);
    if (valid) return valid;
  }
  return null;
}

export function thoughtExcerpt(raw: string): string {
  return raw.split(/\r?\n/).map(cleanLine).find(Boolean) ?? '';
}
