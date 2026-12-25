package speech

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeStatusMatchesPlatform(t *testing.T) {
	st := ProbeStatus()
	if st.Platform != runtime.GOOS {
		t.Fatalf("expected platform %q, got %q", runtime.GOOS, st.Platform)
	}
	if runtime.GOOS == "darwin" {
		if !st.Available || st.Engine != EngineAppleNative || !st.SupportsContextualStrings {
			t.Fatalf("expected darwin apple_native available status, got %+v", st)
		}
	} else {
		if st.Available {
			t.Fatalf("expected non-darwin status unavailable, got %+v", st)
		}
	}
}

func TestSanitizeContextualStringsAndSplitPromptTerms(t *testing.T) {
	longTerm := strings.Repeat("a", 200)
	raw := make([]string, 0, 80)
	raw = append(raw, "  hebi8-Orbit ", "HEBI8-ORBIT", "", "  ", "zero\x00byte", longTerm)
	for i := 0; i < 70; i++ {
		raw = append(raw, "term-"+string(rune('A'+i%26))+"-"+strings.Repeat("x", i%5+1)+string(rune('0'+i/26)))
	}

	got := SanitizeContextualStrings(raw)
	if len(got) != MaxContextualStrings {
		t.Fatalf("expected %d contextual strings, got %d", MaxContextualStrings, len(got))
	}
	if got[0] != "hebi8-Orbit" {
		t.Fatalf("expected first term hebi8-Orbit, got %q", got[0])
	}
	if got[1] != "zerobyte" {
		t.Fatalf("expected NUL stripped to zerobyte, got %q", got[1])
	}
	if len([]rune(got[2])) != MaxContextualStringRunes {
		t.Fatalf("expected rune truncation to %d, got %d", MaxContextualStringRunes, len([]rune(got[2])))
	}

	split := SplitPromptTerms("Hebi8, Ryugi，Spine; h8s；\nhebi8\r\nACP")
	want := []string{"Hebi8", "Ryugi", "Spine", "h8s", "ACP"}
	if len(split) != len(want) {
		t.Fatalf("SplitPromptTerms mismatch: got %v want %v", split, want)
	}
	for i := range want {
		if split[i] != want[i] {
			t.Fatalf("SplitPromptTerms[%d] = %q, want %q", i, split[i], want[i])
		}
	}
}

func TestJoinTranscriptBoundaries(t *testing.T) {
	cases := []struct {
		a, b, want string
	}{
		{"", "你好", "你好"},
		{"你好", "", "你好"},
		{"你好", "世界", "你好世界"},
		{"打开", "Orbit", "打开Orbit"},
		{"Orbit", "测试", "Orbit测试"},
		{"hello", "world", "hello world"},
		{"v2", "build", "v2 build"},
		{"hello,", "world", "hello,world"},
	}
	for _, tc := range cases {
		if got := JoinTranscript(tc.a, tc.b); got != tc.want {
			t.Errorf("JoinTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestStreamEventMarshalJSON(t *testing.T) {
	raw, err := json.Marshal(StreamEvent{Type: "transcript", Text: "hi", IsFinal: false})
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	if string(raw) != `{"type":"transcript","text":"hi","isFinal":false}` {
		t.Fatalf("unexpected transcript JSON: %s", raw)
	}
	rawLvl, err := json.Marshal(StreamEvent{Type: "level", RMS: 0})
	if err != nil {
		t.Fatalf("marshal level: %v", err)
	}
	if string(rawLvl) != `{"type":"level","rms":0}` {
		t.Fatalf("unexpected level JSON: %s", rawLvl)
	}
}

type fakeLiveSession struct {
	stopCalled   atomic.Bool
	cancelCalled atomic.Bool
	done         chan struct{}
	onStop       func()
	onCancel     func()
	closeOnce    sync.Once
}

func newFakeLiveSession(onStop, onCancel func()) *fakeLiveSession {
	return &fakeLiveSession{
		done:     make(chan struct{}),
		onStop:   onStop,
		onCancel: onCancel,
	}
}

func (f *fakeLiveSession) finish() {
	f.closeOnce.Do(func() { close(f.done) })
}

func (f *fakeLiveSession) Stop() {
	f.stopCalled.Store(true)
	if f.onStop != nil {
		f.onStop()
	}
	f.finish()
}

func (f *fakeLiveSession) Cancel() {
	f.cancelCalled.Store(true)
	if f.onCancel != nil {
		f.onCancel()
	}
	f.finish()
}

func (f *fakeLiveSession) Done() <-chan struct{} {
	return f.done
}

func TestManagerPreservesStopDuringAsyncStartup(t *testing.T) {
	started := make(chan struct{})
	releaseStart := make(chan struct{})
	var fake *fakeLiveSession

	mgr := NewManagerWithStarter(func(ctx context.Context, opts StreamOptions, onEvent func(StreamEvent)) (LiveSession, error) {
		close(started)
		<-releaseStart
		fake = newFakeLiveSession(func() {
			onEvent(StreamEvent{Type: "transcript", Text: "flushed", IsFinal: true})
		}, nil)
		return fake, nil
	})

	var (
		mu     sync.Mutex
		events []StreamEvent
	)
	runDone := make(chan error, 1)
	go func() {
		runDone <- mgr.Run(context.Background(), "s1", StreamOptions{Locale: "zh-CN"}, func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})
	}()

	<-started
	if !mgr.Stop("s1") {
		t.Fatalf("expected Stop(s1) during startup to match active session")
	}
	close(releaseStart)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Run to exit after Stop during startup")
	}

	if fake == nil || !fake.stopCalled.Load() {
		t.Fatalf("expected Stop() to be delivered to newly started session")
	}
	if fake.cancelCalled.Load() {
		t.Fatalf("did not expect Cancel() when Stop() was requested")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Text != "flushed" || !events[0].IsFinal || events[1].Type != "ended" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestManagerPreservesCancelDuringAsyncStartup(t *testing.T) {
	started := make(chan struct{})
	var sawCanceled atomic.Bool

	mgr := NewManagerWithStarter(func(ctx context.Context, opts StreamOptions, onEvent func(StreamEvent)) (LiveSession, error) {
		close(started)
		<-ctx.Done()
		sawCanceled.Store(true)
		return nil, ctx.Err()
	})

	var events []StreamEvent
	var mu sync.Mutex
	runDone := make(chan error, 1)
	go func() {
		runDone <- mgr.Run(context.Background(), "s-cancel", StreamOptions{}, func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})
	}()

	<-started
	if !mgr.Cancel("s-cancel") {
		t.Fatalf("expected Cancel to match active starting session")
	}

	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled Run")
	}

	if !sawCanceled.Load() {
		t.Fatalf("expected starter ctx to be cancelled immediately")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].Type != "ended" {
		t.Fatalf("expected single ended event on cancel, got %+v", events)
	}
}

func TestManagerSerializesConcurrentGenerationsWithZeroOverlap(t *testing.T) {
	var (
		activeCount atomic.Int32
		maxOverlap  atomic.Int32
		startsCount atomic.Int32
	)
	firstReady := make(chan struct{})
	secondReady := make(chan struct{})

	mgr := NewManagerWithStarter(func(ctx context.Context, opts StreamOptions, onEvent func(StreamEvent)) (LiveSession, error) {
		n := activeCount.Add(1)
		for {
			cur := maxOverlap.Load()
			if n <= cur || maxOverlap.CompareAndSwap(cur, n) {
				break
			}
		}
		idx := startsCount.Add(1)
		sess := newFakeLiveSession(nil, nil)
		sess.onCancel = func() {
			// Simulate brief hardware teardown latency before releasing mic.
			time.Sleep(30 * time.Millisecond)
			activeCount.Add(-1)
		}
		sess.onStop = func() {
			activeCount.Add(-1)
		}
		onEvent(StreamEvent{Type: "listening", Engine: EngineAppleNative})
		if idx == 1 {
			close(firstReady)
		} else if idx == 2 {
			close(secondReady)
		}
		return sess, nil
	})

	done1 := make(chan error, 1)
	go func() {
		done1 <- mgr.Run(context.Background(), "gen-1", StreamOptions{}, nil)
	}()
	<-firstReady

	done2 := make(chan error, 1)
	go func() {
		done2 <- mgr.Run(context.Background(), "gen-2", StreamOptions{}, nil)
	}()
	<-secondReady

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("gen-1 did not finish before gen-2 started")
	}

	if maxOverlap.Load() > 1 {
		t.Fatalf("detected overlapping microphone sessions: maxOverlap=%d", maxOverlap.Load())
	}

	mgr.Close()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("gen-2 did not terminate on Manager.Close")
	}
	if err := mgr.Run(context.Background(), "gen-3", StreamOptions{}, nil); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("expected ErrManagerClosed after Close, got %v", err)
	}
}
