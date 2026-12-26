package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"sort"
	"strings"
	"time"
)

// --- Per-task continuity state & atomic promotion ---

func isNonHumanActorIDPrefix(actorID string) bool {
	aid := strings.ToLower(strings.TrimSpace(actorID))
	for _, p := range []string{"bus:", "schedule:", "agent:", "review_gate:", "pa:", "system:", "cron:", "timer:", "webhook:"} {
		if strings.HasPrefix(aid, p) {
			return true
		}
	}
	return false
}

func defaultContinuityViewForTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.TaskContinuityView, error) {
	var projectID, createdBy, parentID, delegatedByAttID string
	var createdAt int64
	err := tx.QueryRowContext(ctx, `
		SELECT project_id, COALESCE(parent_task_id, ''), COALESCE(delegated_by_attempt_id, ''), created_by, created_at
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&projectID, &parentID, &delegatedByAttID, &createdBy, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return protocol.TaskContinuityView{}, err
	}

	// Inspect task.created event and initial attempt payload (if present) so pre-upgrade
	// bus:spawn:*, schedule:*, agent:*, and PA-created tasks never falsely recover as human_direct.
	var evActorKindStr, evActorID string
	evErr := tx.QueryRowContext(ctx, `
		SELECT actor_kind, actor_id
		FROM events
		WHERE task_id = ? AND kind = 'task.created'
		ORDER BY seq ASC
		LIMIT 1
	`, taskID).Scan(&evActorKindStr, &evActorID)
	if evErr != nil && !errors.Is(evErr, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, evErr
	}

	var initAttemptID, initTPJSON string
	tpErr := tx.QueryRowContext(ctx, `
		SELECT attempt_id, trigger_payload_json
		FROM attempts
		WHERE task_id = ? AND attempt_no = 1
		LIMIT 1
	`, taskID).Scan(&initAttemptID, &initTPJSON)
	if tpErr != nil && !errors.Is(tpErr, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, tpErr
	}
	var initTP map[string]any
	if strings.TrimSpace(initTPJSON) != "" {
		_ = json.Unmarshal([]byte(initTPJSON), &initTP)
	}

	var hasBusWake int
	if strings.TrimSpace(initAttemptID) != "" {
		bwErr := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM pa_action_receipts WHERE action = 'bus_wake' AND param_hash = ?)
		`, initAttemptID).Scan(&hasBusWake)
		if bwErr != nil && !errors.Is(bwErr, sql.ErrNoRows) {
			return protocol.TaskContinuityView{}, bwErr
		}
	}

	tier := protocol.ContinuityTierInteractive
	prov := protocol.InputProvenanceHumanDirect
	actorKind := protocol.ActorHuman
	actorID := strings.TrimSpace(evActorID)

	if projectID == protocol.PAProjectID && strings.TrimSpace(parentID) == "" {
		tier = protocol.ContinuityTierHebi8
		if actorID == "" {
			actorID = "human"
		}
	} else if strings.TrimSpace(parentID) != "" || strings.TrimSpace(delegatedByAttID) != "" {
		tier = protocol.ContinuityTierWorker
		if protocol.ActorKind(evActorKindStr) == protocol.ActorPA || protocol.TaskCreatedBy(createdBy) == protocol.TaskCreatedByPA {
			actorKind = protocol.ActorPA
			prov = protocol.InputProvenancePADispatch
		} else {
			actorKind = protocol.ActorAgent
			prov = protocol.InputProvenanceAgentDelegation
		}
	} else {
		// Top-level non-Hebi8 task: derive real actor/provenance from task.created + initial attempt + created_by.
		effActorKind := protocol.ActorKind(strings.TrimSpace(evActorKindStr))
		if effActorKind == "" {
			if initAK := strings.TrimSpace(stringField(initTP, "initiatorActorKind")); initAK != "" {
				effActorKind = protocol.ActorKind(initAK)
			}
		}
		if actorID == "" {
			actorID = strings.TrimSpace(stringField(initTP, "initiatorActorId"))
		}
		initSrc := strings.TrimSpace(stringField(initTP, "initiatorSource"))

		switch {
		case protocol.TaskCreatedBy(createdBy) == protocol.TaskCreatedByPA || effActorKind == protocol.ActorPA || initSrc == string(protocol.PendingSourcePA):
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorPA
			prov = protocol.InputProvenancePADispatch
		case effActorKind == protocol.ActorAgent || initSrc == string(protocol.PendingSourceAgent):
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorAgent
			prov = protocol.InputProvenanceAgentDelegation
		case (effActorKind != "" && effActorKind != protocol.ActorHuman) ||
			isNonHumanActorIDPrefix(actorID) ||
			hasBusWake > 0 ||
			initSrc == string(protocol.PendingSourceSystem) ||
			stringField(initTP, "busWakeTicketId") != "" ||
			stringField(initTP, "busWakeReason") != "":
			tier = protocol.ContinuityTierWorker
			actorKind = effActorKind
			if actorKind == "" || actorKind == protocol.ActorHuman {
				actorKind = protocol.ActorSystem
			}
			prov = InferInputProvenance(actorKind, actorID, protocol.TriggerInitial, initTP, false, false, false, hasBusWake > 0)
			if prov.IsTrustedHuman() {
				prov = protocol.InputProvenanceSystem
			}
		case protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByHuman &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByCLI &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByTemplate &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByAnnotation:
			// Unknown legacy origin: never default to verified human_direct.
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorSystem
			prov = protocol.InputProvenanceSystem
		}
	}
	if actorID == "" {
		actorID = string(actorKind)
	}
	return protocol.TaskContinuityView{
		TaskID:           taskID,
		Tier:             tier,
		OriginActorKind:  actorKind,
		OriginActorID:    actorID,
		OriginProvenance: prov,
		PolicyRev:        1,
		RuntimeEpoch:     1,
		UpdatedAt:        createdAt,
	}, nil
}

func loadTaskContinuityStateTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.TaskContinuityView, error) {
	var v protocol.TaskContinuityView
	var tierStr, originActorKind, originActorID, originProv, promotedFrom, promotedBy string
	var promotedAt sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT task_id, tier, origin_actor_kind, origin_actor_id, origin_provenance,
		       policy_rev, runtime_epoch, promoted_from_tier, promoted_by_input_id, promoted_at, updated_at
		FROM task_continuity_state
		WHERE task_id = ?
	`, taskID).Scan(
		&v.TaskID, &tierStr, &originActorKind, &originActorID, &originProv,
		&v.PolicyRev, &v.RuntimeEpoch, &promotedFrom, &promotedBy, &promotedAt, &v.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultContinuityViewForTaskTx(ctx, tx, taskID)
	}
	if err != nil {
		return v, err
	}
	v.Tier = protocol.ContinuityTier(tierStr)
	v.OriginActorKind = protocol.ActorKind(originActorKind)
	v.OriginActorID = originActorID
	v.OriginProvenance = protocol.InputProvenanceKind(originProv)
	v.PromotedFromTier = protocol.ContinuityTier(promotedFrom)
	v.PromotedByInputID = promotedBy
	if promotedAt.Valid && promotedAt.Int64 > 0 {
		ts := promotedAt.Int64
		v.PromotedAt = &ts
	}
	return v, nil
}

func initTaskContinuityStateTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	tier protocol.ContinuityTier,
	actorKind protocol.ActorKind,
	actorID string,
	provenance protocol.InputProvenanceKind,
	now int64,
) error {
	if !tier.IsValid() {
		tier = protocol.ContinuityTierInteractive
	}
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_continuity_state (
			task_id, tier, origin_actor_kind, origin_actor_id, origin_provenance,
			policy_rev, runtime_epoch, promoted_from_tier, promoted_by_input_id, promoted_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 1, 1, '', '', NULL, ?)
		ON CONFLICT(task_id) DO NOTHING
	`, taskID, string(tier), string(actorKind), strings.TrimSpace(actorID), string(provenance), now)
	return err
}

// promoteWorkerToInteractiveTx atomically promotes a Worker task to Interactive continuity inside
// the caller's BEGIN IMMEDIATE input transaction using CAS on policy_rev. Never auto-demotes.
func promoteWorkerToInteractiveTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	inputID string,
	now int64,
) (bool, error) {
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	st, err := loadTaskContinuityStateTx(ctx, tx, taskID)
	if err != nil {
		return false, err
	}
	if st.Tier != protocol.ContinuityTierWorker {
		return false, nil
	}
	// Ensure row exists before CAS update (for legacy pre-migration worker tasks).
	if err := initTaskContinuityStateTx(ctx, tx, taskID, st.Tier, st.OriginActorKind, st.OriginActorID, st.OriginProvenance, now); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE task_continuity_state
		SET tier = ?,
		    policy_rev = policy_rev + 1,
		    promoted_from_tier = ?,
		    promoted_by_input_id = ?,
		    promoted_at = COALESCE(promoted_at, ?),
		    updated_at = ?
		WHERE task_id = ? AND tier = ? AND policy_rev = ?
	`, string(protocol.ContinuityTierInteractive), string(protocol.ContinuityTierWorker),
		strings.TrimSpace(inputID), now, now, taskID, string(protocol.ContinuityTierWorker), st.PolicyRev)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func bumpTaskRuntimeEpochTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	st, err := loadTaskContinuityStateTx(ctx, tx, taskID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if err := initTaskContinuityStateTx(ctx, tx, taskID, st.Tier, st.OriginActorKind, st.OriginActorID, st.OriginProvenance, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_continuity_state
		SET runtime_epoch = runtime_epoch + 1, updated_at = ?
		WHERE task_id = ?
	`, now, taskID)
	return err
}

// GetTaskContinuityState returns the continuity tier, provenance, policy revision, and promotion metadata for taskID.
func (s *Store) GetTaskContinuityState(ctx context.Context, taskID string) (protocol.TaskContinuityView, error) {
	var out protocol.TaskContinuityView
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadTaskContinuityStateTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

// --- Attributed Context Inputs ---

type recordContextInputTxParams struct {
	InputID            string
	TaskID             string
	AttemptID          string
	ActorKind          protocol.ActorKind
	ActorID            string
	Provenance         protocol.InputProvenanceKind
	RawBody            string
	ExplicitHumanSpans []byteSpan
	CreatedAt          int64
	MaybeExisting      bool
}

func recordContextInputTx(ctx context.Context, tx *sql.Tx, p recordContextInputTxParams) (protocol.ContextInputRecord, error) {
	var rec protocol.ContextInputRecord
	if strings.TrimSpace(p.TaskID) == "" || p.RawBody == "" {
		return rec, nil
	}
	now := p.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	inputID := strings.TrimSpace(p.InputID)
	if inputID == "" {
		inputID = newID("inp")
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(p.ActorID) == "" {
		p.ActorID = string(p.ActorKind)
	}
	if !p.Provenance.IsValid() {
		p.Provenance = protocol.InputProvenanceSystem
	}

	// Only check for an existing row when caller explicitly binds a previously queued inputID
	// (e.g. ConsumeNextPendingInput); fresh enqueue/create paths execute a single INSERT.
	if p.MaybeExisting {
		if attID := strings.TrimSpace(p.AttemptID); attID != "" {
			if updRes, uErr := tx.ExecContext(ctx, `
				UPDATE task_context_inputs SET attempt_id = ?
				WHERE input_id = ? AND task_id = ? AND attempt_id = ''
			`, attID, inputID, p.TaskID); uErr == nil {
				if aff, _ := updRes.RowsAffected(); aff > 0 {
					return loadContextInputByIDTx(ctx, tx, p.TaskID, inputID)
				}
			}
		}
		var existingTaskID string
		err := tx.QueryRowContext(ctx, `
			SELECT task_id FROM task_context_inputs WHERE input_id = ?
		`, inputID).Scan(&existingTaskID)
		if err == nil && existingTaskID == p.TaskID {
			return loadContextInputByIDTx(ctx, tx, p.TaskID, inputID)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return rec, err
		}
	}

	var parts []protocol.ContextInputPart
	var hasHuman bool
	if len(p.ExplicitHumanSpans) > 0 && p.ActorKind == protocol.ActorHuman && p.Provenance.IsTrustedHuman() {
		wrapperKind := protocol.InputPartSystemDelta
		if p.Provenance == protocol.InputProvenanceHumanAnnotation {
			wrapperKind = protocol.InputPartAnnotationContext
		}
		parts = buildPartsFromExplicitHumanSpans(inputID, p.RawBody, p.ExplicitHumanSpans, wrapperKind)
		for _, pt := range parts {
			if pt.Trusted && pt.Kind == protocol.InputPartHuman && strings.TrimSpace(pt.Text) != "" {
				hasHuman = true
				break
			}
		}
	} else {
		parts, hasHuman = SplitContextInputParts(inputID, p.RawBody, p.Provenance, p.ActorKind)
	}
	partsBytes, err := json.Marshal(parts)
	if err != nil {
		return rec, err
	}
	hasHumanInt := 0
	if hasHuman {
		hasHumanInt = 1
	}
	rawSHA := sha256Hex(p.RawBody)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_context_inputs (
			input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
			raw_body, raw_sha256, parts_json, has_verified_human, created_at
		) VALUES (
			?, ?, ?,
			COALESCE((SELECT MAX(turn_no) FROM task_context_inputs WHERE task_id = ?), 0) + 1,
			?, ?, ?, ?, ?, ?, ?, ?
		)
	`, inputID, p.TaskID, strings.TrimSpace(p.AttemptID), p.TaskID,
		string(p.ActorKind), strings.TrimSpace(p.ActorID), string(p.Provenance),
		p.RawBody, rawSHA, string(partsBytes), hasHumanInt, now); err != nil {
		return rec, fmt.Errorf("insert task_context_inputs: %w", err)
	}

	return protocol.ContextInputRecord{
		InputID:          inputID,
		TaskID:           p.TaskID,
		AttemptID:        strings.TrimSpace(p.AttemptID),
		ActorKind:        p.ActorKind,
		ActorID:          strings.TrimSpace(p.ActorID),
		Provenance:       p.Provenance,
		RawBody:          p.RawBody,
		RawSHA256:        rawSHA,
		Parts:            parts,
		HasVerifiedHuman: hasHuman,
		CreatedAt:        now,
	}, nil
}

func inferQueueEditorProvenance(actorKind protocol.ActorKind, actorID string) protocol.InputProvenanceKind {
	switch actorKind {
	case protocol.ActorHuman:
		return protocol.InputProvenanceHumanDirect
	case protocol.ActorPA:
		return protocol.InputProvenancePADispatch
	case protocol.ActorAgent:
		return protocol.InputProvenanceAgentDelegation
	default:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(actorID)), "schedule") {
			return protocol.InputProvenanceScheduleTrigger
		}
		return protocol.InputProvenanceSystem
	}
}

func updatePendingContextInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID, newBody string, editorActorKind protocol.ActorKind, editorActorID string) error {
	var origActorKind, origActorID, origProv string
	err := tx.QueryRowContext(ctx, `
		SELECT actor_kind, actor_id, provenance
		FROM task_context_inputs
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, taskID, inputID).Scan(&origActorKind, &origActorID, &origProv)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if editorActorKind == "" {
		editorActorKind = protocol.ActorKind(origActorKind)
	}
	if strings.TrimSpace(editorActorID) == "" {
		editorActorID = origActorID
		if strings.TrimSpace(editorActorID) == "" {
			editorActorID = string(editorActorKind)
		}
	}
	effProv := protocol.InputProvenanceKind(origProv)
	if editorActorKind != protocol.ActorHuman {
		// Non-human edit of a queued item MUST overwrite provenance & strip human trust.
		effProv = inferQueueEditorProvenance(editorActorKind, editorActorID)
	} else if !effProv.IsTrustedHuman() {
		effProv = protocol.InputProvenanceHumanDirect
	}
	parts, hasHuman := SplitContextInputParts(inputID, newBody, effProv, editorActorKind)
	partsBytes, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	hasHumanInt := 0
	if hasHuman {
		hasHumanInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_context_inputs
		SET actor_kind = ?, actor_id = ?, provenance = ?, raw_body = ?, raw_sha256 = ?, parts_json = ?, has_verified_human = ?
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, string(editorActorKind), editorActorID, string(effProv), newBody, sha256Hex(newBody), string(partsBytes), hasHumanInt, taskID, inputID)
	return err
}

func deletePendingContextInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM task_context_inputs
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, taskID, inputID)
	return err
}

func loadContextInputByIDTx(ctx context.Context, tx *sql.Tx, taskID, inputID string) (protocol.ContextInputRecord, error) {
	var rec protocol.ContextInputRecord
	var actorKind, prov, partsJSON string
	var hasHumanInt int
	err := tx.QueryRowContext(ctx, `
		SELECT input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
		       raw_body, raw_sha256, parts_json, has_verified_human, created_at
		FROM task_context_inputs
		WHERE task_id = ? AND input_id = ?
	`, taskID, inputID).Scan(
		&rec.InputID, &rec.TaskID, &rec.AttemptID, &rec.TurnNo,
		&actorKind, &rec.ActorID, &prov,
		&rec.RawBody, &rec.RawSHA256, &partsJSON, &hasHumanInt, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, fmt.Errorf("%w: input %s not found on task %s", ErrNotFound, inputID, taskID)
	}
	if err != nil {
		return rec, err
	}
	rec.ActorKind = protocol.ActorKind(actorKind)
	rec.Provenance = protocol.InputProvenanceKind(prov)
	rec.HasVerifiedHuman = hasHumanInt != 0
	if strings.TrimSpace(partsJSON) != "" {
		_ = json.Unmarshal([]byte(partsJSON), &rec.Parts)
	}
	if rec.Parts == nil {
		rec.Parts = []protocol.ContextInputPart{}
	}
	return rec, nil
}

// LookupAttemptHumanInputID returns the latest verified-human context_inputs input_id bound to
// (taskID, attemptID), or "" if none is recorded.
func (s *Store) LookupAttemptHumanInputID(ctx context.Context, taskID, attemptID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return "", nil
	}
	var inputID string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		qErr := tx.QueryRowContext(ctx, `
			SELECT input_id
			FROM task_context_inputs
			WHERE task_id = ? AND attempt_id = ? AND has_verified_human = 1
			ORDER BY turn_no DESC, created_at DESC
			LIMIT 1
		`, taskID, attemptID).Scan(&inputID)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		return qErr
	})
	return strings.TrimSpace(inputID), err
}

// ListTaskContextInputs returns attributed inputs for taskID ordered chronologically (turn_no ASC).
func (s *Store) ListTaskContextInputs(ctx context.Context, taskID string, limit int) ([]protocol.ContextInputRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []protocol.ContextInputRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
			       raw_body, raw_sha256, parts_json, has_verified_human, created_at
			FROM task_context_inputs
			WHERE task_id = ?
			ORDER BY turn_no DESC, created_at DESC
			LIMIT ?
		`, taskID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec protocol.ContextInputRecord
			var actorKind, prov, partsJSON string
			var hasHumanInt int
			if err := rows.Scan(
				&rec.InputID, &rec.TaskID, &rec.AttemptID, &rec.TurnNo,
				&actorKind, &rec.ActorID, &prov,
				&rec.RawBody, &rec.RawSHA256, &partsJSON, &hasHumanInt, &rec.CreatedAt,
			); err != nil {
				return err
			}
			rec.ActorKind = protocol.ActorKind(actorKind)
			rec.Provenance = protocol.InputProvenanceKind(prov)
			rec.HasVerifiedHuman = hasHumanInt != 0
			if strings.TrimSpace(partsJSON) != "" {
				_ = json.Unmarshal([]byte(partsJSON), &rec.Parts)
			}
			if rec.Parts == nil {
				rec.Parts = []protocol.ContextInputPart{}
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Reverse to chronological order (oldest -> newest).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return nil
	})
	if out == nil {
		out = []protocol.ContextInputRecord{}
	}
	return out, err
}

// VerifiedHumanSlice represents one trusted human-only text slice extracted from an attributed input.
type VerifiedHumanSlice struct {
	InputID   string
	PartID    string
	AttemptID string
	TurnNo    int
	Text      string
	SHA256    string
	CreatedAt int64
}

// ListTaskVerifiedHumanSlices returns chronological verified human-only slices for taskID
// (excluding excludeAttemptID when provided so the current in-flight request is never duplicated).
// When minAttemptNo > 0, inputs/attempts at or before minAttemptNo (pre-reset floor) are excluded.
// When maxAttemptNo > 0, inputs/attempts after maxAttemptNo are excluded.
// Machine receipts, bus envelopes, system deltas, and child_result turns are strictly excluded.
func (s *Store) ListTaskVerifiedHumanSlices(
	ctx context.Context,
	taskID string,
	excludeAttemptID string,
	minAttemptNo int,
	maxAttemptNo int,
	limit int,
) ([]VerifiedHumanSlice, error) {
	if limit <= 0 || limit > 200 {
		limit = 64
	}
	excludeAttemptID = strings.TrimSpace(excludeAttemptID)

	type orderedSlice struct {
		slice     VerifiedHumanSlice
		attemptNo int
		orderIdx  int
	}
	var merged []orderedSlice

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		// Strictly exclude unconsumed/undispatched mutable queue rows in task_pending_inputs
		// so future queued items never leak into an earlier attempt's Working View verbatim slot,
		// while still preserving immutable initial task goals (not in task_pending_inputs).
		rows, err := tx.QueryContext(ctx, `
			SELECT i.input_id, i.attempt_id, i.turn_no, i.parts_json, i.created_at, COALESCE(a.attempt_no, 0)
			FROM task_context_inputs i
			LEFT JOIN attempts a ON a.attempt_id = i.attempt_id
			WHERE i.task_id = ?
			  AND i.has_verified_human = 1
			  AND i.actor_kind = 'human'
			  AND NOT EXISTS (
			      SELECT 1 FROM task_pending_inputs p
			      WHERE p.input_id = i.input_id
			        AND (p.state != 'dispatched' OR i.attempt_id = '')
			  )
			ORDER BY COALESCE(a.attempt_no, i.turn_no) DESC, i.turn_no DESC, i.created_at DESC
			LIMIT ?
		`, taskID, limit*2)
		if err != nil {
			return err
		}
		type rawRow struct {
			inputID   string
			attemptID string
			turnNo    int
			partsJSON string
			createdAt int64
			attemptNo int
		}
		var fetched []rawRow
		for rows.Next() {
			var r rawRow
			if err := rows.Scan(&r.inputID, &r.attemptID, &r.turnNo, &r.partsJSON, &r.createdAt, &r.attemptNo); err != nil {
				rows.Close()
				return err
			}
			if excludeAttemptID != "" && strings.TrimSpace(r.attemptID) == excludeAttemptID {
				continue
			}
			effNo := r.attemptNo
			if effNo <= 0 {
				effNo = r.turnNo
			}
			if effNo <= 0 {
				continue
			}
			if minAttemptNo > 0 && effNo <= minAttemptNo {
				continue
			}
			if maxAttemptNo > 0 && effNo > maxAttemptNo {
				continue
			}
			fetched = append(fetched, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Reverse to chronological order (oldest -> newest) before unpacking parts.
		for i, j := 0, len(fetched)-1; i < j; i, j = i+1, j-1 {
			fetched[i], fetched[j] = fetched[j], fetched[i]
		}
		for _, r := range fetched {
			var parts []protocol.ContextInputPart
			if json.Unmarshal([]byte(r.partsJSON), &parts) != nil {
				continue
			}
			for pi, p := range parts {
				if !p.Trusted || p.Kind != protocol.InputPartHuman || strings.TrimSpace(p.Text) == "" {
					continue
				}
				merged = append(merged, orderedSlice{
					slice: VerifiedHumanSlice{
						InputID:   r.inputID,
						PartID:    p.PartID,
						AttemptID: r.attemptID,
						TurnNo:    r.turnNo,
						Text:      p.Text,
						SHA256:    p.SHA256,
						CreatedAt: r.createdAt,
					},
					attemptNo: r.attemptNo,
					orderIdx:  pi,
				})
			}
		}

		// Per-attempt legacy fallback: any pre-migration historical attempt that does NOT have
		// a task_context_inputs row yet (even if newer turns already wrote to task_context_inputs)
		// is split cleanly so human turns survive upgrades while machine/child_result/bus turns never enter.
		var taskParentID, taskDelegatedByAttID string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(parent_task_id, ''), COALESCE(delegated_by_attempt_id, '')
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&taskParentID, &taskDelegatedByAttID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		originCont, originErr := loadTaskContinuityStateTx(ctx, tx, taskID)
		if originErr != nil {
			return originErr
		}

		aRows, qErr := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.trigger_payload_json, a.started_at
			FROM attempts a
			WHERE a.task_id = ?
			  AND a.trigger_kind IN ('initial', 'followup', 'annotation_batch')
			  AND (? <= 0 OR a.attempt_no > ?)
			  AND (? <= 0 OR a.attempt_no <= ?)
			  AND NOT EXISTS (
			      SELECT 1 FROM task_context_inputs i
			      WHERE i.task_id = a.task_id AND i.attempt_id = a.attempt_id
			  )
			ORDER BY a.attempt_no ASC
		`, taskID, minAttemptNo, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if qErr != nil {
			return qErr
		}
		defer aRows.Close()
		for aRows.Next() {
			var attID, trig, tpJSON string
			var attNo int
			var startedAt int64
			if err := aRows.Scan(&attID, &attNo, &trig, &tpJSON, &startedAt); err != nil {
				return err
			}
			if excludeAttemptID != "" && attID == excludeAttemptID {
				continue
			}
			if trig == string(protocol.TriggerInitial) {
				if strings.TrimSpace(taskParentID) != "" ||
					strings.TrimSpace(taskDelegatedByAttID) != "" ||
					originCont.OriginActorKind != protocol.ActorHuman ||
					!originCont.OriginProvenance.IsTrustedHuman() {
					continue
				}
			}
			var tp map[string]any
			_ = json.Unmarshal([]byte(tpJSON), &tp)
			initActor := strings.TrimSpace(stringField(tp, "initiatorActorKind"))
			initActorID := strings.TrimSpace(stringField(tp, "initiatorActorId"))
			initSource := strings.TrimSpace(stringField(tp, "initiatorSource"))
			if initActor != "" && initActor != string(protocol.ActorHuman) {
				continue
			}
			if isNonHumanActorIDPrefix(initActorID) ||
				stringField(tp, "busWakeTicketId") != "" ||
				stringField(tp, "busWakeReason") != "" {
				continue
			}
			if initSource != "" &&
				initSource != string(protocol.PendingSourceHuman) &&
				initSource != string(protocol.PendingSourceDiffDrawer) &&
				initSource != string(protocol.PendingSourceRyugi) {
				continue
			}
			prompt := strings.TrimSpace(extractFullPromptText(tpJSON))
			if prompt == "" {
				continue
			}
			legacyProv := protocol.InputProvenanceHumanDirect
			if trig == string(protocol.TriggerAnnotationBatch) {
				legacyProv = protocol.InputProvenanceHumanAnnotation
			}
			legacyInputID := fmt.Sprintf("att_%d", attNo)
			parts, hasHuman := SplitContextInputParts(legacyInputID, prompt, legacyProv, protocol.ActorHuman)
			if !hasHuman {
				continue
			}
			for pi, p := range parts {
				if p.Trusted && p.Kind == protocol.InputPartHuman && strings.TrimSpace(p.Text) != "" {
					merged = append(merged, orderedSlice{
						slice: VerifiedHumanSlice{
							InputID:   legacyInputID,
							PartID:    p.PartID,
							AttemptID: attID,
							TurnNo:    attNo,
							Text:      p.Text,
							SHA256:    p.SHA256,
							CreatedAt: startedAt,
						},
						attemptNo: attNo,
						orderIdx:  pi,
					})
				}
			}
		}
		return aRows.Err()
	})
	if err != nil {
		return nil, err
	}

	sort.SliceStable(merged, func(i, j int) bool {
		ai, aj := merged[i].attemptNo, merged[j].attemptNo
		if ai > 0 && aj > 0 && ai != aj {
			return ai < aj
		}
		if merged[i].slice.CreatedAt != merged[j].slice.CreatedAt {
			return merged[i].slice.CreatedAt < merged[j].slice.CreatedAt
		}
		if merged[i].slice.TurnNo != merged[j].slice.TurnNo {
			return merged[i].slice.TurnNo < merged[j].slice.TurnNo
		}
		return merged[i].orderIdx < merged[j].orderIdx
	})
	out := make([]VerifiedHumanSlice, 0, len(merged))
	for _, m := range merged {
		out = append(out, m.slice)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// --- Native Compaction Observation Telemetry ---

// UsageSample represents one ordered acp.usage observation from an active Outbox batch.
type UsageSample struct {
	Used int64
	Size int64
}

// CompactDetection records a detected sharp context drop caused by native adapter compaction.
type CompactDetection struct {
	Before int64
	After  int64
	Size   int64
}

// RecordTaskUsageSamplesForContinuity tracks peak_used_tokens and flags degraded_by_native_compact
// on sharp (>35% AND >40,000 token) drops, emitting an explicit acp.compact_detected telemetry event
// WITHOUT triggering any automatic cold-seal or session reset.
func (s *Store) RecordTaskUsageSamplesForContinuity(
	ctx context.Context,
	taskID string,
	attemptID string,
	samples []UsageSample,
) (bool, []protocol.EventRecord, error) {
	filtered := make([]UsageSample, 0, len(samples))
	for _, sm := range samples {
		if sm.Used > 0 {
			filtered = append(filtered, sm)
		}
	}
	if len(filtered) == 0 {
		return false, nil, nil
	}
	var degradedNow bool
	var emitted []protocol.EventRecord
	now := time.Now().UnixMilli()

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
		// Track peak acp.usage per runtime instance (runtime_epoch + wb_session_id + provider_session_id)
		// so switching to a fresh session/adapter never false-triggers degraded_by_native_compact.
		cont, _ := loadTaskContinuityStateTx(ctx, tx, taskID)
		var wbSessID, provSessID sql.NullString
		if strings.TrimSpace(attemptID) != "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT a.wb_session_id, s.provider_session_id
				FROM attempts a
				LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
				WHERE a.attempt_id = ?
			`, strings.TrimSpace(attemptID)).Scan(&wbSessID, &provSessID)
		}
		curEpoch := cont.RuntimeEpoch
		if curEpoch <= 0 {
			curEpoch = 1
		}
		curWB := strings.TrimSpace(wbSessID.String)
		curProv := strings.TrimSpace(provSessID.String)
		curSessionKey := fmt.Sprintf("e%d:%s:%s", curEpoch, curWB, curProv)
		baseSessionPrefix := fmt.Sprintf("e%d:%s:", curEpoch, curWB)

		sameRuntimeInstance := func(prevKey, nextKey, nextBasePrefix string) bool {
			if prevKey == "" || prevKey == nextKey {
				return true
			}
			// Allow empty provider_session_id -> bound provider_session_id transition on the SAME (epoch, wb_session_id).
			if prevKey == nextBasePrefix || nextKey == nextBasePrefix {
				return strings.HasPrefix(prevKey, nextBasePrefix)
			}
			return false
		}

		changed := false
		if !sameRuntimeInstance(st.PeakUsageSessionKey, curSessionKey, baseSessionPrefix) {
			st.PeakUsedTokens = 0
			st.PeakUsageSessionKey = curSessionKey
			changed = true
		} else if st.PeakUsageSessionKey == "" || (st.PeakUsageSessionKey == baseSessionPrefix && curProv != "") {
			st.PeakUsageSessionKey = curSessionKey
			changed = true
		}
		for _, sm := range filtered {
			used := sm.Used
			if st.PeakUsedTokens > 0 && used < st.PeakUsedTokens {
				drop := st.PeakUsedTokens - used
				dropRatio := float64(drop) / float64(st.PeakUsedTokens)
				if dropRatio > 0.35 && drop > 40_000 {
					before := st.PeakUsedTokens
					if !st.DegradedByNativeCompact {
						degradedNow = true
					}
					st.DegradedByNativeCompact = true
					st.PeakUsedTokens = used
					changed = true

					payload := map[string]any{
						"before":     before,
						"after":      used,
						"source":     "usage_drop",
						"confidence": "inferred",
						"observedAt": now,
					}
					if sm.Size > 0 {
						payload["size"] = sm.Size
					}
					ev, evErr := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + taskID,
						ProjectID:  projectID,
						TaskID:     taskID,
						AttemptID:  strings.TrimSpace(attemptID),
						ActorKind:  protocol.ActorSystem,
						ActorID:    "continuity",
						Kind:       protocol.EventACPCompactDetected,
						Visibility: protocol.VisibilityAudit,
						Payload:    payload,
						CreatedAt:  now,
					})
					if evErr != nil {
						return evErr
					}
					emitted = append(emitted, ev)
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
	return degradedNow, emitted, err
}
