import {
  ORBIT_UI_MAX_EXPR_DEPTH,
  ORBIT_UI_MAX_EXPR_LENGTH,
  ORBIT_UI_MAX_EXPR_TOKENS,
  type OrbitUiValue,
} from './types';

// ============================================================================
// Pure Bounded Recursive-Descent Arithmetic Parser (Zero dynamic code execution)
// ============================================================================

type ExprToken =
  | { kind: 'num'; value: number }
  | { kind: 'var'; name: string }
  | { kind: 'ident'; name: string }
  | { kind: 'op'; value: string }
  | { kind: 'punct'; value: '(' | ')' | ',' | '?' | ':' };

const ALLOWED_EXPR_FUNCS = new Set(['min', 'max', 'round', 'floor', 'ceil', 'abs']);

function tokenizeExpr(
  src: string,
  lookup: (controlId: string) => OrbitUiValue | undefined,
): ExprToken[] | null {
  if (!src || src.length > ORBIT_UI_MAX_EXPR_LENGTH) return null;
  const tokens: ExprToken[] = [];
  let i = 0;
  const n = src.length;

  while (i < n) {
    while (i < n && /\s/.test(src[i])) i++;
    if (i >= n) break;
    if (tokens.length >= ORBIT_UI_MAX_EXPR_TOKENS) return null;

    const ch = src[i];
    const next = i + 1 < n ? src[i + 1] : '';

    // Two-character comparison operators
    if (
      (ch === '<' && next === '=') ||
      (ch === '>' && next === '=') ||
      (ch === '=' && next === '=') ||
      (ch === '!' && next === '=')
    ) {
      tokens.push({ kind: 'op', value: ch + next });
      i += 2;
      continue;
    }

    if (ch === '+' || ch === '-' || ch === '*' || ch === '/' || ch === '%' || ch === '<' || ch === '>') {
      tokens.push({ kind: 'op', value: ch });
      i++;
      continue;
    }

    if (ch === '(' || ch === ')' || ch === ',' || ch === '?' || ch === ':') {
      tokens.push({ kind: 'punct', value: ch });
      i++;
      continue;
    }

    // Numeric literal
    if (/[0-9]/.test(ch) || (ch === '.' && /[0-9]/.test(next))) {
      const start = i;
      let sawDot = false;
      while (i < n) {
        const c = src[i];
        if (c === '.') {
          if (sawDot) return null;
          sawDot = true;
          i++;
        } else if (/[0-9]/.test(c)) {
          i++;
        } else {
          break;
        }
      }
      const val = Number(src.slice(start, i));
      if (!Number.isFinite(val)) return null;
      tokens.push({ kind: 'num', value: val });
      continue;
    }

    // Variable reference: $controlId (supports hyphenated IDs like `$row-0` while preserving tight subtraction `$mem-64`).
    if (ch === '$') {
      i++;
      const start = i;
      if (i >= n || !/[A-Za-z0-9._]/.test(src[i])) return null;
      let baseEnd = i;
      while (baseEnd < n && /[A-Za-z0-9._]/.test(src[baseEnd])) baseEnd++;
      let fullEnd = baseEnd;
      while (fullEnd < n && /[A-Za-z0-9._-]/.test(src[fullEnd])) fullEnd++;
      while (fullEnd > baseEnd && src[fullEnd - 1] === '-') fullEnd--;

      let chosenEnd = baseEnd;
      if (fullEnd > baseEnd) {
        let probeEnd = fullEnd;
        while (probeEnd > baseEnd) {
          const candidate = src.slice(start, probeEnd);
          if (lookup(candidate) !== undefined) {
            chosenEnd = probeEnd;
            break;
          }
          const prevDash = src.lastIndexOf('-', probeEnd - 1);
          if (prevDash <= baseEnd) break;
          probeEnd = prevDash;
        }
      }
      tokens.push({ kind: 'var', name: src.slice(start, chosenEnd) });
      i = chosenEnd;
      continue;
    }

    // Function identifier
    if (/[A-Za-z_]/.test(ch)) {
      const start = i;
      while (i < n && /[A-Za-z0-9_]/.test(src[i])) i++;
      const name = src.slice(start, i);
      if (!ALLOWED_EXPR_FUNCS.has(name)) return null;
      tokens.push({ kind: 'ident', name });
      continue;
    }

    return null;
  }

  return tokens;
}

export function coerceOrbitUiNumericValue(val: OrbitUiValue | undefined): number {
  if (typeof val === 'number') return Number.isFinite(val) ? val : NaN;
  if (typeof val === 'boolean') return val ? 1 : 0;
  if (typeof val === 'string') {
    const trimmed = val.trim();
    if (!trimmed) return 0;
    const n = Number(trimmed);
    return Number.isFinite(n) ? n : NaN;
  }
  if (Array.isArray(val)) return val.length;
  return NaN;
}

/**
 * Evaluates a bounded arithmetic expression using a pure recursive-descent parser.
 * Supports numeric literals, `$controlId` lookups, `+ - * / %`, `( )`,
 * `< <= > >= == !=`, ternary `? :`, and `min/max/round/floor/ceil/abs`.
 */
export function evaluateOrbitUiExpr(
  expr: string,
  lookup: (controlId: string) => OrbitUiValue | undefined,
): number | null {
  const tokens = tokenizeExpr(expr, lookup);
  if (!tokens || tokens.length === 0) return null;

  let pos = 0;
  let depth = 0;
  let failed = false;

  const peek = (): ExprToken | undefined => tokens[pos];
  const consume = (): ExprToken | undefined => tokens[pos++];

  const enter = (): boolean => {
    depth += 1;
    if (depth > ORBIT_UI_MAX_EXPR_DEPTH) {
      failed = true;
      return false;
    }
    return true;
  };
  const leave = () => {
    depth -= 1;
  };

  const parseTernary = (): number => {
    if (!enter()) return NaN;
    const cond = parseEquality();
    const t = peek();
    if (!failed && t?.kind === 'punct' && t.value === '?') {
      consume();
      const thenVal = parseTernary();
      const colon = consume();
      if (!colon || colon.kind !== 'punct' || colon.value !== ':') {
        failed = true;
        leave();
        return NaN;
      }
      const elseVal = parseTernary();
      leave();
      if (failed || !Number.isFinite(cond)) return NaN;
      return cond !== 0 ? thenVal : elseVal;
    }
    leave();
    return cond;
  };

  const parseEquality = (): number => {
    let left = parseComparison();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '==' || t.value === '!=')) {
        consume();
        const right = parseComparison();
        if (!Number.isFinite(left) || !Number.isFinite(right)) return NaN;
        left = t.value === '==' ? (left === right ? 1 : 0) : (left !== right ? 1 : 0);
      } else {
        break;
      }
    }
    return left;
  };

  const parseComparison = (): number => {
    let left = parseAdditive();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '<' || t.value === '<=' || t.value === '>' || t.value === '>=')) {
        consume();
        const right = parseAdditive();
        if (!Number.isFinite(left) || !Number.isFinite(right)) return NaN;
        if (t.value === '<') left = left < right ? 1 : 0;
        else if (t.value === '<=') left = left <= right ? 1 : 0;
        else if (t.value === '>') left = left > right ? 1 : 0;
        else left = left >= right ? 1 : 0;
      } else {
        break;
      }
    }
    return left;
  };

  const parseAdditive = (): number => {
    let left = parseMultiplicative();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '+' || t.value === '-')) {
        consume();
        const right = parseMultiplicative();
        left = t.value === '+' ? left + right : left - right;
      } else {
        break;
      }
    }
    return left;
  };

  const parseMultiplicative = (): number => {
    let left = parseUnary();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '*' || t.value === '/' || t.value === '%')) {
        consume();
        const right = parseUnary();
        if (t.value === '*') left = left * right;
        else if (t.value === '/') left = right === 0 ? NaN : left / right;
        else left = right === 0 ? NaN : left % right;
      } else {
        break;
      }
    }
    return left;
  };

  const parseUnary = (): number => {
    if (!enter()) return NaN;
    const t = peek();
    if (t?.kind === 'op' && (t.value === '+' || t.value === '-')) {
      consume();
      const val = parseUnary();
      leave();
      return t.value === '+' ? +val : -val;
    }
    const res = parsePrimary();
    leave();
    return res;
  };

  const parsePrimary = (): number => {
    const t = peek();
    if (!t) {
      failed = true;
      return NaN;
    }
    if (t.kind === 'num') {
      consume();
      return t.value;
    }
    if (t.kind === 'var') {
      consume();
      return coerceOrbitUiNumericValue(lookup(t.name));
    }
    if (t.kind === 'punct' && t.value === '(') {
      consume();
      const val = parseTernary();
      const close = consume();
      if (!close || close.kind !== 'punct' || close.value !== ')') {
        failed = true;
        return NaN;
      }
      return val;
    }
    if (t.kind === 'ident') {
      consume();
      const open = consume();
      if (!open || open.kind !== 'punct' || open.value !== '(') {
        failed = true;
        return NaN;
      }
      const args: number[] = [];
      if (peek()?.kind !== 'punct' || (peek() as { value?: string })?.value !== ')') {
        while (!failed) {
          args.push(parseTernary());
          const sep = peek();
          if (sep?.kind === 'punct' && sep.value === ',') {
            consume();
            if (args.length >= 16) {
              failed = true;
              return NaN;
            }
            continue;
          }
          break;
        }
      }
      const close = consume();
      if (!close || close.kind !== 'punct' || close.value !== ')') {
        failed = true;
        return NaN;
      }
      if (args.length === 0 || args.some((a) => !Number.isFinite(a))) return NaN;
      switch (t.name) {
        case 'min':
          return Math.min(...args);
        case 'max':
          return Math.max(...args);
        case 'round':
          if (args.length === 1) return Math.round(args[0]);
          if (args.length === 2) {
            const digits = Math.min(6, Math.max(0, Math.round(args[1])));
            const factor = 10 ** digits;
            return Math.round(args[0] * factor) / factor;
          }
          failed = true;
          return NaN;
        case 'floor':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.floor(args[0]);
        case 'ceil':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.ceil(args[0]);
        case 'abs':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.abs(args[0]);
        default:
          failed = true;
          return NaN;
      }
    }
    failed = true;
    return NaN;
  };

  const result = parseTernary();
  if (failed || pos !== tokens.length || !Number.isFinite(result)) return null;
  return result;
}
