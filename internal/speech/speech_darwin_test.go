//go:build darwin

package speech

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDarwinTranscribeWAVBytesEndToEnd(t *testing.T) {
	if speechAuthStatusRaw() != authStatusAuthorized {
		t.Skip("Apple Speech recognition not authorized in this test process")
	}
	sayBin, err := exec.LookPath("say")
	if err != nil {
		t.Skip("macOS say utility unavailable")
	}
	afconvertBin, err := exec.LookPath("afconvert")
	if err != nil {
		t.Skip("macOS afconvert utility unavailable")
	}

	tmpDir := t.TempDir()
	aiffPath := filepath.Join(tmpDir, "phrase.aiff")
	wavPath := filepath.Join(tmpDir, "phrase.wav")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, sayBin, "-o", aiffPath, "hello orbit speech test").CombinedOutput(); err != nil {
		t.Skipf("say failed to synthesize speech audio: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, afconvertBin, "-f", "WAVE", "-d", "LEI16@16000", "-c", "1", aiffPath, wavPath).CombinedOutput(); err != nil {
		t.Fatalf("afconvert failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read synthesized wav: %v", err)
	}

	text, err := TranscribeWAVBytes(ctx, wavBytes, TranscribeOptions{
		Locale:            "en-US",
		ContextualStrings: []string{"orbit", "speech"},
		AllowAuthPrompt:   false,
	})
	if err != nil {
		if errors.Is(err, ErrNotAllowed) || errors.Is(err, ErrUnavailable) {
			t.Skipf("native speech recognizer unavailable: %v", err)
		}
		t.Fatalf("TranscribeWAVBytes failed: %v", err)
	}
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "hello") && !strings.Contains(lower, "test") && !strings.Contains(lower, "speech") {
		t.Fatalf("unexpected transcription output: %q", text)
	}
}

func TestDarwinNoBundleDoesNotCrashWhenNotAuthorized(t *testing.T) {
	if speechAuthStatusRaw() == authStatusAuthorized {
		t.Skip("process already has speech authorization; unauthorized guard not exercised here")
	}
	_, err := TranscribeWAVBytes(context.Background(), []byte("RIFF\x00\x00\x00\x00WAVE"), TranscribeOptions{
		Locale:          "en-US",
		AllowAuthPrompt: false,
	})
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("expected ErrNotAllowed without TCC crash, got %v", err)
	}
}
