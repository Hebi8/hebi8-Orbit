package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

const (
	sessionRolloverConfigSettingKey = "session_rollover_config"
	rolloverMaxSpineEntries         = 12

	RolloverPhaseNone     = ""
	RolloverPhaseSealing  = "sealing"
	RolloverPhaseRenewing = "renewing"
)

// RolloverConfigPatch supports atomic partial updates to the global SessionRolloverConfig
// inside a single BEGIN IMMEDIATE transaction (preventing concurrent PUT lost updates).
type RolloverConfigPatch struct {
	Enabled        *bool    `json:"enabled"`
	MinTokens      *int     `json:"minTokens"`
	MaxTokens      *int     `json:"maxTokens"`
	WindowRatio    *float64 `json:"windowRatio"`
	MaxWindowRatio *float64 `json:"maxWindowRatio"`
	MinDeltaTokens *int     `json:"minDeltaTokens"`
}

// SessionRolloverStateCard captures structured continuity facts carried across linear session generations.
type SessionRolloverStateCard struct {
	GoalAndPlan          string   `json:"goalAndPlan"`
	LockedInvariants     []string `json:"lockedInvariants"`
	DecisionsAndDeadEnds []string `json:"decisionsAndDeadEnds"`
	WorkspaceFacts       string   `json:"workspaceFacts"`
	OpenAndNext          string   `json:"openAndNext"`
}

// SessionRolloverSpineItem records a compact one-line milestone for one sealed generation node.
type SessionRolloverSpineItem struct {
	Gen            int      `json:"gen"`
	NodeID         string   `json:"nodeId"`
	Window         string   `json:"window"`
	TurnCount      int      `json:"turnCount"`
	OneLiner       string   `json:"oneLiner"`
	Title          string   `json:"title,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	CoveredFromSeq int64    `json:"coveredFromSeq,omitempty"`
	CoveredToSeq   int64    `json:"coveredToSeq,omitempty"`
	CoveredFromMs  int64    `json:"coveredFromMs,omitempty"`
	CoveredToMs    int64    `json:"coveredToMs,omitempty"`
}

// TaskRolloverPendingSwitch stores a staged handoff prepared by :seal for Form B lazy :renew.
type TaskRolloverPendingSwitch struct {
	RunID              string                          `json:"runId"`
	Trigger            protocol.SessionRolloverTrigger `json:"trigger"`
	TargetGeneration   int                             `json:"targetGeneration"`
	TargetNodeID       string                          `json:"targetNodeId"`
	HandoffPrompt      string                          `json:"handoffPrompt"`
	FallbackHeader     string                          `json:"fallbackHeader,omitempty"`
	UsedBefore         int64                           `json:"usedBefore,omitempty"`
	SealMode           string                          `json:"sealMode,omitempty"` // "warm" | "cold"
	UserHint           string                          `json:"userHint,omitempty"`
	SealedThroughAttNo int                             `json:"sealedThroughAttNo,omitempty"`
	CoveredFromSeq     int64                           `json:"coveredFromSeq,omitempty"`
	CoveredToSeq       int64                           `json:"coveredToSeq,omitempty"`
	CoveredFromMs      int64                           `json:"coveredFromMs,omitempty"`
	CoveredToMs        int64                           `json:"coveredToMs,omitempty"`
	CandidateStateCard *SessionRolloverStateCard       `json:"candidateStateCard,omitempty"`
	CandidateSpineItem *SessionRolloverSpineItem       `json:"candidateSpineItem,omitempty"`
	CreatedAt          int64                           `json:"createdAt"`
}

// RolloverPendingSettlement atomically records the exact terminal outcome of an internal
// rollover attempt inside the SAME transaction that clears tasks.active_attempt_id.
// This guarantees Hub settlement & orphan recovery always replay from the authoritative
// terminal state and never race normal completion or ordinary followups.
type RolloverPendingSettlement struct {
	RunID            string                `json:"runId"`
	Phase            string                `json:"phase"` // "sealing" | "renewing"
	AttemptID        string                `json:"attemptId"`
	TriggerKind      protocol.TriggerKind  `json:"triggerKind"`
	TerminalState    protocol.AttemptState `json:"terminalState"`
	CancelReasonKind string                `json:"cancelReasonKind,omitempty"`
	SteerInputID     string                `json:"steerInputId,omitempty"`
	ErrorCode        string                `json:"errorCode,omitempty"`
	ErrorDetail      string                `json:"errorDetail,omitempty"`
	SettledAt        int64                 `json:"settledAt"`
}

// TaskRolloverState persists linear rollover state per task in task_rollover_state.
type TaskRolloverState struct {
	TaskID                  string                     `json:"taskId"`
	Generation              int                        `json:"generation"`
	ActiveNodeID            string                     `json:"activeNodeId"`
	LastRolloverUsedTokens  int64                      `json:"lastRolloverUsedTokens"`
	PeakUsedTokens          int64                      `json:"peakUsedTokens"`
	PeakUsageSessionKey     string                     `json:"peakUsageSessionKey,omitempty"`
	DegradedByNativeCompact bool                       `json:"degradedByNativeCompact"`
	ActiveRunID             string                     `json:"activeRunId,omitempty"`
	ActivePhase             string                     `json:"activePhase,omitempty"`
	ActiveAttemptID         string                     `json:"activeAttemptId,omitempty"`
	PendingSettlement       *RolloverPendingSettlement `json:"pendingSettlement,omitempty"`
	CancelIntentKind        string                     `json:"cancelIntentKind,omitempty"`
	CancelSteerInputID      string                     `json:"cancelSteerInputId,omitempty"`
	PendingSwitch           *TaskRolloverPendingSwitch `json:"pendingSwitch,omitempty"`
	StateCard               SessionRolloverStateCard   `json:"stateCard"`
	Spine                   []SessionRolloverSpineItem `json:"spine,omitempty"`
	LastSealedAttemptNo     int                        `json:"lastSealedAttemptNo,omitempty"`
	UpdatedAt               int64                      `json:"updatedAt"`
}

// RolloverSettlementCandidate pairs an unsettled/orphaned TaskRolloverState with its
// persisted AttemptRecord (when available) so recovery replays from real terminal state.
type RolloverSettlementCandidate struct {
	State         TaskRolloverState
	ActiveAttempt *AttemptRecord
}

func defaultTaskRolloverState(taskID string) TaskRolloverState {
	return TaskRolloverState{
		TaskID:       taskID,
		Generation:   1,
		ActiveNodeID: protocol.FormatRolloverNodeID(1),
		StateCard: SessionRolloverStateCard{
			LockedInvariants:     []string{},
			DecisionsAndDeadEnds: []string{},
		},
		Spine: []SessionRolloverSpineItem{},
	}
}

func loadRolloverConfigTx(ctx context.Context, tx *sql.Tx) (protocol.SessionRolloverConfig, error) {
	cfg := protocol.DefaultSessionRolloverConfig()
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, sessionRolloverConfigSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return protocol.DefaultSessionRolloverConfig(), fmt.Errorf("decode %s: %w", sessionRolloverConfigSettingKey, err)
	}
	return cfg, nil
}

// GetRolloverConfig loads the persisted global SessionRolloverConfig, defaulting to canonical defaults.
func (s *Store) GetRolloverConfig(ctx context.Context) (protocol.SessionRolloverConfig, error) {
	var cfg protocol.SessionRolloverConfig
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		cfg, err = loadRolloverConfigTx(ctx, tx)
		return err
	})
	return cfg, err
}

// SaveRolloverConfig validates and persists the global SessionRolloverConfig in SQLite hub_settings.
func (s *Store) SaveRolloverConfig(ctx context.Context, cfg protocol.SessionRolloverConfig) (protocol.SessionRolloverConfig, error) {
	if err := protocol.ValidateSessionRolloverConfig(cfg); err != nil {
		return protocol.SessionRolloverConfig{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := s.SetHubSetting(ctx, sessionRolloverConfigSettingKey, cfg); err != nil {
		return protocol.SessionRolloverConfig{}, err
	}
	return cfg, nil
}

// UpdateRolloverConfig atomically reads, merges a partial patch, validates, and writes
// SessionRolloverConfig inside a single BEGIN IMMEDIATE write transaction.
func (s *Store) UpdateRolloverConfig(ctx context.Context, patch RolloverConfigPatch) (protocol.SessionRolloverConfig, error) {
	var out protocol.SessionRolloverConfig
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cfg, err := loadRolloverConfigTx(ctx, tx)
		if err != nil {
			return err
		}
		if patch.Enabled != nil {
			cfg.Enabled = *patch.Enabled
		}
		if patch.MinTokens != nil {
			cfg.MinTokens = *patch.MinTokens
		}
		if patch.MaxTokens != nil {
			cfg.MaxTokens = *patch.MaxTokens
		}
		if patch.WindowRatio != nil {
			cfg.WindowRatio = *patch.WindowRatio
		}
		if patch.MaxWindowRatio != nil {
			cfg.MaxWindowRatio = *patch.MaxWindowRatio
		}
		if patch.MinDeltaTokens != nil {
			cfg.MinDeltaTokens = *patch.MinDeltaTokens
		}
		if err := protocol.ValidateSessionRolloverConfig(cfg); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO hub_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, sessionRolloverConfigSettingKey, string(raw), now); err != nil {
			return err
		}
		out = cfg
		return nil
	})
	return out, err
}

func loadTaskRolloverStateTx(ctx context.Context, tx *sql.Tx, taskID string) (TaskRolloverState, error) {
	st := defaultTaskRolloverState(taskID)
	var activeNodeID, peakUsageSessionKey, activeRunID, activePhase, activeAttemptID, pendingSettlementJSON, cancelIntentKind, cancelSteerInputID, pendingJSON, cardJSON, spineJSON string
	var degradedInt int
	err := tx.QueryRowContext(ctx, `
		SELECT generation, active_node_id, last_rollover_used_tokens, peak_used_tokens,
		       COALESCE(peak_usage_session_key, ''), degraded_by_native_compact, active_run_id,
		       COALESCE(active_phase, ''), COALESCE(active_attempt_id, ''), COALESCE(pending_settlement_json, ''),
		       COALESCE(cancel_intent_kind, ''), COALESCE(cancel_steer_input_id, ''),
		       pending_switch_json, state_card_json, spine_json, last_sealed_attempt_no, updated_at
		FROM task_rollover_state
		WHERE task_id = ?
	`, taskID).Scan(
		&st.Generation, &activeNodeID, &st.LastRolloverUsedTokens, &st.PeakUsedTokens,
		&peakUsageSessionKey, &degradedInt, &activeRunID,
		&activePhase, &activeAttemptID, &pendingSettlementJSON,
		&cancelIntentKind, &cancelSteerInputID,
		&pendingJSON, &cardJSON, &spineJSON, &st.LastSealedAttemptNo, &st.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if st.Generation < 1 {
		st.Generation = 1
	}
	if strings.TrimSpace(activeNodeID) != "" {
		st.ActiveNodeID = activeNodeID
	} else {
		st.ActiveNodeID = protocol.FormatRolloverNodeID(st.Generation)
	}
	st.PeakUsageSessionKey = strings.TrimSpace(peakUsageSessionKey)
	st.DegradedByNativeCompact = degradedInt != 0
	st.ActiveRunID = strings.TrimSpace(activeRunID)
	st.ActivePhase = strings.TrimSpace(activePhase)
	st.ActiveAttemptID = strings.TrimSpace(activeAttemptID)
	st.CancelIntentKind = strings.TrimSpace(cancelIntentKind)
	st.CancelSteerInputID = strings.TrimSpace(cancelSteerInputID)
	if strings.TrimSpace(pendingSettlementJSON) != "" {
		var ps RolloverPendingSettlement
		if json.Unmarshal([]byte(pendingSettlementJSON), &ps) == nil && strings.TrimSpace(ps.RunID) != "" {
			st.PendingSettlement = &ps
		}
	}
	if strings.TrimSpace(pendingJSON) != "" {
		var ps TaskRolloverPendingSwitch
		if json.Unmarshal([]byte(pendingJSON), &ps) == nil && strings.TrimSpace(ps.RunID) != "" {
			st.PendingSwitch = &ps
		}
	}
	// Backfill legacy rows where active_run_id was set before active_phase existed.
	if st.ActiveRunID != "" && st.ActivePhase == "" {
		if st.PendingSwitch != nil && st.PendingSwitch.RunID == st.ActiveRunID {
			st.ActivePhase = RolloverPhaseRenewing
		} else {
			st.ActivePhase = RolloverPhaseSealing
		}
	}
	if strings.TrimSpace(cardJSON) != "" {
		var card SessionRolloverStateCard
		if json.Unmarshal([]byte(cardJSON), &card) == nil {
			if card.LockedInvariants == nil {
				card.LockedInvariants = []string{}
			}
			if card.DecisionsAndDeadEnds == nil {
				card.DecisionsAndDeadEnds = []string{}
			}
			st.StateCard = card
		}
	}
	if strings.TrimSpace(spineJSON) != "" {
		var spine []SessionRolloverSpineItem
		if json.Unmarshal([]byte(spineJSON), &spine) == nil {
			st.Spine = spine
		}
	}
	return st, nil
}

func saveTaskRolloverStateTx(ctx context.Context, tx *sql.Tx, st TaskRolloverState, now int64) error {
	if st.Generation < 1 {
		st.Generation = 1
	}
	if strings.TrimSpace(st.ActiveNodeID) == "" {
		st.ActiveNodeID = protocol.FormatRolloverNodeID(st.Generation)
	}
	degradedInt := 0
	if st.DegradedByNativeCompact {
		degradedInt = 1
	}
	pendingSettlementJSON := ""
	if st.PendingSettlement != nil {
		b, err := json.Marshal(st.PendingSettlement)
		if err != nil {
			return err
		}
		pendingSettlementJSON = string(b)
	}
	pendingJSON := ""
	if st.PendingSwitch != nil {
		b, err := json.Marshal(st.PendingSwitch)
		if err != nil {
			return err
		}
		pendingJSON = string(b)
	}
	if st.StateCard.LockedInvariants == nil {
		st.StateCard.LockedInvariants = []string{}
	}
	if st.StateCard.DecisionsAndDeadEnds == nil {
		st.StateCard.DecisionsAndDeadEnds = []string{}
	}
	cardBytes, err := json.Marshal(st.StateCard)
	if err != nil {
		return err
	}
	spine := st.Spine
	if spine == nil {
		spine = []SessionRolloverSpineItem{}
	}
	if len(spine) > rolloverMaxSpineEntries {
		spine = spine[len(spine)-rolloverMaxSpineEntries:]
	}
	spineBytes, err := json.Marshal(spine)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_rollover_state (
			task_id, generation, active_node_id, last_rollover_used_tokens, peak_used_tokens,
			peak_usage_session_key, degraded_by_native_compact, active_run_id, active_phase, active_attempt_id,
			pending_settlement_json, cancel_intent_kind, cancel_steer_input_id, pending_switch_json,
			state_card_json, spine_json, last_sealed_attempt_no, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET
			generation = excluded.generation,
			active_node_id = excluded.active_node_id,
			last_rollover_used_tokens = excluded.last_rollover_used_tokens,
			peak_used_tokens = excluded.peak_used_tokens,
			peak_usage_session_key = excluded.peak_usage_session_key,
			degraded_by_native_compact = excluded.degraded_by_native_compact,
			active_run_id = excluded.active_run_id,
			active_phase = excluded.active_phase,
			active_attempt_id = excluded.active_attempt_id,
			pending_settlement_json = excluded.pending_settlement_json,
			cancel_intent_kind = excluded.cancel_intent_kind,
			cancel_steer_input_id = excluded.cancel_steer_input_id,
			pending_switch_json = excluded.pending_switch_json,
			state_card_json = excluded.state_card_json,
			spine_json = excluded.spine_json,
			last_sealed_attempt_no = excluded.last_sealed_attempt_no,
			updated_at = excluded.updated_at
	`, st.TaskID, st.Generation, st.ActiveNodeID, st.LastRolloverUsedTokens, st.PeakUsedTokens,
		strings.TrimSpace(st.PeakUsageSessionKey), degradedInt, strings.TrimSpace(st.ActiveRunID), strings.TrimSpace(st.ActivePhase), strings.TrimSpace(st.ActiveAttemptID),
		pendingSettlementJSON, strings.TrimSpace(st.CancelIntentKind), strings.TrimSpace(st.CancelSteerInputID), pendingJSON,
		string(cardBytes), string(spineBytes), st.LastSealedAttemptNo, now)
	return err
}

// recordRolloverCancelIntentTx durably records explicit human Stop / Steer cancellation intent
// on task_rollover_state when an active internal rollover attempt is cancelled, ensuring buffered
// Runner `succeeded` frames arriving later can never override an accepted Stop (P1 #5).
func recordRolloverCancelIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	att AttemptRecord,
	cancelKind, steerInputID string,
	now int64,
) error {
	if !att.TriggerKind.IsInternalRollover() {
		return nil
	}
	st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if st.ActiveRunID == "" {
		return nil
	}
	if st.ActiveAttemptID != "" && st.ActiveAttemptID != att.AttemptID {
		return nil
	}
	st.CancelIntentKind = strings.TrimSpace(cancelKind)
	st.CancelSteerInputID = strings.TrimSpace(steerInputID)
	return saveTaskRolloverStateTx(ctx, tx, st, now)
}

// recordRolloverAttemptTerminalTx persists PendingSettlement inside the SAME BEGIN IMMEDIATE
// transaction that clears tasks.active_attempt_id for an internal rollover attempt.
func recordRolloverAttemptTerminalTx(
	ctx context.Context,
	tx *sql.Tx,
	att AttemptRecord,
	terminalState protocol.AttemptState,
	errCode, errDetail string,
	now int64,
) error {
	if !att.TriggerKind.IsInternalRollover() {
		return nil
	}
	st, err := loadTaskRolloverStateTx(ctx, tx, att.TaskID)
	if err != nil {
		return err
	}
	var tp map[string]any
	if strings.TrimSpace(att.TriggerPayloadJSON) != "" {
		_ = json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp)
	}
	runID := stringField(tp, "rolloverRunId")
	if runID == "" {
		runID = st.ActiveRunID
	}
	if st.ActiveRunID == "" || (runID != "" && st.ActiveRunID != runID) {
		return nil
	}
	if st.ActiveAttemptID != "" && st.ActiveAttemptID != att.AttemptID {
		return nil
	}
	phase := RolloverPhaseSealing
	if att.TriggerKind == protocol.TriggerRolloverRenew {
		phase = RolloverPhaseRenewing
	}
	st.ActivePhase = phase
	st.ActiveAttemptID = att.AttemptID
	cancelKind := strings.TrimSpace(att.CancelReasonKind)
	if cancelKind == "" {
		cancelKind = strings.TrimSpace(st.CancelIntentKind)
	}
	if cancelKind == "" && att.CancelRequested {
		cancelKind = "human"
	}
	steerID := strings.TrimSpace(att.SteerInputID)
	if steerID == "" {
		steerID = strings.TrimSpace(st.CancelSteerInputID)
	}
	st.PendingSettlement = &RolloverPendingSettlement{
		RunID:            st.ActiveRunID,
		Phase:            phase,
		AttemptID:        att.AttemptID,
		TriggerKind:      att.TriggerKind,
		TerminalState:    terminalState,
		CancelReasonKind: cancelKind,
		SteerInputID:     steerID,
		ErrorCode:        errCode,
		ErrorDetail:      errDetail,
		SettledAt:        now,
	}
	return saveTaskRolloverStateTx(ctx, tx, st, now)
}

func loadTaskRolloverSummaryTx(ctx context.Context, tx *sql.Tx, taskID string) (*protocol.TaskRolloverSummary, error) {
	st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	if st.Generation <= 1 && st.ActiveRunID == "" && st.PendingSwitch == nil && st.PendingSettlement == nil {
		return nil, nil
	}
	summary := &protocol.TaskRolloverSummary{
		Generation:    st.Generation,
		PendingSwitch: st.PendingSwitch != nil,
		ActiveRunID:   st.ActiveRunID,
	}
	if st.ActiveRunID != "" {
		if st.ActivePhase == RolloverPhaseRenewing || (st.PendingSwitch != nil && st.PendingSwitch.RunID == st.ActiveRunID) {
			summary.Status = protocol.RolloverStatusSwitching
		} else {
			summary.Status = protocol.RolloverStatusSealing
		}
	} else if st.PendingSwitch != nil {
		summary.Status = protocol.RolloverStatusSealed
	} else {
		summary.Status = protocol.RolloverStatusDone
	}
	return summary, nil
}

// loadTaskRolloverRunsTx aggregates all session.rollover timeline events for taskID independently
// of the 500-event timeline page cap so historical rollover dividers never disappear.
func loadTaskRolloverRunsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.SessionRolloverRunView, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, payload_json, created_at
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq ASC
	`, taskID, string(protocol.EventSessionRollover))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var order []string
	byRun := map[string]*protocol.SessionRolloverRunView{}
	for rows.Next() {
		var seq, createdAt int64
		var raw string
		if err := rows.Scan(&seq, &raw, &createdAt); err != nil {
			return nil, err
		}
		var payload protocol.SessionRolloverEventPayload
		if json.Unmarshal([]byte(raw), &payload) != nil {
			continue
		}
		runID := strings.TrimSpace(payload.RunID)
		if runID == "" {
			continue
		}
		cur, exists := byRun[runID]
		if !exists {
			trigger := payload.Trigger
			if !trigger.IsValid() {
				trigger = protocol.RolloverTriggerManual
			}
			status := payload.Status
			if !status.IsValid() {
				status = protocol.RolloverStatusSealing
			}
			gen := payload.Generation
			if gen < 1 {
				gen = 2
			}
			nodeID := strings.TrimSpace(payload.NodeID)
			if nodeID == "" {
				nodeID = protocol.FormatRolloverNodeID(gen)
			}
			rec := &protocol.SessionRolloverRunView{
				RunID:           runID,
				Trigger:         trigger,
				Status:          status,
				Generation:      gen,
				NodeID:          nodeID,
				Title:           strings.TrimSpace(payload.Title),
				Tags:            protocol.NormalizeNodeTags(payload.Tags, protocol.MaxRolloverNodeTags),
				Summary:         strings.TrimSpace(payload.Summary),
				UsedBefore:      payload.UsedBefore,
				UsedAfter:       payload.UsedAfter,
				Reason:          strings.TrimSpace(payload.Reason),
				AnchorCreatedAt: createdAt,
				UpdatedAt:       createdAt,
				FirstSeq:        seq,
				LastSeq:         seq,
				CoveredFromSeq:  payload.CoveredFromSeq,
				CoveredToSeq:    payload.CoveredToSeq,
				CoveredFromMs:   payload.CoveredFromMs,
				CoveredToMs:     payload.CoveredToMs,
			}
			byRun[runID] = rec
			order = append(order, runID)
			continue
		}
		if payload.Trigger.IsValid() {
			cur.Trigger = payload.Trigger
		}
		if payload.Status.IsValid() {
			cur.Status = payload.Status
		}
		if payload.Generation > 0 {
			cur.Generation = payload.Generation
		}
		if strings.TrimSpace(payload.NodeID) != "" {
			cur.NodeID = strings.TrimSpace(payload.NodeID)
		}
		if strings.TrimSpace(payload.Title) != "" {
			cur.Title = strings.TrimSpace(payload.Title)
		}
		if normTags := protocol.NormalizeNodeTags(payload.Tags, protocol.MaxRolloverNodeTags); len(normTags) > 0 {
			cur.Tags = normTags
		}
		if strings.TrimSpace(payload.Summary) != "" {
			cur.Summary = strings.TrimSpace(payload.Summary)
		}
		if payload.UsedBefore != nil {
			v := *payload.UsedBefore
			cur.UsedBefore = &v
		}
		if payload.UsedAfter != nil {
			v := *payload.UsedAfter
			cur.UsedAfter = &v
		}
		if strings.TrimSpace(payload.Reason) != "" {
			cur.Reason = strings.TrimSpace(payload.Reason)
		} else if payload.Status == protocol.RolloverStatusDone {
			cur.Reason = ""
		}
		if payload.CoveredFromSeq > 0 {
			cur.CoveredFromSeq = payload.CoveredFromSeq
		}
		if payload.CoveredToSeq > 0 {
			cur.CoveredToSeq = payload.CoveredToSeq
		}
		if payload.CoveredFromMs > 0 {
			cur.CoveredFromMs = payload.CoveredFromMs
		}
		if payload.CoveredToMs > 0 {
			cur.CoveredToMs = payload.CoveredToMs
		}
		cur.LastSeq = seq
		cur.UpdatedAt = createdAt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Enrich from persisted spine (and legacy OneLiner fallback) without rewriting historical events.
	if st, stErr := loadTaskRolloverStateTx(ctx, tx, taskID); stErr == nil && len(st.Spine) > 0 {
		spineByGen := make(map[int]SessionRolloverSpineItem, len(st.Spine))
		for _, sp := range st.Spine {
			spineByGen[sp.Gen] = sp
		}
		for _, id := range order {
			cur := byRun[id]
			if sp, ok := spineByGen[cur.Generation]; ok {
				if cur.Title == "" {
					cur.Title = strings.TrimSpace(sp.Title)
					if cur.Title == "" {
						cur.Title = strings.TrimSpace(sp.OneLiner)
					}
				}
				if len(cur.Tags) == 0 {
					cur.Tags = protocol.NormalizeNodeTags(sp.Tags, protocol.MaxRolloverNodeTags)
				}
				if cur.Summary == "" {
					cur.Summary = strings.TrimSpace(sp.Summary)
					if cur.Summary == "" {
						cur.Summary = strings.TrimSpace(sp.OneLiner)
					}
				}
				if cur.CoveredFromSeq == 0 && sp.CoveredFromSeq > 0 {
					cur.CoveredFromSeq = sp.CoveredFromSeq
				}
				if cur.CoveredToSeq == 0 && sp.CoveredToSeq > 0 {
					cur.CoveredToSeq = sp.CoveredToSeq
				}
				if cur.CoveredFromMs == 0 && sp.CoveredFromMs > 0 {
					cur.CoveredFromMs = sp.CoveredFromMs
				}
				if cur.CoveredToMs == 0 && sp.CoveredToMs > 0 {
					cur.CoveredToMs = sp.CoveredToMs
				}
			}
		}
	}
	// Backfill covered event range for any historical runs predating explicit coveredFromSeq persistence.
	for _, id := range order {
		cur := byRun[id]
		if cur.CoveredFromSeq <= 0 && cur.FirstSeq > 0 {
			fromSeq, toSeq, fromMs, toMs := computeRolloverCoveredRangeTx(ctx, tx, taskID, cur.FirstSeq)
			cur.CoveredFromSeq = fromSeq
			cur.CoveredToSeq = toSeq
			cur.CoveredFromMs = fromMs
			cur.CoveredToMs = toMs
		}
	}
	out := make([]protocol.SessionRolloverRunView, 0, len(order))
	for _, id := range order {
		out = append(out, *byRun[id])
	}
	return out, nil
}

// GetTaskRolloverState loads the linear rollover state for taskID.
func (s *Store) GetTaskRolloverState(ctx context.Context, taskID string) (TaskRolloverState, error) {
	var out TaskRolloverState
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadTaskRolloverStateTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

func firstNonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func rolloverPayloadToMap(p protocol.SessionRolloverEventPayload) map[string]any {
	m := map[string]any{
		"runId":      p.RunID,
		"trigger":    p.Trigger,
		"status":     p.Status,
		"generation": p.Generation,
	}
	if strings.TrimSpace(p.NodeID) != "" {
		m["nodeId"] = strings.TrimSpace(p.NodeID)
	}
	if strings.TrimSpace(p.Title) != "" {
		m["title"] = strings.TrimSpace(p.Title)
	}
	if tags := protocol.NormalizeNodeTags(p.Tags, protocol.MaxRolloverNodeTags); len(tags) > 0 {
		m["tags"] = tags
	}
	if strings.TrimSpace(p.Summary) != "" {
		m["summary"] = strings.TrimSpace(p.Summary)
	}
	if p.UsedBefore != nil {
		m["usedBefore"] = *p.UsedBefore
	}
	if p.UsedAfter != nil {
		m["usedAfter"] = *p.UsedAfter
	}
	if strings.TrimSpace(p.Reason) != "" {
		m["reason"] = strings.TrimSpace(p.Reason)
	}
	if p.CoveredFromSeq > 0 {
		m["coveredFromSeq"] = p.CoveredFromSeq
	}
	if p.CoveredToSeq > 0 {
		m["coveredToSeq"] = p.CoveredToSeq
	}
	if p.CoveredFromMs > 0 {
		m["coveredFromMs"] = p.CoveredFromMs
	}
	if p.CoveredToMs > 0 {
		m["coveredToMs"] = p.CoveredToMs
	}
	return m
}

// computeRolloverCoveredRangeTx derives the exact [fromSeq, toSeq] and [fromMs, toMs] event range
// sealed by a rollover run starting at beforeSeq (or at live seal time when beforeSeq == 0),
// honoring both prior committed session.rollover(done) watermarks and intervening explicit session resets.
func computeRolloverCoveredRangeTx(ctx context.Context, tx *sql.Tx, taskID string, beforeSeq int64) (fromSeq, toSeq, fromMs, toMs int64) {
	var taskFloorSeq int64
	var taskFloorAttNo int
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(delta_floor_event_seq, 0), COALESCE(delta_floor_attempt_no, 0)
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&taskFloorSeq, &taskFloorAttNo)

	var floorSeq int64
	if beforeSeq <= 0 {
		if taskFloorAttNo > 0 {
			floorSeq = taskFloorSeq
			var attMaxSeq int64
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(e.seq), 0)
				FROM events e
				JOIN attempts a ON a.attempt_id = e.attempt_id
				WHERE e.task_id = ? AND a.attempt_no <= ?
			`, taskID, taskFloorAttNo).Scan(&attMaxSeq)
			if attMaxSeq > floorSeq {
				floorSeq = attMaxSeq
			}
		}
	} else {
		if taskFloorAttNo > 0 && taskFloorSeq > 0 && taskFloorSeq < beforeSeq {
			floorSeq = taskFloorSeq
		}
		// Also check historical fork_new_session attempt boundaries (attempt_no > 1) strictly before beforeSeq.
		var resetFirstSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(min_seq), 0) FROM (
				SELECT MIN(e.seq) AS min_seq
				FROM events e
				JOIN attempts a ON a.attempt_id = e.attempt_id
				WHERE e.task_id = ? AND a.attempt_no > 1 AND e.seq < ?
				  AND json_extract(a.trigger_payload_json, '$.mode') = 'fork_new_session'
				GROUP BY a.attempt_id
			)
		`, taskID, beforeSeq).Scan(&resetFirstSeq)
		if resetFirstSeq > 1 && (resetFirstSeq-1) > floorSeq {
			floorSeq = resetFirstSeq - 1
		}
	}

	var prevDoneSeq int64
	if beforeSeq > 0 {
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0)
			FROM events
			WHERE task_id = ? AND kind = ? AND seq < ?
			  AND json_extract(payload_json, '$.status') = 'done'
		`, taskID, string(protocol.EventSessionRollover), beforeSeq).Scan(&prevDoneSeq)
	} else {
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0)
			FROM events
			WHERE task_id = ? AND kind = ?
			  AND json_extract(payload_json, '$.status') = 'done'
		`, taskID, string(protocol.EventSessionRollover)).Scan(&prevDoneSeq)
	}

	baseFloor := floorSeq
	if prevDoneSeq > baseFloor {
		baseFloor = prevDoneSeq
	}
	// Event sequences are workspace-wide. The first event above the floor
	// can belong to another task, including between a reset and its attempt.
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0),
		       COALESCE(MIN(created_at), 0), COALESCE(MAX(created_at), 0)
		FROM events
		WHERE task_id = ? AND seq > ? AND (? <= 0 OR seq < ?)
	`, taskID, baseFloor, beforeSeq, beforeSeq).Scan(&fromSeq, &toSeq, &fromMs, &toMs)
	return fromSeq, toSeq, fromMs, toMs
}

func emitSessionRolloverEventTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, taskID, attemptID string,
	payload protocol.SessionRolloverEventPayload,
	now int64,
) (protocol.EventRecord, error) {
	return insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + taskID,
		ProjectID:  projectID,
		TaskID:     taskID,
		AttemptID:  attemptID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    "rollover",
		Kind:       protocol.EventSessionRollover,
		Visibility: protocol.VisibilityTimeline,
		Payload:    rolloverPayloadToMap(payload),
		CreatedAt:  now,
	})
}

// RecordTaskUsageSamplesForRollover processes ordered acp.usage samples inside one write tx,
// tracking peak_used_tokens per task and flagging degraded_by_native_compact whenever context
// usage drops sharply (>35% AND >40,000 tokens) outside an Orbit rollover (Lody Hard Trap #3),
// including intra-batch drops like 320K -> 150K.
func (s *Store) RecordTaskUsageSamplesForRollover(ctx context.Context, taskID string, samples []int64) (bool, error) {
	filtered := make([]int64, 0, len(samples))
	for _, u := range samples {
		if u > 0 {
			filtered = append(filtered, u)
		}
	}
	if len(filtered) == 0 {
		return false, nil
	}
	var degradedNow bool
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		changed := false
		for _, used := range filtered {
			if st.PeakUsedTokens > 0 && used < st.PeakUsedTokens {
				drop := st.PeakUsedTokens - used
				dropRatio := float64(drop) / float64(st.PeakUsedTokens)
				if dropRatio > 0.35 && drop > 40_000 {
					if !st.DegradedByNativeCompact {
						degradedNow = true
					}
					st.DegradedByNativeCompact = true
					st.PeakUsedTokens = used
					changed = true
				}
			} else if used > st.PeakUsedTokens {
				st.PeakUsedTokens = used
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return saveTaskRolloverStateTx(ctx, tx, st, now)
	})
	return degradedNow, err
}

// RecordTaskUsageForRollover tracks a single acp.usage sample for taskID.
func (s *Store) RecordTaskUsageForRollover(ctx context.Context, taskID string, used int64) (bool, error) {
	if used <= 0 {
		return false, nil
	}
	return s.RecordTaskUsageSamplesForRollover(ctx, taskID, []int64{used})
}

// MarkTaskDegradedByNativeCompact explicitly marks degraded_by_native_compact=true (e.g. on /compact).
func (s *Store) MarkTaskDegradedByNativeCompact(ctx context.Context, taskID string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		st.DegradedByNativeCompact = true
		return saveTaskRolloverStateTx(ctx, tx, st, now)
	})
}

// GetTaskLatestContextUsage returns the latest context window usage (requiring positive window size)
// for taskID's active session.
func (s *Store) GetTaskLatestContextUsage(ctx context.Context, taskID string) (*protocol.ContextUsage, error) {
	var out *protocol.ContextUsage
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadTaskLatestContextUsageTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

// GetTaskLatestRolloverUsage returns the latest acp.usage for taskID's active live session,
// accepting used > 0 even when window size == 0 so auto-rollover can apply Lody's maxTokens
// fallback when an ACP provider omits context window size.
func (s *Store) GetTaskLatestRolloverUsage(ctx context.Context, taskID string) (*protocol.ContextUsage, error) {
	var out *protocol.ContextUsage
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sessID, runtimeState string
		var locked int
		err := tx.QueryRowContext(ctx, `
			SELECT a.wb_session_id, s.runtime_state, s.locked
			FROM attempts a
			JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
			WHERE a.task_id = ? AND a.wb_session_id IS NOT NULL AND TRIM(a.wb_session_id) != ''
			ORDER BY a.attempt_no DESC
			LIMIT 1
		`, taskID).Scan(&sessID, &runtimeState, &locked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		sessID = strings.TrimSpace(sessID)
		if sessID == "" || locked != 0 || runtimeState == string(protocol.SessionDead) {
			return nil
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT e.attempt_id, e.payload_json, e.created_at
			FROM events e
			JOIN attempts a ON a.attempt_id = e.attempt_id
			WHERE e.task_id = ? AND e.kind = ? AND a.wb_session_id = ?
			  AND a.state != 'expired'
			  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
			ORDER BY e.seq DESC
			LIMIT 20
		`, taskID, string(protocol.EventACPUsage), sessID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var attID sql.NullString
			var payloadRaw string
			var createdAt int64
			if err := rows.Scan(&attID, &payloadRaw, &createdAt); err != nil {
				return err
			}
			var doc struct {
				Used int64 `json:"used"`
				Size int64 `json:"size"`
			}
			if json.Unmarshal([]byte(payloadRaw), &doc) != nil {
				continue
			}
			if out == nil {
				if doc.Used <= 0 {
					continue
				}
				cu := &protocol.ContextUsage{
					Used:      doc.Used,
					Size:      doc.Size,
					UpdatedAt: createdAt,
				}
				if attID.Valid {
					cu.AttemptID = attID.String
				}
				out = cu
				if out.Size > 0 {
					return nil
				}
			} else if out.Size <= 0 && doc.Size > 0 {
				out.Size = doc.Size
				return nil
			}
		}
		return rows.Err()
	})
	return out, err
}

// GetAttemptLatestContextUsage returns the latest acp.usage recorded for attemptID, if any.
func (s *Store) GetAttemptLatestContextUsage(ctx context.Context, attemptID string) (*protocol.ContextUsage, error) {
	var out *protocol.ContextUsage
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT payload_json, created_at
			FROM events
			WHERE attempt_id = ? AND kind = ?
			ORDER BY seq DESC
			LIMIT 10
		`, attemptID, string(protocol.EventACPUsage))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			var createdAt int64
			if err := rows.Scan(&raw, &createdAt); err != nil {
				return err
			}
			var doc struct {
				Used int64 `json:"used"`
				Size int64 `json:"size"`
			}
			if json.Unmarshal([]byte(raw), &doc) != nil || (doc.Used <= 0 && doc.Size <= 0) {
				continue
			}
			out = &protocol.ContextUsage{
				Used:      doc.Used,
				Size:      doc.Size,
				AttemptID: attemptID,
				UpdatedAt: createdAt,
			}
			return nil
		}
		return rows.Err()
	})
	return out, err
}

// GetTaskLatestLiveSession returns the most recent unlocked, non-dead ACP session with a provider_session_id.
func (s *Store) GetTaskLatestLiveSession(ctx context.Context, taskID string) (*AgentSessionRecord, error) {
	var out *AgentSessionRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rec AgentSessionRecord
		var adp, rstate string
		var provSID sql.NullString
		var locked int
		err := tx.QueryRowContext(ctx, `
			SELECT wb_session_id, task_id, project_id, machine_id, adapter,
			       provider_session_id, cwd, desired_config_json,
			       runtime_state, locked, last_activity_at, created_at
			FROM agent_sessions
			WHERE task_id = ? AND locked = 0 AND runtime_state != 'dead'
			  AND provider_session_id IS NOT NULL AND TRIM(provider_session_id) != ''
			ORDER BY created_at DESC, rowid DESC
			LIMIT 1
		`, taskID).Scan(
			&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
			&provSID, &rec.CWD, &rec.DesiredConfigJSON,
			&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rec.Adapter = protocol.SessionAdapter(adp)
		rec.RuntimeState = protocol.SessionRuntimeState(rstate)
		rec.Locked = locked != 0
		if provSID.Valid {
			rec.ProviderSessionID = provSID.String
		}
		out = &rec
		return nil
	})
	return out, err
}

// lookupWorktreeBaseSHATx returns the most recent verified non-empty base_sha recorded on taskID
// for the exact (machineID, worktreePath), ignoring failed/internal attempts with empty base_sha.
func lookupWorktreeBaseSHATx(ctx context.Context, tx *sql.Tx, taskID, machineID, worktreePath string) string {
	worktreePath = strings.TrimSpace(worktreePath)
	machineID = strings.TrimSpace(machineID)
	if worktreePath == "" || machineID == "" {
		return ""
	}
	var base sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT base_sha FROM attempts
		WHERE task_id = ? AND machine_id = ? AND worktree_path = ?
		  AND base_sha IS NOT NULL AND TRIM(base_sha) != ''
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID, machineID, worktreePath).Scan(&base); err == nil && base.Valid && strings.TrimSpace(base.String) != "" {
		return strings.TrimSpace(base.String)
	}
	return ""
}

// lookupTaskWorktreeForRouteTx resolves the prior worktree_path + verified base_sha strictly scoped
// to the target (machineID, locationID, partID). It NEVER falls back across machines so a Machine B
// followup cannot inherit Machine A's absolute path, and ALWAYS backfills verified non-empty base_sha
// matching the resolved worktree path even if a newer failed attempt had empty base_sha (P0 #1).
func lookupTaskWorktreeForRouteTx(ctx context.Context, tx *sql.Tx, taskID, machineID, locationID, partID string, isolation protocol.LocationIsolation) (string, string) {
	machineID = strings.TrimSpace(machineID)
	locationID = strings.TrimSpace(locationID)
	partID = strings.TrimSpace(partID)
	if machineID == "" {
		return "", ""
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT worktree_path, COALESCE(base_sha, ''), COALESCE(location_id, ''), COALESCE(part_id, '')
		FROM attempts
		WHERE task_id = ? AND machine_id = ? AND worktree_path IS NOT NULL AND TRIM(worktree_path) != ''
		AND (? = '' OR COALESCE(isolation, '') IN ('', ?))
		ORDER BY attempt_no DESC
		LIMIT 20
	`, taskID, machineID, isolation, isolation)
	if err == nil {
		defer rows.Close()
		var chosenWT, chosenBase string
		var fallbackWT, fallbackBase string
		sawAnyAttemptOnMachine := false
		for rows.Next() {
			var wt, base, attLoc, attPart string
			if scanErr := rows.Scan(&wt, &base, &attLoc, &attPart); scanErr != nil {
				break
			}
			wt = strings.TrimSpace(wt)
			base = strings.TrimSpace(base)
			attLoc = strings.TrimSpace(attLoc)
			attPart = strings.TrimSpace(attPart)
			if wt == "" {
				continue
			}
			sawAnyAttemptOnMachine = true
			locConflict := locationID != "" && attLoc != "" && attLoc != locationID
			partConflict := partID != "" && attPart != "" && attPart != partID
			if locConflict || partConflict {
				continue
			}
			exactLoc := locationID == "" || attLoc == locationID
			exactPart := partID == "" || attPart == partID
			if exactLoc && exactPart {
				chosenWT = wt
				chosenBase = base
				break
			}
			if fallbackWT == "" {
				fallbackWT = wt
				fallbackBase = base
			}
		}
		rows.Close()
		if chosenWT == "" {
			chosenWT = fallbackWT
			chosenBase = fallbackBase
		}
		if chosenWT != "" {
			if chosenBase == "" {
				chosenBase = lookupWorktreeBaseSHATx(ctx, tx, taskID, machineID, chosenWT)
			}
			return chosenWT, chosenBase
		}
		if sawAnyAttemptOnMachine && (locationID != "" || partID != "") {
			// Attempts exist on this machine but strictly for a different location/part; do not reuse them.
			return "", ""
		}
	}

	if locationID == "" && partID == "" && isolation == "" {
		var cwd sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT cwd FROM agent_sessions
			WHERE task_id = ? AND machine_id = ? AND cwd IS NOT NULL AND TRIM(cwd) != ''
			ORDER BY created_at DESC, rowid DESC LIMIT 1
		`, taskID, machineID).Scan(&cwd); err == nil && cwd.Valid && strings.TrimSpace(cwd.String) != "" {
			wt := strings.TrimSpace(cwd.String)
			return wt, lookupWorktreeBaseSHATx(ctx, tx, taskID, machineID, wt)
		}
	}
	return "", ""
}

// lookupAnyTaskWorktreeDisplayTx returns the latest recorded worktree path across attempts for
// informational display in handoff briefs only (never for execution routing).
func lookupAnyTaskWorktreeDisplayTx(ctx context.Context, tx *sql.Tx, taskID string) string {
	var wt sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT worktree_path FROM attempts
		WHERE task_id = ? AND worktree_path IS NOT NULL AND TRIM(worktree_path) != ''
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID).Scan(&wt); err == nil && wt.Valid && strings.TrimSpace(wt.String) != "" {
		return strings.TrimSpace(wt.String)
	}
	return ""
}

// GetAttemptAssistantText returns the projected reply for the sealed attempt.
func (s *Store) GetAttemptAssistantText(ctx context.Context, attemptID string) (string, error) {
	var out string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		out = loadAttemptAssistantReplyTx(ctx, tx, attemptID, 128_000)
		return nil
	})
	return out, err
}

// CountTaskOpenApprovals returns the number of pending approvals on taskID.
func (s *Store) CountTaskOpenApprovals(ctx context.Context, taskID string) (int, error) {
	var count int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals
			WHERE task_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
		`, taskID).Scan(&count)
	})
	return count, err
}

// HasActiveNativeSwarmMembers reports whether taskID has any non-child native swarm board member still working.
func (s *Store) HasActiveNativeSwarmMembers(ctx context.Context, taskID string) (bool, error) {
	var count int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM board_members
			WHERE task_id = ? AND state = 'working' AND COALESCE(source_kind, '') != 'orbit_child'
		`, taskID).Scan(&count)
	})
	return count > 0, err
}

// RolloverContextTurn captures one visible turn (user prompt + assistant reply) for cold fallback / tail assembly.
type RolloverContextTurn struct {
	AttemptID   string
	AttemptNo   int
	TriggerKind protocol.TriggerKind
	State       protocol.AttemptState
	UserPrompt  string
	ReplyText   string
	Worktree    string
	StartedAt   int64
	FinishedAt  *int64
}

// RolloverContextDelivery captures compact delivery metadata for workspace anchor synthesis.
type RolloverContextDelivery struct {
	DeliveryID   string
	HeadSHA      string
	Summary      string
	FilesChanged int
	Insertions   int
	Deletions    int
	WorktreePath string
	CreatedAt    int64
}

// TaskRolloverContextData bundles SQLite timeline facts needed to build bounded rollover handoff briefs.
type TaskRolloverContextData struct {
	Task                protocol.TaskSummary
	DeltaFloorAttemptNo int
	State               TaskRolloverState
	Turns               []RolloverContextTurn
	LatestDeliveries    []RolloverContextDelivery
	WorktreePath        string
	MaxAttemptNo        int
}

// SessionRecovery contains only prior work that can be shown to an uninitialized
// provider. The active attempt and pre-reset history are never evidence of prior work.
type SessionRecovery struct {
	DeltaFloorAttemptNo int
	HasPriorTurn        bool
	Generation          int
	Card                *SessionRolloverStateCard
	Spine               []SessionRolloverSpineItem
	UserHint            string
}

func (s *Store) LoadSessionRecovery(ctx context.Context, att AttemptRecord) (SessionRecovery, error) {
	var rec SessionRecovery
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		// A forced fallback session starts at the preceding :renew attempt number.
		// Preparing failures never advance that watermark, even across Hub restarts.
		var renewPayload sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT t.delta_floor_attempt_no, EXISTS (
				SELECT 1 FROM attempts a
				WHERE a.task_id = t.task_id AND a.attempt_no > t.delta_floor_attempt_no AND a.attempt_no < ?
				  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
				  AND (a.prompt_dispatched = 1 OR a.output_delivery_id IS NOT NULL)
			), r.trigger_payload_json
			FROM tasks t
			LEFT JOIN attempts r ON r.task_id = t.task_id AND r.attempt_no = ?
			  AND r.attempt_no > t.delta_floor_attempt_no AND r.trigger_kind = 'rollover_renew'
			WHERE t.task_id = ?
		`, att.AttemptNo, att.SessionLastSyncedAttemptNo, att.TaskID).Scan(
			&rec.DeltaFloorAttemptNo, &rec.HasPriorTurn, &renewPayload,
		); err != nil {
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, att.TaskID)
		if err != nil {
			return err
		}
		if st.LastSealedAttemptNo > rec.DeltaFloorAttemptNo || (rec.DeltaFloorAttemptNo == 0 && len(st.Spine) > 0) {
			rec.Generation, rec.Card, rec.Spine = st.Generation, &st.StateCard, st.Spine
		}
		if renewPayload.Valid {
			var renew struct {
				Generation    int                       `json:"rolloverTargetGen"`
				SealedThrough int                       `json:"rolloverSealedThrough"`
				Card          *SessionRolloverStateCard `json:"rolloverCard"`
				SpineItem     *SessionRolloverSpineItem `json:"rolloverSpineItem"`
				UserHint      string                    `json:"rolloverUserHint"`
			}
			if err := json.Unmarshal([]byte(renewPayload.String), &renew); err != nil {
				return err
			}
			if rec.DeltaFloorAttemptNo > 0 && renew.SealedThrough <= rec.DeltaFloorAttemptNo {
				return nil
			}
			rec.Generation, rec.UserHint = renew.Generation, renew.UserHint
			if renew.Card != nil {
				rec.Card = renew.Card
			}
			if renew.SpineItem != nil {
				rec.Spine = append(rec.Spine, *renew.SpineItem)
			}
		}
		return nil
	})
	return rec, err
}

// LoadTaskRolloverContext gathers immutable task goal, rollover state, visible turns, and recent deliveries.
func (s *Store) LoadTaskRolloverContext(ctx context.Context, taskID string) (TaskRolloverContextData, error) {
	var data TaskRolloverContextData
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		data.Task = task
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0) FROM tasks WHERE task_id = ?`, taskID).Scan(&data.DeltaFloorAttemptNo)

		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if data.DeltaFloorAttemptNo > 0 && st.LastSealedAttemptNo <= data.DeltaFloorAttemptNo {
			// Pre-reset state card and spine MUST NOT bleed across an explicit session reset floor.
			st.StateCard = SessionRolloverStateCard{
				LockedInvariants:     []string{},
				DecisionsAndDeadEnds: []string{},
			}
			st.Spine = []SessionRolloverSpineItem{}
		}
		data.State = st

		rows, err := tx.QueryContext(ctx, `
			SELECT attempt_id, attempt_no, trigger_kind, state, trigger_payload_json, worktree_path, started_at, finished_at
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND (? <= 0 OR attempt_no > ?)
			ORDER BY attempt_no ASC
		`, taskID, data.DeltaFloorAttemptNo, data.DeltaFloorAttemptNo)
		if err != nil {
			return err
		}
		var turns []RolloverContextTurn
		for rows.Next() {
			var t RolloverContextTurn
			var trig, stStr, tpJSON string
			var wt sql.NullString
			var finAt sql.NullInt64
			if err := rows.Scan(&t.AttemptID, &t.AttemptNo, &trig, &stStr, &tpJSON, &wt, &t.StartedAt, &finAt); err != nil {
				rows.Close()
				return err
			}
			t.TriggerKind = protocol.TriggerKind(trig)
			t.State = protocol.AttemptState(stStr)
			if wt.Valid {
				t.Worktree = strings.TrimSpace(wt.String)
				if t.Worktree != "" {
					data.WorktreePath = t.Worktree
				}
			}
			if finAt.Valid {
				v := finAt.Int64
				t.FinishedAt = &v
			}
			t.UserPrompt = extractFullPromptText(tpJSON)
			if t.UserPrompt == "" && t.AttemptNo == 1 {
				t.UserPrompt = strings.TrimSpace(task.Goal)
			}
			if t.AttemptNo > data.MaxAttemptNo {
				data.MaxAttemptNo = t.AttemptNo
			}
			turns = append(turns, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		// Populate assistant replies for the most recent 16 visible turns (bounded).
		startIdx := 0
		if len(turns) > 16 {
			startIdx = len(turns) - 16
		}
		for i := startIdx; i < len(turns); i++ {
			turns[i].ReplyText = loadAttemptAssistantReplyTx(ctx, tx, turns[i].AttemptID, 6000)
		}
		data.Turns = turns

		if data.WorktreePath == "" {
			data.WorktreePath = lookupAnyTaskWorktreeDisplayTx(ctx, tx, taskID)
		}

		dRows, err := tx.QueryContext(ctx, `
			SELECT delivery_id, head_sha, summary, manifest_json, created_at
			FROM deliveries
			WHERE task_id = ? AND late_arrival = 0
			ORDER BY created_at DESC
			LIMIT 5
		`, taskID)
		if err != nil {
			return err
		}
		defer dRows.Close()
		for dRows.Next() {
			var d RolloverContextDelivery
			var manifestJSON string
			if err := dRows.Scan(&d.DeliveryID, &d.HeadSHA, &d.Summary, &manifestJSON, &d.CreatedAt); err != nil {
				return err
			}
			var m protocol.DeliveryManifest
			if json.Unmarshal([]byte(manifestJSON), &m) == nil {
				d.FilesChanged = m.FilesChanged
				d.Insertions = m.Insertions
				d.Deletions = m.Deletions
				d.WorktreePath = strings.TrimSpace(m.WorktreePath)
			}
			data.LatestDeliveries = append(data.LatestDeliveries, d)
		}
		return dRows.Err()
	})
	return data, err
}
