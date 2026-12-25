package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/speech"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func newVoiceTestHub(t *testing.T) *Server {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(t.Context(), tmp+"/orbit.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = tmp + "/data"
	cfg.ConfigDir = tmp + "/cfg"
	cfg.DevToken = "dev-secret"
	cfg.DisableAutoBus = true
	srv, err := NewServer(t.Context(), ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		DisableAutoBus: true,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() {
		srv.Shutdown()
		_ = st.Close()
	})
	return srv
}

func buildMultipartAudioBody(t *testing.T, audio []byte, fields map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "dictation.wav")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(audio); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	return &buf, mw.FormDataContentType()
}

func TestVoiceSettingsSanitizationPersistenceAndWorkerRestriction(t *testing.T) {
	s := newVoiceTestHub(t)

	s.SetVoiceHooksForTest(func() speech.Status {
		return speech.Status{Available: true, Engine: speech.EngineAppleNative, SupportsContextualStrings: true, Platform: "darwin"}
	}, nil, nil)

	// 1. Default GET returns native provider + dynamic hubNativeAvailable=true and hasApiKey=false.
	req := httptest.NewRequest(http.MethodGet, "/api/settings/voice", nil)
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/settings/voice status=%d body=%s", w.Code, w.Body.String())
	}
	var initial protocol.VoiceSettingsView
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial voice settings: %v", err)
	}
	if initial.Provider != protocol.VoiceProviderNative || !initial.HubNativeAvailable || initial.HasAPIKey || initial.PolishEnabled {
		t.Fatalf("unexpected initial voice settings: %+v", initial)
	}

	// 2. PATCH updates fields + secret key without ever echoing secret in response.
	secretKey := "sk-voice-super-secret-value-123"
	patchBody := `{"provider":"external","endpointUrl":"http://127.0.0.1:8000/v1","model":"whisper-large-v3","apiKey":"` + secretKey + `","customVocabulary":"Hebi8, Ryugi","polishEnabled":true,"polishEndpointUrl":"http://127.0.0.1:11434","polishModel":"qwen2.5:7b"}`
	req2 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(patchBody))
	req2.RemoteAddr = "127.0.0.1:4310"
	req2.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req2.Header.Set("X-Orbit-Request", "1")
	w2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("PATCH /api/settings/voice status=%d body=%s", w2.Code, w2.Body.String())
	}
	if strings.Contains(w2.Body.String(), secretKey) {
		t.Fatalf("plaintext apiKey leaked in PATCH response: %s", w2.Body.String())
	}
	var updated protocol.VoiceSettingsView
	if err := json.Unmarshal(w2.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated voice settings: %v", err)
	}
	if updated.Provider != protocol.VoiceProviderExternal || !updated.HasAPIKey || !updated.PolishEnabled || updated.CustomVocabulary != "Hebi8, Ryugi" {
		t.Fatalf("unexpected updated voice settings: %+v", updated)
	}

	// 3. Partial PATCH with omitted apiKey preserves stored secret; empty string clears it.
	req3 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"model":"whisper-turbo"}`))
	req3.RemoteAddr = "127.0.0.1:4310"
	req3.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req3.Header.Set("X-Orbit-Request", "1")
	w3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("partial PATCH status=%d body=%s", w3.Code, w3.Body.String())
	}
	var afterPartial protocol.VoiceSettingsView
	_ = json.Unmarshal(w3.Body.Bytes(), &afterPartial)
	if !afterPartial.HasAPIKey || afterPartial.Model != "whisper-turbo" {
		t.Fatalf("partial PATCH should preserve apiKey and update model: %+v", afterPartial)
	}

	// Bootstrap embeds voiceSettings cleanly without leaking apiKey.
	bootReq := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	bootReq.RemoteAddr = "127.0.0.1:4310"
	bootReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	bootW := httptest.NewRecorder()
	s.Handler().ServeHTTP(bootW, bootReq)
	if bootW.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", bootW.Code, bootW.Body.String())
	}
	if strings.Contains(bootW.Body.String(), secretKey) {
		t.Fatalf("apiKey leaked in /api/bootstrap response")
	}
	var boot protocol.BootstrapResponse
	_ = json.Unmarshal(bootW.Body.Bytes(), &boot)
	if boot.VoiceSettings == nil || !boot.VoiceSettings.HasAPIKey || !boot.VoiceSettings.HubNativeAvailable {
		t.Fatalf("bootstrap missing voiceSettings: %+v", boot.VoiceSettings)
	}

	// Clear apiKey with empty string.
	req4 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"apiKey":""}`))
	req4.RemoteAddr = "127.0.0.1:4310"
	req4.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req4.Header.Set("X-Orbit-Request", "1")
	w4 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w4, req4)
	if w4.Code != http.StatusOK {
		t.Fatalf("clear apiKey PATCH status=%d body=%s", w4.Code, w4.Body.String())
	}
	var afterClear protocol.VoiceSettingsView
	_ = json.Unmarshal(w4.Body.Bytes(), &afterClear)
	if afterClear.HasAPIKey {
		t.Fatalf("expected apiKey cleared, got %+v", afterClear)
	}

	// Invalid endpoint scheme rejected.
	badReq := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"endpointUrl":"file:///etc/passwd"}`))
	badReq.RemoteAddr = "127.0.0.1:4310"
	badReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	badReq.Header.Set("X-Orbit-Request", "1")
	badW := httptest.NewRecorder()
	s.Handler().ServeHTTP(badW, badReq)
	if badW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid scheme, got %d %s", badW.Code, badW.Body.String())
	}

	// Worker-bound client token MUST receive 403 ERR_WORKER_RESTRICTED on PATCH /api/settings/voice.
	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-node', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	workerToken, _, err := s.store.CreateClientToken(t.Context(), "worker-cli", "cli", "worker-node")
	if err != nil {
		t.Fatal(err)
	}
	wReq := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"provider":"native"}`))
	wReq.RemoteAddr = "127.0.0.1:5000"
	wReq.Header.Set("Authorization", "Bearer "+workerToken)
	wRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusForbidden || !strings.Contains(wRec.Body.String(), "ERR_WORKER_RESTRICTED") {
		t.Fatalf("worker PATCH /api/settings/voice expected 403 ERR_WORKER_RESTRICTED, got %d %s", wRec.Code, wRec.Body.String())
	}
}

func TestAudioTranscribeNativeFallbackExternalForwardAndLimit(t *testing.T) {
	s := newVoiceTestHub(t)

	var (
		nativeCalled bool
		nativeLocale string
		nativeTerms  []string
		nativePrompt bool
	)
	s.SetVoiceHooksForTest(
		func() speech.Status {
			return speech.Status{Available: true, Engine: speech.EngineAppleNative, SupportsContextualStrings: true, Platform: "darwin"}
		},
		func(_ context.Context, wav []byte, opts speech.TranscribeOptions) (string, error) {
			nativeCalled = true
			nativeLocale = opts.Locale
			nativeTerms = opts.ContextualStrings
			nativePrompt = opts.AllowAuthPrompt
			if len(wav) == 0 {
				return "", speech.ErrInvalidAudio
			}
			return "原生 Hub 兜底转写成功", nil
		},
		nil,
	)

	// 1. Default native mode uses Hub native speech with AllowAuthPrompt=false.
	body, ct := buildMultipartAudioBody(t, []byte("RIFFmockwav"), map[string]string{
		"language": "zh",
		"prompt":   "Hebi8, Ryugi",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/audio/transcribe", body)
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req.Header.Set("X-Orbit-Request", "1")
	req.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("native transcribe status=%d body=%s", w.Code, w.Body.String())
	}
	if !nativeCalled || nativePrompt || nativeLocale != "zh-CN" || len(nativeTerms) < 2 {
		t.Fatalf("unexpected native call args: called=%v prompt=%v locale=%q terms=%v", nativeCalled, nativePrompt, nativeLocale, nativeTerms)
	}
	var trResp protocol.AudioTranscribeResponse
	_ = json.Unmarshal(w.Body.Bytes(), &trResp)
	if trResp.Text != "原生 Hub 兜底转写成功" {
		t.Fatalf("unexpected native transcribe text: %+v", trResp)
	}

	// 2. External OpenAI-compatible ASR forwarding + API key redaction on error.
	secretKey := "sk-ext-asr-secret-999"
	failUpstream := false
	upstream := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("unexpected external ASR path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+secretKey {
			t.Errorf("missing Bearer auth header: %q", r.Header.Get("Authorization"))
		}
		if failUpstream {
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(rw, "invalid key "+secretKey)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("parse upstream multipart: %v", err)
		}
		if r.FormValue("model") != "whisper-v3" || r.FormValue("language") != "en" {
			t.Errorf("unexpected multipart fields model=%q lang=%q", r.FormValue("model"), r.FormValue("language"))
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, `{"text":"external asr ok"}`)
	}))
	defer upstream.Close()

	s.SetVoiceHooksForTest(
		func() speech.Status { return speech.Status{Available: false, Platform: "linux"} },
		nil,
		upstream.Client(),
	)

	cfgBody := `{"provider":"external","endpointUrl":"` + upstream.URL + `","model":"whisper-v3","apiKey":"` + secretKey + `"}`
	cfgReq := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(cfgBody))
	cfgReq.RemoteAddr = "127.0.0.1:4310"
	cfgReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfgReq.Header.Set("X-Orbit-Request", "1")
	cfgW := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("save external config failed: %d %s", cfgW.Code, cfgW.Body.String())
	}

	extBody, extCT := buildMultipartAudioBody(t, []byte("RIFFmockwav"), map[string]string{"language": "en"})
	extReq := httptest.NewRequest(http.MethodPost, "/api/audio/transcribe", extBody)
	extReq.RemoteAddr = "127.0.0.1:4310"
	extReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	extReq.Header.Set("X-Orbit-Request", "1")
	extReq.Header.Set("Content-Type", extCT)
	extW := httptest.NewRecorder()
	s.Handler().ServeHTTP(extW, extReq)
	if extW.Code != http.StatusOK {
		t.Fatalf("external transcribe status=%d body=%s", extW.Code, extW.Body.String())
	}
	var extResp protocol.AudioTranscribeResponse
	_ = json.Unmarshal(extW.Body.Bytes(), &extResp)
	if extResp.Text != "external asr ok" {
		t.Fatalf("unexpected external transcribe text: %+v", extResp)
	}

	// Upstream error must redact secretKey completely.
	failUpstream = true
	errBody, errCT := buildMultipartAudioBody(t, []byte("RIFFmockwav"), nil)
	errReq := httptest.NewRequest(http.MethodPost, "/api/audio/transcribe", errBody)
	errReq.RemoteAddr = "127.0.0.1:4310"
	errReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	errReq.Header.Set("X-Orbit-Request", "1")
	errReq.Header.Set("Content-Type", errCT)
	errW := httptest.NewRecorder()
	s.Handler().ServeHTTP(errW, errReq)
	if errW.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on upstream failure, got %d %s", errW.Code, errW.Body.String())
	}
	if strings.Contains(errW.Body.String(), secretKey) {
		t.Fatalf("apiKey leaked in error body: %s", errW.Body.String())
	}

	// 3. Oversized (> 25 MiB) upload returns 413 ERR_AUDIO_TOO_LARGE.
	oversized := bytes.Repeat([]byte{0x01}, maxVoiceAudioBytes+1024)
	bigBody, bigCT := buildMultipartAudioBody(t, oversized, nil)
	bigReq := httptest.NewRequest(http.MethodPost, "/api/audio/transcribe", bigBody)
	bigReq.RemoteAddr = "127.0.0.1:4310"
	bigReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	bigReq.Header.Set("X-Orbit-Request", "1")
	bigReq.Header.Set("Content-Type", bigCT)
	bigW := httptest.NewRecorder()
	s.Handler().ServeHTTP(bigW, bigReq)
	if bigW.Code != http.StatusRequestEntityTooLarge || !strings.Contains(bigW.Body.String(), "ERR_AUDIO_TOO_LARGE") {
		t.Fatalf("expected 413 ERR_AUDIO_TOO_LARGE, got %d %s", bigW.Code, bigW.Body.String())
	}
}

func TestAudioPolishDerivesEndpointAndCleansTranscript(t *testing.T) {
	s := newVoiceTestHub(t)

	var sawPath string
	var sawTemp float64
	var sawModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		var body struct {
			Model       string  `json:"model"`
			Temperature float64 `json:"temperature"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawModel = body.Model
		sawTemp = body.Temperature
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, `{"choices":[{"message":{"content":"请检查 hebi8-Orbit 的 worktree 状态"}}]}`)
	}))
	defer upstream.Close()

	s.SetVoiceHooksForTest(nil, nil, upstream.Client())

	// Configure only endpointUrl (ASR path) and leave polishEndpointUrl empty -> should derive /v1/chat/completions.
	cfgBody := `{"endpointUrl":"` + upstream.URL + `/v1/audio/transcriptions","polishEnabled":true,"polishModel":"qwen2.5:7b"}`
	cfgReq := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(cfgBody))
	cfgReq.RemoteAddr = "127.0.0.1:4310"
	cfgReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfgReq.Header.Set("X-Orbit-Request", "1")
	cfgW := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("save polish config failed: %d %s", cfgW.Code, cfgW.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"呃 请检查 黑笔8 orbit 的 沃克tree 状态","context":"hebi8-Orbit, worktree"}`))
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req.Header.Set("X-Orbit-Request", "1")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("polish status=%d body=%s", w.Code, w.Body.String())
	}
	if sawPath != "/v1/chat/completions" || sawTemp != 0 || sawModel != "qwen2.5:7b" {
		t.Fatalf("unexpected polish upstream call: path=%q temp=%v model=%q", sawPath, sawTemp, sawModel)
	}
	var resp protocol.AudioPolishResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Text != "请检查 hebi8-Orbit 的 worktree 状态" {
		t.Fatalf("unexpected polished text: %+v", resp)
	}

	// Reject > 8000 rune text.
	tooLong := strings.Repeat("字", maxVoicePolishRunes+1)
	longReq := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"`+tooLong+`"}`))
	longReq.RemoteAddr = "127.0.0.1:4310"
	longReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	longReq.Header.Set("X-Orbit-Request", "1")
	longW := httptest.NewRecorder()
	s.Handler().ServeHTTP(longW, longReq)
	if longW.Code != http.StatusBadRequest || !strings.Contains(longW.Body.String(), "ERR_TEXT_TOO_LONG") {
		t.Fatalf("expected 400 ERR_TEXT_TOO_LONG, got %d %s", longW.Code, longW.Body.String())
	}
}
