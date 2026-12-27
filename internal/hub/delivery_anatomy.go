package hub

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func (s *Server) collectDeliveryDiffStats(
	ctx context.Context,
	deliveryID string,
	folderChanges *protocol.FolderChangesSummary,
) []protocol.DiffFileStat {
	var stats []protocol.DiffFileStat

	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID != "" && s != nil && s.store != nil {
		if dlv, _, _, proj, err := s.store.GetDeliveryDetail(ctx, deliveryID); err == nil {
			if strings.TrimSpace(proj.MirrorBarePath) != "" &&
				strings.TrimSpace(dlv.BaseSHA) != "" &&
				strings.TrimSpace(dlv.HeadSHA) != "" {
				if files, dErr := gitops.ComputeMirrorDiffStats(ctx, proj.MirrorBarePath, dlv.BaseSHA, dlv.HeadSHA); dErr == nil && len(files) > 0 {
					stats = files
				}
			}
		}
	}

	if len(stats) == 0 && folderChanges != nil && len(folderChanges.Files) > 0 {
		stats = make([]protocol.DiffFileStat, 0, len(folderChanges.Files))
		for _, fc := range folderChanges.Files {
			p := normalizeRelPath(fc.Path)
			if p == "" {
				continue
			}
			status := "modified"
			switch strings.ToLower(strings.TrimSpace(fc.Kind)) {
			case "add", "added":
				status = "added"
			case "del", "delete", "deleted":
				status = "deleted"
			}
			stats = append(stats, protocol.DiffFileStat{
				Path:       p,
				Status:     status,
				Insertions: fc.Insertions,
				Deletions:  fc.Deletions,
			})
		}
	}

	return stats
}

// inspectDeliveryAnatomy computes a compact objective change skeleton (DeliveryAnatomy)
// and any file paths violating allowedFiles from either the Git mirror diff (when deliveryID
// and proj.MirrorBarePath exist) or plain-folder folderChanges.
func (s *Server) inspectDeliveryAnatomy(
	ctx context.Context,
	projectID string,
	deliveryID string,
	folderChanges *protocol.FolderChangesSummary,
	allowedFiles []string,
	delegatedRole string,
) (string, []string) {
	stats := s.collectDeliveryDiffStats(ctx, deliveryID, folderChanges)
	if len(stats) == 0 {
		return "", nil
	}

	return buildDeliveryAnatomyFromStats(stats, allowedFiles, delegatedRole)
}

func (s *Server) inspectReadOnlyRoleDirtyWarning(
	ctx context.Context,
	deliveryID string,
	folderChanges *protocol.FolderChangesSummary,
	delegatedRole string,
) string {
	if !isReadOnlyDelegatedRole(delegatedRole) {
		return ""
	}
	return formatReadOnlyRoleDirtyWarning(delegatedRole, s.collectDeliveryDiffStats(ctx, deliveryID, folderChanges))
}

func formatReadOnlyRoleDirtyWarning(delegatedRole string, stats []protocol.DiffFileStat) string {
	if !isReadOnlyDelegatedRole(delegatedRole) || len(stats) == 0 {
		return ""
	}
	changedPaths := make([]string, 0, len(stats))
	for _, st := range stats {
		if p := normalizeRelPath(st.Path); p != "" {
			changedPaths = append(changedPaths, p)
		}
	}
	sort.Strings(changedPaths)
	return fmt.Sprintf("- ⚠️ Read-only role modified workspace files (%s, %d files): %s",
		strings.TrimSpace(delegatedRole), len(stats), joinCappedList(changedPaths, 6))
}

func buildDeliveryAnatomyFromStats(stats []protocol.DiffFileStat, allowedFiles []string, delegatedRole string) (string, []string) {
	if len(stats) == 0 {
		return "", nil
	}
	totalIns := 0
	totalDel := 0
	var addedPaths []string
	var deletedPaths []string
	violationSet := map[string]bool{}
	var violations []string

	checkPath := func(raw string) {
		p := normalizeRelPath(raw)
		if p == "" || len(allowedFiles) == 0 {
			return
		}
		if !matchesAnyAllowedFilePattern(p, allowedFiles) && !violationSet[p] {
			violationSet[p] = true
			violations = append(violations, p)
		}
	}

	sortedStats := make([]protocol.DiffFileStat, len(stats))
	copy(sortedStats, stats)
	for i := range sortedStats {
		sortedStats[i].Path = normalizeRelPath(sortedStats[i].Path)
		sortedStats[i].OldPath = normalizeRelPath(sortedStats[i].OldPath)
		st := sortedStats[i]
		totalIns += st.Insertions
		totalDel += st.Deletions
		switch st.Status {
		case "added":
			addedPaths = append(addedPaths, st.Path)
		case "deleted":
			deletedPaths = append(deletedPaths, st.Path)
		}
		checkPath(st.Path)
		if st.OldPath != "" {
			checkPath(st.OldPath)
		}
	}
	sort.Strings(addedPaths)
	sort.Strings(deletedPaths)
	sort.Strings(violations)

	sort.Slice(sortedStats, func(i, j int) bool {
		ci := sortedStats[i].Insertions + sortedStats[i].Deletions
		cj := sortedStats[j].Insertions + sortedStats[j].Deletions
		if ci != cj {
			return ci > cj
		}
		return sortedStats[i].Path < sortedStats[j].Path
	})

	var lines []string
	lines = append(lines, fmt.Sprintf("- Files changed: %d (+%d/-%d)", len(sortedStats), totalIns, totalDel))
	if len(addedPaths) > 0 {
		lines = append(lines, fmt.Sprintf("- Added (%d): %s", len(addedPaths), joinCappedList(addedPaths, 4)))
	}
	if len(deletedPaths) > 0 {
		lines = append(lines, fmt.Sprintf("- Deleted (%d): %s", len(deletedPaths), joinCappedList(deletedPaths, 4)))
	}

	const maxTopFiles = 6
	topEntries := make([]string, 0, min(len(sortedStats), maxTopFiles))
	for i := 0; i < len(sortedStats) && i < maxTopFiles; i++ {
		st := sortedStats[i]
		if st.Binary {
			topEntries = append(topEntries, fmt.Sprintf("%s (binary)", st.Path))
		} else {
			topEntries = append(topEntries, fmt.Sprintf("%s (+%d/-%d)", st.Path, st.Insertions, st.Deletions))
		}
	}
	if len(sortedStats) > maxTopFiles {
		topEntries = append(topEntries, fmt.Sprintf("(+%d more)", len(sortedStats)-maxTopFiles))
	}
	if len(topEntries) <= 3 {
		lines = append(lines, "- Top changed: "+strings.Join(topEntries, "; "))
	} else {
		lines = append(lines, "- Top changed: "+strings.Join(topEntries[:3], "; "))
		lines = append(lines, "  "+strings.Join(topEntries[3:], "; "))
	}
	if len(violations) > 0 {
		lines = append(lines, fmt.Sprintf("- ⚠️ Boundary violations (outside allowed_files, %d): %s", len(violations), joinCappedList(violations, 6)))
	}
	if warn := formatReadOnlyRoleDirtyWarning(delegatedRole, sortedStats); warn != "" {
		lines = append(lines, warn)
	}
	return strings.Join(lines, "\n"), violations
}

func joinCappedList(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:limit], ", "), len(items)-limit)
}

func normalizeRelPath(raw string) string {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "." {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func matchesAnyAllowedFilePattern(filePath string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	fp := normalizeRelPath(filePath)
	if fp == "" {
		return true
	}
	for _, pat := range patterns {
		if matchAllowedFilePattern(fp, pat) {
			return true
		}
	}
	return false
}

// matchAllowedFilePattern matches a slash-normalized relative filePath against an allowed_files
// pattern supporting exact paths, directory prefixes ("dir/"), recursive globs ("dir/**", "**/foo.go"),
// and single-segment globs ("internal/runner/*test.go", "internal/hub/*").
func matchAllowedFilePattern(filePath, pattern string) bool {
	fp := normalizeRelPath(filePath)
	rawPat := strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	for strings.HasPrefix(rawPat, "./") {
		rawPat = strings.TrimPrefix(rawPat, "./")
	}
	rawPat = strings.TrimPrefix(rawPat, "/")
	if rawPat == "" || fp == "" {
		return false
	}
	if rawPat == "*" || rawPat == "**" {
		return true
	}
	if strings.HasSuffix(rawPat, "/") {
		prefix := strings.TrimSuffix(rawPat, "/")
		return fp == prefix || strings.HasPrefix(fp, prefix+"/")
	}
	pat := path.Clean(rawPat)
	if fp == pat {
		return true
	}
	if !strings.Contains(pat, "**") {
		matched, err := path.Match(pat, fp)
		return err == nil && matched
	}
	pathSegs := strings.Split(fp, "/")
	patSegs := strings.Split(pat, "/")
	return matchPathSegments(pathSegs, patSegs)
}

func matchPathSegments(pathSegs, patSegs []string) bool {
	if len(patSegs) == 0 {
		return len(pathSegs) == 0
	}
	if patSegs[0] == "**" {
		if matchPathSegments(pathSegs, patSegs[1:]) {
			return true
		}
		if len(pathSegs) > 0 {
			return matchPathSegments(pathSegs[1:], patSegs)
		}
		return false
	}
	if len(pathSegs) == 0 {
		return false
	}
	matched, err := path.Match(patSegs[0], pathSegs[0])
	if err != nil || !matched {
		return false
	}
	return matchPathSegments(pathSegs[1:], patSegs[1:])
}
