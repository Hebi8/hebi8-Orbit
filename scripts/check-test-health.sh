#!/usr/bin/env bash
set -euo pipefail

# Mechanical test-suite & source-file health gate (non-increasing ratchet ceilings):
# 1. Web tests must not add new readFileSync scans against application source files (src/).
# 2. Hub tests must not add new real h8o-busd daemon fixture calls beyond the current ceiling.
# 3. Runner tests must not add new serial (non-t.Parallel) top-level tests beyond the ceiling
#    justified by t.Setenv or process-global logger mutations.
# 4. Production source files (<= 1,200 LOC) and test files (<= 1,500 LOC) must not exceed
#    default ceilings or per-file legacy ratchet ceilings; split cohesive sibling modules instead.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

python3 - <<'PY'
from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

# Non-increasing ratchet ceilings (lower these as legacy fixtures are retired).
MAX_WEB_SRC_READFILESYNC = 0
MAX_HUB_BUSD_FIXTURES = 64
# Justified serial runner tests: 8 using t.Setenv (directly or via helpers) + 1 redirecting global log/slog output.
MAX_RUNNER_SERIAL_TESTS = 9

# File-size ceilings (non-generated source & test files).
# Legacy files above the default ceiling carry a small bugfix buffer and must only ratchet down
# (remove entries here once a module split brings a file below the default ceiling).
MAX_PROD_FILE_LINES = 1200
MAX_TEST_FILE_LINES = 1500
SOURCE_CHECK_EXTS = (".go", ".ts", ".tsx", ".mjs", ".cjs", ".js", ".jsx")

LEGACY_PROD_FILE_CEILINGS: dict[str, int] = {
    "busd/internal/store/wake.go": 1350,
    "cmd/h8o/bus.go": 1650,
    "cmd/h8o/commands.go": 1850,
    "cmd/h8o/mesh_cli.go": 1350,
    "cmd/h8o/network.go": 1550,
    "desktop/loopback_gateway.go": 1550,
    "desktop/managed.go": 1400,
    "internal/hub/bus_handlers.go": 1900,
    "internal/hub/dag_orchestrator.go": 1600,
    "internal/hub/handlers_tasks.go": 2300,
    "internal/hub/hebi8_line.go": 2100,
    "internal/hub/in_turn.go": 1300,
    "internal/hub/machines_api.go": 1850,
    "internal/hub/passkey_elevation.go": 1400,
    "internal/hub/runner_gateway.go": 1350,
    "internal/hub/ryugi.go": 1550,
    "internal/hub/scheduler.go": 1900,
    "internal/hub/server.go": 1650,
    "internal/hub/working_view.go": 1600,
    "internal/mcpserver/server.go": 1450,
    "internal/protocol/dto.go": 2450,
    "internal/protocol/enums.go": 1400,
    "internal/runner/acp_permissions.go": 1450,
    "internal/runner/agent_auth.go": 2000,
    "internal/runner/agent_manager.go": 1650,
    "internal/runner/attempt_exec.go": 1550,
    "internal/runner/driver.go": 1450,
    "internal/runner/hub_ws.go": 1350,
    "internal/runner/local_delegate.go": 1300,
    "internal/runner/session_config.go": 1650,
    "internal/speech/speech_darwin.go": 1500,
    "internal/store/approvals.go": 1550,
    "internal/store/attempts.go": 1700,
    "internal/store/children.go": 1500,
    "internal/store/hebi8.go": 1950,
    "internal/store/onboarding.go": 2000,
    "internal/store/outbox.go": 1850,
    "internal/store/pending_inputs.go": 1350,
    "internal/store/project_composition.go": 1350,
    "internal/store/store.go": 1450,
    "internal/store/task_views.go": 1500,
    "internal/store/tasks.go": 1400,
    "web/src/hooks/queries.ts": 1300,
    "web/src/lib/api.ts": 1800,
    "web/src/lib/voiceCall.ts": 1600,
    "web/src/lib/voiceDictation.ts": 1350,
    "web/src/preview/api.ts": 1450,
    "web/src/session/SessionConversation.tsx": 1450,
}

LEGACY_TEST_FILE_CEILINGS: dict[str, int] = {
    "busd/internal/store/store_test.go": 1850,
    "internal/hub/bus_integration_test.go": 2100,
    "internal/hub/continuity_test.go": 1700,
    "internal/hub/ssh_archive_ryugi_test.go": 1700,
    "internal/hub/subsession_test.go": 1750,
    "internal/hub/voice_test.go": 1700,
    "internal/runner/bin_identity_test.go": 1900,
    "internal/runner/subsession_runner_test.go": 1950,
    "internal/store/children_test.go": 1700,
}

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


def list_candidate_source_files() -> list[str]:
    try:
        out = subprocess.check_output(
            ["git", "ls-files", "--cached", "--others", "--exclude-standard"],
            text=True,
        )
        return sorted(set(line.strip() for line in out.splitlines() if line.strip()))
    except Exception:
        skip_dirs = {".git", "node_modules", "dist", "bin"}
        found: list[str] = []
        for p in Path(".").rglob("*"):
            if any(part in skip_dirs for part in p.parts):
                continue
            if p.is_file():
                found.append(p.as_posix())
        return sorted(found)


def is_test_source_file(rel: str) -> bool:
    return (
        rel.endswith("_test.go")
        or ".test." in rel
        or ".spec." in rel
        or rel.startswith("web/tests/")
        or "/__tests__/" in rel
    )


def check_oversized_files() -> list[str]:
    hits: list[str] = []
    for rel in list_candidate_source_files():
        if not rel.endswith(SOURCE_CHECK_EXTS):
            continue
        if rel.startswith("web/src/generated/") or "/generated/" in rel:
            continue
        p = Path(rel)
        if not p.is_file():
            continue
        with p.open("r", encoding="utf-8", errors="replace") as fp:
            line_count = sum(1 for _ in fp)
        if is_test_source_file(rel):
            ceiling = LEGACY_TEST_FILE_CEILINGS.get(rel, MAX_TEST_FILE_LINES)
            kind = "test"
        else:
            ceiling = LEGACY_PROD_FILE_CEILINGS.get(rel, MAX_PROD_FILE_LINES)
            kind = "prod"
        if line_count > ceiling:
            hits.append(f"{rel} ({kind}): {line_count} > ceiling {ceiling}")
    return hits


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

oversized_hits = check_oversized_files()
if oversized_hits:
    failures.append(
        f"[oversized-files] {len(oversized_hits)} file(s) exceed line-count ceiling "
        f"(default prod <= {MAX_PROD_FILE_LINES}, test <= {MAX_TEST_FILE_LINES}; "
        "extract cohesive sibling modules or consolidate table-driven tests instead of expanding monoliths):\n  "
        + "\n  ".join(oversized_hits)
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
    f"runner-serial-tests={runner_serial_count}/{MAX_RUNNER_SERIAL_TESTS}, "
    f"oversized-files=0 [prod<={MAX_PROD_FILE_LINES}, test<={MAX_TEST_FILE_LINES}])"
)
PY
