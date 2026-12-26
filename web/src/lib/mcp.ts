import type { MachineMCPServerView, MachineView } from '../generated/protocol';

const VALID_MCP_NAME_RE = /^[A-Za-z0-9._-]+$/;
const RESERVED_ORBIT_HEX_RE = /^orbit[0-9a-f]{8}$/;

export const MAX_IMPORT_MCP_JSON_BYTES = 64 * 1024;

export function isReservedMCPName(name: string): boolean {
  const s = name.trim().toLowerCase();
  if (!s) return false;
  return s === 'orbit' || RESERVED_ORBIT_HEX_RE.test(s);
}

export function isValidMCPName(name: string): boolean {
  return VALID_MCP_NAME_RE.test(name) && !isReservedMCPName(name);
}

export function isValidMCPHttpUrl(raw?: string | null): boolean {
  const s = (raw ?? '').trim();
  if (!s) return false;
  try {
    const parsed = new URL(s);
    return (parsed.protocol === 'http:' || parsed.protocol === 'https:') && Boolean(parsed.hostname.trim());
  } catch {
    return false;
  }
}

export function parseMCPArgsInput(input: string): string[] {
  const args: string[] = [];
  let cur = '';
  let quote: '"' | "'" | null = null;
  let hasToken = false;

  for (let i = 0; i < input.length; i += 1) {
    const ch = input[i];
    if (quote) {
      if (ch === '\\' && quote === '"' && i + 1 < input.length) {
        cur += input[i + 1];
        i += 1;
      } else if (ch === quote) {
        quote = null;
      } else {
        cur += ch;
      }
      hasToken = true;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      hasToken = true;
      continue;
    }
    if (ch === '\\' && i + 1 < input.length) {
      cur += input[i + 1];
      i += 1;
      hasToken = true;
      continue;
    }
    if (/\s/.test(ch)) {
      if (hasToken) {
        args.push(cur);
        cur = '';
        hasToken = false;
      }
      continue;
    }
    cur += ch;
    hasToken = true;
  }
  if (hasToken) args.push(cur);
  return args;
}

export function formatMCPArgsInput(args?: readonly string[] | null): string {
  if (!args || args.length === 0) return '';
  return args
    .map((arg) => {
      if (arg === '') return '""';
      if (/[\s"'\\]/.test(arg)) {
        return `"${arg.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`;
      }
      return arg;
    })
    .join(' ');
}

export function summarizeMCPServer(srv: Pick<MachineMCPServerView, 'type' | 'command' | 'args' | 'url'>): string {
  if (srv.type === 'stdio') {
    const parts = [srv.command ?? '', ...(srv.args ?? [])].filter(Boolean);
    return parts.join(' ');
  }
  return srv.url ?? '';
}

export function normalizeMCPNames(names?: readonly string[] | null): string[] {
  if (!names || names.length === 0) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of names) {
    if (typeof raw !== 'string') continue;
    const name = raw.trim();
    if (!name || !isValidMCPName(name) || seen.has(name)) continue;
    seen.add(name);
    out.push(name);
  }
  out.sort();
  return out;
}

export function parseMCPNamesCSV(raw?: string | null): string[] {
  if (!raw || !raw.trim()) return [];
  return normalizeMCPNames(raw.split(','));
}

export function formatMCPNamesCSV(names?: readonly string[] | null): string {
  return normalizeMCPNames(names).join(',');
}

export function toggleMCPName(current: readonly string[], name: string): string[] {
  const norm = normalizeMCPNames(current);
  const clean = name.trim();
  if (!clean || !isValidMCPName(clean)) return norm;
  if (norm.includes(clean)) {
    return norm.filter((item) => item !== clean);
  }
  return normalizeMCPNames([...norm, clean]);
}

export function resolveMachineAvailableMCPs(
  machines?: readonly MachineView[],
  machineId?: string,
): string[] {
  if (!machines || machines.length === 0) return [];
  if (machineId) {
    const exact = machines.find((m) => m.machineId === machineId);
    return normalizeMCPNames(exact?.availableMcps);
  }
  const fallback =
    machines.find((m) => m.transportMode !== 'ssh_outbound' && m.status === 'online') ??
    machines.find((m) => m.transportMode !== 'ssh_outbound');
  return normalizeMCPNames(fallback?.availableMcps);
}
