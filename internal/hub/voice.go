package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/speech"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	maxVoiceAudioBytes        = 25 << 20 // 25 MiB
	maxVoiceMultipartBytes    = maxVoiceAudioBytes + (1 << 20)
	maxVoicePolishRunes       = 8000
	maxVoiceSpeechRunes       = protocol.MaxVoiceSpokenRunes
	maxVoiceInstructionsRunes = 1000
	maxVoiceContextRunes      = 4000
	maxVoiceVocabRunes        = 8000
	maxVoiceModelRunes        = 256
	defaultVoicePolishModel   = "gpt-4o-mini"
	defaultVoiceTTSModel      = "tts-1"
)

func (s *Server) probeNativeSpeech() speech.Status {
	s.testHookMu.Lock()
	fn := s.speechProbeFn
	s.testHookMu.Unlock()
	if fn != nil {
		return fn()
	}
	return speech.ProbeStatus()
}

func (s *Server) transcribeNativeWAV(ctx context.Context, wavBytes []byte, opts speech.TranscribeOptions) (string, error) {
	s.testHookMu.Lock()
	fn := s.speechTranscribeFn
	s.testHookMu.Unlock()
	if fn != nil {
		return fn(ctx, wavBytes, opts)
	}
	return speech.TranscribeWAVBytes(ctx, wavBytes, opts)
}

func (s *Server) voiceHTTPClient() *http.Client {
	s.testHookMu.Lock()
	cli := s.voiceClient
	s.testHookMu.Unlock()
	base := cli
	if base == nil {
		base = &http.Client{Timeout: 60 * time.Second}
	}
	cloned := *base
	origRedirect := base.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && normalizedURLOrigin(req.URL.String()) != normalizedURLOrigin(via[0].URL.String()) {
			req.Header.Del("Authorization")
		}
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		return nil
	}
	return &cloned
}

// SetVoiceHooksForTest overrides native speech probing, native WAV transcription, and outbound HTTP client in tests.
func (s *Server) SetVoiceHooksForTest(
	probe func() speech.Status,
	transcribe func(context.Context, []byte, speech.TranscribeOptions) (string, error),
	client *http.Client,
) {
	s.testHookMu.Lock()
	s.speechProbeFn = probe
	s.speechTranscribeFn = transcribe
	s.voiceClient = client
	s.testHookMu.Unlock()
}

func (s *Server) currentVoiceSettingsView(ctx context.Context) (protocol.VoiceSettingsView, error) {
	vs, err := s.store.GetVoiceSettings(ctx)
	if err != nil {
		return protocol.VoiceSettingsView{}, err
	}
	return vs.ToView(s.probeNativeSpeech().Available), nil
}

func validateVoiceEndpointURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errors.New("endpoint URL must not contain control characters")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		return "", errors.New("invalid endpoint URL")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", errors.New("endpoint URL must use http:// or https://")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("endpoint URL must include a host")
	}
	return trimmed, nil
}

func resolveExternalTranscribeURL(endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "/audio/transcriptions") || strings.HasSuffix(lower, "/transcriptions") {
		return base
	}
	if strings.HasSuffix(lower, "/v1") {
		return base + "/audio/transcriptions"
	}
	return base + "/v1/audio/transcriptions"
}

func resolvePolishEndpointURL(polishEndpoint, asrEndpoint string) string {
	if p := strings.TrimRight(strings.TrimSpace(polishEndpoint), "/"); p != "" {
		lower := strings.ToLower(p)
		if strings.HasSuffix(lower, "/chat/completions") {
			return p
		}
		if strings.HasSuffix(lower, "/v1") {
			return p + "/chat/completions"
		}
		return p + "/v1/chat/completions"
	}
	rawASR := strings.TrimSpace(asrEndpoint)
	if rawASR == "" {
		return ""
	}
	u, err := url.Parse(rawASR)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	prefix := ""
	if idx := strings.Index(strings.ToLower(u.Path), "/v1"); idx >= 0 {
		prefix = strings.TrimRight(u.Path[:idx], "/")
	}
	return u.Scheme + "://" + u.Host + prefix + "/v1/chat/completions"
}

func resolveTTSEndpointURL(ttsEndpoint, asrEndpoint string, provider protocol.VoiceProviderMode) string {
	if p := strings.TrimRight(strings.TrimSpace(ttsEndpoint), "/"); p != "" {
		lower := strings.ToLower(p)
		if strings.HasSuffix(lower, "/audio/speech") {
			return p
		}
		if strings.HasSuffix(lower, "/v1") {
			return p + "/audio/speech"
		}
		return p + "/v1/audio/speech"
	}
	if provider != protocol.VoiceProviderExternal {
		return ""
	}
	rawASR := strings.TrimSpace(asrEndpoint)
	if rawASR == "" {
		return ""
	}
	u, err := url.Parse(rawASR)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	prefix := ""
	if idx := strings.Index(strings.ToLower(u.Path), "/v1"); idx >= 0 {
		prefix = strings.TrimRight(u.Path[:idx], "/")
	}
	return u.Scheme + "://" + u.Host + prefix + "/v1/audio/speech"
}

func normalizedURLOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}

// shouldSendAPIKeyToOrigin enforces strict origin binding for stored voice API keys.
// A key is sent only to the exact origin (scheme + host + port) it was bound to when saved
// (falling back to endpointUrl's origin for legacy rows without apiKeyOrigin).
func shouldSendAPIKeyToOrigin(vs store.VoiceSettings, targetURL string) bool {
	if strings.TrimSpace(vs.APIKey) == "" {
		return false
	}
	targetOrigin := normalizedURLOrigin(targetURL)
	if targetOrigin == "" {
		return false
	}
	if bound := strings.TrimSpace(vs.APIKeyOrigin); bound != "" {
		return targetOrigin == bound
	}
	asrOrigin := normalizedURLOrigin(vs.EndpointURL)
	return asrOrigin != "" && targetOrigin == asrOrigin
}

func resolveBoundAPIKeyOrigin(cur store.VoiceSettings, req protocol.UpdateVoiceSettingsRequest) string {
	if strings.TrimSpace(cur.APIKey) == "" {
		return ""
	}
	// Bind to the endpoint explicitly provided in the same PATCH, or to the active mode's endpoint.
	if req.EndpointURL != nil && strings.TrimSpace(cur.EndpointURL) != "" {
		return normalizedURLOrigin(cur.EndpointURL)
	}
	if req.PolishEndpointURL != nil && req.EndpointURL == nil && strings.TrimSpace(cur.PolishEndpointURL) != "" && cur.Provider == protocol.VoiceProviderNative {
		return normalizedURLOrigin(cur.PolishEndpointURL)
	}
	if req.TTSEndpointURL != nil && req.EndpointURL == nil && req.PolishEndpointURL == nil && strings.TrimSpace(cur.TTSEndpointURL) != "" {
		return normalizedURLOrigin(cur.TTSEndpointURL)
	}
	if cur.Provider == protocol.VoiceProviderExternal && strings.TrimSpace(cur.EndpointURL) != "" {
		return normalizedURLOrigin(cur.EndpointURL)
	}
	if strings.TrimSpace(cur.PolishEndpointURL) != "" {
		return normalizedURLOrigin(cur.PolishEndpointURL)
	}
	if strings.TrimSpace(cur.TTSEndpointURL) != "" {
		return normalizedURLOrigin(cur.TTSEndpointURL)
	}
	return normalizedURLOrigin(cur.EndpointURL)
}

func redactSecret(msg, secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

func normalizeTranscribeLocale(raw string) string {
	s := strings.TrimSpace(raw)
	switch strings.ToLower(s) {
	case "", "zh", "zh-cn", "zh_cn", "zh-hans":
		return "zh-CN"
	case "ja", "ja-jp", "ja_jp":
		return "ja-JP"
	case "en", "en-us", "en_us":
		return "en-US"
	default:
		return speech.NormalizeLocaleTag(s)
	}
}

func sanitizeUploadFilename(name string) string {
	base := strings.TrimSpace(filepath.Base(name))
	if base == "" || base == "." || base == "/" {
		return "audio.wav"
	}
	base = strings.ReplaceAll(base, "\"", "")
	base = strings.ReplaceAll(base, "\r", "")
	base = strings.ReplaceAll(base, "\n", "")
	if base == "" {
		return "audio.wav"
	}
	return base
}

func (s *Server) handleGetVoiceSettings(w http.ResponseWriter, r *http.Request) {
	view, err := s.currentVoiceSettingsView(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_SETTINGS_LOAD", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleUpdateVoiceSettings(w http.ResponseWriter, r *http.Request) {
	var req protocol.UpdateVoiceSettingsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if req.Provider != nil && !req.Provider.IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_VOICE_PROVIDER", fmt.Sprintf("invalid voice provider %q", *req.Provider))
		return
	}
	var cleanEndpoint string
	if req.EndpointURL != nil {
		var err error
		cleanEndpoint, err = validateVoiceEndpointURL(*req.EndpointURL)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ENDPOINT_URL", err.Error())
			return
		}
	}
	var cleanPolishEndpoint string
	if req.PolishEndpointURL != nil {
		var err error
		cleanPolishEndpoint, err = validateVoiceEndpointURL(*req.PolishEndpointURL)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_POLISH_ENDPOINT_URL", err.Error())
			return
		}
	}
	var cleanTTSEndpoint string
	if req.TTSEndpointURL != nil {
		var err error
		cleanTTSEndpoint, err = validateVoiceEndpointURL(*req.TTSEndpointURL)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_TTS_ENDPOINT_URL", err.Error())
			return
		}
	}
	var cleanTTSSpokenLang string
	if req.TTSSpokenLang != nil {
		var ok bool
		cleanTTSSpokenLang, ok = store.NormalizeTTSSpokenLang(*req.TTSSpokenLang)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_TTS_LANG", fmt.Sprintf("invalid ttsSpokenLang %q (use empty, ja-JP, zh-CN, or en-US)", *req.TTSSpokenLang))
			return
		}
	}
	if req.CustomVocabulary != nil && utf8.RuneCountInString(*req.CustomVocabulary) > maxVoiceVocabRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_VOCABULARY_TOO_LONG", fmt.Sprintf("customVocabulary exceeds %d characters", maxVoiceVocabRunes))
		return
	}
	if req.Model != nil && utf8.RuneCountInString(*req.Model) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_MODEL_TOO_LONG", "model name too long")
		return
	}
	if req.PolishModel != nil && utf8.RuneCountInString(*req.PolishModel) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_MODEL_TOO_LONG", "polishModel name too long")
		return
	}
	if req.TTSModel != nil && utf8.RuneCountInString(*req.TTSModel) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_MODEL_TOO_LONG", "ttsModel name too long")
		return
	}
	if req.TTSVoice != nil && utf8.RuneCountInString(*req.TTSVoice) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_VOICE_TOO_LONG", "ttsVoice name too long")
		return
	}

	updated, ev, err := s.store.UpdateVoiceSettings(r.Context(), actorFromContext(r.Context()), func(cur *store.VoiceSettings) error {
		prev := *cur
		if req.Provider != nil {
			cur.Provider = *req.Provider
		}
		if req.EndpointURL != nil {
			cur.EndpointURL = cleanEndpoint
		}
		if req.Model != nil {
			cur.Model = strings.TrimSpace(*req.Model)
		}
		if req.CustomVocabulary != nil {
			cur.CustomVocabulary = strings.TrimSpace(*req.CustomVocabulary)
		}
		if req.PolishEnabled != nil {
			cur.PolishEnabled = *req.PolishEnabled
		}
		if req.PolishEndpointURL != nil {
			cur.PolishEndpointURL = cleanPolishEndpoint
		}
		if req.PolishModel != nil {
			cur.PolishModel = strings.TrimSpace(*req.PolishModel)
		}
		if req.TTSEnabled != nil {
			cur.TTSEnabled = *req.TTSEnabled
		}
		if req.TTSEndpointURL != nil {
			cur.TTSEndpointURL = cleanTTSEndpoint
		}
		if req.TTSModel != nil {
			cur.TTSModel = strings.TrimSpace(*req.TTSModel)
		}
		if req.TTSVoice != nil {
			cur.TTSVoice = strings.TrimSpace(*req.TTSVoice)
		}
		if req.TTSSpokenLang != nil {
			cur.TTSSpokenLang = cleanTTSSpokenLang
		}
		if req.APIKey != nil {
			cur.APIKey = strings.TrimSpace(*req.APIKey)
			cur.APIKeyOrigin = resolveBoundAPIKeyOrigin(*cur, req)
		} else if cur.APIKey != "" && cur.APIKeyOrigin == "" {
			// Freeze legacy rows strictly to the pre-PATCH ASR endpoint origin; only an explicit apiKey may rebind.
			cur.APIKeyOrigin = normalizedURLOrigin(prev.EndpointURL)
		}
		return nil
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_SETTINGS_SAVE", err.Error())
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusOK, updated.ToView(s.probeNativeSpeech().Available))
}

func (s *Server) handleAudioTranscribe(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxVoiceMultipartBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "ERR_AUDIO_TOO_LARGE", "audio upload exceeds 25 MiB limit")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_MULTIPART", "multipart/form-data with audio file is required")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_MISSING_AUDIO_FILE", "form field 'file' is required")
		return
	}
	defer file.Close()

	audioBytes, err := io.ReadAll(io.LimitReader(file, maxVoiceAudioBytes+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_READ_AUDIO_FAILED", "failed to read uploaded audio")
		return
	}
	if len(audioBytes) == 0 {
		writeAPIError(w, http.StatusBadRequest, "ERR_EMPTY_AUDIO", "uploaded audio file is empty")
		return
	}
	if len(audioBytes) > maxVoiceAudioBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "ERR_AUDIO_TOO_LARGE", "audio upload exceeds 25 MiB limit")
		return
	}

	language := strings.TrimSpace(r.FormValue("language"))
	prompt := strings.TrimSpace(r.FormValue("prompt"))
	providerOverride := strings.TrimSpace(r.FormValue("provider"))

	vs, err := s.store.GetVoiceSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_SETTINGS_LOAD", err.Error())
		return
	}

	mode := vs.Provider
	if providerOverride != "" {
		m := protocol.VoiceProviderMode(providerOverride)
		if !m.IsValid() {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_VOICE_PROVIDER", fmt.Sprintf("invalid provider override %q", providerOverride))
			return
		}
		mode = m
	}

	if mode == protocol.VoiceProviderExternal {
		if strings.TrimSpace(vs.EndpointURL) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_VOICE_NOT_CONFIGURED", "external ASR endpointUrl is not configured")
			return
		}
		filename := "audio.wav"
		if header != nil && header.Filename != "" {
			filename = sanitizeUploadFilename(header.Filename)
		}
		text, err := s.forwardExternalTranscribe(r.Context(), vs, audioBytes, filename, language, prompt)
		if err != nil {
			writeAPIError(w, http.StatusBadGateway, "ERR_ASR_UPSTREAM", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, protocol.AudioTranscribeResponse{Text: text})
		return
	}

	// Network-wide native fallback: execute Apple Speech directly on a macOS Hub (AllowAuthPrompt: false).
	if !s.probeNativeSpeech().Available {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_VOICE_NATIVE_UNAVAILABLE", "Hub host does not support native speech recognition; configure an external ASR endpoint")
		return
	}

	terms := speech.SplitPromptTerms(prompt)
	if vs.CustomVocabulary != "" {
		terms = speech.SanitizeContextualStrings(append(terms, speech.SplitPromptTerms(vs.CustomVocabulary)...))
	}

	text, err := s.transcribeNativeWAV(r.Context(), audioBytes, speech.TranscribeOptions{
		Locale:            normalizeTranscribeLocale(language),
		ContextualStrings: terms,
		AllowAuthPrompt:   false,
	})
	if err != nil {
		switch {
		case errors.Is(err, speech.ErrNotAllowed):
			writeAPIError(w, http.StatusForbidden, "ERR_VOICE_NOT_ALLOWED", err.Error())
		case errors.Is(err, speech.ErrInvalidAudio):
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_AUDIO", err.Error())
		case errors.Is(err, speech.ErrUnavailable):
			writeAPIError(w, http.StatusServiceUnavailable, "ERR_VOICE_NATIVE_UNAVAILABLE", err.Error())
		default:
			writeAPIError(w, http.StatusBadGateway, "ERR_VOICE_TRANSCRIBE_FAILED", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, protocol.AudioTranscribeResponse{Text: strings.TrimSpace(text)})
}

func (s *Server) forwardExternalTranscribe(
	ctx context.Context,
	vs store.VoiceSettings,
	audioBytes []byte,
	filename string,
	language string,
	prompt string,
) (string, error) {
	targetURL := resolveExternalTranscribeURL(vs.EndpointURL)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", fmt.Errorf("create multipart audio field: %w", err)
	}
	if _, err := fw.Write(audioBytes); err != nil {
		return "", fmt.Errorf("write multipart audio payload: %w", err)
	}
	model := strings.TrimSpace(vs.Model)
	if model == "" {
		model = "whisper-1"
	}
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("response_format", "json")
	if language != "" {
		_ = mw.WriteField("language", language)
	}
	effectivePrompt := strings.TrimSpace(prompt)
	if effectivePrompt == "" && vs.CustomVocabulary != "" {
		effectivePrompt = strings.TrimSpace(vs.CustomVocabulary)
	}
	if effectivePrompt != "" {
		_ = mw.WriteField("prompt", effectivePrompt)
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("close multipart request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, &body)
	if err != nil {
		return "", fmt.Errorf("build external ASR request: %s", redactSecret(err.Error(), vs.APIKey))
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if shouldSendAPIKeyToOrigin(vs, targetURL) {
		req.Header.Set("Authorization", "Bearer "+vs.APIKey)
	}

	resp, err := s.voiceHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("external ASR request failed: %s", redactSecret(err.Error(), vs.APIKey))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("read external ASR response: %s", redactSecret(err.Error(), vs.APIKey))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(redactSecret(string(respBody), vs.APIKey))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		if snippet == "" {
			return "", fmt.Errorf("external ASR upstream returned HTTP %d", resp.StatusCode)
		}
		return "", fmt.Errorf("external ASR upstream returned HTTP %d: %s", resp.StatusCode, snippet)
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBody, &parsed); err == nil {
		return redactSecret(strings.TrimSpace(parsed.Text), vs.APIKey), nil
	}
	// Support plain-text ASR responses as a clean fallback.
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/plain") {
		return redactSecret(strings.TrimSpace(string(respBody)), vs.APIKey), nil
	}
	return "", fmt.Errorf("invalid JSON response from external ASR upstream")
}

const voicePolishSystemPrompt = `You are a strict speech-to-text post-processor for a software engineering workbench.
Clean the raw dictated transcript with minimal edits:
1. Correct homophone and technical/code identifier misrecognitions using the provided vocabulary context when clearly intended.
2. Collapse spoken self-corrections (for example "不对，改成..." or "actually make that...") so only the final intended phrasing remains.
3. Remove verbal filler disfluencies (for example "呃", "嗯", "那个", "uh", "um") while keeping punctuation and meaning natural.
4. Preserve the original language and intent strictly. NEVER answer questions, NEVER expand or add new content, NEVER translate, and NEVER add commentary or quotes.
Return ONLY the cleaned transcript text.`

func (s *Server) handleAudioPolish(w http.ResponseWriter, r *http.Request) {
	var req protocol.AudioPolishRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	rawText := strings.TrimSpace(req.Text)
	if rawText == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_EMPTY_TEXT", "text is required")
		return
	}
	if utf8.RuneCountInString(rawText) > maxVoicePolishRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_TEXT_TOO_LONG", fmt.Sprintf("text exceeds %d character limit", maxVoicePolishRunes))
		return
	}
	ctxHint := strings.TrimSpace(req.Context)
	if utf8.RuneCountInString(ctxHint) > maxVoiceContextRunes {
		runes := []rune(ctxHint)
		ctxHint = string(runes[:maxVoiceContextRunes])
	}

	vs, err := s.store.GetVoiceSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_SETTINGS_LOAD", err.Error())
		return
	}
	targetURL := resolvePolishEndpointURL(vs.PolishEndpointURL, vs.EndpointURL)
	if targetURL == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_POLISH_NOT_CONFIGURED", "polishEndpointUrl or endpointUrl must be configured for audio polish")
		return
	}

	model := strings.TrimSpace(vs.PolishModel)
	if model == "" {
		model = defaultVoicePolishModel
	}

	var userPrompt strings.Builder
	if ctxHint != "" {
		userPrompt.WriteString("Vocabulary/context:\n")
		userPrompt.WriteString(ctxHint)
		userPrompt.WriteString("\n\n")
	} else if vs.CustomVocabulary != "" {
		userPrompt.WriteString("Vocabulary/context:\n")
		userPrompt.WriteString(vs.CustomVocabulary)
		userPrompt.WriteString("\n\n")
	}
	userPrompt.WriteString("Raw transcript:\n")
	userPrompt.WriteString(rawText)

	payload := map[string]any{
		"model":       model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": voicePolishSystemPrompt},
			{"role": "user", "content": userPrompt.String()},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_POLISH_ENCODE", err.Error())
		return
	}

	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_POLISH_UPSTREAM", redactSecret(err.Error(), vs.APIKey))
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if shouldSendAPIKeyToOrigin(vs, targetURL) {
		httpReq.Header.Set("Authorization", "Bearer "+vs.APIKey)
	}

	resp, err := s.voiceHTTPClient().Do(httpReq)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_POLISH_UPSTREAM", fmt.Sprintf("polish upstream failed: %s", redactSecret(err.Error(), vs.APIKey)))
		return
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_POLISH_UPSTREAM", fmt.Sprintf("read polish response failed: %s", redactSecret(err.Error(), vs.APIKey)))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(redactSecret(string(respBytes), vs.APIKey))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		msg := fmt.Sprintf("polish upstream returned HTTP %d", resp.StatusCode)
		if snippet != "" {
			msg += ": " + snippet
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_POLISH_UPSTREAM", msg)
		return
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || len(parsed.Choices) == 0 {
		writeAPIError(w, http.StatusBadGateway, "ERR_POLISH_UPSTREAM", "invalid JSON response from polish upstream")
		return
	}
	cleaned := strings.TrimSpace(redactSecret(parsed.Choices[0].Message.Content, vs.APIKey))
	if cleaned == "" {
		cleaned = rawText
	}
	writeJSON(w, http.StatusOK, protocol.AudioPolishResponse{Text: cleaned})
}

func sanitizeTTSContentType(raw string) string {
	ct := strings.TrimSpace(raw)
	if idx := strings.Index(ct, ";"); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	lower := strings.ToLower(ct)
	if lower == "application/ogg" {
		return "audio/ogg"
	}
	if strings.HasPrefix(lower, "audio/") && !strings.ContainsAny(lower, "\r\n") {
		return lower
	}
	return "audio/wav"
}

func isAllowedTTSContentType(raw string) bool {
	ct := strings.TrimSpace(raw)
	if idx := strings.Index(ct, ";"); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	lower := strings.ToLower(ct)
	return lower == "" ||
		lower == "application/octet-stream" ||
		lower == "application/ogg" ||
		strings.HasPrefix(lower, "audio/")
}

func looksLikeNonAudioErrorBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '{' && json.Valid(trimmed) {
		return true
	}
	limit := len(trimmed)
	if limit > 32 {
		limit = 32
	}
	head := strings.ToLower(string(trimmed[:limit]))
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html")
}

func headersContainSecret(h http.Header, secret string) bool {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return false
	}
	for _, vals := range h {
		for _, v := range vals {
			if strings.Contains(v, secret) {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	var req protocol.AudioSpeechRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	input := strings.TrimSpace(req.Input)
	if input == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_EMPTY_TEXT", "input is required")
		return
	}
	if utf8.RuneCountInString(input) > maxVoiceSpeechRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_TEXT_TOO_LONG", fmt.Sprintf("input exceeds %d character limit", maxVoiceSpeechRunes))
		return
	}
	if req.Speed != nil && (math.IsNaN(*req.Speed) || math.IsInf(*req.Speed, 0) || *req.Speed < 0.25 || *req.Speed > 4.0) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_SPEED", "speed must be between 0.25 and 4.0")
		return
	}

	vs, err := s.store.GetVoiceSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_SETTINGS_LOAD", err.Error())
		return
	}
	targetURL := resolveTTSEndpointURL(vs.TTSEndpointURL, vs.EndpointURL, vs.Provider)
	if targetURL == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_TTS_NOT_CONFIGURED", "ttsEndpointUrl is not configured")
		return
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(vs.TTSModel)
	}
	if model == "" {
		model = defaultVoiceTTSModel
	}
	if utf8.RuneCountInString(model) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_MODEL_TOO_LONG", "model name too long")
		return
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = strings.TrimSpace(vs.TTSVoice)
	}
	if utf8.RuneCountInString(voice) > maxVoiceModelRunes {
		writeAPIError(w, http.StatusBadRequest, "ERR_VOICE_TOO_LONG", "voice name too long")
		return
	}
	instructions := strings.TrimSpace(req.Instructions)
	if utf8.RuneCountInString(instructions) > maxVoiceInstructionsRunes {
		instructions = string([]rune(instructions)[:maxVoiceInstructionsRunes])
	}

	payload := map[string]any{
		"model":           model,
		"input":           input,
		"response_format": "wav",
	}
	if voice != "" {
		payload["voice"] = voice
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	if req.Speed != nil {
		payload["speed"] = *req.Speed
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TTS_ENCODE", err.Error())
		return
	}

	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", redactSecret(err.Error(), vs.APIKey))
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if shouldSendAPIKeyToOrigin(vs, targetURL) {
		httpReq.Header.Set("Authorization", "Bearer "+vs.APIKey)
	}

	resp, err := s.voiceHTTPClient().Do(httpReq)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", fmt.Sprintf("TTS upstream failed: %s", redactSecret(err.Error(), vs.APIKey)))
		return
	}
	defer resp.Body.Close()

	audioBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxVoiceAudioBytes+1))
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", fmt.Sprintf("read TTS response failed: %s", redactSecret(err.Error(), vs.APIKey)))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(redactSecret(string(audioBytes), vs.APIKey))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		msg := fmt.Sprintf("TTS upstream returned HTTP %d", resp.StatusCode)
		if snippet != "" {
			msg += ": " + snippet
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", msg)
		return
	}
	if len(audioBytes) == 0 {
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", "TTS upstream returned empty audio")
		return
	}
	if len(audioBytes) > maxVoiceAudioBytes {
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_AUDIO_TOO_LARGE", "TTS upstream audio exceeds 25 MiB limit")
		return
	}
	if secret := strings.TrimSpace(vs.APIKey); secret != "" {
		if bytes.Contains(audioBytes, []byte(secret)) || headersContainSecret(resp.Header, secret) {
			writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", "TTS upstream response rejected due to sensitive content")
			return
		}
	}
	rawCT := resp.Header.Get("Content-Type")
	if !isAllowedTTSContentType(rawCT) || looksLikeNonAudioErrorBody(audioBytes) {
		ctLabel := strings.TrimSpace(redactSecret(rawCT, vs.APIKey))
		if ctLabel == "" {
			ctLabel = "non-audio body"
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_TTS_UPSTREAM", fmt.Sprintf("TTS upstream returned non-audio response (%s)", ctLabel))
		return
	}

	w.Header().Set("Content-Type", sanitizeTTSContentType(rawCT))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(audioBytes)
}

type voiceInterruptIdempCtxKey struct{}

func withVoiceInterruptIdempKey(ctx context.Context, key string) context.Context {
	if strings.TrimSpace(key) == "" {
		return ctx
	}
	return context.WithValue(ctx, voiceInterruptIdempCtxKey{}, strings.TrimSpace(key))
}

func voiceInterruptIdempKeyFromContext(ctx context.Context) string {
	v, _ := ctx.Value(voiceInterruptIdempCtxKey{}).(string)
	return strings.TrimSpace(v)
}

func truncateVoiceRunes(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func voiceInterruptFollowupIdempotencyKey(taskID, reqIdemp string, vi *protocol.VoiceInterruptNote, msg string) string {
	if k := strings.TrimSpace(reqIdemp); k != "" {
		return "followup:" + k
	}
	if vi == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(taskID) + "\x00" + strings.TrimSpace(vi.EventID) + "\x00" + strings.TrimSpace(vi.HeardBody) + "\x00" + strings.TrimSpace(msg)))
	return "followup:" + hex.EncodeToString(sum[:12])
}

func formatVoiceBargeInPrefix(vi *protocol.VoiceInterruptNote) string {
	if vi == nil {
		return ""
	}
	heard := strings.Join(strings.Fields(strings.TrimSpace(vi.HeardBody)), " ")
	if heard == "" {
		return ""
	}
	heard = truncateVoiceRunes(heard, 1200)
	return fmt.Sprintf(
		"[Voice barge-in: user interrupted your previous Say after hearing: %q — unread remainder was cut off on screen. Continue directly from their new utterance without repeating the heard prefix.]",
		heard,
	)
}

func formatVoiceInTurnPromptFields(
	body string,
	voiceMode bool,
	vi *protocol.VoiceInterruptNote,
	vs *protocol.VoiceStreamNote,
	spokenLang string,
) string {
	var prefixes []string
	isSpecPrefix := vs != nil && vs.Stage == protocol.VoiceStreamPrefix
	if voiceMode {
		cue := "[Voice Mode active: reply in 1-2 short spoken bus_say sentences (<=45 chars / <=25 words per beat; "
		if !isSpecPrefix {
			cue += "send a <=15-char spoken ack before calling tools; "
		}
		cue += "no code blocks or tables in bus_say.body — put visual structure in detail)"
		if lang := strings.TrimSpace(spokenLang); lang != "" {
			cue += fmt.Sprintf("; write concise screen text in body and natural spoken %s in spoken when languages differ", lang)
		}
		cue += ".]"
		prefixes = append(prefixes, cue)
	}
	if bargeIn := formatVoiceBargeInPrefix(vi); bargeIn != "" {
		prefixes = append(prefixes, bargeIn)
	}
	if specCue := formatVoiceSpeculativePrefixCue(vs); specCue != "" {
		prefixes = append(prefixes, specCue)
	}
	if len(prefixes) == 0 {
		return body
	}
	return strings.Join(prefixes, "\n") + "\n\n" + body
}

func formatVoiceInTurnPrompt(body string, payload map[string]any, spokenLang string) string {
	voiceMode := false
	if payload != nil {
		if b, ok := payload["voiceMode"].(bool); ok && b {
			voiceMode = true
		}
	}
	vi := store.ExtractVoiceInterruptNote(payload)
	vs := store.ExtractVoiceStreamNote(payload)
	return formatVoiceInTurnPromptFields(body, voiceMode, vi, vs, spokenLang)
}

func (s *Server) handleVoiceInterruptTask(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	var req protocol.VoiceInterruptRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.EventID = strings.TrimSpace(req.EventID)
	req.HeardBody = strings.TrimSpace(req.HeardBody)
	req.HeardSpoken = strings.TrimSpace(req.HeardSpoken)
	if req.ReleaseStandby && req.EventID == "" {
		if taskID == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "taskId is required")
			return
		}
		s.cancelVoiceSpeculativeGate(taskID)
		if !s.maybeCancelEmptyVoicePrewarm(r.Context(), taskID, actorFromContext(r.Context())) {
			s.closeBusReadStandby(taskID)
		}
		writeJSON(w, http.StatusOK, protocol.VoiceInterruptResponse{OK: true})
		return
	}
	if taskID == "" || req.EventID == "" || req.HeardBody == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "eventId and heardBody are required")
		return
	}
	s.cancelVoiceSpeculativeGate(taskID)
	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" {
		idem = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if idem == "" {
		idem = strings.TrimSpace(r.Header.Get("X-Idempotency-Key"))
	}
	ev, origEventID, _, err := s.store.RecordBusSayToUserInterrupt(
		r.Context(), taskID, req.EventID, req.HeardBody, req.HeardSpoken, idem,
	)
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_INTERRUPT", err.Error())
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusOK, protocol.VoiceInterruptResponse{
		OK:              true,
		EventID:         origEventID,
		RevisionEventID: ev.EventID,
		Seq:             ev.Seq,
	})
}
