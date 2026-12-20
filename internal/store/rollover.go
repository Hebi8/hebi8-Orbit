package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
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
	fromSeq = baseFloor + 1

	if beforeSeq > 0 {
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM events WHERE task_id = ? AND seq < ?
		`, taskID, beforeSeq).Scan(&toSeq)
	} else {
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM events WHERE task_id = ?
		`, taskID).Scan(&toSeq)
	}
	if toSeq < fromSeq {
		return 0, 0, 0, 0
	}
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(MIN(created_at), 0), COALESCE(MAX(created_at), 0)
		FROM events
		WHERE task_id = ? AND seq >= ? AND seq <= ?
	`, taskID, fromSeq, toSeq).Scan(&fromMs, &toMs)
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
func lookupTaskWorktreeForRouteTx(ctx context.Context, tx *sql.Tx, taskID, machineID, locationID, partID string) (string, string) {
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
		ORDER BY attempt_no DESC
		LIMIT 20
	`, taskID, machineID)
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

	if locationID == "" && partID == "" {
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

// GetAttemptAssistantText returns the full concatenated acp.message_batch text for attemptID.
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

// BeginRolloverSealParams configures atomically starting a warm or cold :seal run.
type BeginRolloverSealParams struct {
	TaskID                    string
	RunID                     string
	Trigger                   protocol.SessionRolloverTrigger
	TargetGeneration          int
	TargetNodeID              string
	UsedBefore                *int64
	UserHint                  string
	ExpectedProviderSessionID string
	RequireNoPendingSwitch    bool
	RequireIdleQueue          bool
	CreateWarmAttempt         bool
	MachineID                 string
	Adapter                   protocol.Adapter
	PartID                    string
	LocationID                string
	Isolation                 protocol.LocationIsolation
	WorktreePath              string
	DesiredConfig             map[string]string
	ExplicitFullPermission    bool
	Anchor                    *protocol.ProjectAnchorConfig
	AnchorCapability          string
	SealPrompt                string
	LeaseTTLMs                int64
}

// BeginRolloverSealResult holds the created warm seal attempt (if any) and emitted events.
type BeginRolloverSealResult struct {
	Attempt *AttemptRecord
	State   TaskRolloverState
	Events  []protocol.EventRecord
}

// BeginRolloverSeal atomically verifies task eligibility, idleness, and single-flight rollover run
// ownership, emits session.rollover(sealing), and optionally creates the hidden rollover_seal attempt.
func (s *Store) BeginRolloverSeal(ctx context.Context, p BeginRolloverSealParams) (BeginRolloverSealResult, error) {
	var res BeginRolloverSealResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, prefAdapter string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, preferred_adapter, active_attempt_id, archived_at, latest_delivery_id
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &prefAdapter, &activeAtt, &archivedAt, &latestDlv)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if projectID == protocol.PAProjectID ||
			protocol.Adapter(prefAdapter) == protocol.AdapterSSHDeploy ||
			protocol.Adapter(prefAdapter) == protocol.AdapterManual {
			return fmt.Errorf("%w: task %s is not eligible for linear rollover", ErrForbidden, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskActive, p.TaskID, activeAtt.String)
		}

		// Ensure latest visible attempt is not blocked on needs_verification
		if _, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, false, ""); err != nil {
			return err
		}

		var openApprovals int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals
			WHERE task_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
		`, p.TaskID).Scan(&openApprovals); err != nil {
			return err
		}
		if openApprovals > 0 {
			return fmt.Errorf("%w: task %s has %d open approvals", ErrConflict, p.TaskID, openApprovals)
		}

		if p.RequireIdleQueue {
			var queuedCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCount); err != nil {
				return err
			}
			if queuedCount > 0 {
				return fmt.Errorf("%w: task %s has %d queued inputs", ErrConflict, p.TaskID, queuedCount)
			}
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			return fmt.Errorf("%w: rollover run %s already in progress", ErrConflict, st.ActiveRunID)
		}
		if p.RequireNoPendingSwitch && st.PendingSwitch != nil {
			return fmt.Errorf("%w: pending switch already staged for task %s", ErrConflict, p.TaskID)
		}

		st.ActiveRunID = p.RunID
		st.ActivePhase = RolloverPhaseSealing
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""

		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, p.TaskID, 0)
		evSeal, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          p.RunID,
			Trigger:        p.Trigger,
			Status:         protocol.RolloverStatusSealing,
			Generation:     p.TargetGeneration,
			NodeID:         p.TargetNodeID,
			UsedBefore:     p.UsedBefore,
			CoveredFromSeq: covFromSeq,
			CoveredToSeq:   covToSeq,
			CoveredFromMs:  covFromMs,
			CoveredToMs:    covToMs,
		}, now)
		if err != nil {
			return err
		}
		res.Events = append(res.Events, evSeal)

		if p.CreateWarmAttempt {
			wt := strings.TrimSpace(p.WorktreePath)
			baseSHA := ""
			if wt == "" {
				wt, baseSHA = lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, p.MachineID, p.LocationID, p.PartID)
			} else {
				baseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, p.MachineID, wt)
			}
			tp := map[string]any{
				"prompt":                p.SealPrompt,
				"rolloverRunId":         p.RunID,
				"rolloverTrigger":       string(p.Trigger),
				"rolloverTargetGen":     p.TargetGeneration,
				"rolloverTargetNodeId":  p.TargetNodeID,
				"rolloverUserHint":      p.UserHint,
				"temporaryThoughtLevel": "low",
			}
			if expSID := strings.TrimSpace(p.ExpectedProviderSessionID); expSID != "" {
				tp["rolloverExpectedProviderSessionId"] = expSID
			}
			if p.UsedBefore != nil {
				tp["rolloverUsedBefore"] = *p.UsedBefore
			}
			if p.ExplicitFullPermission || protocol.IsAgyYoloMode(p.Adapter, p.DesiredConfig["mode"]) {
				tp["explicitFullPermission"] = true
			}
			att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
				TaskID:           p.TaskID,
				ProjectID:        projectID,
				MachineID:        p.MachineID,
				Adapter:          p.Adapter,
				PartID:           p.PartID,
				LocationID:       p.LocationID,
				Isolation:        p.Isolation,
				TriggerKind:      protocol.TriggerRolloverSeal,
				TriggerPayload:   tp,
				Prompt:           p.SealPrompt,
				WorktreePath:     wt,
				BaseSHA:          baseSHA,
				InputDeliveryID:  strings.TrimSpace(latestDlv.String),
				DesiredConfig:    p.DesiredConfig,
				Anchor:           p.Anchor,
				AnchorCapability: p.AnchorCapability,
				ForceNewSession:  false,
				LeaseTTLMs:       p.LeaseTTLMs,
				ActorKind:        protocol.ActorSystem,
				ActorID:          "rollover",
				Now:              now,
			})
			if err != nil {
				return err
			}
			st.ActiveAttemptID = att.AttemptID
			res.Attempt = &att
			res.Events = append(res.Events, evAtt)
		}

		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		res.State = st
		return nil
	})
	return res, err
}

// CommitColdRolloverSealParams configures a single-transaction attempt-less cold seal
// (eliminating the Begin -> Commit orphan-recovery race window; P1 #4).
type CommitColdRolloverSealParams struct {
	TaskID                 string
	Pending                TaskRolloverPendingSwitch
	UsedBefore             *int64
	Reason                 string
	RequireNoPendingSwitch bool
	RequireIdleQueue       bool
}

// CommitColdRolloverSeal atomically verifies task eligibility, idleness, and single-flight
// ownership, persists pendingSwitch, arms pending_queue_drain if queued inputs already exist
// (P0 #3), and emits session.rollover(sealing) + session.rollover(sealed) in ONE write tx.
func (s *Store) CommitColdRolloverSeal(ctx context.Context, p CommitColdRolloverSealParams) ([]protocol.EventRecord, error) {
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, prefAdapter string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, preferred_adapter, active_attempt_id, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &prefAdapter, &activeAtt, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if projectID == protocol.PAProjectID ||
			protocol.Adapter(prefAdapter) == protocol.AdapterSSHDeploy ||
			protocol.Adapter(prefAdapter) == protocol.AdapterManual {
			return fmt.Errorf("%w: task %s is not eligible for linear rollover", ErrForbidden, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskActive, p.TaskID, activeAtt.String)
		}
		if _, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, false, ""); err != nil {
			return err
		}
		var openApprovals int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals
			WHERE task_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
		`, p.TaskID).Scan(&openApprovals); err != nil {
			return err
		}
		if openApprovals > 0 {
			return fmt.Errorf("%w: task %s has %d open approvals", ErrConflict, p.TaskID, openApprovals)
		}
		var queuedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
		`, p.TaskID).Scan(&queuedCount); err != nil {
			return err
		}
		if p.RequireIdleQueue && queuedCount > 0 {
			return fmt.Errorf("%w: task %s has %d queued inputs", ErrConflict, p.TaskID, queuedCount)
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			return fmt.Errorf("%w: rollover run %s already in progress", ErrConflict, st.ActiveRunID)
		}
		if p.RequireNoPendingSwitch && st.PendingSwitch != nil {
			return fmt.Errorf("%w: pending switch already staged for task %s", ErrConflict, p.TaskID)
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, p.TaskID, 0)
		pCopy := p.Pending
		if pCopy.CoveredFromSeq <= 0 {
			pCopy.CoveredFromSeq = covFromSeq
			pCopy.CoveredToSeq = covToSeq
			pCopy.CoveredFromMs = covFromMs
			pCopy.CoveredToMs = covToMs
		}
		if pCopy.CandidateSpineItem != nil && pCopy.CandidateSpineItem.CoveredFromSeq <= 0 {
			spCopy := *pCopy.CandidateSpineItem
			spCopy.CoveredFromSeq = pCopy.CoveredFromSeq
			spCopy.CoveredToSeq = pCopy.CoveredToSeq
			spCopy.CoveredFromMs = pCopy.CoveredFromMs
			spCopy.CoveredToMs = pCopy.CoveredToMs
			pCopy.CandidateSpineItem = &spCopy
		}
		st.PendingSwitch = &pCopy
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		if queuedCount > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, p.TaskID); err != nil {
				return err
			}
		}

		usedBefore := p.UsedBefore
		if usedBefore == nil && p.Pending.UsedBefore > 0 {
			v := p.Pending.UsedBefore
			usedBefore = &v
		}
		evSealing, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealing,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			UsedBefore:     usedBefore,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		if err != nil {
			return err
		}
		var sealTitle, sealSummary string
		var sealTags []string
		if sp := pCopy.CandidateSpineItem; sp != nil {
			sealTitle = firstNonEmptyTrimmed(sp.Title, sp.OneLiner)
			sealTags = protocol.NormalizeNodeTags(sp.Tags, protocol.MaxRolloverNodeTags)
			sealSummary = firstNonEmptyTrimmed(sp.Summary, sp.OneLiner)
		}
		evSealed, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealed,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			Title:          sealTitle,
			Tags:           sealTags,
			Summary:        sealSummary,
			UsedBefore:     usedBefore,
			Reason:         p.Reason,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		if err != nil {
			return err
		}
		events = append(events, evSealing, evSealed)
		return nil
	})
	return events, err
}

// CommitRolloverSeal atomically persists the staged pendingSwitch and emits session.rollover(sealed)
// ONLY when task_rollover_state STILL owns pending.RunID in active_phase="sealing" and matching
// active_attempt_id (preventing preempted/cancelled runs from resurrecting via cold fallback).
// Also arms durable pending_queue_drain=1 in the same tx when queued inputs already exist (P0 #3).
func (s *Store) CommitRolloverSeal(
	ctx context.Context,
	taskID string,
	pending TaskRolloverPendingSwitch,
	expectedAttemptID string,
	reason string,
) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != pending.RunID || st.ActivePhase != RolloverPhaseSealing {
			return fmt.Errorf("%w: rollover seal run %s is no longer active (active=%q phase=%q)", ErrConflict, pending.RunID, st.ActiveRunID, st.ActivePhase)
		}
		if st.ActiveAttemptID != expectedAttemptID {
			return fmt.Errorf("%w: rollover seal attempt %q does not match active %q", ErrConflict, expectedAttemptID, st.ActiveAttemptID)
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		var sealFirstSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MIN(seq), 0)
			FROM events
			WHERE task_id = ? AND kind = ? AND json_extract(payload_json, '$.runId') = ?
		`, taskID, string(protocol.EventSessionRollover), pending.RunID).Scan(&sealFirstSeq)
		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, taskID, sealFirstSeq)
		pCopy := pending
		if pCopy.CoveredFromSeq <= 0 {
			pCopy.CoveredFromSeq = covFromSeq
			pCopy.CoveredToSeq = covToSeq
			pCopy.CoveredFromMs = covFromMs
			pCopy.CoveredToMs = covToMs
		}
		if pCopy.CandidateSpineItem != nil && pCopy.CandidateSpineItem.CoveredFromSeq <= 0 {
			spCopy := *pCopy.CandidateSpineItem
			spCopy.CoveredFromSeq = pCopy.CoveredFromSeq
			spCopy.CoveredToSeq = pCopy.CoveredToSeq
			spCopy.CoveredFromMs = pCopy.CoveredFromMs
			spCopy.CoveredToMs = pCopy.CoveredToMs
			pCopy.CandidateSpineItem = &spCopy
		}
		st.PendingSwitch = &pCopy
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		// P0 #3: If user messages already queued while :seal was running, persist pending_queue_drain=1
		// atomically inside this commit tx so a Hub restart before drain still recovers into lazy :renew!
		var queuedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
		`, taskID).Scan(&queuedCount); err != nil {
			return err
		}
		if queuedCount > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, taskID); err != nil {
				return err
			}
		}
		var usedBefore *int64
		if pending.UsedBefore > 0 {
			v := pending.UsedBefore
			usedBefore = &v
		}
		var sealTitle, sealSummary string
		var sealTags []string
		if sp := pending.CandidateSpineItem; sp != nil {
			sealTitle = firstNonEmptyTrimmed(sp.Title, sp.OneLiner)
			sealTags = protocol.NormalizeNodeTags(sp.Tags, protocol.MaxRolloverNodeTags)
			sealSummary = firstNonEmptyTrimmed(sp.Summary, sp.OneLiner)
		}
		ev, err = emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealed,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			Title:          sealTitle,
			Tags:           sealTags,
			Summary:        sealSummary,
			UsedBefore:     usedBefore,
			Reason:         reason,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		return err
	})
	return ev, err
}

// InterruptRolloverRun clears active seal state via strict CAS on (active_run_id, active_attempt_id)
// without arming pendingSwitch and emits session.rollover(interrupted).
// When drainSteerInputID is non-empty, sets pending_queue_drain=1 targeting that steered input;
// when empty (e.g. human Stop), clears pending_queue_drain so queued items are preserved without auto-draining.
func (s *Store) InterruptRolloverRun(
	ctx context.Context,
	taskID, runID, expectedAttemptID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore *int64,
	reason string,
	drainSteerInputID string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	drainSteerInputID = strings.TrimSpace(drainSteerInputID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		if drainSteerInputID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, drainSteerInputID, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, taskID); err != nil {
				return err
			}
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusInterrupted,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     reason,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// FailRolloverSeal clears active seal state via strict CAS and emits session.rollover(failed).
func (s *Store) FailRolloverSeal(
	ctx context.Context,
	taskID, runID, expectedAttemptID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore *int64,
	reason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseSealing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusFailed,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     reason,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// StartRolloverRenewParams configures Form B lazy :renew while atomically holding a user turn.
type StartRolloverRenewParams struct {
	TaskID                 string
	ExistingHeldInputID    string
	HoldFollowup           *SubmitFollowupParams
	HoldAnnotations        *DispatchAnnotationsParams
	MachineID              string
	Adapter                protocol.Adapter
	PartID                 string
	LocationID             string
	Isolation              protocol.LocationIsolation
	RouteExplicit          bool
	DesiredConfig          map[string]string
	ExplicitFullPermission bool
	RequiredResources      []string
	Anchor                 *protocol.ProjectAnchorConfig
	AnchorCapability       string
	LeaseTTLMs             int64
	HandoffPromptOverride  string
	FallbackHeaderOverride string
}

// StartRolloverRenewResult returns the hidden :renew attempt, held PendingInput (if newly inserted),
// locked prior agent sessions to close on runners, and all emitted events.
type StartRolloverRenewResult struct {
	Started                 bool
	BusWakeAlreadyDelivered bool
	Task                    protocol.TaskSummary
	RenewAttempt   *AttemptRecord
	HeldInput      *protocol.PendingInput
	QueuedAnnCount int
	ClosedSessions []AgentSessionRecord
	Events         []protocol.EventRecord
}

// StartRolloverRenew atomically transitions a task with pendingSwitch into Form B lazy :renew:
// 1. Verifies task is idle and pendingSwitch is staged with no active_run_id or pendingSettlement.
// 2. Optionally holds the incoming user followup or annotation batch at position 1 in task_pending_inputs.
// 3. Locks & clears all prior agent_sessions for taskID (Lody Hard Trap #1).
// 4. Creates a hidden rollover_renew attempt on a fresh wb_session_id (reusing worktree ONLY on matching machine/location).
// 5. Emits session.rollover(switching).
// If task is busy or has no pendingSwitch (race), returns Started=false without error so caller can proceed normally.
func (s *Store) StartRolloverRenew(ctx context.Context, p StartRolloverRenewParams) (StartRolloverRenewResult, error) {
	var res StartRolloverRenewResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var busWakeReceipt BusWakeReceipt
		if p.HoldFollowup != nil {
			busWakeTicketID := stringField(p.HoldFollowup.PayloadExtra, "busWakeTicketId")
			busWakeReceipt = BusWakeReceipt{
				TicketID:         busWakeTicketID,
				TaskID:           p.TaskID,
				ConsumedMsgIDs:   extractStringSlice(p.HoldFollowup.PayloadExtra, "busWakeConsumedMsgIds"),
				ConsumedFeedSeqs: extractInt64Slice(p.HoldFollowup.PayloadExtra, "busWakeConsumedFeedSeqs"),
				HasExplicitSet:   boolField(p.HoldFollowup.PayloadExtra, "busWakeHasExplicitSet"),
				RequeueRemaining: boolField(p.HoldFollowup.PayloadExtra, "busWakeRequeueRemaining"),
			}
			if busWakeTicketID != "" {
				if delivered, wErr := hasBusWakeReceiptTx(ctx, tx, busWakeTicketID); wErr != nil {
					return wErr
				} else if delivered {
					res.BusWakeAlreadyDelivered = true
					return nil
				}
			}
		}
		var projectID, taskStateStr, prefAdapter, desiredCfgJSON, reqResJSON string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &activeAtt, &latestDlv, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		requireIdle := p.HoldFollowup != nil && p.HoldFollowup.RequireIdleUncancelled
		if requireIdle && protocol.TaskState(taskStateStr) == protocol.TaskStateCancelled {
			return fmt.Errorf("%w: task %s", ErrTaskCancelled, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			if requireIdle {
				return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskBusy, p.TaskID, activeAtt.String)
			}
			return nil
		}
		if requireIdle {
			var queuedCnt int
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCnt); qErr != nil {
				return qErr
			}
			if queuedCnt > 0 {
				return fmt.Errorf("%w: task %s has %d queued input(s)", ErrTaskBusy, p.TaskID, queuedCnt)
			}
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			if requireIdle {
				return fmt.Errorf("%w: task %s has active rollover run", ErrTaskBusy, p.TaskID)
			}
			return nil
		}
		if st.PendingSwitch == nil {
			return nil
		}
		pending := *st.PendingSwitch

		// Enforce needs_verification gate before starting renew if this was triggered by a direct user turn.
		var verifiedSite bool
		var verifiedAttemptID string
		if p.HoldFollowup != nil {
			verifiedSite = p.HoldFollowup.VerifiedSite
			verifiedAttemptID = p.HoldFollowup.VerifiedAttemptID
		} else if p.HoldAnnotations != nil {
			verifiedSite = p.HoldAnnotations.VerifiedSite
			verifiedAttemptID = p.HoldAnnotations.VerifiedAttemptID
		}
		lastAtt, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, verifiedSite, verifiedAttemptID)
		if err != nil {
			return err
		}
		if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
			if err := resetParentChildNotificationBackoffTx(ctx, tx, p.TaskID); err != nil {
				return err
			}
			if err := releaseQueuedAnnotationsTx(ctx, tx, lastAtt.AttemptID); err != nil {
				return err
			}
		}

		heldInputID := strings.TrimSpace(p.ExistingHeldInputID)
		effectiveAdapter := p.Adapter
		if effectiveAdapter == "" {
			effectiveAdapter = protocol.Adapter(prefAdapter)
		}
		renewCfg := map[string]string{}
		explicitFull := p.ExplicitFullPermission

		// Hold incoming followup at position 1 inside the SAME transaction.
		if p.HoldFollowup != nil {
			fp := *p.HoldFollowup
			if fp.Mode == "" {
				fp.Mode = protocol.FollowupModeQueue
			}
			if fp.Source == "" {
				fp.Source = protocol.PendingSourceHuman
			}
			if fp.ActorKind == "" {
				fp.ActorKind = protocol.ActorHuman
			}
			if fp.ActorID == "" {
				fp.ActorID = string(fp.ActorKind)
			}
			prevAdp := protocol.Adapter(prefAdapter)
			adp := fp.Adapter
			if adp == "" {
				adp = prevAdp
			}
			effectiveAdapter = adp
			mergedCfg, err := followupConfigTx(ctx, tx, p.TaskID, prevAdp, desiredCfgJSON, fp.DesiredConfig, adp, fp.ExplicitFullPermission)
			if err != nil {
				return err
			}
			for k, v := range mergedCfg {
				renewCfg[k] = v
			}
			explicitFull = fp.ExplicitFullPermission || protocol.IsAgyYoloMode(adp, mergedCfg["mode"])

			reqResources := fp.RequiredResources
			if reqResources == nil {
				reqResources = []string{}
				if reqResJSON != "" {
					_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
				}
			}
			if fp.ActorKind == protocol.ActorHuman {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET auto_hop_count = 0, trace_id = ? WHERE task_id = ?
				`, newTraceID(), p.TaskID); err != nil {
					return err
				}
			} else if fp.PayloadExtra != nil {
				if _, hasHop := fp.PayloadExtra["busWakeAutoHopCount"]; hasHop {
					hopVal := int(int64Field(fp.PayloadExtra, "busWakeAutoHopCount"))
					if hopVal < 0 {
						hopVal = 0
					}
					traceVal := stringField(fp.PayloadExtra, "busWakeTraceId")
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks
						SET auto_hop_count = ?,
						    trace_id = COALESCE(NULLIF(?, ''), trace_id)
						WHERE task_id = ?
					`, hopVal, traceVal, p.TaskID); err != nil {
						return err
					}
				}
			}
			userPayload := sanitizeUserPendingPayload(fp.PayloadExtra)
			delete(userPayload, "busWakeConsumedMsgIds")
			delete(userPayload, "busWakeConsumedFeedSeqs")
			delete(userPayload, "busWakeHasExplicitSet")
			delete(userPayload, "busWakeRequeueRemaining")
			userPayload["prompt"] = fp.Body
			userPayload["mode"] = fp.Mode
			followupProv := fp.InputProvenance
			if !followupProv.IsValid() {
				followupProv = InferInputProvenance(
					fp.ActorKind, fp.ActorID, fp.TriggerKind, fp.PayloadExtra,
					fp.RunnerParentGuard != nil, fp.ChildNotification != nil, fp.ReviewGateStepClear != nil, false,
				)
			}
			queuedRoute := &PendingInputRoute{
				MachineID:              fp.MachineID,
				Adapter:                adp,
				PartID:                 fp.PartID,
				LocationID:             fp.LocationID,
				Isolation:              fp.Isolation,
				RouteExplicit:          fp.RouteExplicit,
				DesiredConfig:          mergedCfg,
				ExplicitFullPermission: explicitFull,
				RequiredResources:      reqResources,
				WorktreePath:           fp.WorktreePath,
				BaseSHA:                fp.BaseSHA,
				InputDeliveryID:        fp.InputDeliveryID,
				AnchorCapability:       fp.AnchorCapability,
				Anchor:                 fp.Anchor,
				ForceNewSession:        false, // Reuse the brand-new session that :renew opens!
				DisableBusMirror:       fp.DisableBusMirror,
				TriggerKind:            fp.TriggerKind,
				ActorKind:              fp.ActorKind,
				ActorID:                fp.ActorID,
				InputProvenance:        followupProv,
			}
			routeVal, err := marshalPendingInputRoute(queuedRoute)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
				WHERE task_id = ? AND state = 'queued'
			`, now, p.TaskID); err != nil {
				return err
			}
			payloadBytes, err := json.Marshal(userPayload)
			if err != nil {
				return err
			}
			heldInputID = newID("inp")
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_pending_inputs (
					input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
				) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, 1, 'queued', ?, ?)
			`, heldInputID, p.TaskID, projectID, string(fp.Source), fp.Body, string(payloadBytes), routeVal, now, now); err != nil {
				return err
			}
			if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:    heldInputID,
				TaskID:     p.TaskID,
				ActorKind:  fp.ActorKind,
				ActorID:    fp.ActorID,
				Provenance: followupProv,
				RawBody:    fp.Body,
				CreatedAt:  now,
			}); rErr != nil {
				return rErr
			} else if fp.ActorKind == protocol.ActorHuman && followupProv.IsTrustedHuman() &&
				fp.RunnerParentGuard == nil && fp.ChildNotification == nil && fp.ReviewGateStepClear == nil &&
				(rec.HasVerifiedHuman || (fp.Adapter != "" && fp.Adapter != prevAdp) || (fp.DesiredConfig != nil && (strings.TrimSpace(fp.DesiredConfig["model"]) != "" || strings.TrimSpace(fp.DesiredConfig["effort"]) != ""))) {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			evQ, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.TaskID,
				ProjectID:  projectID,
				TaskID:     p.TaskID,
				ActorKind:  fp.ActorKind,
				ActorID:    fp.ActorID,
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":  "enqueued",
					"inputId": heldInputID,
					"kind":    protocol.PendingInputFollowup,
					"source":  fp.Source,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evQ)
			res.HeldInput = &protocol.PendingInput{
				InputID:   heldInputID,
				TaskID:    p.TaskID,
				ProjectID: projectID,
				Kind:      protocol.PendingInputFollowup,
				Source:    fp.Source,
				Body:      fp.Body,
				Payload:   userPayload,
				Position:  1,
				State:     protocol.PendingInputQueued,
				CreatedAt: now,
				UpdatedAt: now,
			}
		} else if p.HoldAnnotations != nil {
			ap := *p.HoldAnnotations
			uniqueIDs := dedupeStrings(ap.AnnotationIDs)
			if len(uniqueIDs) == 0 {
				return fmt.Errorf("%w: annotationIds is required", ErrInvalidInput)
			}
			if ap.ActorID == "" {
				ap.ActorID = "human"
			}
			placeholders := make([]string, len(uniqueIDs))
			args := make([]any, 0, len(uniqueIDs)+1)
			args = append(args, p.TaskID)
			for i, id := range uniqueIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			inList := strings.Join(placeholders, ",")
			updRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
				UPDATE annotations SET status = 'queued'
				WHERE task_id = ? AND status = 'open' AND annotation_id IN (%s)
			`, inList), args...)
			if err != nil {
				return err
			}
			affected, _ := updRes.RowsAffected()
			if int(affected) != len(uniqueIDs) {
				return fmt.Errorf("%w: expected %d open annotations on task %s, matched %d", ErrConflict, len(uniqueIDs), p.TaskID, affected)
			}
			res.QueuedAnnCount = int(affected)

			anRows, err := tx.QueryContext(ctx, fmt.Sprintf(`
				SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
				       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
				       resolution_note, created_at, resolved_at
				FROM annotations
				WHERE task_id = ? AND annotation_id IN (%s)
				ORDER BY created_at ASC
			`, inList), args...)
			if err != nil {
				return err
			}
			var anns []protocol.AnnotationView
			hasRyugi, hasDiff := false, false
			deliveryIDSet := map[string]bool{}
			deliveryIDs := []string{}
			for anRows.Next() {
				an, err := scanAnnotationView(anRows)
				if err != nil {
					anRows.Close()
					return err
				}
				if an.Source == protocol.AnnotationSourceRyugi {
					hasRyugi = true
				} else if an.Source == protocol.AnnotationSourceDiffDrawer {
					hasDiff = true
				}
				if an.DeliveryID != "" && !deliveryIDSet[an.DeliveryID] {
					deliveryIDSet[an.DeliveryID] = true
					deliveryIDs = append(deliveryIDs, an.DeliveryID)
				}
				anns = append(anns, an)
			}
			anRows.Close()

			prompt, annHumanSpans := buildAnnotationBatchPromptWithSpans(anns, ap.Message)
			annActorKind := ap.ActorKind
			if annActorKind == "" {
				annActorKind = protocol.ActorHuman
			}
			annProv := protocol.InputProvenanceHumanAnnotation
			if annActorKind != protocol.ActorHuman {
				annProv = InferInputProvenance(annActorKind, ap.ActorID, protocol.TriggerAnnotationBatch, nil, false, false, false, false)
				if annProv.IsTrustedHuman() {
					annProv = protocol.InputProvenanceSystem
				}
			}
			source := protocol.PendingSourceHuman
			if annActorKind != protocol.ActorHuman {
				switch annActorKind {
				case protocol.ActorPA:
					source = protocol.PendingSourcePA
				case protocol.ActorAgent:
					source = protocol.PendingSourceAgent
				default:
					source = protocol.PendingSourceSystem
				}
			} else if hasRyugi && !hasDiff {
				source = protocol.PendingSourceRyugi
			} else if hasDiff {
				source = protocol.PendingSourceDiffDrawer
			}
			if ap.Adapter != "" {
				effectiveAdapter = ap.Adapter
			}
			if desiredCfgJSON != "" {
				_ = json.Unmarshal([]byte(desiredCfgJSON), &renewCfg)
				if protocol.IsFullBypassMode(renewCfg["mode"]) {
					if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
						renewCfg["mode"] = "yolo"
					} else {
						delete(renewCfg, "mode")
					}
				}
			}
			explicitFull = ap.ExplicitFullPermission || protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"])
			inputDlv := ap.InputDeliveryID
			if inputDlv == "" && latestDlv.Valid {
				inputDlv = latestDlv.String
			}
			payload := map[string]any{
				"annotationIds": uniqueIDs,
				"deliveryIds":   deliveryIDs,
				"prompt":        prompt,
				"message":       ap.Message,
			}
			if explicitFull {
				payload["explicitFullPermission"] = true
			}
			annRoute := &PendingInputRoute{
				MachineID:              ap.MachineID,
				Adapter:                effectiveAdapter,
				DesiredConfig:          renewCfg,
				ExplicitFullPermission: explicitFull,
				RequiredResources:      ap.RequiredResources,
				WorktreePath:           ap.WorktreePath,
				BaseSHA:                ap.BaseSHA,
				InputDeliveryID:        inputDlv,
				AnchorCapability:       ap.AnchorCapability,
				Anchor:                 ap.Anchor,
				ForceNewSession:        false,
				ActorKind:              annActorKind,
				ActorID:                ap.ActorID,
				InputProvenance:        annProv,
			}
			routeVal, err := marshalPendingInputRoute(annRoute)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
				WHERE task_id = ? AND state = 'queued'
			`, now, p.TaskID); err != nil {
				return err
			}
			payloadBytes, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			heldInputID = newID("inp")
			bodySummary := fmt.Sprintf("批注包 (%d 条)", len(anns))
			if strings.TrimSpace(ap.Message) != "" {
				bodySummary += ": " + strings.TrimSpace(ap.Message)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_pending_inputs (
					input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
				) VALUES (?, ?, ?, 'annotation_batch', ?, ?, ?, ?, 1, 'queued', ?, ?)
			`, heldInputID, p.TaskID, projectID, string(source), bodySummary, string(payloadBytes), routeVal, now, now); err != nil {
				return err
			}
			if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:            heldInputID,
				TaskID:             p.TaskID,
				ActorKind:          annActorKind,
				ActorID:            ap.ActorID,
				Provenance:         annProv,
				RawBody:            prompt,
				ExplicitHumanSpans: annHumanSpans,
				CreatedAt:          now,
			}); rErr != nil {
				return rErr
			} else if annActorKind == protocol.ActorHuman && annProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			evQ, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.TaskID,
				ProjectID:  projectID,
				TaskID:     p.TaskID,
				ActorKind:  annActorKind,
				ActorID:    ap.ActorID,
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":        "annotation_batch_queued",
					"inputId":       heldInputID,
					"annotationIds": uniqueIDs,
					"deliveryIds":   deliveryIDs,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evQ)
			res.HeldInput = &protocol.PendingInput{
				InputID:   heldInputID,
				TaskID:    p.TaskID,
				ProjectID: projectID,
				Kind:      protocol.PendingInputAnnotationBatch,
				Source:    source,
				Body:      bodySummary,
				Payload:   payload,
				Position:  1,
				State:     protocol.PendingInputQueued,
				CreatedAt: now,
				UpdatedAt: now,
			}
		} else {
			// Using existing queued input: load config from p.DesiredConfig or task defaults.
			if len(p.DesiredConfig) > 0 {
				for k, v := range p.DesiredConfig {
					renewCfg[k] = v
				}
			} else if desiredCfgJSON != "" {
				_ = json.Unmarshal([]byte(desiredCfgJSON), &renewCfg)
				if protocol.IsFullBypassMode(renewCfg["mode"]) {
					if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
						renewCfg["mode"] = "yolo"
					} else {
						delete(renewCfg, "mode")
					}
				}
			}
			if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
				renewCfg["mode"] = "yolo"
				explicitFull = true
			}
		}

		// Lody Hard Trap #1: Atomically collect, lock, and clear provider_session_id on ALL prior agent_sessions
		// BEFORE creating the fresh rollover_renew session so stale resume IDs can NEVER pull back to old ACP sessions!
		sRows, err := tx.QueryContext(ctx, `
			SELECT wb_session_id, task_id, project_id, machine_id, adapter,
			       COALESCE(provider_session_id, ''), cwd, desired_config_json,
			       runtime_state, locked, last_activity_at, created_at
			FROM agent_sessions
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, p.TaskID)
		if err != nil {
			return err
		}
		for sRows.Next() {
			var rec AgentSessionRecord
			var adp, rstate string
			var locked int
			if err := sRows.Scan(
				&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
				&rec.ProviderSessionID, &rec.CWD, &rec.DesiredConfigJSON,
				&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
			); err != nil {
				sRows.Close()
				return err
			}
			rec.Adapter = protocol.SessionAdapter(adp)
			rec.RuntimeState = protocol.SessionRuntimeState(rstate)
			rec.Locked = locked != 0
			res.ClosedSessions = append(res.ClosedSessions, rec)
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return err
		}
		sRows.Close()

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, p.TaskID); err != nil {
			return fmt.Errorf("lock prior agent_sessions before renew: %w", err)
		}

		// Strictly scope worktree/CWD reuse to the target machine + location/part (never leak Machine A's path onto Machine B!).
		worktreePath, baseSHA := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, p.MachineID, p.LocationID, p.PartID)
		renewInputDlv := ""
		if latestDlv.Valid {
			renewInputDlv = strings.TrimSpace(latestDlv.String)
		}

		if strings.TrimSpace(p.HandoffPromptOverride) != "" {
			pending.HandoffPrompt = strings.TrimSpace(p.HandoffPromptOverride)
			if st.PendingSwitch != nil {
				st.PendingSwitch.HandoffPrompt = pending.HandoffPrompt
			}
		}
		if strings.TrimSpace(p.FallbackHeaderOverride) != "" {
			pending.FallbackHeader = strings.TrimSpace(p.FallbackHeaderOverride)
			if st.PendingSwitch != nil {
				st.PendingSwitch.FallbackHeader = pending.FallbackHeader
			}
		}

		tp := map[string]any{
			"prompt":                  pending.HandoffPrompt,
			"forceNewProviderSession": true,
			"temporaryThoughtLevel":   "low",
			"rolloverRunId":           pending.RunID,
			"rolloverTrigger":         string(pending.Trigger),
			"rolloverTargetGen":       pending.TargetGeneration,
			"rolloverTargetNodeId":    pending.TargetNodeID,
			"rolloverUsedBefore":      pending.UsedBefore,
			"rolloverHeldInputId":     heldInputID,
			// Retain the sealed facts for a fresh Working View if :renew fails.
			// Only successful renewal promotes them to the active generation.
			"rolloverSealedThrough": pending.SealedThroughAttNo,
			"rolloverCard":          pending.CandidateStateCard,
			"rolloverSpineItem":     pending.CandidateSpineItem,
			"rolloverUserHint":      pending.UserHint,
		}
		if worktreePath != "" {
			tp["preserveWorktree"] = true
		}
		if explicitFull || protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
			tp["explicitFullPermission"] = true
		}

		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           effectiveAdapter,
			PartID:            p.PartID,
			LocationID:        p.LocationID,
			Isolation:         p.Isolation,
			RouteExplicit:     p.RouteExplicit,
			TriggerKind:       protocol.TriggerRolloverRenew,
			TriggerPayload:    tp,
			Prompt:            pending.HandoffPrompt,
			WorktreePath:      worktreePath,
			BaseSHA:           baseSHA,
			InputDeliveryID:   renewInputDlv,
			DesiredConfig:     renewCfg,
			RequiredResources: p.RequiredResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   true,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         protocol.ActorSystem,
			ActorID:           "rollover",
			Now:               now,
		})
		if err != nil {
			return err
		}

		st.ActiveRunID = pending.RunID
		st.ActivePhase = RolloverPhaseRenewing
		st.ActiveAttemptID = att.AttemptID
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		var usedBefore *int64
		if pending.UsedBefore > 0 {
			v := pending.UsedBefore
			usedBefore = &v
		}
		evSwitch, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:      pending.RunID,
			Trigger:    pending.Trigger,
			Status:     protocol.RolloverStatusSwitching,
			Generation: pending.TargetGeneration,
			NodeID:     pending.TargetNodeID,
			UsedBefore: usedBefore,
		}, now)
		if err != nil {
			return err
		}

		task, err := loadTaskSummaryTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		receiptAttID := att.AttemptID
		if res.HeldInput != nil {
			// When the wakeup body is durably held in task_pending_inputs, failing :renew
			// before dispatch leaves the held input queued; do not roll back the receipt.
			receiptAttID = ""
		}
		busWakeReceipt.AttemptID = receiptAttID
		if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
			return err
		}
		res.Started = true
		res.Task = task
		res.RenewAttempt = &att
		res.Events = append(res.Events, evAtt, evSwitch)
		return nil
	})
	return res, err
}

// CommitRolloverRenewSuccess commits the new generation via strict CAS on (active_run_id, active_phase="renewing", active_attempt_id),
// resets peak/degraded counters, clears pendingSwitch & pendingSettlement, sets durable pending_queue_drain=1
// for heldInputID, and emits session.rollover(done). Returns (nil, nil) if already settled.
func (s *Store) CommitRolloverRenewSuccess(
	ctx context.Context,
	taskID, runID, expectedAttemptID, heldInputID string,
	usedAfter *int64,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		var usedBefore *int64
		var covFromSeq, covToSeq, covFromMs, covToMs int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			covFromSeq = ps.CoveredFromSeq
			covToSeq = ps.CoveredToSeq
			covFromMs = ps.CoveredFromMs
			covToMs = ps.CoveredToMs
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			if ps.CandidateStateCard != nil {
				st.StateCard = *ps.CandidateStateCard
			}
			if ps.CandidateSpineItem != nil {
				filtered := make([]SessionRolloverSpineItem, 0, len(st.Spine)+1)
				for _, item := range st.Spine {
					if item.Gen != ps.TargetGeneration {
						filtered = append(filtered, item)
					}
				}
				filtered = append(filtered, *ps.CandidateSpineItem)
				if len(filtered) > rolloverMaxSpineEntries {
					filtered = filtered[len(filtered)-rolloverMaxSpineEntries:]
				}
				st.Spine = filtered
			}
			if ps.SealedThroughAttNo > st.LastSealedAttemptNo {
				st.LastSealedAttemptNo = ps.SealedThroughAttNo
			}
		}

		var usedAfterVal int64
		if usedAfter != nil && *usedAfter > 0 {
			usedAfterVal = *usedAfter
		}
		st.Generation = targetGen
		st.ActiveNodeID = targetNodeID
		st.LastRolloverUsedTokens = usedAfterVal
		st.PeakUsedTokens = usedAfterVal // Hard Trap #6: reset peak to new generation's baseline!
		st.PeakUsageSessionKey = ""
		st.DegradedByNativeCompact = false
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Ensure held user input drains durably across crashes as well.
		var steerVal any
		if strings.TrimSpace(heldInputID) != "" {
			steerVal = strings.TrimSpace(heldInputID)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, steerVal, taskID); err != nil {
			return err
		}

		var doneTitle, doneSummary string
		var doneTags []string
		if len(st.Spine) > 0 {
			lastSp := st.Spine[len(st.Spine)-1]
			if lastSp.Gen == targetGen {
				doneTitle = firstNonEmptyTrimmed(lastSp.Title, lastSp.OneLiner)
				doneTags = protocol.NormalizeNodeTags(lastSp.Tags, protocol.MaxRolloverNodeTags)
				doneSummary = firstNonEmptyTrimmed(lastSp.Summary, lastSp.OneLiner)
			}
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:          runID,
			Trigger:        trigger,
			Status:         protocol.RolloverStatusDone,
			Generation:     targetGen,
			NodeID:         targetNodeID,
			Title:          doneTitle,
			Tags:           doneTags,
			Summary:        doneSummary,
			UsedBefore:     usedBefore,
			UsedAfter:      usedAfter,
			CoveredFromSeq: covFromSeq,
			CoveredToSeq:   covToSeq,
			CoveredFromMs:  covFromMs,
			CoveredToMs:    covToMs,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// CancelRolloverRenew cleanly settles a human Stop during :renew via strict CAS:
// locks any renew agent_session, clears pendingSwitch & active state, preserves held/queued
// items WITHOUT setting pending_queue_drain=1 (no auto-execution), and emits session.rollover(interrupted).
func (s *Store) CancelRolloverRenew(
	ctx context.Context,
	taskID, runID, expectedAttemptID, heldInputID, reason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		fallbackHeader := ""
		var usedBefore *int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			fallbackHeader = strings.TrimSpace(ps.FallbackHeader)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return err
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Preserve fallback metadata on held input if user manually triggers it later,
		// but explicitly do NOT enable pending_queue_drain on human Stop!
		if targetInputID := strings.TrimSpace(heldInputID); targetInputID != "" {
			attachRolloverFallbackToQueuedInputTx(ctx, tx, taskID, targetInputID, fallbackHeader, now)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, taskID); err != nil {
			return err
		}

		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusInterrupted,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     truncateRunes(reason, 200),
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

func attachRolloverFallbackToQueuedInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID, fallbackHeader string, now int64) {
	inputID = strings.TrimSpace(inputID)
	if inputID == "" {
		return
	}
	var routeRaw sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT route_json FROM task_pending_inputs
		WHERE task_id = ? AND input_id = ? AND state = 'queued'
	`, taskID, inputID).Scan(&routeRaw); err != nil {
		return
	}
	rt := parsePendingInputRoute(routeRaw)
	if rt == nil {
		rt = &PendingInputRoute{}
	}
	rt.ForceNewSession = true
	rt.PreserveWorktree = true
	if strings.TrimSpace(fallbackHeader) != "" {
		rt.RolloverFallbackHeader = strings.TrimSpace(fallbackHeader)
	}
	if routeVal, mErr := marshalPendingInputRoute(rt); mErr == nil {
		_, _ = tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET route_json = ?, updated_at = ?
			WHERE input_id = ?
		`, routeVal, now, inputID)
	}
}

// FailRolloverRenewAndPrepareFallback handles :renew failure OR steer preemption safely via strict CAS:
// locks any failed renew session, clears pendingSwitch & active state, stamps a compact fallback
// handoff header + ForceNewSession + PreserveWorktree onto targetInputID (e.g. steerInputID on steer,
// or heldInputID on execution failure), sets durable pending_queue_drain=1, and emits session.rollover(status).
// Returns (nil, nil) if already settled.
func (s *Store) FailRolloverRenewAndPrepareFallback(
	ctx context.Context,
	taskID, runID, expectedAttemptID, targetInputID string,
	status protocol.SessionRolloverStatus,
	errReason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	if !status.IsValid() {
		status = protocol.RolloverStatusFailed
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		fallbackHeader := ""
		var usedBefore *int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			fallbackHeader = strings.TrimSpace(ps.FallbackHeader)
		}

		// Lock any failed/steered renew agent_sessions so the fallback turn opens a clean fresh ACP session.
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return err
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Attach compact fallback handoff header & ForceNewSession onto the target queued input.
		resolvedInputID := strings.TrimSpace(targetInputID)
		if resolvedInputID == "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT input_id FROM task_pending_inputs
				WHERE task_id = ? AND state = 'queued'
				ORDER BY position ASC, created_at ASC LIMIT 1
			`, taskID).Scan(&resolvedInputID)
		}
		if resolvedInputID != "" {
			attachRolloverFallbackToQueuedInputTx(ctx, tx, taskID, resolvedInputID, fallbackHeader, now)
		}

		var steerVal any
		if resolvedInputID != "" {
			steerVal = resolvedInputID
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, steerVal, taskID); err != nil {
			return err
		}

		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     status,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     truncateRunes(errReason, 200),
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// ListRolloverTasksNeedingSettlement returns tasks with an unsettled rollover run or persisted
// PendingSettlement whose rollover attempt is no longer active on tasks.active_attempt_id,
// paired with the real persisted AttemptRecord so Hub settlement/recovery replays from ground truth.
func (s *Store) ListRolloverTasksNeedingSettlement(ctx context.Context) ([]RolloverSettlementCandidate, error) {
	var out []RolloverSettlementCandidate
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT r.task_id
			FROM task_rollover_state r
			JOIN tasks t ON t.task_id = r.task_id
			WHERE (r.active_run_id != '' OR COALESCE(r.pending_settlement_json, '') != '')
			  AND (
			    t.active_attempt_id IS NULL OR t.active_attempt_id = ''
			    OR (COALESCE(r.active_attempt_id, '') != '' AND t.active_attempt_id != r.active_attempt_id)
			  )
		`)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, id := range ids {
			st, err := loadTaskRolloverStateTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if st.ActiveRunID == "" && st.PendingSettlement == nil {
				continue
			}
			cand := RolloverSettlementCandidate{State: st}
			attID := st.ActiveAttemptID
			if attID == "" && st.PendingSettlement != nil {
				attID = st.PendingSettlement.AttemptID
			}
			if attID != "" {
				if att, aErr := loadAttemptRecordTx(ctx, tx, attID); aErr == nil {
					cand.ActiveAttempt = &att
				}
			}
			out = append(out, cand)
		}
		return nil
	})
	return out, err
}

// ListOrphanedRolloverTasks returns TaskRolloverState rows needing settlement or orphan cleanup.
func (s *Store) ListOrphanedRolloverTasks(ctx context.Context) ([]TaskRolloverState, error) {
	cands, err := s.ListRolloverTasksNeedingSettlement(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TaskRolloverState, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.State)
	}
	return out, nil
}
