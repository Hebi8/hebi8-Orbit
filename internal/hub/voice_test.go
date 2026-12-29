package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	t.Parallel()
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
	t.Parallel()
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
		if r.FormValue("model") != "whisper-v3" || r.FormValue("language") != "en" || r.FormValue("response_format") != "json" {
			t.Errorf("unexpected multipart fields model=%q lang=%q response_format=%q", r.FormValue("model"), r.FormValue("language"), r.FormValue("response_format"))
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
	t.Parallel()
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

func TestAudioPolishKeyIsolationSuccessRedactionAndDefaultModel(t *testing.T) {
	t.Parallel()
	s := newVoiceTestHub(t)
	secretKey := "sk-isolated-asr-secret-777"

	asrSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		// Simulate an upstream echoing the secret inside a 200 OK payload.
		_, _ = io.WriteString(rw, `{"text":"transcribed with `+secretKey+` echoed"}`)
	}))
	defer asrSrv.Close()

	var (
		polishAuthHeader string
		polishModelSeen  string
	)
	polishSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		polishAuthHeader = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		polishModelSeen = body.Model
		rw.Header().Set("Content-Type", "application/json")
		// Simulate an upstream echoing the secret inside a 200 OK chat response.
		_, _ = io.WriteString(rw, `{"choices":[{"message":{"content":"cleaned `+secretKey+` ok"}}]}`)
	}))
	defer polishSrv.Close()

	s.SetVoiceHooksForTest(nil, nil, asrSrv.Client())

	// Configure ASR on origin A with model=whisper-1 + secretKey, and Polish on DIFFERENT origin B with empty polishModel.
	cfgBody := `{"provider":"external","endpointUrl":"` + asrSrv.URL + `","model":"whisper-1","apiKey":"` + secretKey + `","polishEnabled":true,"polishEndpointUrl":"` + polishSrv.URL + `"}`
	cfgReq := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(cfgBody))
	cfgReq.RemoteAddr = "127.0.0.1:4310"
	cfgReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfgReq.Header.Set("X-Orbit-Request", "1")
	cfgW := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("save dual-origin config failed: %d %s", cfgW.Code, cfgW.Body.String())
	}

	// 1. External ASR 200 OK response must redact secretKey.
	asrBody, asrCT := buildMultipartAudioBody(t, []byte("RIFFmockwav"), nil)
	asrReq := httptest.NewRequest(http.MethodPost, "/api/audio/transcribe", asrBody)
	asrReq.RemoteAddr = "127.0.0.1:4310"
	asrReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	asrReq.Header.Set("X-Orbit-Request", "1")
	asrReq.Header.Set("Content-Type", asrCT)
	asrW := httptest.NewRecorder()
	s.Handler().ServeHTTP(asrW, asrReq)
	if asrW.Code != http.StatusOK {
		t.Fatalf("ASR transcribe failed: %d %s", asrW.Code, asrW.Body.String())
	}
	if strings.Contains(asrW.Body.String(), secretKey) || !strings.Contains(asrW.Body.String(), "[REDACTED]") {
		t.Fatalf("expected secretKey redacted from 200 ASR response, got %s", asrW.Body.String())
	}

	// 2. Polish on a DIFFERENT origin must NOT receive ASR's Authorization header,
	//    must default to gpt-4o-mini (NOT whisper-1), and must redact secretKey from 200 OK body.
	polReq := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"测试口语"}`))
	polReq.RemoteAddr = "127.0.0.1:4310"
	polReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	polReq.Header.Set("X-Orbit-Request", "1")
	polW := httptest.NewRecorder()
	s.Handler().ServeHTTP(polW, polReq)
	if polW.Code != http.StatusOK {
		t.Fatalf("polish failed: %d %s", polW.Code, polW.Body.String())
	}
	if polishAuthHeader != "" {
		t.Fatalf("API key leaked cross-origin to separate Polish endpoint: Authorization=%q", polishAuthHeader)
	}
	if polishModelSeen != defaultVoicePolishModel {
		t.Fatalf("expected default polish model %q (not ASR whisper-1), got %q", defaultVoicePolishModel, polishModelSeen)
	}
	if strings.Contains(polW.Body.String(), secretKey) || !strings.Contains(polW.Body.String(), "[REDACTED]") {
		t.Fatalf("expected secretKey redacted from 200 Polish response, got %s", polW.Body.String())
	}

	// 3. Switching to native and clearing endpointUrl WITHOUT re-supplying apiKey MUST NOT rebind or leak
	//    ASR A's previously saved Bearer token to Polish B's origin.
	cfg2 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"provider":"native","endpointUrl":"","polishEndpointUrl":"`+polishSrv.URL+`"}`))
	cfg2.RemoteAddr = "127.0.0.1:4310"
	cfg2.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfg2.Header.Set("X-Orbit-Request", "1")
	cfgW2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW2, cfg2)
	if cfgW2.Code != http.StatusOK {
		t.Fatalf("switch to native+cloud-polish failed: %d %s", cfgW2.Code, cfgW2.Body.String())
	}
	polishAuthHeader = ""
	polReq2 := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"测试"}`))
	polReq2.RemoteAddr = "127.0.0.1:4310"
	polReq2.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	polReq2.Header.Set("X-Orbit-Request", "1")
	polW2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(polW2, polReq2)
	if polW2.Code != http.StatusOK || polishAuthHeader != "" {
		t.Fatalf("expected stale ASR key NOT to leak to Polish B after clearing endpointUrl, code=%d auth=%q", polW2.Code, polishAuthHeader)
	}

	// 4. Explicitly configuring an API key for native ASR + cloud Polish binds it to Polish B's origin.
	polishKey := "sk-polish-only-secret"
	cfg3 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"provider":"native","endpointUrl":"","polishEndpointUrl":"`+polishSrv.URL+`","apiKey":"`+polishKey+`"}`))
	cfg3.RemoteAddr = "127.0.0.1:4310"
	cfg3.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfg3.Header.Set("X-Orbit-Request", "1")
	cfgW3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW3, cfg3)
	if cfgW3.Code != http.StatusOK {
		t.Fatalf("bind polish key failed: %d %s", cfgW3.Code, cfgW3.Body.String())
	}
	polishAuthHeader = ""
	polReq3 := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"测试"}`))
	polReq3.RemoteAddr = "127.0.0.1:4310"
	polReq3.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	polReq3.Header.Set("X-Orbit-Request", "1")
	polW3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(polW3, polReq3)
	if polW3.Code != http.StatusOK || polishAuthHeader != "Bearer "+polishKey {
		t.Fatalf("expected explicitly bound Polish key to be sent, code=%d auth=%q", polW3.Code, polishAuthHeader)
	}

	// 5. Same-host cross-port HTTP 307 redirect must strip Authorization header.
	var redirectedAuth string
	redirectTargetSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		redirectedAuth = r.Header.Get("Authorization")
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer redirectTargetSrv.Close()

	redirectHopSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, redirectTargetSrv.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer redirectHopSrv.Close()

	cfg4 := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(`{"provider":"native","endpointUrl":"","polishEndpointUrl":"`+redirectHopSrv.URL+`","apiKey":"`+polishKey+`"}`))
	cfg4.RemoteAddr = "127.0.0.1:4310"
	cfg4.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	cfg4.Header.Set("X-Orbit-Request", "1")
	cfgW4 := httptest.NewRecorder()
	s.Handler().ServeHTTP(cfgW4, cfg4)
	if cfgW4.Code != http.StatusOK {
		t.Fatalf("configure redirect hop failed: %d %s", cfgW4.Code, cfgW4.Body.String())
	}
	polReq4 := httptest.NewRequest(http.MethodPost, "/api/audio/polish", strings.NewReader(`{"text":"测试"}`))
	polReq4.RemoteAddr = "127.0.0.1:4310"
	polReq4.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	polReq4.Header.Set("X-Orbit-Request", "1")
	polW4 := httptest.NewRecorder()
	s.Handler().ServeHTTP(polW4, polReq4)
	if polW4.Code != http.StatusOK {
		t.Fatalf("redirected polish failed: %d %s", polW4.Code, polW4.Body.String())
	}
	if redirectedAuth != "" {
		t.Fatalf("expected Authorization stripped across same-host cross-port 307 redirect, got %q", redirectedAuth)
	}
}

func TestAudioSpeechProxyOriginIsolationRedactionAndWorkerRestriction(t *testing.T) {
	t.Parallel()
	s := newVoiceTestHub(t)

	// 1. Unconfigured TTS returns 400 ERR_TTS_NOT_CONFIGURED.
	unconfReq := httptest.NewRequest(http.MethodPost, "/api/audio/speech", strings.NewReader(`{"input":"hello"}`))
	unconfReq.RemoteAddr = "127.0.0.1:4310"
	unconfReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	unconfReq.Header.Set("X-Orbit-Request", "1")
	unconfW := httptest.NewRecorder()
	s.Handler().ServeHTTP(unconfW, unconfReq)
	if unconfW.Code != http.StatusBadRequest || !strings.Contains(unconfW.Body.String(), "ERR_TTS_NOT_CONFIGURED") {
		t.Fatalf("expected 400 ERR_TTS_NOT_CONFIGURED, got %d %s", unconfW.Code, unconfW.Body.String())
	}

	// 2. Table-driven validation on TTS settings & /api/audio/speech inputs.
	for _, tc := range []struct {
		name     string
		method   string
		path     string
		body     string
		wantCode int
		wantErr  string
	}{
		{"invalid tts endpoint scheme", http.MethodPatch, "/api/settings/voice", `{"ttsEndpointUrl":"file:///tmp/tts"}`, http.StatusBadRequest, "ERR_INVALID_TTS_ENDPOINT_URL"},
		{"invalid tts spoken lang", http.MethodPatch, "/api/settings/voice", `{"ttsSpokenLang":"xx-ZZ"}`, http.StatusBadRequest, "ERR_INVALID_TTS_LANG"},
		{"empty speech input", http.MethodPost, "/api/audio/speech", `{"input":"   "}`, http.StatusBadRequest, "ERR_EMPTY_TEXT"},
		{"too long speech input", http.MethodPost, "/api/audio/speech", `{"input":"` + strings.Repeat("あ", maxVoiceSpeechRunes+1) + `"}`, http.StatusBadRequest, "ERR_TEXT_TOO_LONG"},
		{"out of range speed", http.MethodPost, "/api/audio/speech", `{"input":"hi","speed":9.5}`, http.StatusBadRequest, "ERR_INVALID_SPEED"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:4310"
		req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
		req.Header.Set("X-Orbit-Request", "1")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantErr) {
			t.Fatalf("%s: expected %d %s, got %d %s", tc.name, tc.wantCode, tc.wantErr, w.Code, w.Body.String())
		}
	}

	// 3. Origin-bound key isolation: ASR key on origin A must NOT leak to distinct TTS origin B,
	//    while explicit ttsEndpointUrl + apiKey binds origin to TTS B, strips auth across redirects,
	//    and redacts secret in upstream errors.
	asrKey := "sk-asr-origin-only-111"
	ttsKey := "sk-tts-origin-only-222"
	var (
		ttsAuthSeen  string
		ttsPathSeen  string
		ttsModelSeen string
		ttsVoiceSeen string
		failTTS      bool
	)
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ttsAuthSeen = r.Header.Get("Authorization")
		ttsPathSeen = r.URL.Path
		var body struct {
			Model string `json:"model"`
			Voice string `json:"voice"`
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ttsModelSeen = body.Model
		ttsVoiceSeen = body.Voice
		if failTTS {
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(rw, "bad key "+ttsKey)
			return
		}
		rw.Header().Set("Content-Type", "audio/wav")
		_, _ = rw.Write([]byte("RIFFfakewavpayload"))
	}))
	defer ttsSrv.Close()

	asrSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/speech" {
			rw.Header().Set("Content-Type", "audio/wav")
			_, _ = rw.Write([]byte("RIFFsameorigintts"))
			return
		}
		rw.WriteHeader(http.StatusOK)
	}))
	defer asrSrv.Close()

	s.SetVoiceHooksForTest(nil, nil, ttsSrv.Client())

	// Bind API key to ASR origin A while pointing TTS to distinct origin B.
	patch := func(body string) protocol.VoiceSettingsView {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/settings/voice", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4310"
		req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
		req.Header.Set("X-Orbit-Request", "1")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PATCH /api/settings/voice failed: %d %s", w.Code, w.Body.String())
		}
		var v protocol.VoiceSettingsView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}

	view := patch(`{"provider":"external","endpointUrl":"` + asrSrv.URL + `","apiKey":"` + asrKey + `","ttsEnabled":true,"ttsEndpointUrl":"` + ttsSrv.URL + `","ttsModel":"Irodori-TTS-v4.1-Small-MF-fp16","ttsVoice":"assistant-ja","ttsSpokenLang":"ja-JP"}`)
	if !view.TTSEnabled || view.TTSModel != "Irodori-TTS-v4.1-Small-MF-fp16" || view.TTSVoice != "assistant-ja" || view.TTSSpokenLang != "ja-JP" {
		t.Fatalf("unexpected saved TTS voice settings: %+v", view)
	}

	postSpeech := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/audio/speech", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4310"
		req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
		req.Header.Set("X-Orbit-Request", "1")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	w1 := postSpeech(`{"input":"確認が終わりました。"}`)
	if w1.Code != http.StatusOK || w1.Header().Get("Content-Type") != "audio/wav" || w1.Body.String() != "RIFFfakewavpayload" {
		t.Fatalf("expected 200 audio/wav from TTS proxy, got %d ct=%q body=%q", w1.Code, w1.Header().Get("Content-Type"), w1.Body.String())
	}
	if ttsPathSeen != "/v1/audio/speech" || ttsModelSeen != "Irodori-TTS-v4.1-Small-MF-fp16" || ttsVoiceSeen != "assistant-ja" {
		t.Fatalf("unexpected TTS upstream request: path=%q model=%q voice=%q", ttsPathSeen, ttsModelSeen, ttsVoiceSeen)
	}
	if ttsAuthSeen != "" {
		t.Fatalf("ASR API key leaked cross-origin to distinct TTS server: %q", ttsAuthSeen)
	}

	// Clearing ttsEndpointUrl while provider=external falls back same-origin to ASR endpointUrl/v1/audio/speech.
	patch(`{"ttsEndpointUrl":""}`)
	wFallback := postSpeech(`{"input":"same origin fallback"}`)
	if wFallback.Code != http.StatusOK || wFallback.Body.String() != "RIFFsameorigintts" {
		t.Fatalf("expected same-origin external TTS fallback, got %d %q", wFallback.Code, wFallback.Body.String())
	}

	// Native mode + explicit ttsEndpointUrl + apiKey binds origin to TTS server and redacts errors.
	patch(`{"provider":"native","endpointUrl":"","ttsEndpointUrl":"` + ttsSrv.URL + `","apiKey":"` + ttsKey + `"}`)
	ttsAuthSeen = ""
	w2 := postSpeech(`{"input":"bound key test"}`)
	if w2.Code != http.StatusOK || ttsAuthSeen != "Bearer "+ttsKey {
		t.Fatalf("expected bound TTS API key sent, code=%d auth=%q", w2.Code, ttsAuthSeen)
	}

	failTTS = true
	wErr := postSpeech(`{"input":"redact error"}`)
	if wErr.Code != http.StatusBadGateway || strings.Contains(wErr.Body.String(), ttsKey) || !strings.Contains(wErr.Body.String(), "[REDACTED]") {
		t.Fatalf("expected 502 with redacted apiKey, got %d %s", wErr.Code, wErr.Body.String())
	}
	failTTS = false

	// Cross-port redirect must strip Authorization.
	var redirectAuth string
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		redirectAuth = r.Header.Get("Authorization")
		rw.Header().Set("Content-Type", "audio/wav")
		_, _ = rw.Write([]byte("RIFFredirected"))
	}))
	defer redirectTarget.Close()
	redirectHop := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, redirectTarget.URL+"/v1/audio/speech", http.StatusTemporaryRedirect)
	}))
	defer redirectHop.Close()

	patch(`{"provider":"native","endpointUrl":"","ttsEndpointUrl":"` + redirectHop.URL + `","apiKey":"` + ttsKey + `"}`)
	wRedir := postSpeech(`{"input":"redirect test"}`)
	if wRedir.Code != http.StatusOK || redirectAuth != "" {
		t.Fatalf("expected Authorization stripped across redirect, code=%d auth=%q", wRedir.Code, redirectAuth)
	}

	// Legacy row (APIKey set, APIKeyOrigin empty, EndpointURL on origin A): PATCHing only ttsEndpointUrl
	// on origin B MUST freeze APIKeyOrigin to origin A and NEVER send the old ASR key to origin B.
	legacyKey := "sk-legacy-asr-secret-key"
	var legacyTTSAuth string
	legacyTTSSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		legacyTTSAuth = r.Header.Get("Authorization")
		rw.Header().Set("Content-Type", "application/octet-stream")
		_, _ = rw.Write([]byte("RIFFmockwav"))
	}))
	defer legacyTTSSrv.Close()
	if _, _, err := s.store.UpdateVoiceSettings(t.Context(), "owner", func(cur *store.VoiceSettings) error {
		cur.Provider = protocol.VoiceProviderExternal
		cur.EndpointURL = "http://127.0.0.1:8765/v1/audio/transcriptions"
		cur.APIKey = legacyKey
		cur.APIKeyOrigin = ""
		cur.TTSEndpointURL = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	patch(`{"ttsEnabled":true,"ttsEndpointUrl":"` + legacyTTSSrv.URL + `"}`)
	wLegacy := postSpeech(`{"input":"legacy origin check"}`)
	if wLegacy.Code != http.StatusOK || wLegacy.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("expected 200 audio/wav fallback for octet-stream, got %d ct=%q body=%s", wLegacy.Code, wLegacy.Header().Get("Content-Type"), wLegacy.Body.String())
	}
	if legacyTTSAuth != "" {
		t.Fatalf("legacy ASR key leaked to cross-origin TTS endpoint: Authorization=%q", legacyTTSAuth)
	}
	vsAfterLegacy, err := s.store.GetVoiceSettings(t.Context())
	if err != nil || vsAfterLegacy.APIKeyOrigin != "http://127.0.0.1:8765" {
		t.Fatalf("expected legacy APIKeyOrigin frozen to pre-PATCH ASR origin, got %q (err=%v)", vsAfterLegacy.APIKeyOrigin, err)
	}

	// HTTP 200 responses that echo the API key (body or header) or return non-audio error payloads
	// MUST be rejected with 502 and zero secret leakage.
	leakKey := "sk-tts-200-leak-secret"
	var badMode string
	bad200Srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch badMode {
		case "json_with_secret":
			rw.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(rw, `{"error":"invalid key `+leakKey+`"}`)
		case "audio_body_with_secret":
			rw.Header().Set("Content-Type", "audio/wav")
			_, _ = io.WriteString(rw, "RIFF"+leakKey)
		case "header_with_secret":
			rw.Header().Set("Content-Type", "audio/wav")
			rw.Header().Set("X-Upstream-Debug", "token="+leakKey)
			_, _ = rw.Write([]byte("RIFFmockwav"))
		case "plain_text_error":
			rw.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(rw, "model warming up")
		case "json_mislabeled_audio":
			rw.Header().Set("Content-Type", "audio/wav")
			_, _ = io.WriteString(rw, `{"error":"bad request"}`)
		case "empty_ct_valid_audio":
			rw.Header()["Content-Type"] = nil
			_, _ = rw.Write([]byte("RIFF\x24\x00\x00\x00WAVEfmt "))
		}
	}))
	defer bad200Srv.Close()
	patch(`{"provider":"native","endpointUrl":"","ttsEndpointUrl":"` + bad200Srv.URL + `","apiKey":"` + leakKey + `"}`)

	for _, tc := range []struct {
		mode     string
		wantCode int
	}{
		{"json_with_secret", http.StatusBadGateway},
		{"audio_body_with_secret", http.StatusBadGateway},
		{"header_with_secret", http.StatusBadGateway},
		{"plain_text_error", http.StatusBadGateway},
		{"json_mislabeled_audio", http.StatusBadGateway},
		{"empty_ct_valid_audio", http.StatusOK},
	} {
		badMode = tc.mode
		rec := postSpeech(`{"input":"probe"}`)
		if rec.Code != tc.wantCode {
			t.Fatalf("mode=%s expected status %d, got %d body=%s", tc.mode, tc.wantCode, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), leakKey) {
			t.Fatalf("mode=%s leaked secret in response body: %s", tc.mode, rec.Body.String())
		}
		if tc.wantCode == http.StatusOK && rec.Header().Get("Content-Type") != "audio/wav" {
			t.Fatalf("mode=%s expected audio/wav fallback, got %q", tc.mode, rec.Header().Get("Content-Type"))
		}
	}

	// Worker-bound ock_ token MUST receive 403 ERR_WORKER_RESTRICTED on POST /api/audio/speech.
	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-tts-node', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	workerToken, _, err := s.store.CreateClientToken(t.Context(), "worker-cli", "cli", "worker-tts-node")
	if err != nil {
		t.Fatal(err)
	}
	wReq := httptest.NewRequest(http.MethodPost, "/api/audio/speech", strings.NewReader(`{"input":"hi"}`))
	wReq.RemoteAddr = "127.0.0.1:5000"
	wReq.Header.Set("Authorization", "Bearer "+workerToken)
	wRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusForbidden || !strings.Contains(wRec.Body.String(), "ERR_WORKER_RESTRICTED") {
		t.Fatalf("worker POST /api/audio/speech expected 403 ERR_WORKER_RESTRICTED, got %d %s", wRec.Code, wRec.Body.String())
	}
}

func TestVoiceModePersistenceBusSaySpokenAndTurnPresenceBudget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newVoiceTestHub(t)

	// 1. SayPayload / SayPayloadWithDetail trim spoken, preserve detail, and enforce 4000-rune cap cleanly.
	pOk := protocol.SayPayload("中文正文", "", true, "  日本語テスト  ")
	if pOk["spoken"] != "日本語テスト" {
		t.Fatalf("expected trimmed spoken in SayPayload, got %+v", pOk)
	}
	pTooLong := protocol.SayPayload("中文正文", "", false, strings.Repeat("あ", protocol.MaxVoiceSpokenRunes+1))
	if _, exists := pTooLong["spoken"]; exists {
		t.Fatalf("expected >4000 rune spoken omitted from SayPayload, got %+v", pTooLong)
	}
	pBoth := protocol.SayPayloadWithDetail("  简要结论  ", "  | A | B |\n| - | - |  ", "inp_1", true, "  要約です  ")
	if pBoth["text"] != "简要结论\n\n" || pBoth["detail"] != "| A | B |\n| - | - |\n\n" || pBoth["spoken"] != "要約です" || pBoth["replyTo"] != "inp_1" || pBoth["phase"] != string(protocol.PhaseFinalAnswer) {
		t.Fatalf("unexpected SayPayloadWithDetail(body+detail): %+v", pBoth)
	}
	pDetailOnly := protocol.SayPayloadWithDetail("   ", "  ```mermaid\ngraph LR\nA-->B\n```  ", "", false)
	if pDetailOnly["text"] != "" || pDetailOnly["detail"] != "```mermaid\ngraph LR\nA-->B\n```\n\n" {
		t.Fatalf("expected detail-only payload to leave text empty for TTS skip, got %+v", pDetailOnly)
	}

	// 2. Seed machine + voice settings with ja-JP spoken language.
	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.UpdateVoiceSettings(ctx, "owner", func(cur *store.VoiceSettings) error {
		cur.TTSEnabled = true
		cur.TTSSpokenLang = "ja-JP"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. CreateTask with voiceMode=true persists in trigger_payload_json (zero new columns) and projects onto AttemptView.
	createReq := httptest.NewRequest(http.MethodPost, "/api/projects/_scratch/tasks", strings.NewReader(`{"goal":"检查语音模式配置","voiceMode":true}`))
	createReq.RemoteAddr = "127.0.0.1:4310"
	createReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	createReq.Header.Set("X-Orbit-Request", "1")
	createW := httptest.NewRecorder()
	s.Handler().ServeHTTP(createW, createReq)
	if createW.Code != http.StatusCreated {
		t.Fatalf("CreateTask voiceMode status=%d body=%s", createW.Code, createW.Body.String())
	}
	var created protocol.CreateTaskResponse
	if err := json.Unmarshal(createW.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Attempt == nil || !created.Attempt.VoiceMode {
		t.Fatalf("expected Attempt.VoiceMode=true on CreateTask response, got %+v", created.Attempt)
	}

	// Verify dispatch frame injects balanced <turn_presence> voice contract with ja-JP and fits reserve budget.
	attRec, err := s.store.GetAttemptRecord(ctx, created.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	scratchProj, err := s.store.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	df, err := s.buildAttemptDispatchFrame(ctx, attRec, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(df.Prompt, `<turn_presence mode="human_present">`) || !strings.Contains(df.Prompt, "ja-JP") || !strings.Contains(df.Prompt, "spoken") || !strings.Contains(df.Prompt, "wait_ms=45000") || strings.Contains(df.Prompt, "Done.") || !strings.HasSuffix(df.Prompt, "</turn_presence>") {
		t.Fatalf("expected trailing voice-mode <turn_presence> with ja-JP, spoken, wait_ms=45000 and zero Done. in dispatch Prompt, got:\n%s", df.Prompt)
	}
	if strings.Contains(df.SystemPromptAppend, "ja-JP") {
		t.Fatalf("expected SystemPromptAppend to stay session-stable without per-turn voice guidance, got:\n%s", df.SystemPromptAppend)
	}
	reserve := maxTurnPresenceReserveUnits()
	for _, mode := range []string{protocol.TurnPresenceHumanPresent, protocol.TurnPresenceHebi8Human} {
		for _, voice := range []bool{false, true} {
			need := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceMode(mode, voice, "ja-JP")+"\n\n") + 1
			if reserve < need {
				t.Fatalf("maxTurnPresenceReserveUnits()=%d < mode %q voice=%v need=%d", reserve, mode, voice, need)
			}
		}
	}

	// 4. Followup while busy with voiceMode=true persists in task_pending_inputs.payload_json and projects into InTurnInput.
	fReq := httptest.NewRequest(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", strings.NewReader(`{"message":"顺便查下超时日志","mode":"inject","voiceMode":true}`))
	fReq.RemoteAddr = "127.0.0.1:4310"
	fReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	fReq.Header.Set("X-Orbit-Request", "1")
	fW := httptest.NewRecorder()
	s.Handler().ServeHTTP(fW, fReq)
	if fW.Code != http.StatusAccepted {
		t.Fatalf("busy followup voiceMode status=%d body=%s", fW.Code, fW.Body.String())
	}
	var fResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(fW.Body.Bytes(), &fResp)
	if fResp.PendingInput == nil || fResp.PendingInput.Payload["voiceMode"] != true {
		t.Fatalf("expected pendingInput.payload.voiceMode=true, got %+v", fResp.PendingInput)
	}
	drained, _, _, err := s.store.DrainInTurnHumanInputs(ctx, created.Task.TaskID, created.Attempt.AttemptID, "agy_hook", 0)
	if err != nil || len(drained) != 1 {
		t.Fatalf("DrainInTurnHumanInputs err=%v drained=%+v", err, drained)
	}
	tl, err := s.store.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Attempts) != 1 || !tl.Attempts[0].VoiceMode {
		t.Fatalf("expected timeline attempt VoiceMode=true, got %+v", tl.Attempts)
	}
	if len(tl.InTurnInputs) != 1 || !tl.InTurnInputs[0].VoiceMode {
		t.Fatalf("expected timeline inTurnInput VoiceMode=true, got %+v", tl.InTurnInputs)
	}

	// 5. handleRunnerDelegateBusSay with single-emoji body + reply_to + non-empty spoken MUST NOT
	//    take the single-emoji reverse-reaction shortcut (writes normal bus_say acp.message_batch with spoken).
	sayBody := `{"callerTaskId":"` + created.Task.TaskID + `","callerAttemptId":"` + created.Attempt.AttemptID + `","to":"user","body":"👍","reply_to":"msg_react_1","spoken":"はい、承知しました。"}`
	sayReq := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-say", strings.NewReader(sayBody))
	sayReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
	sayW := httptest.NewRecorder()
	s.handleRunnerDelegateBusSay(sayW, sayReq)
	if sayW.Code != http.StatusOK || !strings.Contains(sayW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected delivered=user (not user_reaction) when spoken is non-empty, got %d %s", sayW.Code, sayW.Body.String())
	}
	rawEvs, err := s.store.ListAttemptRawEvents(ctx, created.Attempt.AttemptID, 0, 50)
	if err != nil {
		t.Fatalf("ListAttemptRawEvents: %v", err)
	}
	foundSpoken := false
	for _, ev := range rawEvs {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" && ev.Payload["spoken"] == "はい、承知しました。" {
			foundSpoken = true
		}
	}
	if !foundSpoken {
		t.Fatalf("expected bus_say event with spoken persisted, got %+v", rawEvs)
	}

	// 6. Single-emoji body + reply_to + non-empty detail MUST NOT take reverse-reaction shortcut either.
	detailBody := `{"callerTaskId":"` + created.Task.TaskID + `","callerAttemptId":"` + created.Attempt.AttemptID + `","to":"user","body":"👀","detail":"| Metric | Value |\n| --- | --- |\n| p95 | 12ms |","reply_to":"msg_react_2"}`
	detailReq := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-say", strings.NewReader(detailBody))
	detailReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
	detailW := httptest.NewRecorder()
	s.handleRunnerDelegateBusSay(detailW, detailReq)
	if detailW.Code != http.StatusOK || !strings.Contains(detailW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected delivered=user (not user_reaction) when detail is non-empty, got %d %s", detailW.Code, detailW.Body.String())
	}
	rawEvs2, err := s.store.ListAttemptRawEvents(ctx, created.Attempt.AttemptID, 0, 50)
	if err != nil {
		t.Fatalf("ListAttemptRawEvents(2): %v", err)
	}
	foundDetail := false
	for _, ev := range rawEvs2 {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" && ev.Payload["text"] == "👀\n\n" && strings.Contains(fmt.Sprint(ev.Payload["detail"]), "| p95 | 12ms |") {
			foundDetail = true
		}
	}
	if !foundDetail {
		t.Fatalf("expected bus_say event with emoji body + detail persisted, got %+v", rawEvs2)
	}
}

func TestVoiceInterruptEndpointBundledFollowupAndEffortClamp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newVoiceTestHub(t)

	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy","codex"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.UpdateVoiceSettings(ctx, "owner", func(cur *store.VoiceSettings) error {
		cur.TTSEnabled = true
		cur.TTSSpokenLang = "ja-JP"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	doJSON := func(method, path, body string, extraHdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4312"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Request", "1")
		if _, hasAuth := extraHdr["Authorization"]; !hasAuth {
			req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
		}
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	// 1. Create a subscribed voice task and emit a final bus_say bubble.
	cw := doJSON(http.MethodPost, "/api/projects/_scratch/tasks", `{"goal":"帮我分析语音链路延迟","voiceMode":true}`, nil)
	if cw.Code != http.StatusCreated {
		t.Fatalf("create task status=%d body=%s", cw.Code, cw.Body.String())
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(cw.Body.Bytes(), &created)
	taskID := created.Task.TaskID
	attID := created.Attempt.AttemptID

	if _, _, err := s.store.SetTaskHumanSubscription(ctx, taskID, true, "owner"); err != nil {
		t.Fatal(err)
	}
	origSay, _, err := s.store.RecordBusSayToUserWithReplyAndNotify(
		ctx, taskID, attID, "agent:hub",
		"我已经看完前后端代码，接下来准备调整三个模块，最后再跑一遍全量测试。", "", "say_int_1", true,
		"前後のコードを確認しました。次に三つのモジュールを修正します。",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.AckTaskHumanNotify(ctx, taskID, origSay.Seq, "owner"); err != nil {
		t.Fatal(err)
	}

	// 2. Standalone POST /api/tasks/{taskId}/voice-interrupt: validation, success, idempotency, zero human notify, worker denial.
	badW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"","heardBody":""}`, nil)
	if badW.Code != http.StatusBadRequest || !strings.Contains(badW.Body.String(), "ERR_INVALID_INPUT") {
		t.Fatalf("expected 400 ERR_INVALID_INPUT, got %d %s", badW.Code, badW.Body.String())
	}
	missingW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"evt_unknown","heardBody":"截断…"}`, nil)
	if missingW.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown event, got %d %s", missingW.Code, missingW.Body.String())
	}

	intBody := `{"eventId":"` + origSay.EventID + `","heardBody":"我已经看完前后端代码…","heardSpoken":"前後のコードを…","idempotencyKey":"stop_tts_1"}`
	okW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", intBody, nil)
	if okW.Code != http.StatusOK {
		t.Fatalf("expected 200 on voice-interrupt, got %d %s", okW.Code, okW.Body.String())
	}
	var intResp protocol.VoiceInterruptResponse
	if err := json.Unmarshal(okW.Body.Bytes(), &intResp); err != nil || !intResp.OK || intResp.EventID != origSay.EventID || intResp.RevisionEventID == "" || intResp.Seq <= origSay.Seq {
		t.Fatalf("unexpected voice-interrupt response: %+v", intResp)
	}
	// Idempotent replay returns exact same revision & seq.
	okReplay := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", intBody, nil)
	var intReplay protocol.VoiceInterruptResponse
	_ = json.Unmarshal(okReplay.Body.Bytes(), &intReplay)
	if intReplay.RevisionEventID != intResp.RevisionEventID || intReplay.Seq != intResp.Seq {
		t.Fatalf("expected idempotent replay %+v, got %+v", intResp, intReplay)
	}
	// Task must remain read (zero unread OS notification triggered by human interrupt).
	tAfterInt, err := s.store.GetTask(ctx, taskID)
	if err != nil || tAfterInt.HumanUnread {
		t.Fatalf("voice-interrupt must not mark task unread: task=%+v err=%v", tAfterInt, err)
	}

	// Worker-bound token MUST be rejected with 403 ERR_WORKER_RESTRICTED.
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-int-node', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	workerTok, _, err := s.store.CreateClientToken(ctx, "worker-cli", "cli", "worker-int-node")
	if err != nil {
		t.Fatal(err)
	}
	wDeny := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", intBody, map[string]string{
		"Authorization": "Bearer " + workerTok,
	})
	if wDeny.Code != http.StatusForbidden || !strings.Contains(wDeny.Body.String(), "ERR_WORKER_RESTRICTED") {
		t.Fatalf("expected 403 ERR_WORKER_RESTRICTED for worker token, got %d %s", wDeny.Code, wDeny.Body.String())
	}

	// 3. AGY /api/runner/in-turn/drain formats [Voice Mode active:] + [Voice barge-in:] while keeping InTurnInputs clean.
	say2, _, err := s.store.RecordBusSayToUserWithReplyAndNotify(
		ctx, taskID, attID, "agent:hub",
		"第二轮播报正在解释为什么选择方案A以及如何处理降级路径。", "", "say_int_2", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	fBusy := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"直接讲降级路径",
		"mode":"inject",
		"voiceMode":true,
		"voiceInterrupt":{"eventId":"`+say2.EventID+`","heardBody":"第二轮播报正在解释…"}
	}`, nil)
	if fBusy.Code != http.StatusAccepted {
		t.Fatalf("busy voice followup status=%d body=%s", fBusy.Code, fBusy.Body.String())
	}
	attRec, err := s.store.GetAttemptRecord(ctx, attID)
	if err != nil {
		t.Fatal(err)
	}
	drainReq := httptest.NewRequest(http.MethodPost, "/api/runner/in-turn/drain", strings.NewReader(
		`{"taskId":"`+taskID+`","attemptId":"`+attID+`","leaseToken":"`+attRec.LeaseToken+`"}`,
	))
	drainReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
	drainW := httptest.NewRecorder()
	s.handleRunnerInTurnDrain(drainW, drainReq)
	if drainW.Code != http.StatusOK {
		t.Fatalf("handleRunnerInTurnDrain status=%d body=%s", drainW.Code, drainW.Body.String())
	}
	var drainOut struct {
		Items []struct {
			Source string `json:"source"`
			Body   string `json:"body"`
		} `json:"items"`
	}
	if err := json.Unmarshal(drainW.Body.Bytes(), &drainOut); err != nil || len(drainOut.Items) != 1 {
		t.Fatalf("unexpected drain output: %s", drainW.Body.String())
	}
	if !strings.Contains(drainOut.Items[0].Body, "[Voice Mode active:") ||
		!strings.Contains(drainOut.Items[0].Body, "[Voice barge-in:") ||
		!strings.Contains(drainOut.Items[0].Body, "第二轮播报正在解释…") ||
		!strings.HasSuffix(drainOut.Items[0].Body, "直接讲降级路径") {
		t.Fatalf("expected voice mode + barge-in context in AGY drain body, got:\n%s", drainOut.Items[0].Body)
	}
	tlBusy, err := s.store.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil || len(tlBusy.InTurnInputs) != 1 || tlBusy.InTurnInputs[0].Body != "直接讲降级路径" {
		t.Fatalf("expected clean UI InTurnInputs body without barge-in wrapper, got %+v err=%v", tlBusy.InTurnInputs, err)
	}

	// 4. Mark attempt 1 finished -> idle followup with voiceInterrupt truncates bubble, keeps PromptText clean,
	//    and injects [Voice barge-in:] into next-turn AttemptDispatchFrame.Prompt.
	if _, err := s.store.WriteDB().Exec(`UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().Exec(`UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	fIdle := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"改用方案 B 试试",
		"voiceMode":true,
		"voiceInterrupt":{"eventId":"`+origSay.EventID+`","heardBody":"我已经看完…"}
	}`, nil)
	if fIdle.Code != http.StatusCreated {
		t.Fatalf("idle voice followup status=%d body=%s", fIdle.Code, fIdle.Body.String())
	}
	var idleResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(fIdle.Body.Bytes(), &idleResp)
	if idleResp.Attempt == nil || idleResp.Attempt.PromptText != "改用方案 B 试试" {
		t.Fatalf("expected clean Attempt.PromptText on UI, got %+v", idleResp.Attempt)
	}
	att2, err := s.store.GetAttemptRecord(ctx, idleResp.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	scratchProj, err := s.store.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	df2, err := s.buildAttemptDispatchFrame(ctx, att2, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	df2Body, df2TP, hasDF2TP := splitTrailingTurnPresence(df2.Prompt)
	if !hasDF2TP || !strings.Contains(df2TP, "detail") || strings.Contains(df2TP, "Done.") || !strings.Contains(df2.Prompt, "[Voice barge-in:") || !strings.Contains(df2.Prompt, "我已经看完…") || !strings.HasSuffix(df2Body, "改用方案 B 试试") {
		t.Fatalf("expected barge-in note before user body + trailing voice <turn_presence> without Done., got:\n%s", df2.Prompt)
	}

	// Best-effort: followup with unknown voiceInterrupt.eventId MUST still succeed cleanly.
	if _, err := s.store.WriteDB().Exec(`UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, att2.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().Exec(`UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	fBestEffort := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"继续推进",
		"voiceMode":true,
		"voiceInterrupt":{"eventId":"evt_does_not_exist","heardBody":"忽略缺失…"}
	}`, nil)
	if fBestEffort.Code != http.StatusCreated {
		t.Fatalf("expected followup with missing voiceInterrupt target to succeed, got %d %s", fBestEffort.Code, fBestEffort.Body.String())
	}

	// 5. AdapterAgy NEVER overrides TemporaryThoughtLevel in Voice Mode (preserves Gemini Prefix KV Cache),
	// while non-agy adapters (e.g. AdapterCodex) retain the downward-only "medium" clamp.
	for _, tc := range []struct {
		name      string
		adapter   protocol.Adapter
		voiceMode bool
		cfg       map[string]string
		wantTemp  string
	}{
		{"agy_voice_default_empty", protocol.AdapterAgy, true, map[string]string{}, ""},
		{"agy_voice_high_untouched", protocol.AdapterAgy, true, map[string]string{"effort": "high"}, ""},
		{"agy_voice_xhigh_untouched", protocol.AdapterAgy, true, map[string]string{"thought_level": "xhigh"}, ""},
		{"agy_voice_max_untouched", protocol.AdapterAgy, true, map[string]string{"reasoning_effort": "max"}, ""},
		{"agy_voice_medium_untouched", protocol.AdapterAgy, true, map[string]string{"effort": "medium"}, ""},
		{"agy_voice_low_untouched", protocol.AdapterAgy, true, map[string]string{"effort": "low"}, ""},
		{"codex_voice_default_empty", protocol.AdapterCodex, true, map[string]string{}, "medium"},
		{"codex_voice_high", protocol.AdapterCodex, true, map[string]string{"effort": "high"}, "medium"},
		{"codex_voice_xhigh", protocol.AdapterCodex, true, map[string]string{"thought_level": "xhigh"}, "medium"},
		{"codex_voice_max", protocol.AdapterCodex, true, map[string]string{"reasoning_effort": "max"}, "medium"},
		{"codex_voice_medium_unchanged", protocol.AdapterCodex, true, map[string]string{"effort": "medium"}, ""},
		{"codex_voice_low_not_raised", protocol.AdapterCodex, true, map[string]string{"effort": "low"}, ""},
		{"codex_voice_minimal_not_raised", protocol.AdapterCodex, true, map[string]string{"thought_level": "minimal"}, ""},
		{"codex_voice_none_not_raised", protocol.AdapterCodex, true, map[string]string{"effort": "none"}, ""},
		{"codex_voice_fast_not_raised", protocol.AdapterCodex, true, map[string]string{"effort": "fast"}, ""},
		{"codex_text_high_untouched", protocol.AdapterCodex, false, map[string]string{"effort": "high"}, ""},
	} {
		rec := att2
		rec.Adapter = tc.adapter
		rec.AttemptView.VoiceMode = tc.voiceMode
		rec.DesiredConfig = map[string]string{}
		for k, v := range tc.cfg {
			rec.DesiredConfig[k] = v
		}
		origEffort := rec.DesiredConfig["effort"]
		origThought := rec.DesiredConfig["thought_level"]
		df, err := s.buildAttemptDispatchFrame(ctx, rec, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
		if err != nil {
			t.Fatalf("%s: buildAttemptDispatchFrame: %v", tc.name, err)
		}
		if df.TemporaryThoughtLevel != tc.wantTemp {
			t.Fatalf("%s: expected TemporaryThoughtLevel=%q, got %q", tc.name, tc.wantTemp, df.TemporaryThoughtLevel)
		}
		if df.DesiredConfig["effort"] != origEffort || df.DesiredConfig["thought_level"] != origThought {
			t.Fatalf("%s: DesiredConfig was mutated: %+v", tc.name, df.DesiredConfig)
		}
	}

	// 6. Archived task rejects POST /voice-interrupt with 409 ERR_TASK_ARCHIVED.
	if _, err := s.store.WriteDB().Exec(`UPDATE tasks SET archived_at = ? WHERE task_id = ?`, now, taskID); err != nil {
		t.Fatal(err)
	}
	archW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", intBody, nil)
	if archW.Code != http.StatusConflict || !strings.Contains(archW.Body.String(), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED on archived task, got %d %s", archW.Code, archW.Body.String())
	}
}

func TestVoiceBargeInBusReadMirrorFormatsPromptAndHashesRawBody(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Lightweight in-process fake busd HTTP handler (L1, zero h8o-busd daemon spawned).
	var pendingID string
	var ackedIDs []string
	fakeBus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","db_rw":"ok","db_ro":"ok","instance_id":"fake_bus_voice"}`))
		case "/v1/wake/claim":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tickets":[]}`))
		case "/v1/messages/read":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(busReadMessagesResponse{
				Messages: []busDirectMessage{
					{
						MsgSeq:         1,
						MsgID:          "msg_mirror_voice_1",
						FromMailboxID:  "user",
						Priority:       "urgent",
						Body:           "stale mirror body",
						Meta:           json.RawMessage(`{"pending_input_id":"` + pendingID + `","no_wake":true}`),
						IdempotencyKey: "pending_input:" + pendingID,
						State:          "unread",
					},
				},
				RemainingUnread: 1,
			})
		case "/v1/messages/ack":
			var req struct {
				MsgIDs []string `json:"msg_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			ackedIDs = append(ackedIDs, req.MsgIDs...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"acked":1}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(fakeBus.Close)

	tmp := t.TempDir()
	st, err := store.Open(ctx, tmp+"/orbit.db")
	if err != nil {
		t.Fatal(err)
	}
	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = tmp + "/data"
	cfg.ConfigDir = tmp + "/cfg"
	cfg.DevToken = "dev-secret"
	cfg.DisableAutoBus = true
	s, err := NewServer(ctx, ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		BusHTTPURL:     fakeBus.URL,
		DisableAutoBus: true,
	})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := s.bus.Start(ctx); err != nil {
		s.Shutdown()
		_ = st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Shutdown()
		_ = st.Close()
	})

	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	res, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Check bus_read barge-in mirror",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sayEv, _, err := st.RecordBusSayToUserWithReplyAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		"正在播报旧版镜射测试的长消息内容。", "", "busread_say_1", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	pi, _, err := st.EnqueuePendingInput(
		ctx, res.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman,
		"直接跳过这一段",
		map[string]any{
			"mode":      string(protocol.FollowupModeInject),
			"voiceMode": true,
			"voiceInterrupt": map[string]any{
				"eventId":   sayEv.EventID,
				"heardBody": "正在播报旧版镜射…",
			},
		},
		"owner",
	)
	if err != nil {
		t.Fatal(err)
	}
	pendingID = pi.InputID

	readReq := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-read", strings.NewReader(
		`{"callerTaskId":"`+res.Task.TaskID+`","callerAttemptId":"`+res.Attempt.AttemptID+`","defer_ack":true}`,
	))
	readReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
	readW := httptest.NewRecorder()
	s.handleRunnerDelegateBusRead(readW, readReq)
	if readW.Code != http.StatusOK {
		t.Fatalf("bus-read status=%d body=%s", readW.Code, readW.Body.String())
	}
	var readResp struct {
		Messages []struct {
			MsgID string `json:"msg_id"`
			Body  string `json:"body"`
		} `json:"messages"`
		Receipts []protocol.BusInputReceipt `json:"input_receipts"`
	}
	if err := json.Unmarshal(readW.Body.Bytes(), &readResp); err != nil || len(readResp.Messages) != 1 || len(readResp.Receipts) != 1 {
		t.Fatalf("unexpected bus-read response: %s", readW.Body.String())
	}
	if !strings.Contains(readResp.Messages[0].Body, "[Voice Mode active:") ||
		!strings.Contains(readResp.Messages[0].Body, "[Voice barge-in:") ||
		!strings.Contains(readResp.Messages[0].Body, "正在播报旧版镜射…") ||
		!strings.HasSuffix(readResp.Messages[0].Body, "直接跳过这一段") {
		t.Fatalf("expected voice mode + barge-in note in bus-read msg.Body, got:\n%s", readResp.Messages[0].Body)
	}
	if readResp.Receipts[0].BodySHA256 != store.InputBodyHash("直接跳过这一段") {
		t.Fatalf("expected BodySHA256 hashed from raw body, got %+v", readResp.Receipts[0])
	}

	ackPayload, _ := json.Marshal(map[string]any{
		"callerTaskId":    res.Task.TaskID,
		"callerAttemptId": res.Attempt.AttemptID,
		"ack":             readResp.Receipts,
	})
	ackReq := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-read", bytes.NewReader(ackPayload))
	ackReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
	ackW := httptest.NewRecorder()
	s.handleRunnerDelegateBusRead(ackW, ackReq)
	if ackW.Code != http.StatusOK {
		t.Fatalf("bus-read ack status=%d body=%s", ackW.Code, ackW.Body.String())
	}
	if len(ackedIDs) != 1 || ackedIDs[0] != "msg_mirror_voice_1" {
		t.Fatalf("expected fake busd ack for msg_mirror_voice_1, got %v", ackedIDs)
	}
	tl, err := st.GetTaskTimeline(ctx, res.Task.TaskID, 0, false)
	if err != nil || len(tl.InTurnInputs) != 1 || tl.InTurnInputs[0].Body != "直接跳过这一段" {
		t.Fatalf("expected clean InTurnInputs body after bus_read ack, got %+v err=%v", tl.InTurnInputs, err)
	}

	// Low-budget buildSessionRecoveryPrompt fallback preserves both <inbound_message> anchor and barge-in line.
	turnPresence := buildTurnPresenceDirectiveForVoiceMode(protocol.TurnPresenceHebi8Human, true, "ja-JP")
	bargeIn := formatVoiceBargeInPrefix(&protocol.VoiceInterruptNote{
		EventID:   sayEv.EventID,
		HeardBody: "正在播报旧版镜射…",
	})
	rawPrompt := "直接讲结论"
	hugeRefBlock := strings.Repeat("ref context line for budget pressure\n", 900)
	decoratedOversized := turnPresence + "\n\n" + hugeRefBlock + "\n\n" + `<inbound_message id="inp_barge_1" />` + "\n\n" + bargeIn + "\n\n" + rawPrompt
	recovered, recErr := s.buildSessionRecoveryPrompt(
		ctx, *res.Attempt, "", decoratedOversized, rawPrompt, turnPresence, bargeIn, "resume_fallback", store.SessionRecovery{},
	)
	if recErr != nil {
		t.Fatalf("buildSessionRecoveryPrompt: %v", recErr)
	}
	idxInbound := strings.Index(recovered, `<inbound_message id="inp_barge_1" />`)
	idxBarge := strings.Index(recovered, "[Voice barge-in:")
	idxRaw := strings.LastIndex(recovered, rawPrompt)
	if idxInbound < 0 || idxBarge < 0 || !(idxInbound < idxBarge && idxBarge < idxRaw) {
		t.Fatalf("expected <inbound_message> before [Voice barge-in:] before raw prompt in low-budget recovery:\n%s", recovered)
	}
}

func TestVoiceInterruptReleaseStandbyBreaksBusReadWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	fakeBus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","db_rw":"ok","db_ro":"ok","instance_id":"fake_bus_release"}`))
		case "/v1/wake/claim":
			_, _ = w.Write([]byte(`{"tickets":[]}`))
		case "/v1/messages/read":
			_, _ = w.Write([]byte(`{"messages":[],"remaining_unread":0}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(fakeBus.Close)

	tmp := t.TempDir()
	st, err := store.Open(ctx, tmp+"/orbit.db")
	if err != nil {
		t.Fatal(err)
	}
	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = tmp + "/data"
	cfg.ConfigDir = tmp + "/cfg"
	cfg.DevToken = "dev-secret"
	cfg.DisableAutoBus = true
	s, err := NewServer(ctx, ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		BusHTTPURL:     fakeBus.URL,
		DisableAutoBus: true,
	})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := s.bus.Start(ctx); err != nil {
		s.Shutdown()
		_ = st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Shutdown()
		_ = st.Close()
	})

	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	res, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Voice standby hangup test",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start bus_read(wait_ms=10000) in a background goroutine.
	readDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		readReq := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-read", strings.NewReader(
			`{"callerTaskId":"`+res.Task.TaskID+`","callerAttemptId":"`+res.Attempt.AttemptID+`","defer_ack":true,"wait_ms":10000}`,
		))
		readReq.Header.Set("X-Orbit-Machine-Id", "hub-node")
		rec := httptest.NewRecorder()
		s.handleRunnerDelegateBusRead(rec, readReq)
		readDone <- rec
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	for !s.hasBusReadStandby(res.Task.TaskID, res.Attempt.AttemptID) {
		if time.Now().After(waitDeadline) {
			t.Fatal("timed out waiting for bus_read standby registration")
		}
		time.Sleep(5 * time.Millisecond)
	}

	tlBefore, err := st.GetTaskTimeline(ctx, res.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}

	// POST /api/tasks/{taskId}/voice-interrupt with releaseStandby=true breaks standby in <200ms with zero SQLite writes.
	start := time.Now()
	relReq := httptest.NewRequest(http.MethodPost, "/api/tasks/"+res.Task.TaskID+"/voice-interrupt", strings.NewReader(
		`{"eventId":"","heardBody":"","releaseStandby":true}`,
	))
	relReq.RemoteAddr = "127.0.0.1:5000"
	relReq.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	relReq.Header.Set("X-Orbit-Request", "1")
	relReq.Header.Set("Content-Type", "application/json")
	relW := httptest.NewRecorder()
	s.Handler().ServeHTTP(relW, relReq)
	if relW.Code != http.StatusOK {
		t.Fatalf("voice-interrupt releaseStandby status=%d body=%s", relW.Code, relW.Body.String())
	}
	var relResp protocol.VoiceInterruptResponse
	if err := json.Unmarshal(relW.Body.Bytes(), &relResp); err != nil || !relResp.OK {
		t.Fatalf("unexpected releaseStandby response: %s", relW.Body.String())
	}

	select {
	case rec := <-readDone:
		elapsed := time.Since(start)
		if elapsed > 200*time.Millisecond {
			t.Fatalf("expected bus_read standby release in <200ms, took %v", elapsed)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("bus-read status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Messages) != 0 {
			t.Fatalf("expected empty messages after standby release, got %s", rec.Body.String())
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for bus_read to exit after voice-interrupt releaseStandby")
	}

	// Verify zero SQLite writes occurred (event count and seq unchanged).
	tlAfter, err := st.GetTaskTimeline(ctx, res.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlAfter.Events) != len(tlBefore.Events) {
		t.Fatalf("releaseStandby must not write SQLite events: before=%d after=%d", len(tlBefore.Events), len(tlAfter.Events))
	}

	// Direct invocation with empty taskId must return 400 ERR_INVALID_INPUT.
	badReq := httptest.NewRequest(http.MethodPost, "/api/tasks//voice-interrupt", strings.NewReader(
		`{"eventId":"","heardBody":"","releaseStandby":true}`,
	))
	badW := httptest.NewRecorder()
	s.handleVoiceInterruptTask(badW, badReq)
	if badW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty taskId with releaseStandby, got %d %s", badW.Code, badW.Body.String())
	}
}
