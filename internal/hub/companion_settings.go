package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) handleGetCompanionSettings(w http.ResponseWriter, r *http.Request) {
	view, err := s.store.GetCompanionSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_COMPANION_SETTINGS_LOAD", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleUpdateCompanionSettings(w http.ResponseWriter, r *http.Request) {
	var req protocol.UpdateCompanionSettingsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}

	updated, ev, err := s.store.UpdateCompanionSettings(r.Context(), actorFromContext(r.Context()), req)
	if errors.Is(err, store.ErrInvalidAvatarBlob) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_AVATAR_BLOB", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_COMPANION_SETTINGS_SAVE", err.Error())
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusOK, updated)
}
