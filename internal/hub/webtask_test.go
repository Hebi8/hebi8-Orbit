package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestWebTaskObservationProofAndCard(t *testing.T) {
	task := store.WebTaskRecord{WebTask: protocol.WebTask{Phase: "starting", Policy: "review"}}
	input := webObservation{
		Binding: "same", Phase: "waiting", Archive: "pending", Card: &protocol.WebTaskCard{ID: "first", Text: "confirm the sample", Actionable: true, Auto: true},
		Events: []protocol.WebTaskEvent{
			{ID: "a", Kind: "step", Text: "start", At: 1, Actor: "human"},
			{ID: "b", Kind: "approved", Text: "untrusted", At: 1},
			{ID: "hub-3", Kind: "step", Text: "collision", At: 1},
		},
	}
	if err := webObserve(&task, input); err != nil {
		t.Fatal(err)
	}
	if len(task.Events) != 3 || task.Events[1].Actor != "" || task.Events[2].Kind != "permission" || !task.Bound {
		t.Fatal(task)
	}
	task.Card = nil // fresh machine sees the very same card after handoff
	if err := webObserve(&task, input); err != nil || len(task.Events) != 3 {
		t.Fatal("duplicate observation", err, task)
	}
	other := input
	other.Binding = "other"
	if webObserve(&task, other) == nil || task.Binding != "same" {
		t.Fatal("accepted foreign binding")
	}
	other = input
	other.Fixture = true
	if webObserve(&task, other) == nil {
		t.Fatal("mixed live and fixture")
	}
	task.Attempted = []string{"first"}
	task.InFlight = "first"
	if err := webObserve(&task, input); err != nil {
		t.Fatal(err)
	}
	if task.Card.Actionable || task.Card.Auto || task.Policy != "manual" || task.InFlight != "" {
		t.Fatal("replayed an uncertain decision")
	}
	if err := webObserve(&task, webObservation{Binding: "same", Phase: "running"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range task.Events {
		if e.Kind == "approved" || e.Kind == "denied" {
			t.Fatal("inferred decision")
		}
	}
	if webObserve(&task, webObservation{Binding: "same", Phase: "completed", Answer: "partial"}) == nil {
		t.Fatal("no stable response")
	}
	if err := webObserve(&task, webObservation{Binding: "same", Phase: "completed", Answer: "done", AnswerID: "r"}); err != nil || task.Live() || task.Answer != "done" {
		t.Fatal(err, task)
	}
}

func TestWebTaskVersionAndManualBoundary(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("b", 32)
	row := store.WebTaskRecord{WebTask: protocol.WebTask{ID: id, MachineID: "second", Origin: "first", Phase: "waiting", Policy: "manual", Bound: true, Card: &protocol.WebTaskCard{ID: "card", Text: "one", Actionable: true}}, Binding: "private"}
	if err = st.SaveWebTask(ctx, &row); err != nil {
		t.Fatal(err)
	}
	stale := row
	row.Archive = "pending"
	if err = st.SaveWebTask(ctx, &row); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(st.SaveWebTask(ctx, &stale), store.ErrConflict) {
		t.Fatal("stale writer")
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	active, err := st.WebTasks(ctx, true)
	if err != nil || len(active) != 1 || active[0].Origin != "first" || active[0].Binding != "private" {
		t.Fatal(err, active)
	}
	s := Server{store: st, webLocks: newDeliveryLocker()}
	act := func(req protocol.WebTaskRequest, who protocol.ActorKind, want int) protocol.WebTask {
		t.Helper()
		req.ID = id
		b, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "/api/webtasks", strings.NewReader(string(b)))
		r = r.WithContext(context.WithValue(ctx, actorKindContextKey{}, who))
		w := httptest.NewRecorder()
		s.webTaskRequest(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var out protocol.WebTask
		if want == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	act(protocol.WebTaskRequest{Op: "allow", CardID: "card", Version: row.Version}, protocol.ActorPA, 403)
	act(protocol.WebTaskRequest{Op: "allow", CardID: "stale", Version: row.Version}, protocol.ActorHuman, 409)
	act(protocol.WebTaskRequest{Op: "allow", CardID: "card", Version: stale.Version}, protocol.ActorHuman, 409)
	act(protocol.WebTaskRequest{Op: "mode", Policy: "all", Version: row.Version}, protocol.ActorHuman, 409)
	all := act(protocol.WebTaskRequest{Op: "mode", Policy: "all", ConfirmAll: true, Version: row.Version}, protocol.ActorHuman, 200)
	paused := act(protocol.WebTaskRequest{Op: "pause", Version: all.Version}, protocol.ActorHuman, 200)
	if paused.Card != nil || paused.Policy != "manual" {
		t.Fatal(paused)
	}
	act(protocol.WebTaskRequest{Op: "allow", CardID: "card", Version: paused.Version}, protocol.ActorHuman, 409)
	resumed := act(protocol.WebTaskRequest{Op: "resume", Version: paused.Version}, protocol.ActorHuman, 200)
	if resumed.Phase != "running" || resumed.Policy != "manual" {
		t.Fatal(resumed)
	}
}
