//go:build darwin

package speech

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/purego"
)

func TestDarwinAutoreleasePoolLocksOSThreadConcurrently(t *testing.T) {
	if err := ensureDarwinSpeech(); err != nil {
		t.Fatalf("ensureDarwinSpeech: %v", err)
	}
	libSys, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if err != nil {
		t.Fatalf("dlopen libSystem: %v", err)
	}
	var pthreadSelf func() uintptr
	purego.RegisterLibFunc(&pthreadSelf, libSys, "pthread_self")

	var migrations atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				withAutoreleasePool(func() {
					before := pthreadSelf()
					runtime.Gosched()
					if loc := resolveSpeechLocale("en-US"); loc != 0 {
						loc.Send(selRelease)
					}
					runtime.Gosched()
					after := pthreadSelf()
					if before != after {
						migrations.Add(1)
					}
				})
			}
		}()
	}
	wg.Wait()
	if got := migrations.Load(); got != 0 {
		t.Fatalf("detected %d OS thread migrations inside withAutoreleasePool", got)
	}
}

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
