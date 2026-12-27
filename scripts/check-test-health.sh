#!/usr/bin/env bash
set -euo pipefail

# Mechanical test-suite health gate (non-increasing ratchet ceilings):
# 1. Web tests must not add new readFileSync scans against application source files (src/).
# 2. Hub tests must not add new real h8o-busd daemon fixture calls beyond the current ceiling.
# 3. Runner tests must not add new serial (non-t.Parallel) top-level tests beyond the ceiling
#    justified by t.Setenv or process-global logger mutations.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

python3 - <<'PY'
from __future__ import annotations

import re
import sys
from pathlib import Path

# Non-increasing ratchet ceilings (lower these as legacy fixtures are retired).
MAX_WEB_SRC_READFILESYNC = 6
MAX_HUB_BUSD_FIXTURES = 71
# Justified serial runner tests: 8 using t.Setenv (directly or via helpers) + 1 redirecting global log/slog output.
MAX_RUNNER_SERIAL_TESTS = 9

WEB_SRC_ROOT = Path("web/src").resolve()
WEB_STATIC_ASSET_ALLOWLIST = (
    "index.html",
    "public/manifest.webmanifest",
    "public/sw.js",
)
JS_STRING_LIT_RE = re.compile(
    r"'(?:\\.|[^'\\])*'|\"(?:\\.|[^\"\\])*\"|`(?:\\.|[^`\\])*`",
    re.DOTALL,
)
WEB_SRC_PATH_RE = re.compile(r"(?:^|[/\\])src(?:[/\\]|$)")
JS_KEYWORD_SKIP = {"new", "import", "const", "let", "var", "true", "false", "null", "undefined"}


def strip_js_comments(text: str) -> str:
    """Replace JS/TS comments with spaces while preserving strings and line breaks."""
    out: list[str] = []
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if ch in ("'", '"', "`"):
            quote = ch
            out.append(ch)
            i += 1
            while i < n:
                c = text[i]
                out.append(c)
                if c == "\\" and i + 1 < n:
                    i += 1
                    out.append(text[i])
                    i += 1
                    continue
                if c == quote:
                    i += 1
                    break
                i += 1
            continue
        if ch == "/" and nxt == "/":
            i += 2
            while i < n and text[i] != "\n":
                i += 1
            continue
        if ch == "/" and nxt == "*":
            i += 2
            while i + 1 < n and not (text[i] == "*" and text[i + 1] == "/"):
                if text[i] == "\n":
                    out.append("\n")
                i += 1
            i += 2
            continue
        out.append(ch)
        i += 1
    return "".join(out)


def strip_go_literals_and_comments(text: str) -> str:
    """Replace Go comments and string/raw-string/rune literal contents with spaces, keeping line count."""
    out: list[str] = []
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if ch == "/" and nxt == "/":
            i += 2
            while i < n and text[i] != "\n":
                i += 1
            continue
        if ch == "/" and nxt == "*":
            i += 2
            while i + 1 < n and not (text[i] == "*" and text[i + 1] == "/"):
                if text[i] == "\n":
                    out.append("\n")
                i += 1
            i += 2
            continue
        if ch == "`":
            out.append("`")
            i += 1
            while i < n and text[i] != "`":
                out.append("\n" if text[i] == "\n" else " ")
                i += 1
            if i < n:
                out.append("`")
                i += 1
            continue
        if ch in ('"', "'"):
            quote = ch
            out.append(quote)
            i += 1
            while i < n:
                c = text[i]
                if c == "\\" and i + 1 < n:
                    out.append("  ")
                    i += 2
                    continue
                if c == quote:
                    out.append(quote)
                    i += 1
                    break
                out.append("\n" if c == "\n" else " ")
                i += 1
            continue
        out.append(ch)
        i += 1
    return "".join(out)


def extract_paren_arg(text: str, open_paren_idx: int) -> str:
    """Extract content inside balanced parentheses starting at open_paren_idx."""
    depth = 0
    i = open_paren_idx
    n = len(text)
    while i < n:
        ch = text[i]
        if ch in ("'", '"', "`"):
            quote = ch
            i += 1
            while i < n:
                if text[i] == "\\" and i + 1 < n:
                    i += 2
                    continue
                if text[i] == quote:
                    i += 1
                    break
                i += 1
            continue
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            if depth == 0:
                return text[open_paren_idx + 1 : i]
        i += 1
    return text[open_paren_idx + 1 :]


def split_first_arg(arg_str: str) -> str:
    """Return the first top-level argument expression inside a call argument list."""
    depth = 0
    i = 0
    n = len(arg_str)
    while i < n:
        ch = arg_str[i]
        if ch in ("'", '"', "`"):
            quote = ch
            i += 1
            while i < n:
                if arg_str[i] == "\\" and i + 1 < n:
                    i += 2
                    continue
                if arg_str[i] == quote:
                    i += 1
                    break
                i += 1
            continue
        if ch in "([{":
            depth += 1
        elif ch in ")]}":
            depth = max(0, depth - 1)
        elif ch == "," and depth == 0:
            return arg_str[:i].strip()
        i += 1
    return arg_str.strip()


def expr_targets_web_src(expr: str, test_file: Path) -> bool:
    """Return True if any string/template literal in expr points into web/src/."""
    for m in JS_STRING_LIT_RE.finditer(expr):
        val = m.group(0)[1:-1].strip()
        if not val:
            continue
        if WEB_SRC_PATH_RE.search(val):
            return True
        if val.startswith(("./", "../")) and "${" not in val:
            candidate = (test_file.parent / val).resolve()
            if candidate == WEB_SRC_ROOT or WEB_SRC_ROOT in candidate.parents:
                return True
    return False


def extract_candidate_idents(expr: str) -> list[str]:
    """Extract value variable identifiers (excluding object receivers `obj.` and callees `fn(`)."""
    parts = [JS_STRING_LIT_RE.sub(" ", expr)]
    for m in JS_STRING_LIT_RE.finditer(expr):
        lit = m.group(0)
        if lit.startswith("`"):
            for interp in re.finditer(r"\$\{([^}]+)\}", lit):
                parts.append(interp.group(1))
    idents: list[str] = []
    for part in parts:
        for m in re.finditer(r"(?<![.\w$])([A-Za-z_$][\w$]*)\b(?!\s*[.(])", part):
            name = m.group(1)
            if name in JS_KEYWORD_SKIP or name in idents:
                continue
            idents.append(name)
    return idents


def extract_balanced_expr(text: str, start_idx: int, stop_chars: str) -> str:
    """Extract a JS/TS expression from start_idx until a top-level stop character."""
    depth = 0
    i = start_idx
    n = len(text)
    while i < n:
        ch = text[i]
        if ch in ("'", '"', "`"):
            quote = ch
            i += 1
            while i < n:
                if text[i] == "\\" and i + 1 < n:
                    i += 2
                    continue
                if text[i] == quote:
                    i += 1
                    break
                i += 1
            continue
        if ch in "([{":
            depth += 1
        elif ch in ")]}":
            if depth == 0 and ch in stop_chars:
                break
            depth = max(0, depth - 1)
        elif depth == 0 and ch in stop_chars:
            break
        i += 1
    return text[start_idx:i].strip()


def find_nearest_js_binding(prefix: str, ident: str) -> tuple[int, str] | None:
    """Find the nearest preceding `for (const x of ...)` or `const/let/var x = ...` RHS."""
    esc = re.escape(ident)
    best: tuple[int, str] | None = None

    for m in re.finditer(rf"\bfor\s*\(\s*(?:const|let|var)\s+{esc}\s+of\s+", prefix):
        rhs = extract_balanced_expr(prefix, m.end(), ")")
        if best is None or m.start() > best[0]:
            best = (m.start(), rhs)

    for m in re.finditer(rf"\b(?:const|let|var)\s+{esc}\s*=\s*", prefix):
        rhs = extract_balanced_expr(prefix, m.end(), ";\n")
        if best is None or m.start() > best[0]:
            best = (m.start(), rhs)

    return best


def readfilesync_targets_web_src(cleaned: str, call_start: int, arg_str: str, test_file: Path) -> bool:
    """Return True iff readFileSync(...) targets application source under web/src/."""
    first_arg = split_first_arg(arg_str)
    if expr_targets_web_src(first_arg, test_file):
        return True
    # Static assets outside src/ never match WEB_SRC_PATH_RE; skip explicit allowlist early.
    if any(
        (f"'{asset}'" in first_arg or f'"{asset}"' in first_arg)
        for asset in WEB_STATIC_ASSET_ALLOWLIST
    ):
        return False

    prefix = cleaned[:call_start]
    seen: set[str] = set()
    queue: list[tuple[str, int, int]] = [
        (ident, call_start, 0) for ident in extract_candidate_idents(first_arg)
    ]
    while queue:
        ident, limit, depth = queue.pop(0)
        if ident in seen or depth > 2:
            continue
        seen.add(ident)
        binding = find_nearest_js_binding(prefix[:limit], ident)
        if binding is None:
            continue
        bind_pos, rhs = binding
        if expr_targets_web_src(rhs, test_file):
            return True
        for next_ident in extract_candidate_idents(rhs):
            if next_ident not in seen:
                queue.append((next_ident, bind_pos, depth + 1))
    return False


def check_web_readfilesync() -> tuple[int, list[str]]:
    test_files: list[Path] = []
    web_tests = Path("web/tests")
    if web_tests.exists():
        for p in sorted(web_tests.rglob("*")):
            if p.is_file() and p.suffix in {".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"}:
                test_files.append(p)
    web_src = Path("web/src")
    if web_src.exists():
        for p in sorted(web_src.rglob("*")):
            if not p.is_file() or p.suffix not in {".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"}:
                continue
            if ".test." in p.name or ".spec." in p.name or "__tests__" in p.parts:
                test_files.append(p)

    call_re = re.compile(r"\breadFileSync\s*\(")
    hits: list[str] = []
    for path in test_files:
        raw = path.read_text(encoding="utf-8", errors="replace")
        cleaned = strip_js_comments(raw)
        raw_lines = raw.splitlines()
        for m in call_re.finditer(cleaned):
            arg_str = extract_paren_arg(cleaned, m.end() - 1)
            if not readfilesync_targets_web_src(cleaned, m.start(), arg_str, path):
                continue
            lineno = cleaned.count("\n", 0, m.start()) + 1
            snippet = raw_lines[lineno - 1].strip() if lineno <= len(raw_lines) else ""
            hits.append(f"{path}:{lineno}: {snippet}")
    return len(hits), hits


def check_hub_busd_fixtures() -> tuple[int, list[str]]:
    call_re = re.compile(r"\b(?:setupMultiProjectBus|setupBusHubEnv)\s*\(")
    def_re = re.compile(r"^\s*func\s+(?:setupMultiProjectBus|setupBusHubEnv)\s*\(")
    hits: list[str] = []
    for path in sorted(Path("internal/hub").glob("*_test.go")):
        raw = path.read_text(encoding="utf-8", errors="replace")
        cleaned = strip_go_literals_and_comments(raw)
        raw_lines = raw.splitlines()
        for idx, line in enumerate(cleaned.splitlines(), 1):
            if path.name == "bus_fixtures_test.go" and def_re.match(line):
                continue
            for _ in call_re.finditer(line):
                snippet = raw_lines[idx - 1].strip() if idx <= len(raw_lines) else ""
                hits.append(f"{path}:{idx}: {snippet}")
    return len(hits), hits


def has_outer_parallel(body: str, t_param: str) -> bool:
    """Return True if t_param.Parallel() is called outside nested func literals."""
    func_lit_re = re.compile(r"\bfunc\s*\(")
    par_re = re.compile(rf"\b{re.escape(t_param)}\.Parallel\s*\(")

    # Mask nested anonymous func(...) { ... } bodies so shadowed subtest t.Parallel() does not count.
    chars = list(body)
    n = len(body)
    pos = 0
    while pos < n:
        m = func_lit_re.search(body, pos)
        if not m:
            break
        # Walk past the parameter list (...) and optional single-line return type.
        p = m.end() - 1
        pdepth = 0
        while p < n:
            if body[p] == "(":
                pdepth += 1
            elif body[p] == ")":
                pdepth -= 1
                if pdepth == 0:
                    p += 1
                    break
            p += 1
        # Scan optional return type on the same line until '{' or statement/type terminator.
        brace_idx = -1
        rdepth = 0
        while p < n:
            ch = body[p]
            if ch == "(":
                rdepth += 1
            elif ch == ")":
                if rdepth == 0:
                    break
                rdepth -= 1
            elif rdepth == 0:
                if ch == "{":
                    brace_idx = p
                    break
                if ch in ("\n", ";", ","):
                    break
            p += 1
        if brace_idx == -1:
            pos = m.end()
            continue
        depth = 0
        j = brace_idx
        while j < n:
            if body[j] == "{":
                depth += 1
            elif body[j] == "}":
                depth -= 1
                if depth == 0:
                    for k in range(brace_idx, j + 1):
                        if chars[k] != "\n":
                            chars[k] = " "
                    pos = j + 1
                    break
            j += 1
        else:
            break
    outer_only = "".join(chars)
    return bool(par_re.search(outer_only))


def check_runner_serial_tests() -> tuple[int, list[str]]:
    func_re = re.compile(
        r"^func\s+(Test\w+)\s*\(\s*(\w+)\s+\*testing\.T\s*\)\s*\{",
        re.MULTILINE,
    )
    serial: list[str] = []
    for path in sorted(Path("internal/runner").glob("*_test.go")):
        raw = path.read_text(encoding="utf-8", errors="replace")
        cleaned = strip_go_literals_and_comments(raw)
        n = len(cleaned)
        for m in func_re.finditer(cleaned):
            name, t_param = m.group(1), m.group(2)
            if name == "TestMain":
                continue
            body_start = m.end() - 1
            depth = 0
            j = body_start
            while j < n:
                if cleaned[j] == "{":
                    depth += 1
                elif cleaned[j] == "}":
                    depth -= 1
                    if depth == 0:
                        break
                j += 1
            body = cleaned[body_start + 1 : j]
            if not has_outer_parallel(body, t_param):
                lineno = cleaned.count("\n", 0, m.start()) + 1
                serial.append(f"{path}:{lineno}: {name}")
    return len(serial), serial


failures: list[str] = []

web_count, web_hits = check_web_readfilesync()
if web_count > MAX_WEB_SRC_READFILESYNC:
    failures.append(
        f"[web-src-readFileSync] {web_count} > ceiling {MAX_WEB_SRC_READFILESYNC} "
        "(do not scan src/ source text in tests; assert rendered DOM / behavior instead):\n  "
        + "\n  ".join(web_hits)
    )

hub_count, hub_hits = check_hub_busd_fixtures()
if hub_count > MAX_HUB_BUSD_FIXTURES:
    failures.append(
        f"[hub-busd-fixtures] {hub_count} > ceiling {MAX_HUB_BUSD_FIXTURES} "
        "(prefer non-daemon L1 Hub/Store fixtures unless testing real busd IPC/WakeGate):\n  "
        + "\n  ".join(hub_hits)
    )

runner_serial_count, runner_serial_hits = check_runner_serial_tests()
if runner_serial_count > MAX_RUNNER_SERIAL_TESTS:
    failures.append(
        f"[runner-serial-tests] {runner_serial_count} > ceiling {MAX_RUNNER_SERIAL_TESTS} "
        "(add t.Parallel() to isolated TempDir runner tests; serial tests require t.Setenv or process-global justification):\n  "
        + "\n  ".join(runner_serial_hits)
    )

if failures:
    print("TEST HEALTH CHECK FAILED:", file=sys.stderr)
    for f in failures:
        print(f, file=sys.stderr)
    sys.exit(1)

print(
    f"check-test-health: OK "
    f"(web-src-readFileSync={web_count}/{MAX_WEB_SRC_READFILESYNC}, "
    f"hub-busd-fixtures={hub_count}/{MAX_HUB_BUSD_FIXTURES}, "
    f"runner-serial-tests={runner_serial_count}/{MAX_RUNNER_SERIAL_TESTS})"
)
PY
