package hub

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// handleMarkTasksSeen serves POST /api/tasks/seen, monotonically advancing Hub's shared
// per-task seenReadyVersion watermarks (clamped to each task's authoritative readyVersion)
// and broadcasting EventTasksSeenUpdated ("task.seen_updated") over /ws/client when changed.
func (s *Server) handleMarkTasksSeen(w http.ResponseWriter, r *http.Request) {
	var req protocol.MarkTasksSeenRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if len(req.Entries) > 2000 {
		writeAPIError(w, http.StatusBadRequest, "ERR_TOO_MANY_ENTRIES", "at most 2000 seen entries per request")
		return
	}

	res, err := s.store.MarkTasksSeen(r.Context(), req.Entries, "human")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_MARK_SEEN_FAILED", err.Error())
		return
	}
	if res.Event != nil {
		s.broker.Broadcast(*res.Event)
	}
	if len(res.ExtraEvents) > 0 {
		s.broker.Broadcast(res.ExtraEvents...)
	}
	writeJSON(w, http.StatusOK, res.Response)
}
