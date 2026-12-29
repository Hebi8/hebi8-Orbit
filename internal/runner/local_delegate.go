package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/oklog/ulid/v2"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Strict caller-side DTOs for local Runner Socket /delegate/* endpoints.
// Deliberately omit parentTaskId / parentAttemptId / delegatedByAttemptId so DisallowUnknownFields
// rejects any caller attempt to inject or shadow authoritative session identity (including case variants).
type localDelegateSpawnInput struct {
	Title              string                   `json:"title,omitempty"`
	Goal               string                   `json:"goal"`
	Tags               []string                 `json:"tags,omitempty"`
	Role               string                   `json:"role,omitempty"`
	ProjectID          string                   `json:"projectId,omitempty"`
	MachineID          string                   `json:"machineId,omitempty"`
	PartID             string                   `json:"partId,omitempty"`
	LocationID         string                   `json:"locationId,omitempty"`
	UseWorktree        *bool                    `json:"useWorktree,omitempty"`
	RequiredCapability string                   `json:"requiredCapability,omitempty"`
	Adapter                protocol.Adapter         `json:"adapter,omitempty"`
	Config                 map[string]string        `json:"config,omitempty"`
	ExplicitFullPermission bool                     `json:"explicitFullPermission,omitempty"`
	NotifyParent           *bool                    `json:"notifyParent,omitempty"`
	SettlePolicy       string                   `json:"settlePolicy,omitempty"`
	BarrierGroup       string                   `json:"barrierGroup,omitempty"`
	AfterTaskID        string                   `json:"afterTaskId,omitempty"`
	ReviewGate         *protocol.ReviewGateSpec `json:"reviewGate,omitempty"`
	IdempotencyKey     string                   `json:"idempotencyKey,omitempty"`
}

type localDelegateListInput struct {
	IncludeArchived bool `json:"includeArchived,omitempty"`
	IncludeTargets  bool `json:"includeTargets,omitempty"`
}

type localDelegateSendInput struct {
	ChildTaskID    string                `json:"childTaskId"`
	Action         string                `json:"action,omitempty"`
	InputID        string                `json:"inputId,omitempty"`
	Message        string                `json:"message"`
	Mode           protocol.FollowupMode `json:"mode,omitempty"`
	IdempotencyKey string                `json:"idempotencyKey,omitempty"`
}

type localDelegateReadInput struct {
	ChildTaskID string `json:"childTaskId"`
	Limit       int    `json:"limit,omitempty"`
}

type localDelegateCancelInput struct {
	ChildTaskID string `json:"childTaskId"`
	Reason      string `json:"reason,omitempty"`
}

type hubDelegateSpawnPayload struct {
	ParentTaskID         string `json:"parentTaskId"`
	ParentAttemptID      string `json:"parentAttemptId"`
	ParentFullPermission *bool  `json:"parentFullPermission,omitempty"`
	protocol.CreateChildTaskRequest
}

type hubDelegateListPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	localDelegateListInput
}

type hubDelegateSendPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	localDelegateSendInput
}

type hubDelegateReadPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	localDelegateReadInput
}

type hubDelegateCancelPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	localDelegateCancelInput
}

type localDelegateBusSayInput struct {
	End            bool            `json:"end,omitempty"`
	To             string          `json:"to"`
	Body           string          `json:"body,omitempty"`
	Detail         *string         `json:"detail,omitempty"`
	EditOf         string          `json:"edit_of,omitempty"`
	Spoken         string          `json:"spoken,omitempty"`
	ReplyTo        string          `json:"reply_to,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Wake           bool            `json:"wake,omitempty"`
	ClaimCheck     map[string]any  `json:"claim_check,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
}

type hubDelegateBusSayPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	localDelegateBusSayInput
}

const (
	defaultDelegateHTTPTimeout = 30 * time.Second
	maxDelegateBusReadWaitMs   = 60000
)

func clampDelegateBusReadWaitMs(ms int) int {
	if ms <= 0 {
		return 0
	}
	if ms > maxDelegateBusReadWaitMs {
		return maxDelegateBusReadWaitMs
	}
	return ms
}

// SetHTTPClientForTest overrides the Runner's delegate HTTP client in unit tests.
func (r *Runner) SetHTTPClientForTest(cli *http.Client) {
	if cli != nil {
		r.httpClient = cli
	}
}

type localDelegateBusReadInput struct {
	DeferAck    bool                       `json:"defer_ack,omitempty"`
	Ack         []protocol.BusInputReceipt `json:"ack,omitempty"`
	Limit       int                        `json:"limit,omitempty"`
	IncludeRead bool                       `json:"include_read,omitempty"`
	MsgID       string                     `json:"msg_id,omitempty"`
	WaitMs      int                        `json:"wait_ms,omitempty"`
}

type hubDelegateBusReadPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	localDelegateBusReadInput
}

type localDelegateBusNewsInput struct {
	TopicID string `json:"topic_id,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Peek    bool   `json:"peek,omitempty"`
}

type hubDelegateBusNewsPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	localDelegateBusNewsInput
}

type localDelegateBusSubscribeInput struct {
	Action          string   `json:"action"`
	TopicID         string   `json:"topic_id,omitempty"`
	TopicKind       string   `json:"topic_kind,omitempty"`
	FeedURL         string   `json:"feed_url,omitempty"`
	Repo            string   `json:"repo,omitempty"`
	Events          []string `json:"events,omitempty"`
	PollIntervalSec int      `json:"poll_interval_sec,omitempty"`
	WakeMode        string   `json:"wake_mode,omitempty"`
	WakeFilter      string   `json:"wake_filter,omitempty"`
	Title           string   `json:"title,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	URL             string   `json:"url,omitempty"`
	Severity        string   `json:"severity,omitempty"`
	DedupKey        string   `json:"dedup_key,omitempty"`
}

type hubDelegateBusSubscribePayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	localDelegateBusSubscribeInput
}

type localDelegateBusScheduleInput struct {
	Action         string          `json:"action"`
	ScheduleID     string          `json:"schedule_id,omitempty"`
	TargetKind     string          `json:"target_kind,omitempty"`
	TargetID       string          `json:"target_id,omitempty"`
	RuleKind       string          `json:"rule_kind,omitempty"`
	DelaySec       *int            `json:"delay_sec,omitempty"`
	RunAt          string          `json:"run_at,omitempty"`
	IntervalSec    *int            `json:"interval_sec,omitempty"`
	CronExpr       string          `json:"cron_expr,omitempty"`
	Timezone       string          `json:"timezone,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Title          string          `json:"title,omitempty"`
	Body           string          `json:"body,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	MaxRuns        int             `json:"max_runs,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

type hubDelegateBusSchedulePayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	localDelegateBusScheduleInput
}

type localDelegateBusHookCheckInput struct {
	Peek   bool   `json:"peek,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	TaskID string `json:"taskId,omitempty"`
}

type localDelegateContextGoalInput struct {
	Action  protocol.GoalAction `json:"action"`
	GoalID  string              `json:"goalId,omitempty"`
	Title   string              `json:"title,omitempty"`
	InputID string              `json:"inputId,omitempty"`
	Propose bool                `json:"propose,omitempty"`
	CWD     string              `json:"cwd,omitempty"`
	TaskID  string              `json:"taskId,omitempty"`
}

type localDelegateWhoamiInput struct {
	CWD    string `json:"cwd,omitempty"`
	TaskID string `json:"task_id,omitempty"`
}

// LocalWhoamiResponse is returned by POST /delegate/whoami on ORBIT_RUNNER_SOCK.
type LocalWhoamiResponse struct {
	Matched   bool   `json:"matched"`
	TaskID    string `json:"task_id,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
}

type hubDelegateBusHookCheckPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Peek            bool   `json:"peek,omitempty"`
}

func decodeStrictLocalDelegateJSON(rawBody []byte, dst any) error {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil
	}
	// Reject duplicate keys at the top-level JSON object before strict typed decoding.
	if err := rejectDuplicateTopLevelJSONKeys(trimmed); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func rejectDuplicateTopLevelJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("request body must be a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := kTok.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		lower := strings.ToLower(key)
		if seen[lower] {
			return fmt.Errorf("duplicate or conflicting JSON field %q", key)
		}
		seen[lower] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

// HandleLocalDelegate validates the per-session delegate token and live session/attempt state
// on ORBIT_RUNNER_SOCK, enforces plan/read-only write guards, strictly decodes caller fields,
// and forwards a freshly constructed typed payload with authoritative parentTaskId/parentAttemptId to Hub.
func (r *Runner) HandleLocalDelegate(ctx context.Context, action, delegateToken string, rawBody []byte) (int, []byte, error) {
	// Read-only worktree/attempt identity resolution always matches active attempts by CWD/task_id
	// without mutating attempt state or requiring X-Orbit-Delegate-Token.
	if action == "whoami" {
		return r.handleTokenlessWhoami(rawBody)
	}
	delegateToken = strings.TrimSpace(delegateToken)
	if delegateToken == "" {
		// Allow tokenless calls from agent shell subprocesses that inherit ORBIT_RUNNER_SOCK
		// without MCP-scoped ORBIT_DELEGATE_TOKEN.
		switch action {
		case "bus-hook-check":
			return r.handleTokenlessBusHookCheck(ctx, rawBody)
		case "context-goal":
			return r.handleTokenlessContextGoal(ctx, rawBody)
		}
		return http.StatusUnauthorized, nil, errors.New("missing X-Orbit-Delegate-Token")
	}
	r.mu.Lock()
	entry, ok := r.delegateTokens[delegateToken]
	var snap delegateTokenEntry
	var slot *sessionSlot
	var att *attemptContext
	if ok && entry != nil {
		snap = *entry
		slot = r.sessions[snap.WBSessionID]
		att = r.attempts[snap.AttemptID]
	}
	r.mu.Unlock()
	if !ok || snap.TaskID == "" || snap.AttemptID == "" || slot == nil || att == nil {
		return http.StatusUnauthorized, nil, errors.New("invalid or expired delegate token")
	}

	slot.mu.Lock()
	slotLive := slot.runtimeState != protocol.SessionDead &&
		slot.runtimeState != protocol.SessionIdleClosed &&
		slot.orbitMCPAttached &&
		slot.delegateToken == delegateToken
	slotMode := slot.appliedMode
	slot.mu.Unlock()
	if !slotLive {
		return http.StatusUnauthorized, nil, errors.New("session is closed or dead")
	}

	att.mu.Lock()
	attActive := !att.finalized && slices.Contains(protocol.ActiveAttemptStates, att.state)
	if attActive {
		att.receivedOutputFrame = true
	}
	attMode := att.appliedMode
	attExplicitFull := att.dispatch.ExplicitFullPermission
	desiredMode := att.dispatch.DesiredConfig["mode"]
	attLeaseToken := att.dispatch.LeaseToken
	att.mu.Unlock()
	if !attActive {
		return http.StatusUnauthorized, nil, errors.New("session has no active attempt")
	}
	if r.checkAndMarkLeaseLost(att) {
		return http.StatusConflict, nil, errors.New("attempt lease expired")
	}

	// Independently enforce read-only/plan session mode at the Socket execution boundary for write actions.
	appliedMode := attMode
	if appliedMode == "" {
		appliedMode = slotMode
	}
	effectiveMode := appliedMode
	if effectiveMode == "" {
		effectiveMode = desiredMode
	}
	parentFullPerm := attExplicitFull && protocol.IsFullBypassMode(appliedMode)
	if (action == "spawn" || action == "cancel") && isReadOnlySessionMode(effectiveMode) {
		return http.StatusForbidden, nil, fmt.Errorf("delegate action %q is forbidden in %s mode", action, effectiveMode)
	}

	if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return http.StatusServiceUnavailable, nil, errors.New("hub HTTP URL is not configured on runner")
	}

	var (
		upstreamPayload  any
		delegateIdempKey string
		noAutoRetry      bool
		busReadWaitMs    int
		isBusSayToUser   bool
		busSayUserBody   string
		busSayUserIdem   string
		isSpoolable      bool
		spoolID          string
		spoolTarget      string
		spoolRowKey      string
		spoolPayloadKey  string
	)
	switch action {
	case "spawn":
		var in localDelegateSpawnInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate spawn JSON: %w", err)
		}
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if idemKey == "" {
			idemKey = "dlg_spawn_" + ulid.Make().String()
		}
		delegateIdempKey = idemKey
		upstreamPayload = hubDelegateSpawnPayload{
			ParentTaskID:         snap.TaskID,
			ParentAttemptID:      snap.AttemptID,
			ParentFullPermission: &parentFullPerm,
			CreateChildTaskRequest: protocol.CreateChildTaskRequest{
				Title:                  in.Title,
				Goal:                   in.Goal,
				Tags:                   in.Tags,
				Role:                   in.Role,
				DelegatedByAttemptID:   snap.AttemptID,
				ProjectID:              in.ProjectID,
				MachineID:              in.MachineID,
				PartID:                 in.PartID,
				LocationID:             in.LocationID,
				UseWorktree:            in.UseWorktree,
				RequiredCapability:     in.RequiredCapability,
				Adapter:                in.Adapter,
				Config:                 in.Config,
				ExplicitFullPermission: false,
				NotifyParent:           in.NotifyParent,
				SettlePolicy:           in.SettlePolicy,
				BarrierGroup:           in.BarrierGroup,
				AfterTaskID:            in.AfterTaskID,
				ReviewGate:             in.ReviewGate,
				IdempotencyKey:         idemKey,
			},
		}
	case "list":
		var in localDelegateListInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate list JSON: %w", err)
		}
		upstreamPayload = hubDelegateListPayload{
			ParentTaskID:           snap.TaskID,
			ParentAttemptID:        snap.AttemptID,
			localDelegateListInput: in,
		}
	case "send":
		var in localDelegateSendInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate send JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if subAct == "" {
			subAct = "send"
		}
		if isReadOnlySessionMode(effectiveMode) && subAct != "list_queue" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, subAct, effectiveMode)
		}
		sendIdem := strings.TrimSpace(in.IdempotencyKey)
		if subAct == "send" {
			if sendIdem == "" {
				sendIdem = "dlg_send_" + ulid.Make().String()
			}
			delegateIdempKey = sendIdem
		} else if subAct == "withdraw" || subAct == "replace" {
			// Single-attempt delivery: avoid blind automatic retries overwriting concurrent edits
			// if the original HTTP response was dropped after Hub committed.
			noAutoRetry = true
		}
		in.IdempotencyKey = sendIdem
		upstreamPayload = hubDelegateSendPayload{
			ParentTaskID:           snap.TaskID,
			ParentAttemptID:        snap.AttemptID,
			localDelegateSendInput: in,
		}
	case "read":
		var in localDelegateReadInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate read JSON: %w", err)
		}
		upstreamPayload = hubDelegateReadPayload{
			ParentTaskID:           snap.TaskID,
			ParentAttemptID:        snap.AttemptID,
			localDelegateReadInput: in,
		}
	case "cancel":
		var in localDelegateCancelInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate cancel JSON: %w", err)
		}
		upstreamPayload = hubDelegateCancelPayload{
			ParentTaskID:             snap.TaskID,
			ParentAttemptID:          snap.AttemptID,
			localDelegateCancelInput: in,
		}
	case "bus-say":
		var in localDelegateBusSayInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-say JSON: %w", err)
		}
		normalizedTo, isReservedTarget := protocol.CanonicalBusSayReservedTarget(in.To)
		if isReadOnlySessionMode(effectiveMode) && !isReservedTarget {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q to %q is forbidden in %s mode", action, normalizedTo, effectiveMode)
		}
		trimmedEditOf := strings.TrimSpace(in.EditOf)
		trimmedDetail := ""
		if in.Detail != nil {
			trimmedDetail = strings.TrimSpace(*in.Detail)
		}
		if in.End && normalizedTo != "user" {
			return http.StatusBadRequest, nil, errors.New("end requires to=user")
		}
		if trimmedEditOf != "" && normalizedTo != "user" {
			return http.StatusBadRequest, nil, errors.New("edit_of requires to=user")
		}
		if trimmedDetail != "" && normalizedTo != "user" {
			return http.StatusBadRequest, nil, errors.New("detail requires to=user")
		}
		trimmedBody := strings.TrimSpace(in.Body)
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if normalizedTo == "user" {
			hasUserContent := trimmedBody != "" || trimmedDetail != ""
			if idemKey == "" && hasUserContent {
				idemKey = "bussay:" + ulid.Make().String()
			}
			if trimmedEditOf == "" {
				isBusSayToUser = hasUserContent
				busSayUserBody = trimmedBody
				busSayUserIdem = idemKey
			} else {
				// Edits must be validated by Hub against the target event; never blindly enqueue
				// into offline local outbox without Hub validation.
				delegateIdempKey = idemKey
			}
		} else if normalizedTo != "" && trimmedBody != "" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if idemKey == "" {
				idemKey = "spool:" + spoolID
			}
			spoolPayloadKey = idemKey
			spoolTarget = normalizeBusSpoolMailboxTarget(normalizedTo)
			spoolRowKey = buildBusSpoolDedupKey("bus-say", spoolTarget, snap.TaskID, idemKey)
		}
		in.To = normalizedTo
		if in.Detail != nil {
			if trimmedDetail != "" || (trimmedEditOf != "" && normalizedTo == "user") {
				d := trimmedDetail
				in.Detail = &d
			} else {
				in.Detail = nil
			}
		}
		in.EditOf = trimmedEditOf
		if normalizedTo == "user" {
			in.Spoken = strings.TrimSpace(in.Spoken)
		} else {
			in.Spoken = ""
		}
		in.IdempotencyKey = idemKey
		upstreamPayload = hubDelegateBusSayPayload{
			CallerTaskID:             snap.TaskID,
			CallerAttemptID:          snap.AttemptID,
			localDelegateBusSayInput: in,
		}
	case "bus-read":
		var in localDelegateBusReadInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-read JSON: %w", err)
		}
		if in.Ack != nil && (len(in.Ack) == 0 || len(in.Ack) > 100) {
			return http.StatusBadRequest, nil, errors.New("invalid input receipt count")
		}
		in.WaitMs = clampDelegateBusReadWaitMs(in.WaitMs)
		if len(in.Ack) > 0 {
			in.WaitMs = 0
		}
		busReadWaitMs = in.WaitMs
		noAutoRetry = len(in.Ack) == 0
		in.MsgID = strings.TrimSpace(in.MsgID)
		upstreamPayload = hubDelegateBusReadPayload{
			CallerTaskID:              snap.TaskID,
			CallerAttemptID:           snap.AttemptID,
			localDelegateBusReadInput: in,
		}
	case "bus-news":
		var in localDelegateBusNewsInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-news JSON: %w", err)
		}
		if !in.Peek {
			noAutoRetry = true
		}
		upstreamPayload = hubDelegateBusNewsPayload{
			CallerTaskID:              snap.TaskID,
			CallerAttemptID:           snap.AttemptID,
			localDelegateBusNewsInput: in,
		}
	case "bus-subscribe":
		var in localDelegateBusSubscribeInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-subscribe JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if isReadOnlySessionMode(effectiveMode) && subAct != "list" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, in.Action, effectiveMode)
		}
		dedupKey := strings.TrimSpace(in.DedupKey)
		if subAct != "" && subAct != "list" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if subAct == "post_topic" {
				if dedupKey == "" {
					dedupKey = "spool:" + spoolID
				}
				spoolPayloadKey = dedupKey
				spoolTarget = strings.TrimSpace(in.TopicID)
				spoolRowKey = buildBusSpoolDedupKey("bus-subscribe:post_topic", spoolTarget, snap.TaskID, dedupKey)
			} else {
				spoolPayloadKey = "spool:" + spoolID
				spoolTarget = strings.TrimSpace(in.TopicID)
				if spoolTarget == "" {
					spoolTarget = strings.TrimSpace(in.FeedURL)
				}
				if spoolTarget == "" {
					spoolTarget = strings.TrimSpace(in.Repo)
				}
				spoolRowKey = buildBusSpoolDedupKey("bus-subscribe:"+subAct, spoolTarget, snap.TaskID, spoolID)
			}
		}
		in.DedupKey = dedupKey
		upstreamPayload = hubDelegateBusSubscribePayload{
			CallerTaskID:                   snap.TaskID,
			CallerAttemptID:                snap.AttemptID,
			localDelegateBusSubscribeInput: in,
		}
	case "bus-schedule":
		var in localDelegateBusScheduleInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-schedule JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if isReadOnlySessionMode(effectiveMode) && subAct != "list" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, in.Action, effectiveMode)
		}
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if subAct == "create" || subAct == "cancel" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if subAct == "create" {
				if idemKey == "" {
					idemKey = "spool:" + spoolID
				}
				spoolPayloadKey = idemKey
				tk := strings.TrimSpace(in.TargetKind)
				if tk == "" {
					tk = "direct"
				}
				tid := strings.TrimSpace(in.TargetID)
				if tk == "direct" {
					if tid == "" {
						tid = "task:" + snap.TaskID
					} else {
						tid = normalizeBusSpoolMailboxTarget(tid)
					}
				}
				spoolTarget = tk + ":" + tid
				spoolRowKey = buildBusSpoolDedupKey("bus-schedule:create", spoolTarget, snap.TaskID, idemKey)
			} else {
				spoolPayloadKey = "spool:" + spoolID
				sid := strings.TrimSpace(in.ScheduleID)
				spoolTarget = sid
				keyPart := sid
				if keyPart == "" {
					keyPart = spoolID
				}
				spoolRowKey = buildBusSpoolDedupKey("bus-schedule:cancel", spoolTarget, snap.TaskID, keyPart)
			}
		}
		in.IdempotencyKey = idemKey
		upstreamPayload = hubDelegateBusSchedulePayload{
			CallerTaskID:                  snap.TaskID,
			CallerAttemptID:               snap.AttemptID,
			localDelegateBusScheduleInput: in,
		}
	case "bus-hook-check":
		var in localDelegateBusHookCheckInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-hook-check JSON: %w", err)
		}
		upstreamPayload = hubDelegateBusHookCheckPayload{
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			Peek:            in.Peek,
		}
	case "context-goal":
		var in localDelegateContextGoalInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate context-goal JSON: %w", err)
		}
		if reqTaskID := strings.TrimSpace(in.TaskID); reqTaskID != "" && reqTaskID != snap.TaskID {
			return http.StatusForbidden, nil, fmt.Errorf("cannot modify goal trail of another task (%s != %s)", reqTaskID, snap.TaskID)
		}
		noAutoRetry = true
		upstreamPayload = map[string]any{
			"taskId":    snap.TaskID,
			"attemptId": snap.AttemptID,
			"goal": protocol.UpdateTaskGoalRequest{
				Action:  in.Action,
				GoalID:  in.GoalID,
				Title:   in.Title,
				InputID: in.InputID,
				Propose: in.Propose,
			},
		}
	default:
		return http.StatusNotFound, nil, fmt.Errorf("unknown delegate action %q", action)
	}

	forwarded, err := json.Marshal(upstreamPayload)
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}

	// Category 0: bus-hook-check must remain strict fail-open without multi-second retries.
	if action == "bus-hook-check" {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, "", 0)
		if postErr != nil {
			return http.StatusBadGateway, nil, fmt.Errorf("forward delegate %s to hub: %w", action, postErr)
		}
		return status, respBytes, nil
	}

	// Category A: bus-say(to="user") falls back to the attempt's local SQLite outbox with
	// a deterministic evt_bussay_* ID so Hub reconnect ingestion deduplicates cleanly.
	if isBusSayToUser {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, "", 0)
		if !isTransientDelegateHubFailure(status, postErr) {
			return status, respBytes, nil
		}
		if r.outbox != nil {
			sum := sha256.Sum256([]byte(snap.TaskID + "\x00" + snap.AttemptID + "\x00" + busSayUserIdem))
			eventID := "evt_bussay_" + hex.EncodeToString(sum[:12])
			say := upstreamPayload.(hubDelegateBusSayPayload)
			sayDetail := ""
			if say.Detail != nil {
				sayDetail = *say.Detail
			}
			if _, _, oErr := r.outbox.EnqueueIdempotent(
				context.Background(),
				snap.AttemptID,
				attLeaseToken,
				eventID,
				protocol.OutboxFrameEvents,
				map[string]any{
					"eventId":    eventID,
					"kind":       string(protocol.EventACPMessageBatch),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agent:" + r.cfg.MachineID,
					"payload":    protocol.SayPayloadWithDetail(busSayUserBody, sayDetail, say.ReplyTo, say.End, say.Spoken),
				},
			); oErr == nil {
				r.wakeOutboxPump()
				body, _ := json.Marshal(map[string]any{
					"delivered":           "user",
					"queued_local_outbox": true,
					"event_id":            eventID,
					"idempotency_key":     busSayUserIdem,
				})
				return http.StatusOK, body, nil
			}
		}
		return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
	}

	// Category B: Idempotent outbound bus writes (bus-say non-user, bus-schedule create/cancel,
	// bus-subscribe write actions) do a quick retry and then persist into local bus_spool.
	if isSpoolable {
		backoffs := r.effectiveBusSpoolRetryBackoffs()
		var (
			status    int
			respBytes []byte
			postErr   error
		)
		for attempt := 0; ; attempt++ {
			status, respBytes, postErr = r.postHubDelegate(ctx, action, forwarded, false, "", 0)
			if !isTransientDelegateHubFailure(status, postErr) {
				return status, respBytes, nil
			}
			if attempt >= len(backoffs) {
				break
			}
			if !sleepWithContext(ctx, backoffs[attempt]) {
				break
			}
		}
		if r.outbox != nil {
			stored, sErr := r.outbox.EnqueueBusSpool(context.Background(), BusSpoolItem{
				SpoolID:        spoolID,
				Action:         action,
				Target:         spoolTarget,
				TaskID:         snap.TaskID,
				AttemptID:      snap.AttemptID,
				IdempotencyKey: spoolRowKey,
				PayloadJSON:    string(forwarded),
			})
			if sErr == nil {
				r.wakeBusSpoolDrain()
				body, _ := json.Marshal(map[string]any{
					"queued_local_spool": true,
					"spool_id":           stored.SpoolID,
					"idempotency_key":    spoolPayloadKey,
				})
				return http.StatusOK, body, nil
			}
		}
		return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
	}

	// Stateful-consuming reads (bus-read, bus-news with peek=false) MUST NOT be auto-retried
	// after dispatch because the first request may have already marked messages read or advanced cursors.
	if noAutoRetry {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, delegateIdempKey, busReadWaitMs)
		if isTransientDelegateHubFailure(status, postErr) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
		return status, respBytes, nil
	}

	// Category C: Side-effect-free reads and idempotent/keyed ops (list, read,
	// send(list_queue/withdraw/replace/keyed send), spawn, cancel, bus-news(peek=true))
	// retry up to 3 times with short backoff (~2.1s total) and then return 503 ERR_HUB_UNREACHABLE.
	backoffs := r.effectiveDelegateRetryBackoffs()
	for attempt := 0; ; attempt++ {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, delegateIdempKey, 0)
		if !isTransientDelegateHubFailure(status, postErr) {
			return status, respBytes, nil
		}
		if attempt >= len(backoffs) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
		if !sleepWithContext(ctx, backoffs[attempt]) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
	}
}

func normalizeBusSpoolMailboxTarget(raw string) string {
	t := strings.TrimSpace(raw)
	if strings.HasPrefix(t, "tsk_") {
		return "task:" + t
	}
	return t
}

func buildBusSpoolDedupKey(action, target, taskID, callerKey string) string {
	raw, _ := json.Marshal([]string{
		strings.TrimSpace(action),
		strings.TrimSpace(target),
		strings.TrimSpace(taskID),
		strings.TrimSpace(callerKey),
	})
	return string(raw)
}

func (r *Runner) postHubDelegate(ctx context.Context, action string, forwarded []byte, isSpoolReplay bool, idempotencyKey string, waitMs int) (int, []byte, error) {
	baseURL := strings.TrimRight(r.currentHubHTTPURL(), "/")
	if baseURL == "" {
		return http.StatusServiceUnavailable, nil, errors.New("hub HTTP URL is not configured on runner")
	}
	client := r.httpClient
	reqCtx := ctx
	var cancel context.CancelFunc
	if waitMs > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, defaultDelegateHTTPTimeout+time.Duration(waitMs)*time.Millisecond)
		defer cancel()
		var transport http.RoundTripper
		if client != nil {
			transport = client.Transport
		}
		client = &http.Client{Transport: transport}
	}
	targetURL := baseURL + "/api/runner/delegate/" + action
	switch action {
	case "bg-complete":
		targetURL = baseURL + "/api/runner/bg/complete"
	case "bg-ack":
		targetURL = baseURL + "/api/runner/bg/ack"
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(forwarded))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if isSpoolReplay {
		req.Header.Set("X-Orbit-Spool-Replay", "1")
	}
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, respBytes, nil
}

func isTransientDelegateHubFailure(status int, err error) bool {
	if err != nil {
		return true
	}
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func hubUnreachableJSON() []byte {
	return []byte(`{"code":"ERR_HUB_UNREACHABLE","hub_unreachable":true,"retryable":true,"error":"hub temporarily unreachable; wait for hub reconnection"}`)
}

func (r *Runner) effectiveDelegateRetryBackoffs() []time.Duration {
	if r.delegateRetryBackoffs != nil {
		return r.delegateRetryBackoffs
	}
	return []time.Duration{300 * time.Millisecond, 600 * time.Millisecond, 1200 * time.Millisecond}
}

func (r *Runner) effectiveBusSpoolRetryBackoffs() []time.Duration {
	if r.busSpoolRetryBackoffs != nil {
		return r.busSpoolRetryBackoffs
	}
	return []time.Duration{150 * time.Millisecond}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Runner) wakeBusSpoolDrain() {
	if r.busSpoolWakeCh == nil {
		return
	}
	select {
	case r.busSpoolWakeCh <- struct{}{}:
	default:
	}
}

// DrainBusSpoolOnce replays spooled outbound bus writes to Hub in strict FIFO order.
// 2xx deletes the row; deterministic 4xx (except 408/429) logs and deletes the row so
// permanently invalid/deleted/archived targets never block FIFO; transient network/5xx/408/429
// records the attempt error and stops the pass for subsequent retry.
func (r *Runner) DrainBusSpoolOnce(ctx context.Context) error {
	if r.outbox == nil || strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.busSpoolMu.Lock()
	defer r.busSpoolMu.Unlock()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		items, err := r.outbox.ListBusSpool(ctx, 100)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		for _, item := range items {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			status, respBytes, postErr := r.postHubDelegate(callCtx, item.Action, []byte(item.PayloadJSON), true, "", 0)
			cancel()

			if postErr != nil {
				_ = r.outbox.RecordBusSpoolAttemptError(ctx, item.SpoolID, postErr.Error())
				return postErr
			}
			if status >= 200 && status < 300 {
				if err := r.outbox.DeleteBusSpool(ctx, item.SpoolID); err != nil {
					return err
				}
				continue
			}
			if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
				msg := strings.TrimSpace(string(respBytes))
				if msg == "" {
					msg = fmt.Sprintf("http %d", status)
				}
				_ = r.outbox.RecordBusSpoolAttemptError(ctx, item.SpoolID, fmt.Sprintf("http %d: %s", status, msg))
				return fmt.Errorf("hub transient status %d", status)
			}
			// Deterministic 4xx (e.g. 400/403/404/409): drop so a permanently invalid or archived target never blocks FIFO.
			log.Printf("runner bus_spool: dropping deterministic http %d for spool_id=%s action=%s task=%s: %s",
				status, item.SpoolID, item.Action, item.TaskID, strings.TrimSpace(string(respBytes)))
			if err := r.outbox.DeleteBusSpool(ctx, item.SpoolID); err != nil {
				return err
			}
		}
		if len(items) < 100 {
			return nil
		}
	}
}

// handleTokenlessBusHookCheck serves read-only PostToolUse unread probes spawned inside
// agent subprocesses that inherit ORBIT_RUNNER_SOCK but not MCP-scoped ORBIT_DELEGATE_TOKEN.
// Matches a unique active attempt by worktree CWD (longest prefix, rejecting ambiguity) or taskId.
// Fails open with empty should_remind=false when no unique active attempt matches.
func (r *Runner) handleTokenlessBusHookCheck(ctx context.Context, rawBody []byte) (int, []byte, error) {
	var in localDelegateBusHookCheckInput
	if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-hook-check JSON: %w", err)
	}
	emptyResp := []byte(`{"should_remind":false,"unread_count":0}`)

	if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return http.StatusOK, emptyResp, nil
	}
	taskID, attemptID, _, ok := r.findUniqueActiveAttempt(in.CWD, in.TaskID)
	if !ok {
		return http.StatusOK, emptyResp, nil
	}
	forwarded, err := json.Marshal(hubDelegateBusHookCheckPayload{
		CallerTaskID:    taskID,
		CallerAttemptID: attemptID,
		Peek:            in.Peek,
	})
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	targetURL := strings.TrimRight(r.currentHubHTTPURL(), "/") + "/api/runner/delegate/bus-hook-check"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(forwarded))
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("forward tokenless bus-hook-check to hub: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("read hub bus-hook-check response: %w", err)
	}
	return resp.StatusCode, respBytes, nil
}

// handleTokenlessContextGoal serves `h8o context goal` invocations from agent shell
// subprocesses that inherit ORBIT_RUNNER_SOCK without MCP-scoped ORBIT_DELEGATE_TOKEN.
// Identity is resolved strictly by unique worktree CWD (fail-closed) and cross-task writes
// are rejected before forwarding to Hub /api/runner/delegate/context-goal.
func (r *Runner) handleTokenlessContextGoal(ctx context.Context, rawBody []byte) (int, []byte, error) {
	var in localDelegateContextGoalInput
	if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate context-goal JSON: %w", err)
	}
	if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return http.StatusServiceUnavailable, nil, errors.New("hub HTTP URL is not configured on runner")
	}
	att, taskID, attemptID, ok := r.findUniqueActiveAttemptByCWD(in.CWD)
	if !ok {
		return http.StatusForbidden, nil, errors.New("could not uniquely identify active session from working directory")
	}
	if reqTaskID := strings.TrimSpace(in.TaskID); reqTaskID != "" && reqTaskID != taskID {
		return http.StatusForbidden, nil, fmt.Errorf("cannot modify goal trail of another task (%s != %s)", reqTaskID, taskID)
	}
	att.mu.Lock()
	attActive := !att.finalized && slices.Contains(protocol.ActiveAttemptStates, att.state)
	if attActive {
		att.receivedOutputFrame = true
	}
	att.mu.Unlock()
	if !attActive {
		return http.StatusUnauthorized, nil, errors.New("session has no active attempt")
	}
	if r.checkAndMarkLeaseLost(att) {
		return http.StatusConflict, nil, errors.New("attempt lease expired")
	}
	forwarded, err := json.Marshal(map[string]any{
		"taskId":    taskID,
		"attemptId": attemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action:  in.Action,
			GoalID:  in.GoalID,
			Title:   in.Title,
			InputID: in.InputID,
			Propose: in.Propose,
		},
	})
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	status, respBytes, postErr := r.postHubDelegate(ctx, "context-goal", forwarded, false, "", 0)
	if isTransientDelegateHubFailure(status, postErr) {
		return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
	}
	return status, respBytes, nil
}

// handleTokenlessWhoami serves read-only worktree/attempt identity resolution for hooks and CLI
// commands running inside an Orbit worktree without X-Orbit-Delegate-Token.
func (r *Runner) handleTokenlessWhoami(rawBody []byte) (int, []byte, error) {
	var in localDelegateWhoamiInput
	if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate whoami JSON: %w", err)
	}
	taskID, attemptID, projectID, ok := r.findUniqueActiveAttempt(in.CWD, in.TaskID)
	resp := LocalWhoamiResponse{Matched: ok}
	if ok {
		resp.TaskID = taskID
		resp.AttemptID = attemptID
		resp.ProjectID = projectID
	}
	body, err := json.Marshal(resp)
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	return http.StatusOK, body, nil
}

type activeAttemptMatch struct {
	att       *attemptContext
	taskID    string
	attemptID string
	projectID string
	wt        string
}

func (r *Runner) snapshotActiveAttempts() []activeAttemptMatch {
	r.mu.Lock()
	defer r.mu.Unlock()
	var active []activeAttemptMatch
	for _, a := range r.attempts {
		a.mu.Lock()
		isActive := !a.finalized && slices.Contains(protocol.ActiveAttemptStates, a.state)
		wt := a.worktreePath
		tid := a.dispatch.TaskID
		aid := a.dispatch.AttemptID
		pid := a.dispatch.ProjectID
		a.mu.Unlock()
		if !isActive || tid == "" || aid == "" {
			continue
		}
		active = append(active, activeAttemptMatch{att: a, taskID: tid, attemptID: aid, projectID: pid, wt: wt})
	}
	return active
}

func matchActiveAttemptByCWD(active []activeAttemptMatch, rawCWD string) (*activeAttemptMatch, bool) {
	cwd := strings.TrimSpace(rawCWD)
	if cwd == "" {
		return nil, false
	}
	if realCWD, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = realCWD
	}
	cwd = filepath.Clean(cwd)

	var best *activeAttemptMatch
	bestLen := -1
	ambiguous := false
	for i := range active {
		wt := strings.TrimSpace(active[i].wt)
		if wt == "" {
			continue
		}
		if realWT, err := filepath.EvalSymlinks(wt); err == nil {
			wt = realWT
		}
		wt = filepath.Clean(wt)
		if cwd == wt || strings.HasPrefix(cwd, wt+string(filepath.Separator)) {
			if len(wt) > bestLen {
				best = &active[i]
				bestLen = len(wt)
				ambiguous = false
			} else if len(wt) == bestLen {
				ambiguous = true
			}
		}
	}
	if best == nil || ambiguous {
		return nil, false
	}
	return best, true
}

func (r *Runner) findUniqueActiveAttemptByCWD(rawCWD string) (*attemptContext, string, string, bool) {
	active := r.snapshotActiveAttempts()
	if len(active) == 0 {
		return nil, "", "", false
	}
	best, ok := matchActiveAttemptByCWD(active, rawCWD)
	if !ok {
		return nil, "", "", false
	}
	return best.att, best.taskID, best.attemptID, true
}

func (r *Runner) findUniqueActiveAttempt(rawCWD, rawTaskID string) (taskID, attemptID, projectID string, ok bool) {
	active := r.snapshotActiveAttempts()
	if len(active) == 0 {
		return "", "", "", false
	}

	reqTaskID := strings.TrimSpace(rawTaskID)
	if reqTaskID != "" {
		var matched *activeAttemptMatch
		for i := range active {
			if active[i].taskID == reqTaskID {
				if matched != nil {
					return "", "", "", false // ambiguous
				}
				matched = &active[i]
			}
		}
		if matched != nil {
			return matched.taskID, matched.attemptID, matched.projectID, true
		}
	}

	best, ok := matchActiveAttemptByCWD(active, rawCWD)
	if !ok {
		return "", "", "", false
	}
	return best.taskID, best.attemptID, best.projectID, true
}
