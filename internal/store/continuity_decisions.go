package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// --- Append-Only context.decision Ledger & Scoped Net-Active Resolution ---

// RecordContextDecisionParams configures Hub-verified append-only context.decision recording.
type RecordContextDecisionParams struct {
	TaskID              string
	ActorKind           protocol.ActorKind
	ActorID             string
	ExplicitHumanAction bool
	Request             protocol.RecordContextDecisionRequest
}

type recordContextDecisionTxParams struct {
	EventID             string
	TaskID              string
	AttemptID           string
	ActorKind           protocol.ActorKind
	ActorID             string
	ExplicitHumanAction bool
	Idempotent          bool
	CreatedAt           int64
	Request             protocol.RecordContextDecisionRequest
}

// RecordContextDecision validates, verifies human quote/authority strictly on the Hub,
// and appends an immutable context.decision event to the existing events table.
func (s *Store) RecordContextDecision(ctx context.Context, p RecordContextDecisionParams) (protocol.ContextDecision, protocol.EventRecord, error) {
	var dec protocol.ContextDecision
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		dec, ev, _, rErr = recordContextDecisionTx(ctx, tx, recordContextDecisionTxParams{
			TaskID:              p.TaskID,
			ActorKind:           p.ActorKind,
			ActorID:             p.ActorID,
			ExplicitHumanAction: p.ExplicitHumanAction,
			Request:             p.Request,
		})
		return rErr
	})
	return dec, ev, err
}

func recordContextDecisionTx(ctx context.Context, tx *sql.Tx, p recordContextDecisionTxParams) (protocol.ContextDecision, protocol.EventRecord, bool, error) {
	var dec protocol.ContextDecision
	var ev protocol.EventRecord

	taskID := strings.TrimSpace(p.TaskID)
	if taskID == "" {
		return dec, ev, false, fmt.Errorf("%w: taskId is required", ErrInvalidInput)
	}
	req := p.Request
	if !req.Change.IsValid() {
		return dec, ev, false, fmt.Errorf("%w: invalid decision change %q", ErrInvalidInput, req.Change)
	}
	ruleID := strings.TrimSpace(req.RuleID)
	if ruleID == "" {
		if req.Change == protocol.DecisionSetFocus {
			ruleID = "focus"
		} else {
			return dec, ev, false, fmt.Errorf("%w: ruleId is required", ErrInvalidInput)
		}
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(p.ActorID) == "" {
		p.ActorID = string(p.ActorKind)
	}

	scope := protocol.ContextDecisionScope{
		Task:      strings.TrimSpace(req.Scope.Task),
		Artifact:  strings.TrimSpace(req.Scope.Artifact),
		Condition: strings.TrimSpace(req.Scope.Condition),
	}
	if scope.Task == "" {
		scope.Task = taskID
	}

	effect := protocol.ContextDecisionEffect{
		Requirement: strings.TrimSpace(req.Effect.Requirement),
		Action:      strings.TrimSpace(req.Effect.Action),
		Allowed:     req.Effect.Allowed,
		Summary:     strings.TrimSpace(req.Effect.Summary),
		Why:         strings.TrimSpace(req.Effect.Why),
	}
	replaces := dedupeStrings(req.Replaces)
	now := p.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}

	var projectID string
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return dec, ev, false, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		return dec, ev, false, err
	}
	if archivedAt.Valid {
		return dec, ev, false, fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
	}

	// Verify all replaced decision IDs exist within THIS task's append-only event stream.
	for _, oldID := range replaces {
		var foundID string
		qErr := tx.QueryRowContext(ctx, `
			SELECT event_id FROM events
			WHERE task_id = ? AND kind = ? AND event_id = ?
		`, taskID, string(protocol.EventContextDecision), oldID).Scan(&foundID)
		if errors.Is(qErr, sql.ErrNoRows) {
			return dec, ev, false, fmt.Errorf("%w: replaced decision %q not found on task %s", ErrInvalidInput, oldID, taskID)
		}
		if qErr != nil {
			return dec, ev, false, qErr
		}
	}

	// Hub-enforced authority verification (client-supplied Authority NEVER grants confirmed_human!).
	inputID := strings.TrimSpace(req.InputID)
	partID := strings.TrimSpace(req.PartID)
	var verifiedQuote *protocol.ContextDecisionQuote
	authority := protocol.AuthorityCandidateUnverified

	if req.Quote != nil {
		rawRef := strings.TrimSpace(req.Quote.Ref)
		if rawRef == "" {
			return dec, ev, false, fmt.Errorf("%w: quote.ref is required when quote is provided", ErrForbidden)
		}
		refInputID, refPartHint := parseQuoteRef(rawRef)
		if refInputID == "" {
			return dec, ev, false, fmt.Errorf("%w: quote.ref %q must reference a valid inputId", ErrForbidden, req.Quote.Ref)
		}
		if inputID != "" && refInputID != inputID {
			return dec, ev, false, fmt.Errorf("%w: quote.ref %q references input %q, does not match inputId %q", ErrForbidden, req.Quote.Ref, refInputID, inputID)
		}
		qInputID := inputID
		if qInputID == "" {
			qInputID = refInputID
		}
		matchedPart, vq, vErr := verifyHumanQuoteTx(ctx, tx, taskID, qInputID, partID, refPartHint, *req.Quote)
		if vErr != nil {
			return dec, ev, false, vErr
		}
		inputID = qInputID
		partID = matchedPart.PartID
		verifiedQuote = &vq
		if req.Authority != protocol.AuthorityCandidateUnverified {
			authority = protocol.AuthorityConfirmedHuman
		}
	} else if p.ExplicitHumanAction && p.ActorKind == protocol.ActorHuman {
		if inputID != "" {
			inp, iErr := loadContextInputByIDTx(ctx, tx, taskID, inputID)
			if iErr != nil {
				return dec, ev, false, iErr
			}
			if mutable, mErr := isUnconsumedMutablePendingInputTx(ctx, tx, inputID, inp.AttemptID); mErr != nil {
				return dec, ev, false, mErr
			} else if mutable {
				return dec, ev, false, fmt.Errorf("%w: input %s is an unconsumed mutable queue item and cannot back a confirmed decision until dispatched", ErrForbidden, inputID)
			}
			if inp.ActorKind != protocol.ActorHuman || !inp.HasVerifiedHuman {
				return dec, ev, false, fmt.Errorf("%w: input %s does not contain verified human content", ErrForbidden, inputID)
			}
			var matched *protocol.ContextInputPart
			for i := range inp.Parts {
				pt := &inp.Parts[i]
				if !pt.Trusted || pt.Kind != protocol.InputPartHuman {
					continue
				}
				if partID == "" || pt.PartID == partID {
					matched = pt
					break
				}
			}
			if matched == nil {
				return dec, ev, false, fmt.Errorf("%w: no verified human part found on input %s", ErrForbidden, inputID)
			}
			partID = matched.PartID
			verifiedQuote = &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inputID,
				RangeBytes: []int{matched.StartByte, matched.EndByte},
				SHA256:     matched.SHA256,
				Excerpt:    truncateRunes(matched.Text, 240),
			}
		}
		if req.Authority != protocol.AuthorityCandidateUnverified {
			authority = protocol.AuthorityConfirmedHuman
		}
	} else {
		// Model/agent/system proposal without a verified human quote ALWAYS stays candidate_unverified.
		authority = protocol.AuthorityCandidateUnverified
	}

	effectiveFrom := strings.TrimSpace(req.EffectiveFrom)
	if inputID != "" {
		if effectiveFrom != "" {
			parsedEF, _ := parseQuoteRef(effectiveFrom)
			if parsedEF != inputID {
				return dec, ev, false, fmt.Errorf("%w: effectiveFrom %q must match verified source input %q", ErrForbidden, effectiveFrom, inputID)
			}
		}
		effectiveFrom = inputID
	} else if authority != protocol.AuthorityConfirmedHuman {
		// Unquoted non-human candidates without a verified source input cannot claim synthetic effectiveFrom ordering.
		effectiveFrom = ""
	}

	decID := strings.TrimSpace(p.EventID)
	if decID == "" {
		decID = newID("dec")
	}
	payload := map[string]any{
		"id":        decID,
		"ruleId":    ruleID,
		"scope":     scope,
		"change":    req.Change,
		"effect":    effect,
		"authority": authority,
	}
	if inputID != "" {
		payload["inputId"] = inputID
	}
	if partID != "" {
		payload["partId"] = partID
	}
	if len(replaces) > 0 {
		payload["replaces"] = replaces
	}
	if verifiedQuote != nil {
		payload["quote"] = verifiedQuote
	}
	if effectiveFrom != "" {
		payload["effectiveFrom"] = effectiveFrom
	}

	evIns := eventInsert{
		EventID:    decID,
		StreamID:   "task:" + taskID,
		ProjectID:  projectID,
		TaskID:     taskID,
		AttemptID:  strings.TrimSpace(p.AttemptID),
		ActorKind:  p.ActorKind,
		ActorID:    strings.TrimSpace(p.ActorID),
		Kind:       protocol.EventContextDecision,
		Visibility: protocol.VisibilityAudit,
		Payload:    payload,
		CreatedAt:  now,
	}
	var insertedEv protocol.EventRecord
	var inserted bool
	var err error
	if p.Idempotent {
		insertedEv, inserted, err = insertEventIdempotentTx(ctx, tx, evIns)
	} else {
		insertedEv, err = insertEventTx(ctx, tx, evIns)
		inserted = err == nil
	}
	if err != nil {
		return dec, ev, false, err
	}
	ev = insertedEv
	dec = protocol.ContextDecision{
		ID:            decID,
		TaskID:        taskID,
		InputID:       inputID,
		PartID:        partID,
		RuleID:        ruleID,
		Scope:         scope,
		Change:        req.Change,
		Effect:        effect,
		Replaces:      replaces,
		Quote:         verifiedQuote,
		EffectiveFrom: effectiveFrom,
		RecordedSeq:   insertedEv.Seq,
		Authority:     authority,
		CreatedAt:     now,
	}
	return dec, ev, inserted, nil
}

func parseQuoteRef(ref string) (inputID string, partHint string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	ref = strings.TrimPrefix(ref, "turn/")
	ref = strings.TrimPrefix(ref, "input/")
	if hash := strings.IndexByte(ref, '#'); hash >= 0 {
		partHint = strings.TrimSpace(ref[hash+1:])
		ref = ref[:hash]
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "/ \t\n\r") {
		return "", ""
	}
	return ref, partHint
}

func partMatchesHint(pt protocol.ContextInputPart, idx int, hint string) bool {
	if hint == "" {
		return true
	}
	if pt.PartID == hint || strconv.Itoa(idx) == hint {
		return true
	}
	return strings.HasSuffix(pt.PartID, "/"+hint)
}

func isUnconsumedMutablePendingInputTx(ctx context.Context, tx *sql.Tx, inputID, attemptID string) (bool, error) {
	if strings.TrimSpace(attemptID) != "" {
		return false, nil
	}
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM task_pending_inputs
			WHERE input_id = ? AND state != 'dispatched'
		)
	`, inputID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists > 0, nil
}

func verifyHumanQuoteTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	inputID string,
	partID string,
	refPartHint string,
	quote protocol.ContextDecisionQuote,
) (protocol.ContextInputPart, protocol.ContextDecisionQuote, error) {
	inp, err := loadContextInputByIDTx(ctx, tx, taskID, inputID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s not found in task %s", ErrForbidden, inputID, taskID)
		}
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, err
	}
	// Reject quoting unconsumed mutable queue items until they are bound/dispatched to an immutable attempt.
	if mutable, mErr := isUnconsumedMutablePendingInputTx(ctx, tx, inputID, inp.AttemptID); mErr != nil {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, mErr
	} else if mutable {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s is an unconsumed mutable queue item and cannot back a confirmed decision until dispatched", ErrForbidden, inputID)
	}
	if inp.ActorKind != protocol.ActorHuman || !inp.HasVerifiedHuman {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s is not verified human provenance (actor=%s provenance=%s)", ErrForbidden, inputID, inp.ActorKind, inp.Provenance)
	}
	if len(quote.RangeBytes) != 2 {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote.rangeBytes must be [start, end]", ErrInvalidInput)
	}
	start, end := quote.RangeBytes[0], quote.RangeBytes[1]
	if start < 0 || end <= start {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: invalid quote.rangeBytes [%d, %d)", ErrInvalidInput, start, end)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(quote.SHA256))
	if wantSHA == "" {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote.sha256 is required", ErrInvalidInput)
	}

	verifySlice := func(text string, s, e int) (string, bool) {
		if s < 0 || e <= s || e > len(text) {
			return "", false
		}
		if !utf8.RuneStart(text[s]) || (e < len(text) && !utf8.RuneStart(text[e])) {
			return "", false
		}
		sub := text[s:e]
		if !utf8.ValidString(sub) {
			return "", false
		}
		if sha256Hex(sub) != wantSHA {
			return "", false
		}
		return sub, true
	}

	canonicalRef := "turn/" + inputID
	if refPartHint != "" {
		canonicalRef = canonicalRef + "#" + refPartHint
	}

	// Verify against specified (or any) Trusted human part, standardizing stored rangeBytes on canonical
	// raw input UTF-8 byte offsets [rawStart, rawEnd). Supports both canonical raw offsets (matching
	// `h8o context inputs`) and part-relative [0, len(pt.Text)] offsets even when partID is specified.
	for idx, pt := range inp.Parts {
		if partID != "" && pt.PartID != partID {
			continue
		}
		if refPartHint != "" && !partMatchesHint(pt, idx, refPartHint) {
			continue
		}
		if !pt.Trusted || pt.Kind != protocol.InputPartHuman {
			if partID != "" || refPartHint != "" {
				return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: part %s is not a verified human slice (kind=%s)", ErrForbidden, pt.PartID, pt.Kind)
			}
			continue
		}
		// 1. Canonical raw input byte offsets strictly contained inside this Trusted human part.
		if start >= pt.StartByte && end <= pt.EndByte && end <= len(inp.RawBody) {
			if sub, ok := verifySlice(inp.RawBody, start, end); ok {
				return pt, protocol.ContextDecisionQuote{
					Ref:        canonicalRef,
					RangeBytes: []int{start, end},
					SHA256:     wantSHA,
					Excerpt:    truncateRunes(sub, 240),
				}, nil
			}
		}
		// 2. Part-relative offsets inside pt.Text -> resolve to canonical raw byte offsets.
		if sub, ok := verifySlice(pt.Text, start, end); ok {
			return pt, protocol.ContextDecisionQuote{
				Ref:        canonicalRef,
				RangeBytes: []int{pt.StartByte + start, pt.StartByte + end},
				SHA256:     wantSHA,
				Excerpt:    truncateRunes(sub, 240),
			}, nil
		}
	}

	return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote byte range [%d, %d) / sha256 did not match any verified human slice on input %s", ErrForbidden, start, end, inputID)
}

type decisionScopeKey struct {
	Task      string
	Artifact  string
	Condition string
	RuleID    string
}

func normalizeDecisionScopeKey(d protocol.ContextDecision) decisionScopeKey {
	task := strings.ToLower(strings.TrimSpace(d.Scope.Task))
	if task == "" {
		task = strings.ToLower(strings.TrimSpace(d.TaskID))
	}
	return decisionScopeKey{
		Task:      task,
		Artifact:  strings.ToLower(strings.TrimSpace(d.Scope.Artifact)),
		Condition: strings.ToLower(strings.TrimSpace(d.Scope.Condition)),
		RuleID:    strings.ToLower(strings.TrimSpace(d.RuleID)),
	}
}

func canDecisionReplaceTarget(newer, older protocol.ContextDecision) bool {
	nk := normalizeDecisionScopeKey(newer)
	ok := normalizeDecisionScopeKey(older)
	if nk.Task != ok.Task {
		return false
	}
	// Never revoke a sibling rule with a different ruleId (e.g. nav/mobile layout vs review)!
	if nk.RuleID != ok.RuleID {
		return false
	}
	if nk.Artifact != "" && ok.Artifact != "" && nk.Artifact != ok.Artifact {
		return false
	}
	// A scoped condition exception (e.g. condition="mobile") MUST NOT revoke an untouched
	// baseline (condition="" or condition="desktop")!
	if nk.Condition != "" && nk.Condition != ok.Condition {
		return false
	}
	// Global override (nk.Condition == "") replacing a scoped condition requires exact artifact match.
	if nk.Condition == "" && ok.Condition != "" {
		return nk.Artifact == ok.Artifact
	}
	// Exact condition match with matching ruleId and compatible artifact.
	return nk.Artifact == ok.Artifact || nk.Artifact == "" || ok.Artifact == ""
}

type decisionInputOrder struct {
	AttemptNo      int
	TurnNo         int
	AnchorEventSeq int64
	InputRowID     int64
	CreatedAt      int64
}

type decisionEffectiveSortKey struct {
	AnchorSeq   int64
	AttemptNo   int
	TurnNo      int
	InputRowID  int64
	NatTieBreak int64
	RecordedSeq int64
	CreatedAt   int64
	ID          string
	// Temporary metadata used strictly before sorting to normalize synthetic natural-number groups.
	hasNatNum bool
	natPrefix string
	natNum    int64
}

var effectiveFromNaturalRe = regexp.MustCompile(`^(?:turn/|input/)?([A-Za-z_]*?)(\d+)$`)

func buildDecisionSortKey(d protocol.ContextDecision, idx int, inputOrders map[string]decisionInputOrder) decisionEffectiveSortKey {
	baseSeq := d.RecordedSeq
	if baseSeq <= 0 {
		baseSeq = int64(idx + 1)
	}
	k := decisionEffectiveSortKey{
		AnchorSeq:   baseSeq,
		RecordedSeq: d.RecordedSeq,
		CreatedAt:   d.CreatedAt,
		ID:          d.ID,
	}
	refID := strings.TrimSpace(d.EffectiveFrom)
	if refID != "" {
		if parsed, _ := parseQuoteRef(refID); parsed != "" {
			refID = parsed
		}
	}
	if refID == "" {
		refID = strings.TrimSpace(d.InputID)
	}
	if ord, ok := inputOrders[refID]; ok {
		k.AttemptNo = ord.AttemptNo
		k.TurnNo = ord.TurnNo
		k.InputRowID = ord.InputRowID
		if ord.AnchorEventSeq > 0 {
			k.AnchorSeq = ord.AnchorEventSeq
		}
		return k
	}
	if d.InputID != "" {
		if ord, ok := inputOrders[strings.TrimSpace(d.InputID)]; ok {
			k.AttemptNo = ord.AttemptNo
			k.TurnNo = ord.TurnNo
			k.InputRowID = ord.InputRowID
			if ord.AnchorEventSeq > 0 {
				k.AnchorSeq = ord.AnchorEventSeq
			}
			return k
		}
	}
	if ef := strings.TrimSpace(d.EffectiveFrom); ef != "" {
		if m := effectiveFromNaturalRe.FindStringSubmatch(ef); len(m) == 3 {
			if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
				k.hasNatNum = true
				k.natPrefix = strings.ToLower(m[1])
				k.natNum = n
				k.NatTieBreak = n
			}
		}
	}
	return k
}

// decisionSortKeyLess implements a strictly transitive, unconditional lexicographic strict weak ordering.
func decisionSortKeyLess(a, b decisionEffectiveSortKey) bool {
	if a.AnchorSeq != b.AnchorSeq {
		return a.AnchorSeq < b.AnchorSeq
	}
	if a.AttemptNo != b.AttemptNo {
		return a.AttemptNo < b.AttemptNo
	}
	if a.TurnNo != b.TurnNo {
		return a.TurnNo < b.TurnNo
	}
	if a.InputRowID != b.InputRowID {
		return a.InputRowID < b.InputRowID
	}
	if a.NatTieBreak != b.NatTieBreak {
		return a.NatTieBreak < b.NatTieBreak
	}
	if a.RecordedSeq != b.RecordedSeq {
		return a.RecordedSeq < b.RecordedSeq
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt < b.CreatedAt
	}
	return a.ID < b.ID
}

// ResolveContextDecisions computes the deterministic net-active confirmed decision set,
// unverified candidate gaps, and superseded decision IDs from chronological context.decision events.
//
// Invariants:
//   - Only confirmed_human decisions enter ActiveDecisions or supersede prior decisions.
//   - Implicit changes follow canonical effectiveFrom order. An explicit, scope-valid
//     replacement must replay after the confirmed decision it names.
//   - Superseded decisions are removed from ActiveDecisions (never competing in prompt attention)
//     while preserved in append-only History for audit/query.
//   - Scoped exceptions (e.g. condition="mobile") NEVER revoke an untouched baseline
//     (condition="" or "desktop") or another ruleId (e.g. "review-entry").
func ResolveContextDecisions(history []protocol.ContextDecision) (active []protocol.ContextDecision, gaps []protocol.ContextDecision, supersededIDs []string) {
	return resolveContextDecisionsWithOrder(history, nil)
}

func resolveContextDecisionsWithOrder(
	history []protocol.ContextDecision,
	inputOrders map[string]decisionInputOrder,
) (active []protocol.ContextDecision, gaps []protocol.ContextDecision, supersededIDs []string) {
	type replacementTarget struct {
		id    string
		scope decisionScopeKey
	}
	type indexedDecision struct {
		dec     protocol.ContextDecision
		key     decisionEffectiveSortKey
		targets []replacementTarget
	}
	ordered := make([]indexedDecision, len(history))
	prefixGroups := map[string][]int{}
	for i, d := range history {
		k := buildDecisionSortKey(d, i, inputOrders)
		ordered[i] = indexedDecision{
			dec: d,
			key: k,
		}
		if k.hasNatNum {
			prefixGroups[k.natPrefix] = append(prefixGroups[k.natPrefix], i)
		}
	}
	// Normalize synthetic natural-number EffectiveFrom groups (e.g. u09, u10) onto the sorted
	// representative AnchorSeqs of that prefix group before sorting, guaranteeing 100% strict
	// transitivity even when interleaved with unanchored decisions!
	for _, idxs := range prefixGroups {
		minSeqByNum := map[int64]int64{}
		for _, idx := range idxs {
			k := ordered[idx].key
			if prev, exists := minSeqByNum[k.natNum]; !exists || k.AnchorSeq < prev {
				minSeqByNum[k.natNum] = k.AnchorSeq
			}
		}
		if len(minSeqByNum) <= 1 {
			continue
		}
		nums := make([]int64, 0, len(minSeqByNum))
		repSeqs := make([]int64, 0, len(minSeqByNum))
		for num, seq := range minSeqByNum {
			nums = append(nums, num)
			repSeqs = append(repSeqs, seq)
		}
		sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
		sort.Slice(repSeqs, func(i, j int) bool { return repSeqs[i] < repSeqs[j] })
		mapped := make(map[int64]int64, len(nums))
		for j, num := range nums {
			mapped[num] = repSeqs[j]
		}
		for _, idx := range idxs {
			ordered[idx].key.AnchorSeq = mapped[ordered[idx].key.natNum]
		}
	}
	// A confirmation can quote a turn before the rule it explicitly replaces.
	// Process references in append order so chains inherit their target's replay
	// position without changing the quote's effectiveFrom or the sort comparator.
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].dec.RecordedSeq < ordered[j].dec.RecordedSeq
	})
	prior := make(map[string]int)
	latestConfirmedRecordedSeq := make(map[decisionScopeKey]int64)
	for i := range ordered {
		item := &ordered[i]
		d := item.dec
		if d.Authority != protocol.AuthorityConfirmedHuman {
			continue
		}
		latestConfirmedRecordedSeq[normalizeDecisionScopeKey(d)] = d.RecordedSeq
		for _, id := range d.Replaces {
			pos, ok := prior[id]
			if !ok {
				continue
			}
			old := &ordered[pos]
			if !canDecisionReplaceTarget(d, old.dec) {
				continue
			}
			item.targets = append(item.targets, replacementTarget{id, normalizeDecisionScopeKey(old.dec)})
			if d.RecordedSeq > old.dec.RecordedSeq && decisionSortKeyLess(item.key, old.key) {
				item.key = old.key
				item.key.RecordedSeq, item.key.CreatedAt, item.key.ID = d.RecordedSeq, d.CreatedAt, d.ID
			}
		}
		if d.Change != protocol.DecisionRelease {
			prior[d.ID] = i
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return decisionSortKeyLess(ordered[i].key, ordered[j].key)
	})

	activeByKey := map[decisionScopeKey]indexedDecision{}
	supersededSet := map[string]bool{}
	var supersededOrder []string
	markSuperseded := func(id string) {
		if id == "" || supersededSet[id] {
			return
		}
		supersededSet[id] = true
		supersededOrder = append(supersededOrder, id)
	}

	latestConfirmedByKey := map[decisionScopeKey]decisionEffectiveSortKey{}
	var rawCandidates []indexedDecision

	for _, item := range ordered {
		d := item.dec
		if d.Authority != protocol.AuthorityConfirmedHuman {
			rawCandidates = append(rawCandidates, item)
			continue
		}
		dk := normalizeDecisionScopeKey(d)
		latestConfirmedByKey[dk] = item.key

		// Only retire the named rule, never a successor in the same scope.
		for _, target := range item.targets {
			if current, ok := activeByKey[target.scope]; ok && current.dec.ID == target.id {
				delete(activeByKey, target.scope)
				markSuperseded(target.id)
			}
		}

		// Apply the operation on this decision's exact 4-tuple scope key.
		if prev, exists := activeByKey[dk]; exists {
			markSuperseded(prev.dec.ID)
			delete(activeByKey, dk)
		}
		if d.Change == protocol.DecisionRelease {
			// Release removes the rule from active set without installing a replacement command.
			continue
		}
		activeByKey[dk] = item
	}

	activeItems := make([]indexedDecision, 0, len(activeByKey))
	for _, it := range activeByKey {
		activeItems = append(activeItems, it)
	}
	sort.Slice(activeItems, func(i, j int) bool {
		return decisionSortKeyLess(activeItems[i].key, activeItems[j].key)
	})
	active = make([]protocol.ContextDecision, len(activeItems))
	for i, it := range activeItems {
		active[i] = it.dec
	}

	// A human may settle a proposal using an earlier quote. Keep proposals
	// recorded after that action, even when the same scope was confirmed before.
	gapByKey := map[decisionScopeKey]indexedDecision{}
	for _, c := range rawCandidates {
		ck := normalizeDecisionScopeKey(c.dec)
		if c.dec.RecordedSeq > 0 && latestConfirmedRecordedSeq[ck] > c.dec.RecordedSeq {
			continue
		}
		if confKey, ok := latestConfirmedByKey[ck]; ok && decisionSortKeyLess(c.key, confKey) {
			continue
		}
		gapByKey[ck] = c
	}
	gapItems := make([]indexedDecision, 0, len(gapByKey))
	for _, g := range gapByKey {
		gapItems = append(gapItems, g)
	}
	sort.Slice(gapItems, func(i, j int) bool {
		return decisionSortKeyLess(gapItems[i].key, gapItems[j].key)
	})
	gaps = make([]protocol.ContextDecision, len(gapItems))
	for i, g := range gapItems {
		gaps[i] = g.dec
	}

	return active, gaps, supersededOrder
}

func loadTaskDecisionInputOrdersTx(ctx context.Context, tx *sql.Tx, taskID string) (map[string]decisionInputOrder, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT i.input_id,
		       COALESCE(a.attempt_no, 0),
		       i.turn_no,
		       CASE
		         WHEN i.attempt_id != '' THEN COALESCE((SELECT MIN(e.seq) FROM events e WHERE e.task_id = i.task_id AND e.attempt_id = i.attempt_id), 0)
		         ELSE COALESCE((SELECT MIN(e.seq) FROM events e WHERE e.task_id = i.task_id AND e.kind = 'task.created'), 0)
		       END,
		       i.rowid,
		       i.created_at
		FROM task_context_inputs i
		LEFT JOIN attempts a ON a.attempt_id = i.attempt_id
		WHERE i.task_id = ?
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]decisionInputOrder{}
	for rows.Next() {
		var inpID string
		var ord decisionInputOrder
		if err := rows.Scan(&inpID, &ord.AttemptNo, &ord.TurnNo, &ord.AnchorEventSeq, &ord.InputRowID, &ord.CreatedAt); err != nil {
			return nil, err
		}
		out[inpID] = ord
	}
	return out, rows.Err()
}

func loadTaskContextDecisionsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.ContextDecision, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, event_id, actor_kind, payload_json, created_at
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq ASC
	`, taskID, string(protocol.EventContextDecision))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.ContextDecision
	for rows.Next() {
		var seq, createdAt int64
		var eventID, actorKindStr, raw string
		if err := rows.Scan(&seq, &eventID, &actorKindStr, &raw, &createdAt); err != nil {
			return nil, err
		}
		var dec protocol.ContextDecision
		if err := json.Unmarshal([]byte(raw), &dec); err != nil {
			continue
		}
		var lateMeta struct {
			LateArrival bool `json:"late_arrival"`
		}
		_ = json.Unmarshal([]byte(raw), &lateMeta)
		if dec.ID == "" {
			dec.ID = eventID
		}
		dec.TaskID = taskID
		dec.RecordedSeq = seq
		dec.CreatedAt = createdAt
		if !dec.Authority.IsValid() {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		// Defense-in-depth: late_arrival outbox frames and non-human decisions without a verified
		// quote can NEVER be elevated to confirmed_human on read.
		if lateMeta.LateArrival {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		if dec.Authority == protocol.AuthorityConfirmedHuman &&
			protocol.ActorKind(actorKindStr) != protocol.ActorHuman &&
			(dec.Quote == nil || strings.TrimSpace(dec.Quote.Ref) == "" || strings.TrimSpace(dec.Quote.SHA256) == "" || len(dec.Quote.RangeBytes) != 2) {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		out = append(out, dec)
	}
	return out, rows.Err()
}

func filterDecisionSliceAfterResetFloor(
	decisions []protocol.ContextDecision,
	effAttemptFloor int,
	effEventFloor int64,
	inputOrders map[string]decisionInputOrder,
) []protocol.ContextDecision {
	if (effAttemptFloor <= 0 && effEventFloor <= 0) || len(decisions) == 0 {
		return decisions
	}
	out := make([]protocol.ContextDecision, 0, len(decisions))
	for _, d := range decisions {
		if effEventFloor > 0 && d.RecordedSeq > 0 && d.RecordedSeq <= effEventFloor {
			continue
		}
		refID := strings.TrimSpace(d.EffectiveFrom)
		if refID != "" {
			if parsed, _ := parseQuoteRef(refID); parsed != "" {
				refID = parsed
			}
		}
		if refID == "" {
			refID = strings.TrimSpace(d.InputID)
		}
		if ord, ok := inputOrders[refID]; ok {
			if effAttemptFloor > 0 && ord.AttemptNo > 0 && ord.AttemptNo <= effAttemptFloor {
				continue
			}
			if effEventFloor > 0 && ord.AnchorEventSeq > 0 && ord.AnchorEventSeq <= effEventFloor {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

func loadTaskEffectiveResetFloorTx(ctx context.Context, tx *sql.Tx, taskID string, minAttemptNo int) (int, int64) {
	var dbAttemptFloor int
	var dbEventFloor int64
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(delta_floor_attempt_no, 0), COALESCE(delta_floor_event_seq, 0)
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&dbAttemptFloor, &dbEventFloor)
	effAttemptFloor := minAttemptNo
	if dbAttemptFloor > effAttemptFloor {
		effAttemptFloor = dbAttemptFloor
	}
	effEventFloor := dbEventFloor
	if effAttemptFloor > 0 {
		var attFloorSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(e.seq), 0)
			FROM events e
			JOIN attempts a ON a.attempt_id = e.attempt_id
			WHERE a.task_id = ? AND a.attempt_no <= ?
		`, taskID, effAttemptFloor).Scan(&attFloorSeq)
		if attFloorSeq > effEventFloor {
			effEventFloor = attFloorSeq
		}
	}
	return effAttemptFloor, effEventFloor
}

// GetTaskContextDecisionsAfterResetFloor returns the post-reset net-active decisions, unverified gaps,
// superseded IDs, and post-reset history strictly excluding all decisions at or before the task's
// delta_floor_attempt_no / delta_floor_event_seq (including idle decisions recorded between attempts).
func (s *Store) GetTaskContextDecisionsAfterResetFloor(ctx context.Context, taskID string, minAttemptNo int) (protocol.TaskContextDecisionsResponse, error) {
	var resp protocol.TaskContextDecisionsResponse
	resp.TaskID = taskID
	resp.ActiveDecisions = []protocol.ContextDecision{}
	resp.History = []protocol.ContextDecision{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.Continuity = cont
		history, err := loadTaskContextDecisionsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		inputOrders, err := loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		effAttemptFloor, effEventFloor := loadTaskEffectiveResetFloorTx(ctx, tx, taskID, minAttemptNo)
		filteredHistory := filterDecisionSliceAfterResetFloor(history, effAttemptFloor, effEventFloor, inputOrders)
		active, gaps, superseded := resolveContextDecisionsWithOrder(filteredHistory, inputOrders)
		resp.ActiveDecisions = active
		resp.UnverifiedGaps = gaps
		resp.History = filteredHistory
		resp.SupersededIDs = superseded
		return nil
	})
	return resp, err
}

// GetTaskContextDecisions returns continuity state, net-active decisions, unverified gaps,
// superseded IDs, and full append-only decision history for taskID.
func (s *Store) GetTaskContextDecisions(ctx context.Context, taskID string) (protocol.TaskContextDecisionsResponse, error) {
	var resp protocol.TaskContextDecisionsResponse
	resp.TaskID = taskID
	resp.ActiveDecisions = []protocol.ContextDecision{}
	resp.History = []protocol.ContextDecision{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.Continuity = cont
		history, err := loadTaskContextDecisionsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		inputOrders, err := loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		active, gaps, superseded := resolveContextDecisionsWithOrder(history, inputOrders)
		resp.ActiveDecisions = active
		resp.UnverifiedGaps = gaps
		resp.History = history
		resp.SupersededIDs = superseded
		return nil
	})
	return resp, err
}

// FilterContextDecisionsAfterResetFloor removes pre-reset decisions anchored strictly at or before
// the task's effective reset floor (delta_floor_attempt_no / delta_floor_event_seq / minAttemptNo).
func (s *Store) FilterContextDecisionsAfterResetFloor(
	ctx context.Context,
	taskID string,
	decisions []protocol.ContextDecision,
	minAttemptNo int,
) []protocol.ContextDecision {
	if len(decisions) == 0 {
		return decisions
	}
	var effAttemptFloor int
	var effEventFloor int64
	var inputOrders map[string]decisionInputOrder
	_ = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		effAttemptFloor, effEventFloor = loadTaskEffectiveResetFloorTx(ctx, tx, taskID, minAttemptNo)
		if effAttemptFloor > 0 || effEventFloor > 0 {
			inputOrders, _ = loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		}
		return nil
	})
	return filterDecisionSliceAfterResetFloor(decisions, effAttemptFloor, effEventFloor, inputOrders)
}
