# CI and release runbook

Keywords: release, pre-release, verify, tag, package, CI, [ci], [test], [verify], 发版, 发布, 预发布测试, 发版前测试, 打 tag, 跑 CI

## Choose a verification checkpoint

Push CI runs only on the default branch, `master`. Every [CI run](../../../.github/workflows/ci.yml) starts with `Privacy Hygiene` (`make check-privacy`). Non-docs pushes to `master` run the full build and test suite automatically.

Pull requests and pushes to `master` also check the incoming commit range for known assistant names in the author, committer and `Co-authored-by` trailers. The check covers every incoming commit, including commits behind merges. It leaves published history intact. Before integrating a branch, run `make check-attribution BASE=master TIP=feature-branch` and inspect the identities. The default range is `origin/master..HEAD`.

| Trigger | Build, Test & Cross-Compile |
| --- | --- |
| Push to `master` | Full suite unless the diff from `before` changes only `docs/`, root-level `*.md`, or domain `**/AGENTS.md` / `**/CLAUDE.md` files (falls back to full suite on zero/missing `before` SHA or force-pushes) |
| Push to `master` with `[ci]`, `[test]`, or `[verify]` in the head commit message | Full suite, even for documentation |
| Manual CI dispatch on any branch | Full suite |
| Pull request | Full suite unless the diff from the merge base changes only `docs/`, root-level `*.md`, or domain `**/AGENTS.md` / `**/CLAUDE.md` files |
| Release calls `fallback-verify` | Full suite for the release SHA |

Only the three bracketed markers force a build on a docs-only push. They are case-insensitive and apply to the last commit in the push. For example, `docs: prepare v0.3.7 [CI]` verifies the whole snapshot, including earlier daily changes.

Full CI checks generated protocol types, runs frontend tests, builds the web UI once, runs Go vet and race tests for the core, CLI, bus daemon and desktop client, and checks pure-Go builds in parallel for Linux, macOS and Windows. All test steps run deterministically with zero automatic flaky retries.

## Verify before release

To check a branch without publishing, replace `master` with the desired remote branch. Replace `RUN_ID` with the `databaseId` for the intended `headSha`.

```sh
gh workflow run ci.yml -r master
gh run list -w ci.yml -b master -e workflow_dispatch --json databaseId,headSha,status,conclusion
gh run watch RUN_ID --exit-status
```

## Publish a version

Never push, tag, or publish without explicit user instruction. Replace `vX.Y.Z` with the approved version and choose one path.

- **Manual dispatch (`workflow_dispatch`)** — Run `gh workflow run release.yml -r master -f tag=vX.Y.Z` or select **Run workflow** in GitHub Actions and enter the branch and tag. GitHub targets the selected SHA and creates the tag if needed. The workflow rejects a published version or a tag pointing to another commit.
- **Tag push** — At the intended commit, run `git tag vX.Y.Z && git push origin vX.Y.Z`. The `v*` push starts the same [Release workflow](../../../.github/workflows/release.yml).

Append a suffix such as `-rc.1` to publish a prerelease (for example, `v0.3.7-rc.1`). It stays out of `/releases/latest` for the [stable fleet updater](fleet-update.md).

## How Release verifies a commit

Release looks up push and manual CI runs for the exact SHA, sorted newest-first. If a tag push finds no matching run, Release retries after five seconds. It waits for active runs and refreshes the list before checking jobs.

1. Stop before packaging if any `master` `push` run for the SHA failed `Privacy Hygiene` (including commit attribution), or if the newest substantive direct (`push` or manual `workflow_dispatch`) run failed, timed out, failed to start, or requires action. A newer passing `workflow_dispatch` run supersedes an earlier transient `Build, Test & Cross-Compile` failure on the same SHA, while a failed `push` `Privacy Hygiene` run must be rerun in place (`gh run rerun`) or fixed by a new commit.
2. Reuse the newest substantive direct run when both `Privacy Hygiene` and the full `Build, Test & Cross-Compile` suite (including cross-platform builds) succeeded.
3. For a skipped (docs-only) `master` merge commit where `Privacy Hygiene` passed on `master` and `Build, Test & Cross-Compile` was skipped, optimistically reuse the newest substantive `pull_request` CI run for the merged `master`-targeted PR when the PR head shares the exact Git tree SHA, ran after the parent commit landed on `master`, and completed all non-docs verification steps without failure.
4. Otherwise run `fallback-verify` once. This covers failed or unreusable PR CI runs (such as branch-deletion races or transient PR test failures), direct unverified pushes, documentation-only PRs, diverged merges, and cancelled or missing builds.

`fallback-verify` runs the exact same zero-retry test suite as pull requests, `master` pushes, and manual CI runs. Any failure stops the release until its root cause is fixed.

## Package and publish

After verification, `build-web` compiles the embedded web workbench (`web/dist`) once and shares it as a short-lived artifact with the Linux and macOS packaging jobs, which run in parallel. The self-hosted `orbit-mini` runner uses its local Go cache, signs and notarizes the app with the configured Apple credentials, and removes build outputs after upload.

Release downloads only `release-*` artifacts and requires exactly nine nonempty files for one version before publication.

| Packages | Platforms and formats | Count |
| --- | --- | ---: |
| Core tools | Linux and macOS, each on amd64 and arm64, as tar.gz | 4 |
| Standalone CLI | Windows amd64 ZIP | 1 |
| Desktop client | Linux amd64 tar.gz and Windows amd64 ZIP | 2 |
| macOS app | Apple silicon DMG and ZIP | 2 |

Missing, empty or extra files stop publication. Release generates a nine-line `SHA256SUMS.txt` and publishes all nine assets and the manifest together.
