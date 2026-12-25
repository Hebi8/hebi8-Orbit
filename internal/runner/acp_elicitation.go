package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const defaultElicitationTTL = 24 * time.Hour

func (r *Runner) startAcpDriver(ctx context.Context, drv AcpAdapterDriver) error {
	if ed, ok := drv.(ElicitationCapableDriver); ok {
		ed.SetElicitationHandler(r.handleElicitationRequest)
	}
	return drv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
}

func cancelElicitationResponse() acp.CreateElicitationResponse {
	return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
}

// handleElicitationRequest handles inbound ACP elicitation/create RPCs (such as Codex
// request_user_input forms). Unlike tool permission prompts, elicitations are NEVER auto-bypassed
// in YOLO/full modes and pause swarm idle timers while waiting for the human response.
func (r *Runner) handleElicitationRequest(ctx context.Context, req acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	if req.Form == nil || req.Form.Session == nil {
		return cancelElicitationResponse(), nil
	}
	form := req.Form

	r.mu.Lock()
	attemptID := r.sessionOwner[form.Session.SessionId]
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil || r.checkAndMarkLeaseLost(att) {
		return cancelElicitationResponse(), nil
	}

	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.dispatch.TriggerKind.IsInternalRollover() {
		att.mu.Unlock()
		return cancelElicitationResponse(), nil
	}
	attemptCtx := att.attemptCtx
	if attemptCtx == nil {
		attemptCtx = r.runCtx
	}
	if attemptCtx == nil {
		attemptCtx = context.Background()
	}
	att.receivedOutputFrame = true
	leaseToken := att.dispatch.LeaseToken
	baseSHA := att.baseSHA
	att.mu.Unlock()

	elicitMeta, hasMeta := ElicitationWriteMetaFromContext(ctx)
	elicitPayload, actionName, summary, autoResolutionMs := buildElicitationPayload(form, elicitMeta.FieldOrder)

	canonicalBytes, err := json.Marshal(elicitPayload)
	if err != nil {
		return cancelElicitationResponse(), fmt.Errorf("marshal elicitation payload: %w", err)
	}
	sum := sha256.Sum256(canonicalBytes)
	payloadSHA := hex.EncodeToString(sum[:])

	options := []protocol.ApprovalOption{
		{ID: string(protocol.ElicitationActionAccept), Label: "提交回答", Kind: "allow_once"},
		{ID: string(protocol.ElicitationActionDecline), Label: "跳过", Kind: "reject_once"},
		{ID: string(protocol.ElicitationActionCancel), Label: "取消", Kind: "reject_once"},
	}

	schemaCopy := form.RequestedSchema
	approvalID := "apr_" + ulid.Make().String()
	handle := &pendingApprovalHandle{
		approvalID:    approvalID,
		attemptID:     attemptID,
		kind:          protocol.ApprovalACPElicitation,
		payloadSHA256: payloadSHA,
		options:       options,
		ch:            make(chan protocol.ApprovalDecisionPayload, 1),
		resolvedCh:    make(chan protocol.ApprovalState, 1),
		writeMeta:     PermissionWriteMeta{RPCID: elicitMeta.RPCID, WriteDoneCh: elicitMeta.WriteDoneCh},
		hasWriteMeta:  hasMeta && elicitMeta.WriteDoneCh != nil,
		elicitSchema:  &schemaCopy,
	}

	snap := r.snapshotHubClockSync()
	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.checkAndMarkLeaseLostWithSyncLocked(snap, time.Now()) {
		att.mu.Unlock()
		return cancelElicitationResponse(), nil
	}
	prevState, prevResume := att.state, att.resumeState
	firstPending := len(att.pendingApprovals) == 0
	if firstPending {
		if att.state == protocol.AttemptSwarmMonitoring {
			att.resumeState = protocol.ResumeStateSwarmMonitoring
			if att.swarmIdleTimer != nil {
				att.swarmIdleTimer.Stop()
			}
		} else {
			att.resumeState = protocol.ResumeStateRunning
		}
		att.state = protocol.AttemptWaitingApproval
	}
	resumeState := att.resumeState
	att.pendingApprovals[approvalID] = handle
	att.mu.Unlock()

	ttl := defaultElicitationTTL
	if autoResolutionMs > 0 {
		ttl = time.Duration(autoResolutionMs) * time.Millisecond
	}

	r.coalescer.FlushAttempt(attemptID)
	reqPayload := map[string]any{
		"approvalId":       approvalID,
		"kind":             string(protocol.ApprovalACPElicitation),
		"actionName":       actionName,
		"summary":          summary,
		"targetEnv":        r.cfg.MachineID + ":session",
		"inputSha":         baseSHA,
		"payload":          elicitPayload,
		"payloadSha256":    payloadSHA,
		"runnerInstanceId": r.instanceID,
		"options":          options,
		"requestedBy":      string(protocol.ApprovalRequestedByAgent),
		"resumeState":      string(resumeState),
		"expiresAt":        time.Now().Add(ttl).UnixMilli(),
	}
	if hasMeta && elicitMeta.RPCID != "" {
		reqPayload["acpRpcId"] = elicitMeta.RPCID
	}

	if _, err := r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameApprovalRequest, reqPayload); err != nil {
		att.mu.Lock()
		delete(att.pendingApprovals, approvalID)
		if firstPending && len(att.pendingApprovals) == 0 {
			att.state = prevState
			att.resumeState = prevResume
		}
		slot := att.slot
		restoredSwarm := att.state == protocol.AttemptSwarmMonitoring
		att.mu.Unlock()
		if restoredSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
		return cancelElicitationResponse(), fmt.Errorf("persist elicitation approval_request outbox: %w", err)
	}

	reportOutcome := func(out protocol.ApprovalState) {
		select {
		case handle.resolvedCh <- out:
		default:
		}
	}
	cleanupCancelledRPC := func() {
		att.mu.Lock()
		if cur, ok := att.pendingApprovals[approvalID]; ok && cur == handle {
			delete(att.pendingApprovals, approvalID)
		}
		rearmSwarm := false
		slot := att.slot
		if len(att.pendingApprovals) == 0 && att.state == protocol.AttemptWaitingApproval && !att.finalized && !att.finalizing && !att.cancelRequested {
			if att.resumeState == protocol.ResumeStateSwarmMonitoring {
				att.state = protocol.AttemptSwarmMonitoring
				rearmSwarm = true
			} else {
				att.state = protocol.AttemptRunning
			}
		}
		att.mu.Unlock()
		if rearmSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
	}

	select {
	case dec, ok := <-handle.ch:
		if !ok || attemptCtx.Err() != nil || dec.Expired || dec.OptionID == "" || r.checkAndMarkLeaseLost(att) {
			reportOutcome("")
			return cancelElicitationResponse(), nil
		}
		resp, outcome := buildACPElicitationResponse(schemaCopy, dec)
		reportOutcome(outcome)
		return resp, nil
	case <-ctx.Done():
		cleanupCancelledRPC()
		reportOutcome("")
		return cancelElicitationResponse(), nil
	case <-attemptCtx.Done():
		cleanupCancelledRPC()
		reportOutcome("")
		return cancelElicitationResponse(), nil
	}
}

func buildElicitationPayload(form *acp.CreateElicitationForm, wireOrder []string) (payload map[string]any, actionName, summary string, autoResolutionMs int64) {
	schema := form.RequestedSchema
	reqSet := make(map[string]bool, len(schema.Required))
	for _, k := range schema.Required {
		reqSet[k] = true
	}

	orderedKeys := resolveElicitationFieldOrder(schema, wireOrder)
	fields := make([]map[string]any, 0, len(orderedKeys))
	firstQuestionTitle, questionCount := "", 0

	for _, name := range orderedKeys {
		prop, ok := schema.Properties[name]
		if !ok {
			continue
		}
		field := serializeElicitationField(name, prop, reqSet[name])
		if field == nil {
			continue
		}
		fields = append(fields, field)
		if cm, ok := field["codexMeta"].(map[string]any); !ok || cm["role"] != "user_note" {
			questionCount++
			if firstQuestionTitle == "" {
				if t, _ := field["title"].(string); strings.TrimSpace(t) != "" {
					firstQuestionTitle = strings.TrimSpace(t)
				} else if d, _ := field["description"].(string); strings.TrimSpace(d) != "" {
					firstQuestionTitle = strings.TrimSpace(d)
				}
			}
		}
	}

	if form.Meta != nil {
		var cm struct {
			AutoResolutionMs *int64 `json:"autoResolutionMs"`
		}
		if err := form.Meta.Get("codex", &cm); err == nil && cm.AutoResolutionMs != nil && *cm.AutoResolutionMs > 0 {
			autoResolutionMs = *cm.AutoResolutionMs
		}
	}

	payload = map[string]any{"mode": "form", "message": strings.TrimSpace(form.Message), "fields": fields}
	if form.Session != nil && form.Session.ToolCallId != nil && string(*form.Session.ToolCallId) != "" {
		payload["toolCallId"] = string(*form.Session.ToolCallId)
	}
	if schema.Title != nil && strings.TrimSpace(*schema.Title) != "" {
		payload["title"] = strings.TrimSpace(*schema.Title)
	}
	if schema.Description != nil && strings.TrimSpace(*schema.Description) != "" {
		payload["description"] = strings.TrimSpace(*schema.Description)
	}
	if autoResolutionMs > 0 {
		payload["autoResolutionMs"] = autoResolutionMs
	}

	actionName = firstQuestionTitle
	if actionName == "" && schema.Title != nil {
		actionName = strings.TrimSpace(*schema.Title)
	}
	if actionName == "" {
		actionName = strings.TrimSpace(form.Message)
	}
	if actionName == "" {
		actionName = "Agent 提问"
	}
	actionName = truncateRunes(actionName, 80)

	summary = firstQuestionTitle
	if questionCount > 1 && summary != "" {
		summary = fmt.Sprintf("%s（共 %d 题）", truncateRunes(summary, 60), questionCount)
	} else if summary == "" {
		summary = actionName
	}
	return payload, actionName, summary, autoResolutionMs
}

func resolveElicitationFieldOrder(schema acp.ElicitationSchema, wireOrder []string) []string {
	seen := make(map[string]bool, len(schema.Properties))
	out := make([]string, 0, len(schema.Properties))
	add := func(k string) {
		if _, ok := schema.Properties[k]; ok && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range wireOrder {
		add(k)
	}
	for _, k := range schema.Required {
		add(k)
	}
	rem := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		if !seen[k] {
			rem = append(rem, k)
		}
	}
	sort.Strings(rem)
	return append(out, rem...)
}

func serializeTitledOptions(opts []acp.EnumOption) []map[string]any {
	out := make([]map[string]any, 0, len(opts))
	for _, o := range opts {
		entry := map[string]any{"value": o.Const, "label": o.Title}
		if o.Description != nil && *o.Description != "" {
			entry["description"] = *o.Description
		}
		out = append(out, entry)
	}
	return out
}

func serializePlainOptions(vals []string) []map[string]any {
	out := make([]map[string]any, 0, len(vals))
	for _, v := range vals {
		out = append(out, map[string]any{"value": v, "label": v})
	}
	return out
}

func setOptString(dst map[string]any, k string, p *string) {
	if p != nil {
		dst[k] = *p
	}
}

func serializeElicitationField(name string, prop acp.ElicitationPropertySchema, required bool) map[string]any {
	f := map[string]any{"name": name, "required": required}
	var meta acp.Meta
	switch {
	case prop.String != nil:
		s := prop.String
		f["type"] = "string"
		setOptString(f, "title", s.Title)
		setOptString(f, "description", s.Description)
		setOptString(f, "default", s.Default)
		setOptString(f, "pattern", s.Pattern)
		if s.MinLength != nil {
			f["minLength"] = *s.MinLength
		}
		if s.MaxLength != nil {
			f["maxLength"] = *s.MaxLength
		}
		if s.Format != nil {
			f["format"] = string(*s.Format)
		}
		if len(s.OneOf) > 0 {
			f["options"] = serializeTitledOptions(s.OneOf)
		} else if len(s.Enum) > 0 {
			f["options"] = serializePlainOptions(s.Enum)
		}
		meta = s.Meta
	case prop.Array != nil:
		a := prop.Array
		f["type"] = "array"
		setOptString(f, "title", a.Title)
		setOptString(f, "description", a.Description)
		if len(a.Default) > 0 {
			f["default"] = a.Default
		}
		if a.MinItems != nil {
			f["minItems"] = *a.MinItems
		}
		if a.MaxItems != nil {
			f["maxItems"] = *a.MaxItems
		}
		if a.Items.Titled != nil && len(a.Items.Titled.AnyOf) > 0 {
			f["options"] = serializeTitledOptions(a.Items.Titled.AnyOf)
		} else if a.Items.String != nil && len(a.Items.String.Enum) > 0 {
			f["options"] = serializePlainOptions(a.Items.String.Enum)
		}
		meta = a.Meta
	case prop.Boolean != nil:
		b := prop.Boolean
		f["type"] = "boolean"
		setOptString(f, "title", b.Title)
		setOptString(f, "description", b.Description)
		if b.Default != nil {
			f["default"] = *b.Default
		}
		meta = b.Meta
	case prop.Integer != nil:
		n := prop.Integer
		f["type"] = "integer"
		setOptString(f, "title", n.Title)
		setOptString(f, "description", n.Description)
		if n.Default != nil {
			f["default"] = *n.Default
		}
		if n.Minimum != nil {
			f["minimum"] = *n.Minimum
		}
		if n.Maximum != nil {
			f["maximum"] = *n.Maximum
		}
		meta = n.Meta
	case prop.Number != nil:
		n := prop.Number
		f["type"] = "number"
		setOptString(f, "title", n.Title)
		setOptString(f, "description", n.Description)
		if n.Default != nil {
			f["default"] = *n.Default
		}
		if n.Minimum != nil {
			f["minimum"] = *n.Minimum
		}
		if n.Maximum != nil {
			f["maximum"] = *n.Maximum
		}
		meta = n.Meta
	default:
		return nil
	}
	if meta != nil {
		var cm map[string]any
		if err := meta.Get("codex", &cm); err == nil && len(cm) > 0 {
			f["codexMeta"] = cm
		}
	}
	return f
}

func buildACPElicitationResponse(schema acp.ElicitationSchema, dec protocol.ApprovalDecisionPayload) (acp.CreateElicitationResponse, protocol.ApprovalState) {
	action := protocol.ElicitationAction(dec.OptionID)
	var rawContent map[string]any
	if dec.Elicitation != nil {
		if dec.Elicitation.Action.IsValid() {
			action = dec.Elicitation.Action
		}
		rawContent = dec.Elicitation.Content
	}
	switch action {
	case protocol.ElicitationActionAccept:
		return acp.CreateElicitationResponse{
			Accept: &acp.CreateElicitationAccept{Action: "accept", Content: encodeElicitationContent(schema, rawContent)},
		}, protocol.ApprovalConsumedAllowed
	case protocol.ElicitationActionDecline:
		return acp.CreateElicitationResponse{
			Decline: &acp.CreateElicitationDecline{Action: "decline"},
		}, protocol.ApprovalConsumedRejected
	default:
		return cancelElicitationResponse(), protocol.ApprovalConsumedRejected
	}
}

func encodeElicitationContent(schema acp.ElicitationSchema, raw map[string]any) map[string]acp.ElicitationContentValue {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]acp.ElicitationContentValue, len(raw))
	for k, v := range raw {
		if v == nil {
			continue
		}
		if prop, ok := schema.Properties[k]; ok {
			if cv, ok := encodeContentValueForProperty(prop, v); ok {
				out[k] = cv
			}
			continue
		}
		if cv, ok := encodeContentValueUntyped(v); ok {
			out[k] = cv
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeContentValueForProperty(prop acp.ElicitationPropertySchema, v any) (acp.ElicitationContentValue, bool) {
	switch {
	case prop.String != nil:
		if s, ok := v.(string); ok {
			return acp.NewElicitationContentValueString(s), true
		}
		return acp.NewElicitationContentValueString(fmt.Sprint(v)), true
	case prop.Integer != nil:
		if f, ok := toFiniteFloat(v); ok {
			return acp.NewElicitationContentValueInteger(int64(math.Round(f))), true
		}
		return acp.ElicitationContentValue{}, false
	case prop.Number != nil:
		if f, ok := toFiniteFloat(v); ok {
			return acp.NewElicitationContentValueNumber(f), true
		}
		return acp.ElicitationContentValue{}, false
	case prop.Boolean != nil:
		switch val := v.(type) {
		case bool:
			return acp.NewElicitationContentValueBoolean(val), true
		case string:
			if b, err := strconv.ParseBool(strings.TrimSpace(val)); err == nil {
				return acp.NewElicitationContentValueBoolean(b), true
			}
		}
		return acp.ElicitationContentValue{}, false
	case prop.Array != nil:
		switch val := v.(type) {
		case []string:
			return acp.NewElicitationContentValueStringArray(val...), true
		case []any:
			strs := make([]string, 0, len(val))
			for _, item := range val {
				if item != nil {
					strs = append(strs, fmt.Sprint(item))
				}
			}
			return acp.NewElicitationContentValueStringArray(strs...), true
		case string:
			if strings.TrimSpace(val) != "" {
				return acp.NewElicitationContentValueStringArray(val), true
			}
			return acp.NewElicitationContentValueStringArray(), true
		}
		return acp.ElicitationContentValue{}, false
	default:
		return encodeContentValueUntyped(v)
	}
}

func toFiniteFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func encodeContentValueUntyped(v any) (acp.ElicitationContentValue, bool) {
	switch val := v.(type) {
	case string:
		return acp.NewElicitationContentValueString(val), true
	case bool:
		return acp.NewElicitationContentValueBoolean(val), true
	case int64:
		return acp.NewElicitationContentValueInteger(val), true
	case int:
		return acp.NewElicitationContentValueInteger(int64(val)), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return acp.ElicitationContentValue{}, false
		}
		if math.Trunc(val) == val && val >= math.MinInt64 && val <= math.MaxInt64 {
			return acp.NewElicitationContentValueInteger(int64(val)), true
		}
		return acp.NewElicitationContentValueNumber(val), true
	case []string:
		return acp.NewElicitationContentValueStringArray(val...), true
	case []any:
		strs := make([]string, 0, len(val))
		for _, item := range val {
			if item != nil {
				strs = append(strs, fmt.Sprint(item))
			}
		}
		return acp.NewElicitationContentValueStringArray(strs...), true
	default:
		return acp.ElicitationContentValue{}, false
	}
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
