package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/speech"
)

type stubSpeechSession struct {
	onStop   func()
	onCancel func()
	done     chan struct{}
	once     sync.Once
}

func newStubSpeechSession(onStop, onCancel func()) *stubSpeechSession {
	return &stubSpeechSession{
		onStop:   onStop,
		onCancel: onCancel,
		done:     make(chan struct{}),
	}
}

func (s *stubSpeechSession) Stop() {
	if s.onStop != nil {
		s.onStop()
	}
	s.once.Do(func() { close(s.done) })
}

func (s *stubSpeechSession) Cancel() {
	if s.onCancel != nil {
		s.onCancel()
	}
	s.once.Do(func() { close(s.done) })
}

func (s *stubSpeechSession) Done() <-chan struct{} {
	return s.done
}

func TestLoopbackGatewayLocalSpeechAuthAndLifecycle(t *testing.T) {
	started := make(chan struct{}, 1)
	mgr := speech.NewManagerWithStarter(func(ctx context.Context, opts speech.StreamOptions, onEvent func(speech.StreamEvent)) (speech.LiveSession, error) {
		if !opts.AllowAuthPrompt {
			t.Errorf("desktop local speech must pass AllowAuthPrompt=true")
		}
		onEvent(speech.StreamEvent{Type: "listening", Engine: speech.EngineAppleNative})
		onEvent(speech.StreamEvent{Type: "transcript", Text: "hello", IsFinal: false})
		select {
		case started <- struct{}{}:
		default:
		}
		return newStubSpeechSession(func() {
			onEvent(speech.StreamEvent{Type: "transcript", Text: "hello orbit", IsFinal: true})
		}, nil), nil
	})
	defer mgr.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir:      t.TempDir(),
		SpeechManager: mgr,
		SpeechProbe: func() speech.Status {
			return speech.Status{Available: true, Engine: speech.EngineAppleNative, SupportsContextualStrings: true, Platform: "darwin"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	cookie, _ := mustBootCookie(t, gw, "/")

	// 1. Missing gateway cookie rejected with 403.
	respNoCookie, err := http.Get(gw.Origin() + "/api/local-speech/status")
	if err != nil {
		t.Fatal(err)
	}
	respNoCookie.Body.Close()
	if respNoCookie.StatusCode != http.StatusForbidden {
		t.Fatalf("status without cookie=%d want 403", respNoCookie.StatusCode)
	}

	// 2. Cross-origin request rejected with 403 even with valid cookie.
	reqBadOrigin, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/local-speech/status", nil)
	reqBadOrigin.AddCookie(cookie)
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	respBadOrigin, err := http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	respBadOrigin.Body.Close()
	if respBadOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status=%d want 403", respBadOrigin.StatusCode)
	}

	// 3. Valid status request returns probed capabilities.
	reqStatus, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/local-speech/status", nil)
	reqStatus.AddCookie(cookie)
	reqStatus.Header.Set("Origin", gw.Origin())
	respStatus, err := http.DefaultClient.Do(reqStatus)
	if err != nil {
		t.Fatal(err)
	}
	defer respStatus.Body.Close()
	if respStatus.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", respStatus.StatusCode)
	}
	var st speech.Status
	if err := json.NewDecoder(respStatus.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if !st.Available || st.Engine != speech.EngineAppleNative {
		t.Fatalf("unexpected speech status: %+v", st)
	}

	// 4. POST /start without X-Orbit-Request or wrong Content-Type rejected.
	reqNoHeader, _ := http.NewRequest(http.MethodPost, gw.Origin()+"/api/local-speech/start", strings.NewReader(`{"sessionId":"s1"}`))
	reqNoHeader.AddCookie(cookie)
	reqNoHeader.Header.Set("Origin", gw.Origin())
	reqNoHeader.Header.Set("Content-Type", "application/json")
	respNoHeader, err := http.DefaultClient.Do(reqNoHeader)
	if err != nil {
		t.Fatal(err)
	}
	respNoHeader.Body.Close()
	if respNoHeader.StatusCode != http.StatusForbidden {
		t.Fatalf("missing X-Orbit-Request status=%d want 403", respNoHeader.StatusCode)
	}

	reqBadCT, _ := http.NewRequest(http.MethodPost, gw.Origin()+"/api/local-speech/start", strings.NewReader(`{"sessionId":"s1"}`))
	reqBadCT.AddCookie(cookie)
	reqBadCT.Header.Set("Origin", gw.Origin())
	reqBadCT.Header.Set("X-Orbit-Request", "1")
	reqBadCT.Header.Set("Content-Type", "text/plain")
	respBadCT, err := http.DefaultClient.Do(reqBadCT)
	if err != nil {
		t.Fatal(err)
	}
	respBadCT.Body.Close()
	if respBadCT.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong Content-Type status=%d want 415", respBadCT.StatusCode)
	}

	// 5. Streaming start -> stop flushes final transcript and ended cleanly.
	reqStart, _ := http.NewRequest(http.MethodPost, gw.Origin()+"/api/local-speech/start", strings.NewReader(`{"sessionId":"sess-1","locale":"zh-CN","contextualStrings":["Orbit"]}`))
	reqStart.AddCookie(cookie)
	reqStart.Header.Set("Origin", gw.Origin())
	reqStart.Header.Set("X-Orbit-Request", "1")
	reqStart.Header.Set("Content-Type", "application/json")

	eventsCh := make(chan []speech.StreamEvent, 1)
	go func() {
		resp, err := http.DefaultClient.Do(reqStart)
		if err != nil {
			eventsCh <- nil
			return
		}
		defer resp.Body.Close()
		var got []speech.StreamEvent
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			var ev speech.StreamEvent
			if err := json.Unmarshal(scanner.Bytes(), &ev); err == nil {
				got = append(got, ev)
			}
		}
		eventsCh <- got
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for local speech session to start")
	}

	reqStop, _ := http.NewRequest(http.MethodPost, gw.Origin()+"/api/local-speech/stop", strings.NewReader(`{"sessionId":"sess-1"}`))
	reqStop.AddCookie(cookie)
	reqStop.Header.Set("Origin", gw.Origin())
	reqStop.Header.Set("X-Orbit-Request", "1")
	reqStop.Header.Set("Content-Type", "application/json")
	respStop, err := http.DefaultClient.Do(reqStop)
	if err != nil {
		t.Fatal(err)
	}
	respStop.Body.Close()
	if respStop.StatusCode != http.StatusOK {
		t.Fatalf("stop status=%d want 200", respStop.StatusCode)
	}

	select {
	case got := <-eventsCh:
		if len(got) < 4 || got[0].Type != "listening" || got[len(got)-2].Text != "hello orbit" || !got[len(got)-2].IsFinal || got[len(got)-1].Type != "ended" {
			t.Fatalf("unexpected NDJSON event sequence: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for NDJSON stream to close")
	}
}

func TestSetupLocalSpeechHandlerOriginGuard(t *testing.T) {
	mgr := speech.NewManagerWithStarter(func(ctx context.Context, opts speech.StreamOptions, onEvent func(speech.StreamEvent)) (speech.LiveSession, error) {
		return nil, speech.ErrUnavailable
	})
	defer mgr.Close()

	h := newSetupLocalSpeechHandler(
		func() string { return "http://127.0.0.1:4310" },
		"http://127.0.0.1:43200",
		"http://127.0.0.1:43300",
		mgr,
		func() speech.Status { return speech.Status{Available: false, Platform: "linux"} },
	)

	// Disallowed origin rejected.
	reqBad := httptest.NewRequest(http.MethodGet, "/api/local-speech/status", nil)
	reqBad.Header.Set("Origin", "https://evil.example")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed origin, got %d", recBad.Code)
	}

	// Allowed workbench origin succeeds for status.
	reqOK := httptest.NewRequest(http.MethodGet, "/api/local-speech/status", nil)
	reqOK.Header.Set("Origin", "http://127.0.0.1:43300")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for workbench origin, got %d %s", recOK.Code, recOK.Body.String())
	}

	// POST /cancel without X-Orbit-Request rejected.
	reqCancelNoHdr := httptest.NewRequest(http.MethodPost, "/api/local-speech/cancel", strings.NewReader(`{"sessionId":"x"}`))
	reqCancelNoHdr.Header.Set("Origin", "http://127.0.0.1:43300")
	reqCancelNoHdr.Header.Set("Content-Type", "application/json")
	recCancelNoHdr := httptest.NewRecorder()
	h.ServeHTTP(recCancelNoHdr, reqCancelNoHdr)
	if recCancelNoHdr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without X-Orbit-Request, got %d", recCancelNoHdr.Code)
	}
}
