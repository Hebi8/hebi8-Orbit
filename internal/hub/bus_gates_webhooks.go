package hub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const webhookMaxBodyBytes = 2 << 20 // 2 MiB

// --- Multi-condition WakeGate orchestration & REST handlers ---

func (s *Server) signalWakeGateFact(ctx context.Context, fact, evidence string) (int, []store.WakeGateRecord, error) {
	fact = strings.TrimSpace(fact)
	if fact == "" {
		return 0, nil, nil
	}
	updated, triggered, ev, err := s.store.SignalWakeGateFactWithEvent(ctx, fact, evidence)
	if err != nil {
		return 0, nil, err
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	for _, g := range triggered {
		s.deliverTriggeredWakeGate(ctx, g)
	}
	return updated, triggered, nil
}

func (s *Server) evaluateWakeGatesForPresence(ctx context.Context, status protocol.WorkspacePresenceStatus) ([]store.WakeGateRecord, error) {
	triggered, ev, err := s.store.EvaluateArmedWakeGatesForPresenceWithEvent(ctx, status)
	if err != nil {
		return nil, err
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	for _, g := range triggered {
		s.deliverTriggeredWakeGate(ctx, g)
	}
	return triggered, nil
}

func (s *Server) deliverTriggeredWakeGate(ctx context.Context, gate store.WakeGateRecord) {
	if !s.bus.Enabled() {
		return
	}
	markDelivered := func() {
		if ev, mErr := s.store.MarkWakeGateBusDeliveredWithEvent(ctx, gate.GateID); mErr == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
	}
	rawTarget := strings.TrimSpace(gate.TargetMailbox)
	if rawTarget == "" {
		markDelivered()
		return
	}

	var targetMB string
	if taskID, isTask := parseTaskMailboxID(rawTarget); isTask {
		t, err := s.store.GetTask(ctx, taskID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (t.ArchivedAt != nil || t.State == protocol.TaskStateCancelled)) {
			markDelivered()
			return
		}
		if err != nil {
			return
		}
		if err := s.bus.SyncTaskFromStoreErr(ctx, t.TaskID); err != nil {
			log.Printf("hub wake_gate: sync task mailbox %s for gate %s failed (will retry): %v", t.TaskID, gate.GateID, err)
			return
		}
		targetMB = taskMailboxID(t.TaskID)
	} else if projID, isSpawn := parseSpawnMailboxID(rawTarget); isSpawn {
		if projID == protocol.PAProjectID {
			markDelivered()
			return
		}
		if _, pErr := s.store.GetProject(ctx, projID); errors.Is(pErr, store.ErrNotFound) {
			markDelivered()
			return
		} else if pErr != nil {
			return
		}
		if _, st, _, sErr := s.ensureBusSpawnMailbox(ctx, projID); sErr != nil {
			if st == http.StatusNotFound || st == http.StatusConflict || st == http.StatusBadRequest {
				markDelivered()
			} else {
				log.Printf("hub wake_gate: ensure spawn mailbox %s for gate %s failed (will retry): %v", projID, gate.GateID, sErr)
			}
			return
		}
		targetMB = spawnMailboxID(projID)
	} else {
		targetMB = rawTarget
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "[WakeGate 已解锁 · %s]\n%s\n", gate.Title, strings.TrimSpace(gate.WakePrompt))
	if len(gate.SatisfiedFacts) > 0 {
		keys := make([]string, 0, len(gate.SatisfiedFacts))
		for k := range gate.SatisfiedFacts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sb.WriteString("\n已满足条件:\n")
		for _, k := range keys {
			ev := strings.TrimSpace(gate.SatisfiedFacts[k])
			if ev != "" && ev != "ok" {
				fmt.Fprintf(&sb, "- %s: %s\n", k, ev)
			} else {
				fmt.Fprintf(&sb, "- %s\n", k)
			}
		}
	}

	env := s.buildAuthoritativeActorEnvelope(protocol.ActorSystem)
	extra := map[string]any{
		"wake_gate_id":    gate.GateID,
		"wake_gate_title": gate.Title,
		"satisfied_facts": gate.SatisfiedFacts,
	}
	priority := "normal"
	if len(gate.Meta) > 0 {
		var m map[string]any
		if json.Unmarshal(gate.Meta, &m) == nil && m != nil {
			if p, ok := m["priority"].(string); ok && strings.EqualFold(strings.TrimSpace(p), "urgent") {
				priority = "urgent"
			}
		}
	}
	metaRaw := mergeAuthoritativeBusMeta(gate.Meta, env, nil, extra)

	if _, err := s.bus.Say(ctx, busSayRequest{
		ToMailboxID:    targetMB,
		FromMailboxID:  "system:wake_gate",
		Priority:       priority,
		Body:           strings.TrimSpace(sb.String()),
		Meta:           metaRaw,
		IdempotencyKey: "wake_gate:" + gate.GateID,
	}); err != nil {
		log.Printf("hub wake_gate: deliver gate %s -> %s failed (will retry): %v", gate.GateID, targetMB, err)
		return
	}
	markDelivered()
}

func (s *Server) retryUndeliveredWakeGates(ctx context.Context) {
	if !s.bus.Enabled() {
		return
	}
	gates, err := s.store.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub wake_gate: ListUndeliveredTriggeredWakeGates failed: %v", err)
		}
		return
	}
	for _, g := range gates {
		if ctx.Err() != nil {
			return
		}
		s.deliverTriggeredWakeGate(ctx, g)
	}
}

func (s *Server) handleBusCreateGate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetMailbox     string          `json:"target_mailbox"`
		TargetTaskID      string          `json:"target_task_id,omitempty"`
		TaskID            string          `json:"task_id,omitempty"`
		To                string          `json:"to,omitempty"`
		Title             string          `json:"title,omitempty"`
		RequiredFacts     []string        `json:"required_facts"`
		NotDuringPresence []string        `json:"not_during_presence,omitempty"`
		WakePrompt        string          `json:"wake_prompt"`
		Meta              json.RawMessage `json:"meta,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	targetRaw := strings.TrimSpace(req.TargetMailbox)
	if targetRaw == "" {
		targetRaw = strings.TrimSpace(req.TargetTaskID)
	}
	if targetRaw == "" {
		targetRaw = strings.TrimSpace(req.TaskID)
	}
	if targetRaw == "" {
		targetRaw = strings.TrimSpace(req.To)
	}
	if targetRaw == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "target_mailbox is required")
		return
	}
	targetResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), targetRaw)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	gate, ev, err := s.store.CreateWakeGateWithEvent(r.Context(), store.CreateWakeGateParams{
		TargetMailbox:     targetResolved,
		Title:             req.Title,
		RequiredFacts:     req.RequiredFacts,
		NotDuringPresence: req.NotDuringPresence,
		WakePrompt:        req.WakePrompt,
		Meta:              req.Meta,
	})
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WAKE_GATE_CREATE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusCreated, gate)
}

func (s *Server) handleBusListGates(w http.ResponseWriter, r *http.Request) {
	stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
	gates, err := s.store.ListWakeGates(r.Context(), stateFilter)
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WAKE_GATE_LIST", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gates": gates})
}

func (s *Server) handleBusSignalGate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Fact     string `json:"fact"`
		Evidence string `json:"evidence,omitempty"`
		Summary  string `json:"summary,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	ev := strings.TrimSpace(req.Evidence)
	if ev == "" {
		ev = strings.TrimSpace(req.Summary)
	}
	updated, triggered, err := s.signalWakeGateFact(r.Context(), req.Fact, ev)
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WAKE_GATE_SIGNAL", err.Error())
		return
	}
	if triggered == nil {
		triggered = []store.WakeGateRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fact":      strings.TrimSpace(req.Fact),
		"updated":   updated,
		"triggered": triggered,
	})
}

func (s *Server) handleBusCancelGate(w http.ResponseWriter, r *http.Request) {
	gateID := chi.URLParam(r, "gateId")
	gate, ev, err := s.store.CancelWakeGateWithEvent(r.Context(), gateID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_WAKE_GATE_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WAKE_GATE_CANCEL", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, gate)
}

// --- HMAC Webhook Management & Public Narrow-Ingress Receiver ---

func (s *Server) handleBusListWebhooks(w http.ResponseWriter, r *http.Request) {
	sources, err := s.store.ListWebhookSources(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WEBHOOK_LIST", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": sources})
}

// Validate the execution route before registering the mailbox or storing the source.
func (s *Server) webhookSpawnProject(ctx context.Context, projectID string, meta *protocol.WebhookMeta) (protocol.ProjectView, error) {
	proj, err := s.store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) || proj.Archived || protocol.IsVirtualProjectID(projectID) {
		return proj, fmt.Errorf("%w: spawn requires an active non-virtual project", store.ErrInvalidInput)
	}
	if err != nil {
		return proj, err
	}
	var opts protocol.BusSpawnOptions
	if meta != nil && meta.Spawn != nil {
		meta.Spawn.MachineID = strings.TrimSpace(meta.Spawn.MachineID)
		meta.Spawn.Tags = dedupeNonEmptyStrings(meta.Spawn.Tags, 0)
		opts = *meta.Spawn
	}
	route, err := s.resolveExecutionRoute(proj, "", opts.Adapter, opts.MachineID)
	if err != nil {
		return proj, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	machine := route.MachineCfg
	if !protocol.IsSessionAdapterImplemented(route.Adapter) || machine.Transport == protocol.TransportSSHOutbound ||
		(opts.MachineID != "" && !machine.Transport.IsValid()) ||
		(len(machine.Capabilities) == 1 && machine.Capabilities[0] == "deploy-node") {
		return proj, fmt.Errorf("%w: spawn requires a session adapter and a non-deploy machine", store.ErrInvalidInput)
	}
	return proj, nil
}

func (s *Server) handleBusUpsertWebhook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceID      string                `json:"source_id"`
		SecretHMAC    string                `json:"secret_hmac,omitempty"`
		Secret        string                `json:"secret,omitempty"`
		Mode          string                `json:"mode,omitempty"`
		TargetMailbox string                `json:"target_mailbox,omitempty"`
		TopicID       string                `json:"topic_id,omitempty"`
		FactTemplate  string                `json:"fact_template,omitempty"`
		Enabled       *bool                 `json:"enabled,omitempty"`
		Meta          *protocol.WebhookMeta `json:"meta,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	secret := strings.TrimSpace(req.SecretHMAC)
	if secret == "" {
		secret = strings.TrimSpace(req.Secret)
	}
	targetMB := strings.TrimSpace(req.TargetMailbox)
	spawnTarget := strings.EqualFold(strings.TrimSpace(req.Mode), "immediate") && strings.HasPrefix(targetMB, "spawn:")
	if req.Meta != nil && req.Meta.Spawn != nil && !spawnTarget {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "meta.spawn requires an immediate spawn target")
		return
	}
	if spawnTarget {
		projectID, _ := parseSpawnMailboxID(targetMB)
		proj, err := s.webhookSpawnProject(r.Context(), projectID, req.Meta)
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err.Error())
			return
		}
		if err := s.registerBusSpawnMailbox(r.Context(), proj); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		targetMB = spawnMailboxID(proj.ProjectID)
	} else if targetMB != "" {
		resolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), targetMB)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		targetMB = resolved
	}
	src, ev, err := s.store.UpsertWebhookSourceWithEvent(r.Context(), store.UpsertWebhookSourceParams{
		SourceID:      req.SourceID,
		SecretHMAC:    secret,
		Mode:          req.Mode,
		TargetMailbox: targetMB,
		TopicID:       req.TopicID,
		FactTemplate:  req.FactTemplate,
		Enabled:       req.Enabled,
		Meta:          req.Meta,
	})
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WEBHOOK_UPSERT", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleBusDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	sourceID := chi.URLParam(r, "sourceId")
	ev, err := s.store.DeleteWebhookSourceWithEvent(r.Context(), sourceID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_WEBHOOK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WEBHOOK_DELETE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, map[string]any{"source_id": strings.TrimSpace(sourceID), "deleted": true})
}

func verifyWebhookHMACSHA256(secret string, body []byte, sigHeader string) bool {
	secret = strings.TrimSpace(secret)
	sigHeader = strings.TrimSpace(sigHeader)
	if secret == "" || sigHeader == "" {
		return false
	}
	const prefix = "sha256="
	if len(sigHeader) <= len(prefix) || !strings.EqualFold(sigHeader[:len(prefix)], prefix) {
		return false
	}
	gotMAC, err := hex.DecodeString(strings.TrimSpace(sigHeader[len(prefix):]))
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(gotMAC, expectedMAC)
}

func renderWebhookFactTemplate(tmpl, sourceID string, payload map[string]any, r *http.Request) string {
	strVal := func(keys ...string) string {
		for _, k := range keys {
			if payload != nil {
				if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
		}
		return ""
	}
	if strings.TrimSpace(tmpl) == "" {
		return strVal("fact")
	}
	eventName := strings.TrimSpace(r.Header.Get("X-Orbit-Event"))
	if eventName == "" {
		eventName = strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	}
	if eventName == "" {
		eventName = strVal("event", "type")
	}
	replacer := strings.NewReplacer(
		"{{source}}", sourceID,
		"{{event}}", eventName,
		"{{action}}", strVal("action"),
		"{{status}}", strVal("status", "conclusion", "state"),
		"{{fact}}", strVal("fact"),
	)
	return strings.TrimSpace(replacer.Replace(tmpl))
}

func (s *Server) handleIncomingWebhook(w http.ResponseWriter, r *http.Request) {
	sourceID := strings.TrimSpace(chi.URLParam(r, "source"))
	if sourceID == "" {
		writeAPIError(w, http.StatusNotFound, "ERR_WEBHOOK_NOT_FOUND", "webhook source not found")
		return
	}
	src, err := s.store.GetWebhookSource(r.Context(), sourceID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !src.Enabled) {
		writeAPIError(w, http.StatusNotFound, "ERR_WEBHOOK_NOT_FOUND", fmt.Sprintf("webhook source %q not found or disabled", sourceID))
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WEBHOOK_LOOKUP", err.Error())
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(15 * time.Second))
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, webhookMaxBodyBytes+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_BODY", "failed to read webhook body")
		return
	}
	if len(rawBody) > webhookMaxBodyBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "ERR_PAYLOAD_TOO_LARGE", "webhook payload exceeds 2 MiB limit")
		return
	}

	sigHeader := strings.TrimSpace(r.Header.Get("X-Orbit-Signature-256"))
	if sigHeader == "" {
		sigHeader = strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	}
	if !verifyWebhookHMACSHA256(src.SecretHMAC, rawBody, sigHeader) {
		writeAPIError(w, http.StatusUnauthorized, "ERR_WEBHOOK_SIGNATURE", "missing or invalid HMAC-SHA256 webhook signature")
		return
	}

	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	var payload map[string]any
	if len(rawBody) > 0 {
		_ = json.Unmarshal(rawBody, &payload)
	}
	bodySum := sha256.Sum256(rawBody)
	dedupKey := strings.TrimSpace(r.Header.Get("X-Orbit-Delivery"))
	if dedupKey == "" {
		dedupKey = strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	}
	if dedupKey == "" {
		dedupKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if dedupKey == "" {
		dedupKey = fmt.Sprintf("wh:%s:%s", src.SourceID, hex.EncodeToString(bodySum[:]))
	} else {
		dedupKey = fmt.Sprintf("wh:%s:%s", src.SourceID, dedupKey)
	}

	pickStr := func(keys ...string) string {
		if payload == nil {
			return ""
		}
		for _, k := range keys {
			if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	title := pickStr("title", "event", "action")
	if title == "" {
		if evHdr := strings.TrimSpace(r.Header.Get("X-GitHub-Event")); evHdr != "" {
			title = fmt.Sprintf("Webhook %s (%s)", src.SourceID, evHdr)
		} else {
			title = fmt.Sprintf("Webhook %s", src.SourceID)
		}
	}
	summary := pickStr("summary", "message", "body", "text")
	if summary == "" {
		summary = truncateWakeSummary(strings.TrimSpace(string(rawBody)), 1200)
	}
	severity := pickStr("severity")
	if severity == "" {
		severity = "info"
	}
	priority := pickStr("priority")
	if priority == "" {
		priority = "normal"
	}

	respOut := map[string]any{
		"ok":        true,
		"source_id": src.SourceID,
		"mode":      src.Mode,
		"dedup_key": dedupKey,
	}

	switch src.Mode {
	case "inbox":
		topicID := strings.TrimSpace(src.TopicID)
		if topicID == "" {
			topicID = "webhook:" + src.SourceID
		}
		var payloadRaw json.RawMessage
		if json.Valid(rawBody) && len(rawBody) > 0 {
			payloadRaw = json.RawMessage(rawBody)
		} else {
			payloadRaw, _ = json.Marshal(map[string]any{"raw": string(rawBody)})
		}
		var ingestResp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:      topicID,
			TopicKind:    "webhook",
			TopicTitle:   "Webhook · " + src.SourceID,
			DedupKey:     dedupKey,
			Title:        title,
			Summary:      summary,
			URL:          pickStr("url"),
			Severity:     severity,
			Payload:      payloadRaw,
			SuppressWake: true,
		}, &ingestResp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		respOut["topic_id"] = topicID
		respOut["ingest"] = ingestResp

	case "immediate":
		targetMB, st, code, tErr := s.ensureRestBusMailboxIfTask(r.Context(), src.TargetMailbox)
		if tErr != nil {
			writeAPIError(w, st, code, tErr.Error())
			return
		}
		env := s.buildAuthoritativeActorEnvelope(protocol.ActorSystem)
		extra := map[string]any{
			"webhook_source": src.SourceID,
			"webhook_title":  title,
		}
		// A stored object owns the whole binding, even when it contains no fields.
		if src.Meta != nil && src.Meta.Spawn != nil {
			extra["spawn"] = src.Meta.Spawn
		} else if spawn, ok := payload["spawn"]; ok {
			extra["spawn"] = spawn
		}
		metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, extra)
		bodyText := fmt.Sprintf("[Webhook · %s] %s\n%s", src.SourceID, title, summary)
		sayResp, sErr := s.bus.Say(r.Context(), busSayRequest{
			ToMailboxID:    targetMB,
			FromMailboxID:  "webhook:" + src.SourceID,
			Priority:       priority,
			Body:           strings.TrimSpace(bodyText),
			Meta:           metaRaw,
			IdempotencyKey: dedupKey,
		})
		if sErr != nil {
			writeBusUpstreamError(w, sErr)
			return
		}
		respOut["target_mailbox"] = targetMB
		respOut["message"] = sayResp.Message
		respOut["deduplicated"] = sayResp.Deduplicated
		if sayResp.WakeTicketID != "" {
			respOut["wake_ticket_id"] = sayResp.WakeTicketID
		}
	}

	if resolvedFact := renderWebhookFactTemplate(src.FactTemplate, src.SourceID, payload, r); resolvedFact != "" {
		_, triggered, fErr := s.signalWakeGateFact(r.Context(), resolvedFact, summary)
		if fErr == nil {
			respOut["fact_signaled"] = resolvedFact
			respOut["gates_triggered"] = len(triggered)
		}
	}

	writeJSON(w, http.StatusOK, respOut)
}
