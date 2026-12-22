#!/usr/bin/env bash
# Release verification for one Go module: go vet, race tests, then one retry of
# every failed package. Tests that pass only on the retry are annotated as flaky
# so they stay visible. A second failure fails the step.
set -uo pipefail

module="${1:?usage: scripts/go-test-retry.sh MODULE_DIR}"
cd "$module" || exit 1
go vet ./... || exit 1

log=$(mktemp)
trap 'rm -f "$log"' EXIT
go test -race -parallel=3 -count=1 ./... 2>&1 | tee "$log"
status=${PIPESTATUS[0]}
[[ $status -eq 0 ]] && exit 0

# `go test ./...` prints each package's output as one block ending in its
# summary line, so top-level `--- FAIL:` lines belong to the next FAIL summary.
failures=()
while IFS= read -r line; do
  [[ -n "$line" ]] && failures+=("$line")
done < <(awk -F'\t' '
  /^--- FAIL: / { split($0, f, " "); tests = tests " " f[3]; next }
  $1 ~ /^(ok|\?) *$/ { tests = ""; next }
  $1 == "FAIL" && NF >= 2 { split($2, p, " "); print p[1] "\t" (tests == "" ? " (package)" : tests); tests = "" }
' "$log")
[[ ${#failures[@]} -eq 0 ]] && exit "$status"

pkgs=()
for entry in "${failures[@]}"; do pkgs+=("${entry%%$'\t'*}"); done
echo "::group::Retrying ${#pkgs[@]} failed package(s) once"
go test -race -count=1 "${pkgs[@]}"
retry=$?
echo "::endgroup::"
[[ $retry -eq 0 ]] || exit "$retry"

for entry in "${failures[@]}"; do
  echo "::warning title=Flaky Go test::${entry%%$'\t'*}:${entry#*$'\t'} passed only on retry"
done
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### Flaky Go tests ($module)"
    echo
    for entry in "${failures[@]}"; do echo "- \`${entry%%$'\t'*}\`:${entry#*$'\t'}"; done
    echo
  } >> "$GITHUB_STEP_SUMMARY"
fi
