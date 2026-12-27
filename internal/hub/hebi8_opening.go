package hub

import (
	"strings"
	"time"
	"unicode"
)

func formatDateSpan(fromRFC, toRFC string, fromMs, toMs int64) string {
	f := parseNodeTime(fromRFC, fromMs)
	t := parseNodeTime(toRFC, toMs)
	if f.IsZero() && t.IsZero() {
		return "未知时间"
	}
	if f.IsZero() {
		f = t
	}
	if t.IsZero() {
		t = f
	}
	fd := f.Format("2006-01-02")
	td := t.Format("2006-01-02")
	if fd == td {
		return fd
	}
	return fd + " ~ " + td
}

func parseNodeTime(rfc string, ms int64) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms)
	}
	if strings.TrimSpace(rfc) != "" {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(rfc)); err == nil {
			return t
		}
	}
	return time.Time{}
}

func runeLen(s string) int {
	return len([]rune(s))
}

// trimMetadataSnippet trims short metadata strings (such as node titles or keyword snippets)
// cleanly to maxRunes runes, preferring punctuation or whitespace boundaries.
func trimMetadataSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	const suffix = "…"
	suffixRunes := runeLen(suffix)
	if maxRunes <= suffixRunes+1 {
		return string(runes[:maxRunes])
	}
	limit := maxRunes - suffixRunes
	for i := limit - 1; i >= 0; i-- {
		if isSentenceBoundaryAt(runes, i) {
			if cand := strings.TrimSpace(string(runes[:i+1])); cand != "" {
				return cand
			}
		}
	}
	for i := limit - 1; i >= limit/2; i-- {
		r := runes[i]
		if r == '，' || r == '、' || r == '；' || r == ',' || r == ';' || r == ':' || unicode.IsSpace(r) {
			if cand := strings.TrimSpace(string(runes[:i])); cand != "" {
				return cand + suffix
			}
		}
	}
	return strings.TrimSpace(string(runes[:limit])) + suffix
}

func isSentenceBoundaryAt(runes []rune, idx int) bool {
	if idx < 0 || idx >= len(runes) {
		return false
	}
	r := runes[idx]
	switch r {
	case '。', '！', '？', '!', '?':
		return true
	case '.':
		// Do not treat decimal numbers, version numbers (e.g. v2.10, 3.14), or dotted
		// identifiers/filenames (e.g. hub.yaml, foo.bar) as sentence terminators.
		hasPrev := idx > 0
		hasNext := idx+1 < len(runes)
		if hasNext && unicode.IsDigit(runes[idx+1]) {
			return false
		}
		if hasPrev && unicode.IsDigit(runes[idx-1]) && hasNext && (unicode.IsDigit(runes[idx+1]) || unicode.IsLetter(runes[idx+1])) {
			return false
		}
		if hasPrev && unicode.IsLetter(runes[idx-1]) && hasNext && unicode.IsLetter(runes[idx+1]) {
			return false
		}
		return true
	default:
		return false
	}
}
