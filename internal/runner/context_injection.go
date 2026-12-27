package runner

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const maxContextInjectionContentBytes = 16384

var (
	ctxInjAttrTargetAdapterRe = regexp.MustCompile(`target_adapter="([^"]*)"`)
	ctxInjAttrReasonRe        = regexp.MustCompile(`reason="([^"]*)"`)
)

type contextInjectionTagSpec struct {
	openPrefix string
	closeTag   string
	kind       protocol.ContextInjectionKind
}

var contextInjectionTagSpecs = []contextInjectionTagSpec{
	{
		openPrefix: "<hebi8_fold_opening",
		closeTag:   "</hebi8_fold_opening>",
		kind:       protocol.ContextInjectionHebi8Fold,
	},
	{
		openPrefix: "<cross_adapter_delta",
		closeTag:   "</cross_adapter_delta>",
		kind:       protocol.ContextInjectionCrossAdapter,
	},
	{
		openPrefix: "<session_recovery_opening",
		closeTag:   "</session_recovery_opening>",
		kind:       protocol.ContextInjectionSessionRecovery,
	},
}

// extractContextInjectionMeta inspects the exact prompt text dispatched to drv.Prompt(...)
// and extracts ground-truth metadata strictly when one of the 3 Hub injection wrappers
// (<hebi8_fold_opening>, <cross_adapter_delta>, <session_recovery_opening>) is actually present.
func extractContextInjectionMeta(promptText string) *protocol.ContextInjectionMeta {
	s := strings.TrimSpace(promptText)
	if s == "" {
		return nil
	}

	// Strip optional leading <orbit_contract>...</orbit_contract> prepended when the
	// driver lacks native meta system-prompt support.
	if strings.HasPrefix(s, "<orbit_contract>") {
		if end := strings.Index(s, "</orbit_contract>"); end >= 0 {
			s = strings.TrimSpace(s[end+len("</orbit_contract>"):])
		}
	}

	// Strip optional leading single-line owner presence notice emitted before <hebi8_fold_opening>.
	if strings.HasPrefix(s, "[Owner Presence:") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = strings.TrimSpace(s[nl+1:])
		}
	}

	for _, spec := range contextInjectionTagSpecs {
		if !strings.HasPrefix(s, spec.openPrefix) {
			continue
		}
		afterPrefix := s[len(spec.openPrefix):]
		if len(afterPrefix) == 0 || (afterPrefix[0] != '>' && afterPrefix[0] != ' ' && afterPrefix[0] != '\t' && afterPrefix[0] != '\n' && afterPrefix[0] != '\r') {
			continue
		}
		openEnd := strings.IndexByte(s, '>')
		if openEnd < 0 {
			return nil
		}
		attrs := s[len(spec.openPrefix):openEnd]
		rest := s[openEnd+1:]
		closeIdx := strings.Index(rest, spec.closeTag)
		if closeIdx < 0 {
			return nil
		}
		inner := strings.TrimSpace(rest[:closeIdx])
		if inner == "" {
			return nil
		}

		units := (len(inner) + 2) / 3
		content := truncateUTF8Bytes(inner, maxContextInjectionContentBytes)
		meta := &protocol.ContextInjectionMeta{
			Kind:    spec.kind,
			Units:   units,
			Content: content,
		}
		switch spec.kind {
		case protocol.ContextInjectionCrossAdapter:
			if m := ctxInjAttrTargetAdapterRe.FindStringSubmatch(attrs); len(m) == 2 {
				if adp := strings.TrimSpace(m[1]); adp != "" {
					meta.TargetAdapter = protocol.Adapter(adp)
				}
			}
		case protocol.ContextInjectionSessionRecovery:
			if m := ctxInjAttrReasonRe.FindStringSubmatch(attrs); len(m) == 2 {
				meta.Reason = strings.TrimSpace(m[1])
			}
		}
		return meta
	}

	return nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
