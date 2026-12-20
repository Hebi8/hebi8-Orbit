package protocol

import (
	"strings"
)

const MaxRolloverNodeTags = 6

// NormalizeNodeTags trims, deduplicates (preserving order), and caps fold/rollover node tags at maxCount (default 6).
func NormalizeNodeTags(raw []string, maxCount int) []string {
	if maxCount <= 0 {
		maxCount = MaxRolloverNodeTags
	}
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, min(len(raw), maxCount))
	for _, item := range raw {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item), "#"))
		if t == "" {
			continue
		}
		if runes := []rune(t); len(runes) > MaxTaskTagRunes {
			t = string(runes[:MaxTaskTagRunes])
		}
		key := strings.ToLower(t)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
		if len(out) >= maxCount {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
