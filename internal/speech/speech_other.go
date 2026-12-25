//go:build !darwin

package speech

import (
	"context"
	"runtime"
)

// ProbeStatus reports that native Apple speech recognition is unavailable on non-macOS hosts.
func ProbeStatus() Status {
	return Status{
		Available:                 false,
		SupportsContextualStrings: false,
		Platform:                  runtime.GOOS,
	}
}

// TranscribeWAVBytes returns ErrUnavailable on non-macOS hosts.
func TranscribeWAVBytes(_ context.Context, _ []byte, _ TranscribeOptions) (string, error) {
	return "", ErrUnavailable
}

// TranscribeFile returns ErrUnavailable on non-macOS hosts.
func TranscribeFile(_ context.Context, _ string, _ TranscribeOptions) (string, error) {
	return "", ErrUnavailable
}

// StartLiveStream returns ErrUnavailable on non-macOS hosts.
func StartLiveStream(_ context.Context, _ StreamOptions, _ func(StreamEvent)) (LiveSession, error) {
	return nil, ErrUnavailable
}
