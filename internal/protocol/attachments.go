package protocol

import (
	"mime"
	"path"
	"strings"
)

const (
	MaxPromptAttachments     = 8
	MaxPromptAttachmentBytes = 32 << 20 // 32 MiB
)

// SanitizePromptAttachmentName strips path components, control characters, and dangerous dot-segments
// from an untrusted attachment filename or staging path segment.
func SanitizePromptAttachmentName(raw, fallback string, maxRunes int) string {
	if fallback == "" {
		fallback = "attachment"
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	base := strings.TrimSpace(path.Base(s))
	if base == "" || base == "." || base == ".." || base == "/" {
		return fallback
	}
	base = strings.ReplaceAll(base, "..", "_")
	base = strings.Trim(base, " .")
	if base == "" || base == "/" {
		return fallback
	}
	if maxRunes > 0 {
		if runes := []rune(base); len(runes) > maxRunes {
			base = string(runes[:maxRunes])
		}
	}
	return base
}

// NormalizePromptAttachmentMime parses and canonicalizes a MIME media type, falling back to
// application/octet-stream when empty or malformed.
func NormalizePromptAttachmentMime(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "application/octet-stream"
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "application/octet-stream"
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "image/jpg" {
		mediaType = "image/jpeg"
	}
	if !strings.Contains(mediaType, "/") {
		return "application/octet-stream"
	}
	return mediaType
}
