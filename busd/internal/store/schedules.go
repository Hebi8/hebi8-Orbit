package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

// CreateSchedule validates and persists a once, interval, or cron schedule.
func (s *Store) CreateSchedule(ctx context.Context, req model.CreateScheduleRequest) (model.Schedule, error) {
	targetKind := strings.TrimSpace(req.TargetKind)
	if targetKind == "" {
		targetKind = model.TargetKindDirect
	}
	if !model.ValidTargetKind(targetKind) {
		return model.Schedule{}, fmt.Errorf("%w: invalid target_kind %q", ErrInvalidInput, targetKind)
	}
	targetID := strings.TrimSpace(req.TargetID)
	ownerID := strings.TrimSpace(req.OwnerMailboxID)
	if targetID == "" && targetKind == model.TargetKindDirect && ownerID != "" {
		targetID = ownerID
	}
	if targetID == "" {
		return model.Schedule{}, fmt.Errorf("%w: target_id is required", ErrInvalidInput)
	}

	ruleKind := strings.TrimSpace(req.RuleKind)
	if !model.ValidRuleKind(ruleKind) {
		return model.Schedule{}, fmt.Errorf("%w: invalid rule_kind %q", ErrInvalidInput, ruleKind)
	}
	prio := strings.TrimSpace(req.Priority)
	if prio == "" {
		prio = model.PriorityNormal
	}
	if !model.ValidPriority(prio) {
		return model.Schedule{}, fmt.Errorf("%w: invalid priority %q", ErrInvalidInput, prio)
	}
	tzName := strings.TrimSpace(req.Timezone)
	if tzName == "" {
		tzName = "UTC"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("%w: invalid timezone %q: %v", ErrInvalidInput, tzName, err)
	}

	nowTime := s.now()
	nowMs := nowTime.UnixMilli()

	var runAtMs *int64
	var intervalSec *int
	var cronExpr string
	var nextRunAt int64
	maxRuns := req.MaxRuns

	switch ruleKind {
	case model.RuleKindOnce:
		var targetMs int64
		switch {
		case req.RunAtMs != nil && *req.RunAtMs > 0:
			targetMs = *req.RunAtMs
		case strings.TrimSpace(req.RunAt) != "":
			parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(req.RunAt))
			if err != nil {
				return model.Schedule{}, fmt.Errorf("%w: invalid run_at RFC3339 timestamp: %v", ErrInvalidInput, err)
			}
			targetMs = parsed.UnixMilli()
		case req.DelaySec != nil:
			if *req.DelaySec < 0 {
				return model.Schedule{}, fmt.Errorf("%w: delay_sec must be >= 0", ErrInvalidInput)
			}
			targetMs = nowMs + int64(*req.DelaySec)*1000
		default:
			return model.Schedule{}, fmt.Errorf("%w: once schedule requires delay_sec, run_at, or run_at_ms", ErrInvalidInput)
		}
		runAtMs = &targetMs
		nextRunAt = targetMs
		maxRuns = 1

	case model.RuleKindInterval:
		if req.IntervalSec == nil || *req.IntervalSec < 1 {
			return model.Schedule{}, fmt.Errorf("%w: interval schedule requires interval_sec >= 1", ErrInvalidInput)
		}
		iv := *req.IntervalSec
		intervalSec = &iv
		if req.RunAtMs != nil && *req.RunAtMs > 0 {
			nextRunAt = *req.RunAtMs
		} else {
			nextRunAt = nowMs + int64(iv)*1000
		}

	case model.RuleKindCron:
		cronExpr = strings.TrimSpace(req.CronExpr)
		spec, err := ParseCron(cronExpr)
		if err != nil {
			return model.Schedule{}, err
		}
		nextTime, err := spec.Next(nowTime.In(loc))
		if err != nil {
			return model.Schedule{}, err
		}
		nextRunAt = nextTime.UnixMilli()
	}

	if maxRuns < 0 {
		return model.Schedule{}, fmt.Errorf("%w: max_runs must be >= 0", ErrInvalidInput)
	}

	body := strings.TrimSpace(req.Body)
	title := strings.TrimSpace(req.Title)
	if body == "" && title == "" {
		return model.Schedule{}, fmt.Errorf("%w: body or title is required", ErrInvalidInput)
	}
	if body == "" {
		body = title
	}

	schedID := strings.TrimSpace(req.ScheduleID)
	if schedID == "" {
		if idem := strings.TrimSpace(req.IdempotencyKey); idem != "" {
			sum := sha256.Sum256([]byte(ownerID + "\x00" + targetKind + "\x00" + targetID + "\x00" + idem))
			schedID = "sched_" + hex.EncodeToString(sum[:12])
		} else {
			schedID = "sched_" + newULID()
		}
	}
	metaStr := model.NormalizeJSONObject(req.Meta)

	var created model.Schedule
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if existing, found, err := getScheduleTx(ctx, tx, schedID); err != nil {
			return err
		} else if found {
			if existing.OwnerMailboxID == ownerID && existing.TargetKind == targetKind && existing.TargetID == targetID {
				created = existing
				return nil
			}
			return fmt.Errorf("%w: schedule_id %q already exists for another target", ErrConflict, schedID)
		}
		if ownerID != "" {
			mb, found, err := getMailboxTx(ctx, tx, ownerID)
			if err != nil {
				return err
			}
			if found && mb.Lifecycle != model.LifecycleActive {
				return fmt.Errorf("%w: owner mailbox %q is %s", ErrMailboxClosed, ownerID, mb.Lifecycle)
			}
		}
		if targetKind == model.TargetKindDirect {
			mb, found, err := getMailboxTx(ctx, tx, targetID)
			if err != nil {
				return err
			}
			if found && mb.Lifecycle != model.LifecycleActive {
				return fmt.Errorf("%w: target mailbox %q is %s", ErrMailboxClosed, targetID, mb.Lifecycle)
			}
		}

		var ownerArg any
		if ownerID != "" {
			ownerArg = ownerID
		}
		var runAtArg any
		if runAtMs != nil {
			runAtArg = *runAtMs
		}
		var ivArg any
		if intervalSec != nil {
			ivArg = *intervalSec
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schedules (
				schedule_id, owner_mailbox_id, target_kind, target_id,
				rule_kind, run_at_ms, interval_sec, cron_expr, timezone,
				priority, title, body, meta_json, max_runs, run_count,
				last_run_at, next_run_at, state, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, NULL, ?, 'active', ?, ?)
		`, schedID, ownerArg, targetKind, targetID,
			ruleKind, runAtArg, ivArg, cronExpr, tzName,
			prio, title, body, metaStr, maxRuns, nextRunAt, nowMs, nowMs); err != nil {
			return err
		}

		nra := nextRunAt
		created = model.Schedule{
			ScheduleID:     schedID,
			OwnerMailboxID: ownerID,
			TargetKind:     targetKind,
			TargetID:       targetID,
			RuleKind:       ruleKind,
			RunAtMs:        runAtMs,
			IntervalSec:    intervalSec,
			CronExpr:       cronExpr,
			Timezone:       tzName,
			Priority:       prio,
			Title:          title,
			Body:           body,
			Meta:           json.RawMessage(metaStr),
			MaxRuns:        maxRuns,
			RunCount:       0,
			NextRunAt:      &nra,
			State:          model.ScheduleStateActive,
			CreatedAt:      nowMs,
			UpdatedAt:      nowMs,
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.Schedule{}, err
	}
	s.notifyScheduleChanged()
	return created, nil
}

// ListSchedules returns schedules matching optional owner_mailbox_id, target_id, and state filters.
func (s *Store) ListSchedules(ctx context.Context, ownerMailboxID, targetID, state string) ([]model.Schedule, error) {
	var list []model.Schedule
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var conds []string
		var args []any
		if strings.TrimSpace(ownerMailboxID) != "" {
			conds = append(conds, "owner_mailbox_id = ?")
			args = append(args, strings.TrimSpace(ownerMailboxID))
		}
		if strings.TrimSpace(targetID) != "" {
			conds = append(conds, "target_id = ?")
			args = append(args, strings.TrimSpace(targetID))
		}
		st := strings.TrimSpace(state)
		if st != "" && st != "all" {
			conds = append(conds, "state = ?")
			args = append(args, st)
		}
		q := `
			SELECT schedule_id, owner_mailbox_id, target_kind, target_id,
			       rule_kind, run_at_ms, interval_sec, cron_expr, timezone,
			       priority, title, body, meta_json, max_runs, run_count,
			       last_run_at, next_run_at, state, created_at, updated_at
			FROM schedules
		`
		if len(conds) > 0 {
			q += " WHERE " + strings.Join(conds, " AND ")
		}
		q += " ORDER BY COALESCE(next_run_at, 9223372036854775807) ASC, created_at ASC"
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sc, err := scanSchedule(rows)
			if err != nil {
				return err
			}
			list = append(list, sc)
		}
		return rows.Err()
	})
	if list == nil {
		list = []model.Schedule{}
	}
	return list, err
}

// CancelSchedule cancels a schedule. When req.OwnerMailboxID is non-empty, verifies ownership.
func (s *Store) CancelSchedule(ctx context.Context, req model.CancelScheduleRequest) (model.Schedule, error) {
	id := strings.TrimSpace(req.ScheduleID)
	if id == "" {
		return model.Schedule{}, fmt.Errorf("%w: schedule_id is required", ErrInvalidInput)
	}
	ownerFilter := strings.TrimSpace(req.OwnerMailboxID)

	var out model.Schedule
	now := s.nowMs()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		sc, found, err := getScheduleTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: schedule %q", ErrNotFound, id)
		}
		if ownerFilter != "" && sc.OwnerMailboxID != ownerFilter {
			return fmt.Errorf("%w: schedule %q does not belong to mailbox %q", ErrForbidden, id, ownerFilter)
		}
		if sc.State == model.ScheduleStateActive {
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET state = 'cancelled', next_run_at = NULL, updated_at = ?
				WHERE schedule_id = ?
			`, now, id); err != nil {
				return err
			}
			sc.State = model.ScheduleStateCancelled
			sc.NextRunAt = nil
			sc.UpdatedAt = now
		}
		out = sc
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.Schedule{}, err
	}
	s.notifyScheduleChanged()
	return out, nil
}

// NextDueScheduleAt returns the earliest active schedule next_run_at timestamp (Unix ms).
func (s *Store) NextDueScheduleAt(ctx context.Context) (int64, bool, error) {
	var next sql.NullInt64
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT MIN(next_run_at) FROM schedules WHERE state = 'active' AND next_run_at IS NOT NULL
		`).Scan(&next)
	})
	if err != nil {
		return 0, false, err
	}
	if !next.Valid {
		return 0, false, nil
	}
	return next.Int64, true, nil
}

// FireDueSchedules executes all active schedules whose next_run_at <= now.
// Invariant 4: each due schedule delivers its direct_message (+ wake_ticket) or feed_item
// and transitions its schedule state (including once -> completed, next_run_at = NULL)
// strictly inside a single BEGIN IMMEDIATE transaction.
func (s *Store) FireDueSchedules(ctx context.Context) (int, error) {
	nowMs := s.nowMs()

	var dueIDs []string
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT schedule_id
			FROM schedules
			WHERE state = 'active' AND next_run_at IS NOT NULL AND next_run_at <= ?
			ORDER BY next_run_at ASC, schedule_id ASC
		`, nowMs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			dueIDs = append(dueIDs, id)
		}
		return rows.Err()
	}); err != nil {
		return 0, err
	}

	fired := 0
	for _, id := range dueIDs {
		if ctx.Err() != nil {
			return fired, ctx.Err()
		}
		didFire, notifyHosts, err := s.fireSingleSchedule(ctx, id)
		if err != nil {
			return fired, err
		}
		if didFire {
			fired++
		}
		for _, h := range notifyHosts {
			s.wakeSignals.Notify(h)
		}
	}
	return fired, nil
}

func (s *Store) fireSingleSchedule(ctx context.Context, scheduleID string) (bool, []string, error) {
	nowTime := s.now()
	nowMs := nowTime.UnixMilli()
	var didFire bool
	var notifyHosts []string

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		sc, found, err := getScheduleTx(ctx, tx, scheduleID)
		if err != nil {
			return err
		}
		if !found || sc.State != model.ScheduleStateActive || sc.NextRunAt == nil || *sc.NextRunAt > nowMs {
			return nil
		}

		// Guard against closed owner mailbox.
		if sc.OwnerMailboxID != "" {
			mb, mbFound, err := getMailboxTx(ctx, tx, sc.OwnerMailboxID)
			if err != nil {
				return err
			}
			if mbFound && mb.Lifecycle != model.LifecycleActive {
				_, err = tx.ExecContext(ctx, `
					UPDATE schedules SET state = 'cancelled', next_run_at = NULL, updated_at = ?
					WHERE schedule_id = ?
				`, nowMs, sc.ScheduleID)
				return err
			}
		}

		runNo := sc.RunCount + 1
		dedupKey := fmt.Sprintf("sched:%s:%d", sc.ScheduleID, runNo)
		metaMap := map[string]any{
			"schedule_id": sc.ScheduleID,
			"run_no":      runNo,
			"rule_kind":   sc.RuleKind,
		}
		if sc.OwnerMailboxID != "" {
			metaMap["owner_mailbox_id"] = sc.OwnerMailboxID
		}
		if sc.Title != "" {
			metaMap["title"] = sc.Title
		}
		// Merge user-supplied meta JSON if it's a JSON object.
		var userMeta map[string]any
		if len(sc.Meta) > 0 && json.Unmarshal(sc.Meta, &userMeta) == nil {
			for k, v := range userMeta {
				if _, exists := metaMap[k]; !exists {
					metaMap[k] = v
				}
			}
		}
		metaBytes, _ := json.Marshal(metaMap)

		switch sc.TargetKind {
		case model.TargetKindDirect:
			body := sc.Body
			if body == "" {
				body = sc.Title
			}
			_, hostID, err := sendDirectMessageTx(ctx, tx, model.SayRequest{
				ToMailboxID:    sc.TargetID,
				FromMailboxID:  "schedule:" + sc.ScheduleID,
				Priority:       sc.Priority,
				Body:           body,
				Meta:           metaBytes,
				IdempotencyKey: dedupKey,
			}, model.WakeReasonTimer, true, nowMs)
			if err != nil {
				return err
			}
			if hostID != "" {
				notifyHosts = append(notifyHosts, hostID)
			}

		case model.TargetKindTopic:
			sev := model.SeverityInfo
			if sc.Priority == model.PriorityUrgent {
				sev = model.SeverityUrgent
			}
			_, _, _, hosts, err := ingestFeedItemTx(ctx, tx, FeedItemInput{
				TopicID:     sc.TargetID,
				TopicKind:   model.TopicKindTimer,
				DedupKey:    dedupKey,
				Title:       sc.Title,
				Summary:     sc.Body,
				Severity:    sev,
				Payload:     metaBytes,
				PublishedAt: nowMs,
			}, nowMs)
			if err != nil {
				return err
			}
			notifyHosts = append(notifyHosts, hosts...)
		}

		// Atomic schedule state advancement in the exact same BEGIN IMMEDIATE transaction (Invariant 4).
		shouldComplete := sc.RuleKind == model.RuleKindOnce || (sc.MaxRuns > 0 && runNo >= sc.MaxRuns)
		if shouldComplete {
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET state = 'completed',
				    run_count = ?,
				    last_run_at = ?,
				    next_run_at = NULL,
				    updated_at = ?
				WHERE schedule_id = ?
			`, runNo, nowMs, nowMs, sc.ScheduleID); err != nil {
				return err
			}
		} else {
			var nextRun int64
			switch sc.RuleKind {
			case model.RuleKindInterval:
				ivSec := 60
				if sc.IntervalSec != nil && *sc.IntervalSec > 0 {
					ivSec = *sc.IntervalSec
				}
				nextRun = nowMs + int64(ivSec)*1000
			case model.RuleKindCron:
				spec, err := ParseCron(sc.CronExpr)
				if err != nil {
					return err
				}
				loc, err := time.LoadLocation(sc.Timezone)
				if err != nil {
					loc = time.UTC
				}
				nextTime, err := spec.Next(nowTime.In(loc))
				if err != nil {
					return err
				}
				nextRun = nextTime.UnixMilli()
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET run_count = ?,
				    last_run_at = ?,
				    next_run_at = ?,
				    updated_at = ?
				WHERE schedule_id = ?
			`, runNo, nowMs, nextRun, nowMs, sc.ScheduleID); err != nil {
				return err
			}
		}

		didFire = true
		return s.bumpBusSeqTx(ctx, tx)
	})
	return didFire, notifyHosts, err
}

func getScheduleTx(ctx context.Context, tx *sql.Tx, scheduleID string) (model.Schedule, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT schedule_id, owner_mailbox_id, target_kind, target_id,
		       rule_kind, run_at_ms, interval_sec, cron_expr, timezone,
		       priority, title, body, meta_json, max_runs, run_count,
		       last_run_at, next_run_at, state, created_at, updated_at
		FROM schedules
		WHERE schedule_id = ?
	`, scheduleID)
	sc, err := scanSchedule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Schedule{}, false, nil
	}
	if err != nil {
		return model.Schedule{}, false, err
	}
	return sc, true, nil
}

func scanSchedule(s rowScanner) (model.Schedule, error) {
	var sc model.Schedule
	var owner sql.NullString
	var runAt, lastRun, nextRun sql.NullInt64
	var iv sql.NullInt64
	var metaStr string
	if err := s.Scan(
		&sc.ScheduleID, &owner, &sc.TargetKind, &sc.TargetID,
		&sc.RuleKind, &runAt, &iv, &sc.CronExpr, &sc.Timezone,
		&sc.Priority, &sc.Title, &sc.Body, &metaStr, &sc.MaxRuns, &sc.RunCount,
		&lastRun, &nextRun, &sc.State, &sc.CreatedAt, &sc.UpdatedAt,
	); err != nil {
		return model.Schedule{}, err
	}
	if owner.Valid {
		sc.OwnerMailboxID = owner.String
	}
	if runAt.Valid {
		v := runAt.Int64
		sc.RunAtMs = &v
	}
	if iv.Valid {
		v := int(iv.Int64)
		sc.IntervalSec = &v
	}
	if lastRun.Valid {
		v := lastRun.Int64
		sc.LastRunAt = &v
	}
	if nextRun.Valid {
		v := nextRun.Int64
		sc.NextRunAt = &v
	}
	sc.Meta = json.RawMessage(metaStr)
	return sc, nil
}
