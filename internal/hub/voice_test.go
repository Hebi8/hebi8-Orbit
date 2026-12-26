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
