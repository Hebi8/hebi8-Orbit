package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"mime"
	"net/http"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/speech"
)

type localSpeechStartRequest struct {
	SessionID         string   `json:"sessionId"`
	Locale            string   `json:"locale"`
	ContextualStrings []string `json:"contextualStrings"`
}

type localSpeechControlRequest struct {
	SessionID string `json:"sessionId"`
}

func isJSONContentType(headerVal string) bool {
	if strings.TrimSpace(headerVal) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(headerVal)
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func newLocalSpeechSessionID() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return "sp_" + hex.EncodeToString(raw[:])
}

func writeSpeechJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func serveLocalSpeechStatus(w http.ResponseWriter, r *http.Request, probe func() speech.Status) {
	if r.Method != http.MethodGet {
		writeSpeechJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if probe == nil {
		probe = speech.ProbeStatus
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(probe())
}

func serveLocalSpeechStart(w http.ResponseWriter, r *http.Request, mgr *speech.Manager) {
	if r.Method != http.MethodPost {
		writeSpeechJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.Header.Get("X-Orbit-Request") != "1" {
		writeSpeechJSONError(w, http.StatusForbidden, "missing X-Orbit-Request header")
		return
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeSpeechJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if mgr == nil {
		writeSpeechJSONError(w, http.StatusServiceUnavailable, "local speech manager unavailable")
		return
	}
	var req localSpeechStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeSpeechJSONError(w, http.StatusBadRequest, "invalid speech start request")
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = newLocalSpeechSessionID()
	}

	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	_ = mgr.Run(r.Context(), sessionID, speech.StreamOptions{
		Locale:            strings.TrimSpace(req.Locale),
		ContextualStrings: req.ContextualStrings,
		AllowAuthPrompt:   true,
	}, func(ev speech.StreamEvent) {
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = w.Write(append(raw, '\n'))
		if flusher != nil {
			flusher.Flush()
		}
	})
}

func serveLocalSpeechControl(w http.ResponseWriter, r *http.Request, mgr *speech.Manager, cancel bool) {
	if r.Method != http.MethodPost {
		writeSpeechJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.Header.Get("X-Orbit-Request") != "1" {
		writeSpeechJSONError(w, http.StatusForbidden, "missing X-Orbit-Request header")
		return
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeSpeechJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if mgr == nil {
		writeSpeechJSONError(w, http.StatusServiceUnavailable, "local speech manager unavailable")
		return
	}
	var req localSpeechControlRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
		writeSpeechJSONError(w, http.StatusBadRequest, "invalid speech control request")
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	var matched bool
	if cancel {
		matched = mgr.Cancel(sessionID)
	} else {
		matched = mgr.Stop(sessionID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"matched": matched,
	})
}

func (g *LoopbackGateway) handleLocalSpeech(w http.ResponseWriter, r *http.Request) {
	if !g.authorizeProxyRequest(w, r) {
		return
	}
	switch r.URL.Path {
	case "/api/local-speech/status":
		serveLocalSpeechStatus(w, r, g.speechProbe)
	case "/api/local-speech/start":
		serveLocalSpeechStart(w, r, g.speechMgr)
	case "/api/local-speech/stop":
		serveLocalSpeechControl(w, r, g.speechMgr, false)
	case "/api/local-speech/cancel":
		serveLocalSpeechControl(w, r, g.speechMgr, true)
	default:
		writeSpeechJSONError(w, http.StatusNotFound, "unknown local speech endpoint")
	}
}

func newSetupLocalSpeechHandler(
	getHubURL func() string,
	setupOrigin string,
	workbenchOrigin string,
	mgr *speech.Manager,
	probe func() speech.Status,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/local-speech/status":
			if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "GET, OPTIONS", false) {
				return
			}
			serveLocalSpeechStatus(w, r, probe)
		case "/api/local-speech/start":
			if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "POST, OPTIONS", true) {
				return
			}
			serveLocalSpeechStart(w, r, mgr)
		case "/api/local-speech/stop":
			if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "POST, OPTIONS", true) {
				return
			}
			serveLocalSpeechControl(w, r, mgr, false)
		case "/api/local-speech/cancel":
			if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "POST, OPTIONS", true) {
				return
			}
			serveLocalSpeechControl(w, r, mgr, true)
		default:
			writeSpeechJSONError(w, http.StatusNotFound, "unknown local speech endpoint")
		}
	}
}
