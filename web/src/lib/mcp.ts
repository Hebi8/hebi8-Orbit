import type { MachineView } from '../generated/protocol';

const VALID_MCP_NAME_RE = /^[A-Za-z0-9._-]+$/;
const RESERVED_ORBIT_HEX_RE = /^orbit[0-9a-f]{8}$/;

export function isReservedMCPName(name: string): boolean {
  const s = name.trim().toLowerCase();
  if (!s) return false;
  return s === 'orbit' || RESERVED_ORBIT_HEX_RE.test(s);
}

export function isValidMCPName(name: string): boolean {
  return VALID_MCP_NAME_RE.test(name) && !isReservedMCPName(name);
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
