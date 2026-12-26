package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/speech"
)

func restoreSpeechCLIHooks(t *testing.T) {
	t.Helper()
	origProbe := cliSpeechProbeFn
	origTranscribe := cliSpeechTranscribeFn
	origMgr := cliSpeechNewManagerFn
	t.Cleanup(func() {
		cliSpeechProbeFn = origProbe
		cliSpeechTranscribeFn = origTranscribe
		cliSpeechNewManagerFn = origMgr
	})
}

func TestCLISpeechStatusOnlineAndOffline(t *testing.T) {
	restoreSpeechCLIHooks(t)
	cliSpeechProbeFn = func() speech.Status {
		return speech.Status{Available: true, Engine: speech.EngineAppleNative, SupportsContextualStrings: true, Platform: "darwin"}
	}

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/settings/voice" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protocol.VoiceSettingsView{
			Provider:           protocol.VoiceProviderNative,
			HubNativeAvailable: true,
			PolishEnabled:      true,
			PolishModel:        "qwen2.5:7b",
		})
	}))
	defer hubSrv.Close()

	var stdout, stderr bytes.Buffer
	if err := runSpeech(context.Background(), []string{"status", "--hub", hubSrv.URL, "--json"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("speech status online failed: %v", err)
	}
	var online speechStatusOutput
	if err := json.Unmarshal(stdout.Bytes(), &online); err != nil {
		t.Fatalf("decode online status: %v (%s)", err, stdout.String())
	}
	if !online.Local.Available || !online.HubConnected || online.HubSettings == nil || !online.HubSettings.PolishEnabled {
		t.Fatalf("unexpected online status output: %+v", online)
	}

	// Offline Hub still exits cleanly showing local status.
	hubSrv.Close()
	stdout.Reset()
	stderr.Reset()
	if err := runSpeech(context.Background(), []string{"status", "--hub", hubSrv.URL, "--json"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("speech status offline should succeed gracefully, got %v", err)
	}
	var offline speechStatusOutput
	if err := json.Unmarshal(stdout.Bytes(), &offline); err != nil {
		t.Fatalf("decode offline status: %v", err)
	}
	if !offline.Local.Available || offline.HubConnected {
		t.Fatalf("unexpected offline status output: %+v", offline)
	}
}

func TestCLISpeechTranscribeHubPolishLocalAndFallback(t *testing.T) {
	restoreSpeechCLIHooks(t)
	cliSpeechProbeFn = func() speech.Status {
		return speech.Status{Available: true, Engine: speech.EngineAppleNative, SupportsContextualStrings: true, Platform: "darwin"}
	}
	var localCalled bool
	cliSpeechTranscribeFn = func(_ context.Context, wav []byte, opts speech.TranscribeOptions) (string, error) {
		localCalled = true
		if !opts.AllowAuthPrompt {
			t.Errorf("CLI local transcribe should allow auth prompt")
		}
		return "local-text:" + opts.Locale, nil
	}

	var polishCalls int
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/audio/transcribe":
			_ = r.ParseMultipartForm(1 << 20)
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "missing file", http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(f)
			f.Close()
			if len(raw) == 0 {
				http.Error(w, "empty", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(protocol.AudioTranscribeResponse{Text: "raw hub transcript"})
		case "/api/settings/voice":
			_ = json.NewEncoder(w).Encode(protocol.VoiceSettingsView{
				Provider:      protocol.VoiceProviderExternal,
				PolishEnabled: true,
			})
		case "/api/audio/polish":
			polishCalls++
			_ = json.NewEncoder(w).Encode(protocol.AudioPolishResponse{Text: "polished hub transcript"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hubSrv.Close()

	tmpFile := filepath.Join(t.TempDir(), "sample.wav")
	if err := os.WriteFile(tmpFile, []byte("RIFFsamplewav"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Hub transcribe + automatic polish (positional file before flags).
	var stdout, stderr bytes.Buffer
	if err := runSpeech(context.Background(), []string{"transcribe", tmpFile, "--lang", "en-US", "--prompt", "Orbit", "--hub", hubSrv.URL, "--json"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("hub transcribe failed: %v", err)
	}
	var res1 struct {
		Text     string `json:"text"`
		Source   string `json:"source"`
		Polished bool   `json:"polished"`
	}
	_ = json.Unmarshal(stdout.Bytes(), &res1)
	if res1.Text != "polished hub transcript" || res1.Source != "hub" || !res1.Polished || polishCalls != 1 {
		t.Fatalf("unexpected hub+polish result: %+v polishCalls=%d", res1, polishCalls)
	}

	// 2. --no-polish skips polish call.
	stdout.Reset()
	if err := runSpeech(context.Background(), []string{"transcribe", "-", "--no-polish", "--hub", hubSrv.URL, "--json"}, bytes.NewReader([]byte("RIFFstdinwav")), &stdout, &stderr); err != nil {
		t.Fatalf("stdin transcribe --no-polish failed: %v", err)
	}
	var res2 struct {
		Text     string `json:"text"`
		Polished bool   `json:"polished"`
	}
	_ = json.Unmarshal(stdout.Bytes(), &res2)
	if res2.Text != "raw hub transcript" || res2.Polished || polishCalls != 1 {
		t.Fatalf("expected --no-polish to skip polish, got %+v polishCalls=%d", res2, polishCalls)
	}

	// 3. --local calls local engine directly.
	stdout.Reset()
	localCalled = false
	if err := runSpeech(context.Background(), []string{"transcribe", tmpFile, "--local", "--lang", "ja-JP"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("--local transcribe failed: %v", err)
	}
	if !localCalled || strings.TrimSpace(stdout.String()) != "local-text:ja-JP" {
		t.Fatalf("unexpected --local output: called=%v out=%q", localCalled, stdout.String())
	}

	// 4. Unreachable Hub falls back cleanly to local native engine.
	hubSrv.Close()
	stdout.Reset()
	localCalled = false
	if err := runSpeech(context.Background(), []string{"transcribe", tmpFile, "--hub", hubSrv.URL, "--lang", "zh-CN", "--json"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("offline fallback transcribe failed: %v", err)
	}
	if !localCalled || !strings.Contains(stdout.String(), `"source": "local"`) {
		t.Fatalf("expected local fallback, got called=%v out=%s", localCalled, stdout.String())
	}
}

func TestCLISpeechConfigPatchAndClearKey(t *testing.T) {
	var lastReq protocol.UpdateVoiceSettingsRequest
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/settings/voice" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&lastReq)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protocol.VoiceSettingsView{
			Provider:      protocol.VoiceProviderExternal,
			EndpointURL:   "http://127.0.0.1:8000",
			Model:         "whisper-1",
			HasAPIKey:     lastReq.APIKey != nil && *lastReq.APIKey != "",
			PolishEnabled: true,
			TTSEnabled:    true,
			TTSEndpointURL: "http://127.0.0.1:8766",
			TTSModel:      "Irodori-TTS-v4.1-Small-MF-fp16",
			TTSVoice:      "assistant-ja",
			TTSSpokenLang: "ja-JP",
		})
	}))
	defer hubSrv.Close()

	var stdout, stderr bytes.Buffer
	err := runSpeech(context.Background(), []string{
		"config",
		"--hub", hubSrv.URL,
		"--provider", "external",
		"--endpoint", "http://127.0.0.1:8000",
		"--model", "whisper-1",
		"--api-key", "sk-test-123",
		"--vocab", "Hebi8, Spine",
		"--polish", "on",
		"--polish-endpoint", "http://127.0.0.1:11434",
		"--polish-model", "qwen2.5:7b",
		"--tts", "on",
		"--tts-endpoint", "http://127.0.0.1:8766",
		"--tts-model", "Irodori-TTS-v4.1-Small-MF-fp16",
		"--tts-voice", "assistant-ja",
		"--tts-lang", "ja-JP",
		"--json",
	}, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("speech config patch failed: %v", err)
	}
	if lastReq.Provider == nil || *lastReq.Provider != protocol.VoiceProviderExternal ||
		lastReq.APIKey == nil || *lastReq.APIKey != "sk-test-123" ||
		lastReq.PolishEnabled == nil || !*lastReq.PolishEnabled ||
		lastReq.TTSEnabled == nil || !*lastReq.TTSEnabled ||
		lastReq.TTSEndpointURL == nil || *lastReq.TTSEndpointURL != "http://127.0.0.1:8766" ||
		lastReq.TTSModel == nil || *lastReq.TTSModel != "Irodori-TTS-v4.1-Small-MF-fp16" ||
		lastReq.TTSVoice == nil || *lastReq.TTSVoice != "assistant-ja" ||
		lastReq.TTSSpokenLang == nil || *lastReq.TTSSpokenLang != "ja-JP" {
		t.Fatalf("unexpected PATCH payload: %+v", lastReq)
	}

	// Clear API key sends explicit empty string pointer.
	stdout.Reset()
	if err := runSpeech(context.Background(), []string{"config", "--hub", hubSrv.URL, "--clear-api-key", "--json"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("speech config --clear-api-key failed: %v", err)
	}
	if lastReq.APIKey == nil || *lastReq.APIKey != "" {
		t.Fatalf("expected empty apiKey pointer on --clear-api-key, got %+v", lastReq.APIKey)
	}
}

type cliFakeLiveSession struct {
	onStop   func()
	onCancel func()
	done     chan struct{}
	once     sync.Once
}

func (f *cliFakeLiveSession) Stop() {
	if f.onStop != nil {
		f.onStop()
	}
	f.once.Do(func() { close(f.done) })
}

func (f *cliFakeLiveSession) Cancel() {
	if f.onCancel != nil {
		f.onCancel()
	}
	f.once.Do(func() { close(f.done) })
}

func (f *cliFakeLiveSession) Done() <-chan struct{} { return f.done }

func TestCLISpeechListenNDJSONAndInteractive(t *testing.T) {
	restoreSpeechCLIHooks(t)
	cliSpeechNewManagerFn = func() *speech.Manager {
		return speech.NewManagerWithStarter(func(ctx context.Context, opts speech.StreamOptions, onEvent func(speech.StreamEvent)) (speech.LiveSession, error) {
			onEvent(speech.StreamEvent{Type: "listening", Engine: speech.EngineAppleNative})
			onEvent(speech.StreamEvent{Type: "transcript", Text: "partial", IsFinal: false})
			return &cliFakeLiveSession{
				done: make(chan struct{}),
				onStop: func() {
					onEvent(speech.StreamEvent{Type: "transcript", Text: "final flushed line", IsFinal: true})
				},
			}, nil
		})
	}

	// 1. --ndjson receives "stop\n" + EOF and flushes final transcript cleanly without cancel override.
	var stdout, stderr bytes.Buffer
	err := runSpeech(context.Background(), []string{"listen", "--ndjson", "--lang", "zh-CN", "--prompt", "Orbit"}, strings.NewReader("stop\n"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("speech listen --ndjson failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected >=4 NDJSON events, got %d: %s", len(lines), stdout.String())
	}
	if !strings.Contains(lines[0], `"type":"listening"`) || !strings.Contains(lines[len(lines)-2], `"final flushed line"`) || !strings.Contains(lines[len(lines)-1], `"type":"ended"`) {
		t.Fatalf("unexpected NDJSON sequence: %v", lines)
	}

	// 2. Interactive mode stops on Enter and outputs final transcript to stdout.
	stdout.Reset()
	stderr.Reset()
	if err := runSpeech(context.Background(), []string{"stream", "--lang", "en-US"}, strings.NewReader("\n"), &stdout, &stderr); err != nil {
		t.Fatalf("interactive speech stream failed: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "final flushed line" {
		t.Fatalf("expected final flushed line on stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Listening...") {
		t.Fatalf("expected listening status on stderr, got %q", stderr.String())
	}
}

func TestCLISpeechListenEarlyCancelAndEOFNeverHang(t *testing.T) {
	restoreSpeechCLIHooks(t)
	cliSpeechNewManagerFn = func() *speech.Manager {
		return speech.NewManagerWithStarter(func(ctx context.Context, opts speech.StreamOptions, onEvent func(speech.StreamEvent)) (speech.LiveSession, error) {
			onEvent(speech.StreamEvent{Type: "listening", Engine: speech.EngineAppleNative})
			return &cliFakeLiveSession{done: make(chan struct{})}, nil
		})
	}

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"immediate-cancel", "cancel\n"},
		{"immediate-eof", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 50; i++ {
				var stdout, stderr bytes.Buffer
				err := runSpeech(context.Background(), []string{"listen", "--ndjson"}, strings.NewReader(tc.input), &stdout, &stderr)
				if err != nil {
					t.Fatalf("iter %d: unexpected error: %v", i, err)
				}
				if !strings.Contains(stdout.String(), `"type":"ended"`) {
					t.Fatalf("iter %d: missing ended event in %q", i, stdout.String())
				}
			}
		})
	}
}
