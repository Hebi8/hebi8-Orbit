package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// BusBackplane reads only Hub-owned state. Daemon samples are attached by the HTTP handler.
func (s *Store) BusBackplane(ctx context.Context) (protocol.BusBackplaneResponse, error) {
	out := protocol.BusBackplaneResponse{
		WakeTickets:     []protocol.BusWakeTicketView{},
		Mailboxes:       []protocol.BusMailboxView{},
		Subscriptions:   []protocol.BusSubscriptionView{},
		Schedules:       []protocol.BusScheduleView{},
		RecentFeedItems: []protocol.BusFeedItemView{},
		WakeGates:       []protocol.BusWakeGateView{},
		ReviewGates:     []protocol.BusReviewGateView{},
		Barriers:        []protocol.BusBarrierView{},
		WakeupEdges:     []protocol.BusWakeupEdgeView{},
		RecentAlerts:    []protocol.BusAlertView{},
		RunnerSpools:    []protocol.RunnerSpoolView{},
		Unavailable:     []string{},
	}
	presence, err := s.GetWorkspacePresence(ctx)
	if err != nil {
		return out, err
	}
	out.Presence = presence
	type group struct{ parent, name string }
	var groups []group
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := backplaneGates(ctx, tx, &out); err != nil {
			return err
		}
		if err := backplaneAlerts(ctx, tx, &out); err != nil {
			return err
		}
		if err := backplaneRunners(ctx, tx, &out); err != nil {
			return err
		}
		if ghFailing, err := countFailingGitHubSourcesTx(ctx, tx); err != nil {
			return err
		} else {
			out.Counts.GitHubFailing = ghFailing
		}
		if err := backplaneRows(ctx, tx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery
			FROM wakeup_edges
			WHERE state = 'active' AND kind IN ('delegation','pipeline','root_return')
			ORDER BY created_at, edge_id`, func(rows *sql.Rows) error {
			var edge protocol.BusWakeupEdgeView
			if err := rows.Scan(&edge.EdgeID, &edge.FromTaskID, &edge.ToTaskID, &edge.Kind, &edge.Policy, &edge.ForwardDelivery); err != nil {
				return err
			}
			out.WakeupEdges = append(out.WakeupEdges, edge)
			return nil
		}); err != nil {
			return err
		}
		return backplaneRows(ctx, tx, `
			SELECT DISTINCT parent_task_id, barrier_group FROM tasks
			WHERE archived_at IS NULL AND notify_parent_on_finish = 1 AND settle_policy = 'barrier'
			  AND parent_task_id <> '' AND barrier_group <> ''
			ORDER BY parent_task_id, barrier_group`, func(rows *sql.Rows) error {
			var g group
			if err := rows.Scan(&g.parent, &g.name); err != nil {
				return err
			}
			groups = append(groups, g)
			return nil
		})
	})
	if err != nil {
		return out, err
	}
	// The orchestrator's read-only evaluator owns a separate snapshot per group.
	for _, g := range groups {
		ev, err := s.EvaluateChildBarrierGroup(ctx, g.parent, g.name)
		if err != nil {
			return out, err
		}
		if ev.InFlightCount == 0 && len(ev.ReadyNotifications) == 0 {
			continue
		}
		out.Barriers = append(out.Barriers, protocol.BusBarrierView{
			ParentTaskID: ev.ParentTaskID, BarrierGroup: ev.BarrierGroup,
			TotalCount: ev.TotalCount, InFlightCount: ev.InFlightCount,
			InFlightTaskIDs: append([]string{}, ev.InFlightTaskIDs...),
			ShortCircuit:    ev.ShortCircuit, Ready: ev.Ready,
		})
	}
	return out, nil
}

func backplaneRows(ctx context.Context, tx *sql.Tx, query string, visit func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func backplaneGates(ctx context.Context, tx *sql.Tx, out *protocol.BusBackplaneResponse) error {
	// Selecting the union by primary key also includes old gates still awaiting delivery.
	if err := backplaneRows(ctx, tx, `
		SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
		       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
		FROM wake_gates
		WHERE state = 'armed' OR (state = 'triggered' AND (bus_delivered = 0 OR gate_id IN (
			SELECT gate_id FROM wake_gates WHERE state = 'triggered'
			ORDER BY triggered_at DESC, gate_id LIMIT 20
		)))
		ORDER BY state, CASE WHEN state = 'armed' THEN created_at ELSE triggered_at END DESC, gate_id`,
		func(rows *sql.Rows) error {
			g, err := scanWakeGateRow(rows)
			if err != nil {
				return err
			}
			if g.State == "armed" {
				out.Counts.Armed++
			}
			blocked := make([]protocol.WorkspacePresenceStatus, len(g.NotDuringPresence))
			for i, status := range g.NotDuringPresence {
				blocked[i] = protocol.WorkspacePresenceStatus(status)
			}
			out.WakeGates = append(out.WakeGates, protocol.BusWakeGateView{
				GateID: g.GateID, Title: g.Title, TargetMailbox: g.TargetMailbox,
				RequiredFacts: g.RequiredFacts, SatisfiedFacts: g.SatisfiedFacts, NotDuringPresence: blocked,
				State: g.State, BusDelivered: g.BusDelivered, TriggeredAt: g.TriggeredAt,
			})
			return nil
		}); err != nil {
		return err
	}
	return backplaneRows(ctx, tx, `
		SELECT g.parent_task_id, g.worker_task_id, g.reviewer_task_id, g.adapter, g.current_round,
		       g.max_rounds, g.state, substr(g.last_verdict_summary, 1, 160),
		       g.arbiter_task_id, g.arbiter_ruling, substr(g.arbiter_verdict_summary, 1, 160),
		       substr(g.dispute_summary, 1, 160), g.updated_at
		FROM task_review_gates g JOIN tasks t ON t.task_id = g.worker_task_id
		WHERE t.archived_at IS NULL AND g.state IN ('active','in_review','revising','arbitrating','escalated')
		ORDER BY g.updated_at DESC, g.worker_task_id`, func(rows *sql.Rows) error {
		var g protocol.BusReviewGateView
		if err := rows.Scan(&g.ParentTaskID, &g.WorkerTaskID, &g.ReviewerTaskID, &g.Adapter, &g.CurrentRound,
			&g.MaxRounds, &g.State, &g.LastVerdictSummary,
			&g.ArbiterTaskID, &g.ArbiterRuling, &g.ArbiterVerdictSummary,
			&g.DisputeSummary, &g.UpdatedAt); err != nil {
			return err
		}
		out.ReviewGates = append(out.ReviewGates, g)
		return nil
	})
}

func backplaneAlerts(ctx context.Context, tx *sql.Tx, out *protocol.BusBackplaneResponse) error {
	seen := map[string]bool{}
	return backplaneRows(ctx, tx, `
		WITH alerts AS (
			SELECT e.seq, e.task_id, e.payload_json, e.created_at, COALESCE(i.state = 'open', 0) AS is_open
			FROM events e LEFT JOIN inbox_items i ON i.inbox_id = json_extract(e.payload_json, '$.inboxId')
			WHERE e.kind = 'task.blocked' AND e.actor_id = 'bus-bridge' AND e.visibility = 'inbox'
			  AND json_extract(e.payload_json, '$.reason') IN ('hop_ttl_circuit_breaker','wake_ticket_dead_letter')
		)
		SELECT seq, task_id, payload_json, created_at, is_open FROM alerts
		WHERE is_open OR seq IN (SELECT seq FROM alerts ORDER BY seq DESC LIMIT 30)
		ORDER BY seq DESC`, func(rows *sql.Rows) error {
		var seq, createdAt int64
		var taskID string
		var payload []byte
		var open bool
		if err := rows.Scan(&seq, &taskID, &payload, &createdAt, &open); err != nil {
			return err
		}
		var a protocol.BusAlertView
		if err := json.Unmarshal(payload, &a); err != nil {
			return err
		}
		if seen[a.AlertKey] {
			return nil
		}
		seen[a.AlertKey] = true
		a.Seq, a.TaskID, a.CreatedAt, a.Open = seq, taskID, createdAt, open
		if a.MsgIDs == nil {
			a.MsgIDs = []string{}
		}
		if a.Open && a.Reason == "hop_ttl_circuit_breaker" {
			out.Counts.OpenHopAlerts++
		}
		out.RecentAlerts = append(out.RecentAlerts, a)
		return nil
	})
}

func backplaneRunners(ctx context.Context, tx *sql.Tx, out *protocol.BusBackplaneResponse) error {
	removed, err := loadRemovedMachinesSetTx(ctx, tx)
	if err != nil {
		return err
	}
	return backplaneRows(ctx, tx, `
		SELECT machine_id, COALESCE(u.uncertain_count, 0)
		FROM machines `+runnerUncertainApprovalJoin+`
		WHERE transport_mode IN ('local_ws','remote_ws') ORDER BY machine_id`, func(rows *sql.Rows) error {
		var spool protocol.RunnerSpoolView
		if err := rows.Scan(&spool.MachineID, &spool.UncertainApprovalCount); err != nil {
			return err
		}
		if !removed[spool.MachineID] {
			out.RunnerSpools = append(out.RunnerSpools, spool)
		}
		return nil
	})
}

type BusMailboxTitle struct {
	TaskTitle    string
	ProjectID    string
	ProjectTitle string
}

// BusMailboxTitles resolves both mailbox kinds in one indexed lookup per distinct ID.
func (s *Store) BusMailboxTitles(ctx context.Context, ids []string) (map[string]BusMailboxTitle, error) {
	out := map[string]BusMailboxTitle{}
	if len(ids) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH ids AS (SELECT DISTINCT value AS id FROM json_each(?))
			SELECT ids.id, IFNULL(t.title, ''), p.project_id, p.display_name FROM ids
			LEFT JOIN tasks t ON substr(ids.id, 1, 5) = 'task:' AND t.task_id = substr(ids.id, 6)
			JOIN projects p ON p.project_id = CASE WHEN substr(ids.id, 1, 6) = 'spawn:'
			                                      THEN substr(ids.id, 7) ELSE t.project_id END`, string(raw))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var title BusMailboxTitle
			if err := rows.Scan(&id, &title.TaskTitle, &title.ProjectID, &title.ProjectTitle); err != nil {
				return err
			}
			out[id] = title
		}
		return rows.Err()
	})
	return out, err
}

// WakeRunKey is an exact receipt key or one of a spawn ticket's per-item
// idempotency keys. Only pass keys derived from the sampled ticket.
type WakeRunKey struct {
	TicketID  string
	MailboxID string
	Key       string
}

// BusWakeRuns joins one bounded sample in a single query. A delivery may have
// zero or several attempts. Never substitute the most recent task attempt.
func (s *Store) BusWakeRuns(ctx context.Context, keys []WakeRunKey) (map[string][]protocol.BusWakeRunView, error) {
	out := map[string][]protocol.BusWakeRunView{}
	if len(keys) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
   WITH keys AS (
    SELECT json_extract(value,'$.TicketID') AS ticket, json_extract(value,'$.MailboxID') AS mailbox,
           json_extract(value,'$.Key') AS receipt FROM json_each(?)
   ), runs AS (
    SELECT k.ticket, a.task_id, a.attempt_id, a.state, t.title, a.started_at
    FROM keys k
    JOIN pa_action_receipts r ON r.idempotency_key=k.receipt AND r.action='bus_wake'
    JOIN attempts a ON a.attempt_id=r.param_hash AND k.mailbox='task:'||a.task_id
    JOIN tasks t ON t.task_id=a.task_id
    UNION
    SELECT k.ticket, a.task_id, a.attempt_id, a.state, t.title, a.started_at
    FROM keys k
    JOIN tasks t ON t.idempotency_key=k.receipt AND k.mailbox='spawn:'||t.project_id
    JOIN attempts a ON a.task_id=t.task_id AND a.attempt_no=1
    WHERE EXISTS (SELECT 1 FROM events e WHERE e.task_id=t.task_id AND e.kind='task.created'
      AND e.actor_kind='system' AND e.actor_id GLOB 'bus:spawn:*')
   )
   SELECT ticket,task_id,attempt_id,state,COALESCE(title,'') FROM runs ORDER BY started_at, attempt_id
  `, string(raw))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var run protocol.BusWakeRunView
			if err := rows.Scan(&id, &run.TaskID, &run.AttemptID, &run.State, &run.Title); err != nil {
				return err
			}
			out[id] = append(out[id], run)
		}
		return rows.Err()
	})
	return out, err
}
