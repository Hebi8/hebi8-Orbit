import type { ScheduleInput } from '../../lib/bus';

const fields = [
  { min: 0, max: 59 }, { min: 0, max: 23 }, { min: 1, max: 31 },
  { min: 1, max: 12, names: 'JAN FEB MAR APR MAY JUN JUL AUG SEP OCT NOV DEC'.split(' ') },
  { min: 0, max: 7, names: 'SUN MON TUE WED THU FRI SAT'.split(' ') },
];

// Match busd's numeric/name atoms, ranges, lists and steps. The Hub supplies the next run.
export function parseCron(expr: string) {
  const parts = expr.trim().toUpperCase().split(/\s+/);
  if (parts.length !== 5) throw new Error('Cron 表达式需包含分、时、日、月、周五段');
  return fields.map(({ min, max, names }, index) => {
    const values = new Set<number>();
    const atom = (value: string) => {
      if (/^\d+$/.test(value)) return Number(value);
      const n = names?.indexOf(value) ?? -1;
      return n < 0 ? NaN : n + min;
    };
    for (const token of parts[index].split(',')) {
      const match = /^(\*|[A-Z0-9]+(?:-[A-Z0-9]+)?)(?:\/(\d+))?$/.exec(token);
      const [a, b] = (match?.[1] ?? '').split('-');
      const step = Number(match?.[2] ?? 1);
      const first = a === '*' ? min : atom(a);
      const last = b ? atom(b) : a === '*' || match?.[2] ? max : first;
      if (!(first >= min && last <= max && first <= last && step >= 1 && Number.isSafeInteger(step))) {
        throw new Error(`Cron 第 ${index + 1} 段无效（${min}–${max}）`);
      }
      for (let v = first; v <= last; v += step) values.add(v);
    }
    if (index === 4 && values.delete(7)) values.add(0);
    return values;
  });
}

function integer(raw: string, min: number, label: string) {
  if (!raw.trim() || !Number.isSafeInteger(Number(raw)) || Number(raw) < min) {
    throw new Error(`${label}需为至少 ${min} 的整数`);
  }
  return Number(raw);
}

export function scheduleRule(input: {
  kind: ScheduleInput['rule_kind']; absolute: boolean; runAt: string; delay: string; interval: string;
  cron: string; zone: string; max: string;
}) {
  if (input.kind === 'once') {
    const fixed = { rule_kind: 'once' as const, max_runs: 1 };
    if (!input.absolute) return { ...fixed, delay_sec: integer(input.delay, 0, '延迟秒数') };
    const run_at = input.runAt.trim();
    if (!/^\d{4}-\d\d-\d\dT(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-]\d\d:[0-5]\d)$/.test(run_at)
      || Number.isNaN(Date.parse(run_at)) || new Date(run_at.slice(0, 10)).toISOString().slice(0, 10) !== run_at.slice(0, 10)) {
      throw new Error('指定时刻需为含时区的 RFC3339 日期时间');
    }
    return { ...fixed, run_at };
  }
  const max_runs = integer(input.max, 0, '最大次数');
  if (input.kind === 'interval') {
    return { rule_kind: input.kind, max_runs, interval_sec: integer(input.interval, 1, '间隔秒数') } as const;
  }
  const cron_expr = input.cron.trim();
  parseCron(cron_expr);
  const timezone = input.zone.trim();
  try {
    new Intl.DateTimeFormat('en', { timeZone: timezone });
    if (/^[+-]/.test(timezone)) throw new Error();
  } catch {
    throw new Error('请填写有效的 IANA 时区，如 Asia/Tokyo');
  }
  return { rule_kind: input.kind, max_runs, cron_expr, timezone } as const;
}
