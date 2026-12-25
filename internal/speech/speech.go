package speech

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	// MaxContextualStrings caps the number of contextual vocabulary entries forwarded to Apple Speech.
	MaxContextualStrings = 60
	// MaxContextualStringRunes caps each contextual vocabulary entry length in runes.
	MaxContextualStringRunes = 128
	// EngineAppleNative identifies the macOS pure-Go purego/objc Speech framework backend.
	EngineAppleNative = "apple_native"
)

var (
	// ErrUnavailable is returned when native speech recognition is not supported on this host.
	ErrUnavailable = errors.New("native speech recognition unavailable on this platform")
	// ErrNotAllowed is returned when microphone or speech recognition permission is denied or cannot be prompted.
	ErrNotAllowed = errors.New("microphone or speech recognition permission not granted")
	// ErrInvalidAudio is returned when provided audio bytes or file path are empty or unreadable.
	ErrInvalidAudio = errors.New("invalid or empty audio input")
	// ErrAudioCapture is returned when microphone capture fails or produces silent/empty frames.
	ErrAudioCapture = errors.New("microphone audio capture failed")
)

// Status describes native speech recognition capability on the current machine.
type Status struct {
	Available                 bool   `json:"available"`
	Engine                    string `json:"engine,omitempty"`
	SupportsContextualStrings bool   `json:"supportsContextualStrings"`
	Platform                  string `json:"platform"`
}

// TranscribeOptions configures one-shot audio file or WAV byte transcription.
type TranscribeOptions struct {
	Locale            string
	ContextualStrings []string
	// AllowAuthPrompt enables macOS TCC authorization prompts when the process bundle
	// provides the required usage description Info.plist keys.
	AllowAuthPrompt bool
}

// StreamOptions configures live microphone dictation streaming.
type StreamOptions struct {
	Locale            string
	ContextualStrings []string
	// AllowAuthPrompt enables macOS TCC authorization prompts when the process bundle
	// provides the required usage description Info.plist keys.
	AllowAuthPrompt bool
}

// StreamEvent represents one structured NDJSON event emitted by a live dictation session.
type StreamEvent struct {
	Type    string  `json:"type"`
	Engine  string  `json:"engine,omitempty"`
	Text    string  `json:"text,omitempty"`
	IsFinal bool    `json:"isFinal,omitempty"`
	RMS     float64 `json:"rms,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	Code    string  `json:"code,omitempty"`
	Message string  `json:"message,omitempty"`
}

// MarshalJSON encodes canonical event shapes so transcript/level fields stay explicit for NDJSON consumers.
func (e StreamEvent) MarshalJSON() ([]byte, error) {
	switch e.Type {
	case "listening":
		return json.Marshal(struct {
			Type   string `json:"type"`
			Engine string `json:"engine,omitempty"`
		}{Type: e.Type, Engine: e.Engine})
	case "transcript":
		return json.Marshal(struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			IsFinal bool   `json:"isFinal"`
		}{Type: e.Type, Text: e.Text, IsFinal: e.IsFinal})
	case "level":
		return json.Marshal(struct {
			Type string  `json:"type"`
			RMS  float64 `json:"rms"`
		}{Type: e.Type, RMS: e.RMS})
	case "fallback":
		return json.Marshal(struct {
			Type   string `json:"type"`
			Engine string `json:"engine,omitempty"`
			Reason string `json:"reason,omitempty"`
		}{Type: e.Type, Engine: e.Engine, Reason: e.Reason})
	case "error":
		return json.Marshal(struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message,omitempty"`
		}{Type: e.Type, Code: e.Code, Message: e.Message})
	case "ended":
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: e.Type})
	default:
		type rawEvent StreamEvent
		return json.Marshal(rawEvent(e))
	}
}

// LiveSession controls an active native microphone dictation stream.
type LiveSession interface {
	// Stop ends audio capture and flushes trailing speech recognition tokens before closing Done().
	Stop()
	// Cancel aborts capture and recognition immediately without flushing partial tokens.
	Cancel()
	// Done closes once all underlying audio and speech resources have been released.
	Done() <-chan struct{}
}

// StreamStarter starts a live native microphone dictation session.
type StreamStarter func(ctx context.Context, opts StreamOptions, onEvent func(StreamEvent)) (LiveSession, error)

// ErrorCode maps a speech package error to a stable client-facing machine code.
func ErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNotAllowed):
		return "not-allowed"
	case errors.Is(err, ErrAudioCapture):
		return "audio-capture"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrInvalidAudio):
		return "invalid-audio"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "aborted"
	default:
		return "native-error"
	}
}

// SanitizeContextualStrings trims, removes NUL bytes, deduplicates case-insensitively,
// and bounds contextual vocabulary entries to MaxContextualStrings items of at most MaxContextualStringRunes runes.
func SanitizeContextualStrings(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, min(len(raw), MaxContextualStrings))
	for _, item := range raw {
		if len(out) >= MaxContextualStrings {
			break
		}
		clean := strings.TrimSpace(strings.ReplaceAll(item, "\x00", ""))
		if clean == "" {
			continue
		}
		clean = truncateRunes(clean, MaxContextualStringRunes)
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SplitPromptTerms splits a comma/semicolon/newline-delimited prompt string into sanitized contextual strings.
func SplitPromptTerms(prompt string) []string {
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	parts := strings.FieldsFunc(prompt, func(r rune) bool {
		switch r {
		case '\n', '\r', ',', '，', ';', '；':
			return true
		default:
			return false
		}
	})
	return SanitizeContextualStrings(parts)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// JoinTranscript joins two transcript segments cleanly, inserting a single ASCII space
// only when an ASCII alphanumeric boundary meets another ASCII alphanumeric boundary.
func JoinTranscript(left, right string) string {
	a := strings.TrimSpace(left)
	b := strings.TrimSpace(right)
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	lastA, _ := utf8.DecodeLastRuneInString(a)
	firstB, _ := utf8.DecodeRuneInString(b)
	if isASCIIAlphaNum(lastA) && isASCIIAlphaNum(firstB) {
		return a + " " + b
	}
	return a + b
}

// NormalizeLocaleTag normalizes locale identifiers (e.g. "zh_cn" -> "zh-CN") with "zh-CN" default.
func NormalizeLocaleTag(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "_", "-"))
	if s == "" {
		return "zh-CN"
	}
	return s
}
