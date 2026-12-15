package gitops

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

const MaxBundleHaves = 16

var objectIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{40,64}$`)

// IsObjectID excludes revision expressions and command-line options from bundle negotiation.
func IsObjectID(s string) bool { return objectIDPattern.MatchString(s) }

// BundleHaves verifies candidate commits in one local object lookup, preserving priority.
// Missing objects and non-commit refs cannot serve as bundle prerequisites.
func BundleHaves(ctx context.Context, repo string, candidates []string) []string {
	var ids []string
	seen := make(map[string]bool)
	for _, id := range candidates {
		if !IsObjectID(id) {
			continue
		}
		id = strings.ToLower(id)
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var have []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if sha, ok := strings.CutSuffix(line, " commit"); ok && seen[sha] {
			delete(seen, sha)
			have = append(have, sha)
			if len(have) == MaxBundleHaves {
				break
			}
		}
	}
	return have
}
