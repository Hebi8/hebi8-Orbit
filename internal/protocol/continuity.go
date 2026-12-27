package protocol

import (
	"slices"
	"strings"
	"unicode"
)

// ContinuityTier classifies a task's continuity lifecycle policy.
type ContinuityTier string

const (
	ContinuityTierHebi8       ContinuityTier = "hebi8"
	ContinuityTierInteractive ContinuityTier = "interactive"
	ContinuityTierWorker      ContinuityTier = "worker"
)

var AllContinuityTiers = []ContinuityTier{
	ContinuityTierHebi8,
	ContinuityTierInteractive,
	ContinuityTierWorker,
}

func (v ContinuityTier) IsValid() bool { return slices.Contains(AllContinuityTiers, v) }

// InputPartKind classifies one structured segment inside an inbound task turn.
type InputPartKind string

const (
	InputPartHuman             InputPartKind = "human"
	InputPartDelegationReceipt InputPartKind = "delegation_receipt"
	InputPartBusEnvelope       InputPartKind = "bus_envelope"
	InputPartSystemDelta       InputPartKind = "system_delta"
	InputPartScheduleTrigger   InputPartKind = "schedule_trigger"
	InputPartAnnotationContext InputPartKind = "annotation_context"
	InputPartReviewQuote       InputPartKind = "review_quote"
)

var AllInputPartKinds = []InputPartKind{
	InputPartHuman,
	InputPartDelegationReceipt,
	InputPartBusEnvelope,
	InputPartSystemDelta,
	InputPartScheduleTrigger,
	InputPartAnnotationContext,
	InputPartReviewQuote,
}

func (v InputPartKind) IsValid() bool { return slices.Contains(AllInputPartKinds, v) }

// InputProvenanceKind records Hub-trusted ingress attribution for an input turn.
type InputProvenanceKind string

const (
	InputProvenanceHumanDirect     InputProvenanceKind = "human_direct"
	InputProvenanceHumanAnnotation InputProvenanceKind = "human_annotation"
	InputProvenanceAgentDelegation InputProvenanceKind = "agent_delegation"
	InputProvenanceChildResult     InputProvenanceKind = "child_result"
	InputProvenanceBusWake         InputProvenanceKind = "bus_wake"
	InputProvenanceBusSpawn        InputProvenanceKind = "bus_spawn"
	InputProvenanceScheduleTrigger InputProvenanceKind = "schedule_trigger"
	InputProvenanceReviewGate      InputProvenanceKind = "review_gate"
	InputProvenancePADispatch      InputProvenanceKind = "pa_dispatch"
	InputProvenanceSystem          InputProvenanceKind = "system"
)

var AllInputProvenanceKinds = []InputProvenanceKind{
	InputProvenanceHumanDirect,
	InputProvenanceHumanAnnotation,
	InputProvenanceAgentDelegation,
	InputProvenanceChildResult,
	InputProvenanceBusWake,
	InputProvenanceBusSpawn,
	InputProvenanceScheduleTrigger,
	InputProvenanceReviewGate,
	InputProvenancePADispatch,
	InputProvenanceSystem,
}

func (v InputProvenanceKind) IsValid() bool { return slices.Contains(AllInputProvenanceKinds, v) }

// IsTrustedHuman reports whether the provenance originated from a verified human ingress endpoint.
func (v InputProvenanceKind) IsTrustedHuman() bool {
	return v == InputProvenanceHumanDirect || v == InputProvenanceHumanAnnotation
}

// ContextDecisionChange enumerates the 5 canonical append-only decision ledger operations.
type ContextDecisionChange string

const (
	DecisionSetFocus ContextDecisionChange = "set_focus"
	DecisionPreserve ContextDecisionChange = "preserve"
	DecisionRestrict ContextDecisionChange = "restrict"
	DecisionReplace  ContextDecisionChange = "replace"
	DecisionRelease  ContextDecisionChange = "release"
)

var AllContextDecisionChanges = []ContextDecisionChange{
	DecisionSetFocus,
	DecisionPreserve,
	DecisionRestrict,
	DecisionReplace,
	DecisionRelease,
}

func (v ContextDecisionChange) IsValid() bool { return slices.Contains(AllContextDecisionChanges, v) }

// ContextDecisionAuthority distinguishes Hub-verified human authority from unverified model candidates.
type ContextDecisionAuthority string

const (
	AuthorityConfirmedHuman      ContextDecisionAuthority = "confirmed_human"
	AuthorityCandidateUnverified ContextDecisionAuthority = "candidate_unverified"
)

var AllContextDecisionAuthorities = []ContextDecisionAuthority{
	AuthorityConfirmedHuman,
	AuthorityCandidateUnverified,
}

func (v ContextDecisionAuthority) IsValid() bool {
	return slices.Contains(AllContextDecisionAuthorities, v)
}

// ContextInputPart captures one attributed UTF-8 byte slice within an inbound task input.
type ContextInputPart struct {
	PartID    string        `json:"partId"`
	Kind      InputPartKind `json:"kind"`
	Text      string        `json:"text"`
	StartByte int           `json:"startByte"`
	EndByte   int           `json:"endByte"`
	SHA256    string        `json:"sha256"`
	Trusted   bool          `json:"trusted"`
}

// ContextInputRecord stores immutable Hub-attributed input provenance and split parts.
type ContextInputRecord struct {
	InputID          string              `json:"inputId"`
	TaskID           string              `json:"taskId"`
	AttemptID        string              `json:"attemptId,omitempty"`
	TurnNo           int                 `json:"turnNo"`
	ActorKind        ActorKind           `json:"actorKind"`
	ActorID          string              `json:"actorId"`
	Provenance       InputProvenanceKind `json:"provenance"`
	RawBody          string              `json:"rawBody"`
	RawSHA256        string              `json:"rawSha256"`
	Parts            []ContextInputPart  `json:"parts"`
	HasVerifiedHuman bool                `json:"hasVerifiedHuman"`
	CreatedAt        int64               `json:"createdAt"`
}

// ContextDecisionScope defines the exact task/artifact/condition applicability of a decision rule.
type ContextDecisionScope struct {
	Task      string `json:"task,omitempty"`
	Artifact  string `json:"artifact,omitempty"`
	Condition string `json:"condition,omitempty"`
}

// ContextDecisionEffect describes the operational effect and 1-line rationale of a decision.
type ContextDecisionEffect struct {
	Requirement string `json:"requirement,omitempty"`
	Action      string `json:"action,omitempty"`
	Allowed     *bool  `json:"allowed,omitempty"`
	Summary     string `json:"summary,omitempty"`
	Why         string `json:"why,omitempty"`
}

// ContextDecisionQuote binds a decision to an exact UTF-8 byte slice + SHA-256 digest of a verified human input.
type ContextDecisionQuote struct {
	Ref        string `json:"ref"`
	RangeBytes []int  `json:"rangeBytes,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Excerpt    string `json:"excerpt,omitempty"`
}

// ContextDecision is the canonical logical view of an append-only context.decision event.
type ContextDecision struct {
	ID            string                   `json:"id"`
	TaskID        string                   `json:"taskId"`
	InputID       string                   `json:"inputId,omitempty"`
	PartID        string                   `json:"partId,omitempty"`
	RuleID        string                   `json:"ruleId"`
	Scope         ContextDecisionScope     `json:"scope"`
	Change        ContextDecisionChange    `json:"change"`
	Effect        ContextDecisionEffect    `json:"effect"`
	Replaces      []string                 `json:"replaces,omitempty"`
	Quote         *ContextDecisionQuote    `json:"quote,omitempty"`
	EffectiveFrom string                   `json:"effectiveFrom,omitempty"`
	RecordedSeq   int64                    `json:"recordedSeq"`
	Authority     ContextDecisionAuthority `json:"authority"`
	CreatedAt     int64                    `json:"createdAt"`
}

// RecordContextDecisionRequest submits a context.decision event to the Hub.
// Any client-supplied Authority is ignored by the Hub in favor of server-side verification.
type RecordContextDecisionRequest struct {
	InputID       string                   `json:"inputId,omitempty"`
	PartID        string                   `json:"partId,omitempty"`
	RuleID        string                   `json:"ruleId"`
	Scope         ContextDecisionScope     `json:"scope"`
	Change        ContextDecisionChange    `json:"change"`
	Effect        ContextDecisionEffect    `json:"effect"`
	Replaces      []string                 `json:"replaces,omitempty"`
	Quote         *ContextDecisionQuote    `json:"quote,omitempty"`
	EffectiveFrom string                   `json:"effectiveFrom,omitempty"`
	Authority     ContextDecisionAuthority `json:"authority,omitempty"`
}

// TaskContinuityView exposes per-task continuity tier, policy revision, and promotion metadata.
type TaskContinuityView struct {
	TaskID            string              `json:"taskId"`
	Tier              ContinuityTier      `json:"tier"`
	OriginActorKind   ActorKind           `json:"originActorKind,omitempty"`
	OriginActorID     string              `json:"originActorId,omitempty"`
	OriginProvenance  InputProvenanceKind `json:"originProvenance,omitempty"`
	PolicyRev         int64               `json:"policyRev"`
	RuntimeEpoch      int64               `json:"runtimeEpoch"`
	PromotedFromTier  ContinuityTier      `json:"promotedFromTier,omitempty"`
	PromotedByInputID string              `json:"promotedByInputId,omitempty"`
	PromotedAt        *int64              `json:"promotedAt,omitempty"`
	UpdatedAt         int64               `json:"updatedAt"`
}

// TaskContextDecisionsResponse returns resolved net-active decisions, unverified gaps, and full audit history.
type TaskContextDecisionsResponse struct {
	TaskID          string             `json:"taskId"`
	Continuity      TaskContinuityView `json:"continuity"`
	ActiveDecisions []ContextDecision  `json:"activeDecisions"`
	UnverifiedGaps  []ContextDecision  `json:"unverifiedGaps,omitempty"`
	History         []ContextDecision  `json:"history,omitempty"`
	SupersededIDs   []string           `json:"supersededIds,omitempty"`
}

// TaskContextInputsResponse returns attributed inputs for a task with exact human/machine split parts.
type TaskContextInputsResponse struct {
	TaskID string               `json:"taskId"`
	Inputs []ContextInputRecord `json:"inputs"`
}

// WorkingViewSectionMetric reports unit usage against cap for one Working View section.
type WorkingViewSectionMetric struct {
	Name   string `json:"name"`
	Units  int    `json:"units"`
	Budget int    `json:"budget"`
}

// WorkingViewResponse returns the assembled compact fresh-instance Working View and budget telemetry.
type WorkingViewResponse struct {
	TaskID               string                     `json:"taskId"`
	Tier                 ContinuityTier             `json:"tier"`
	TotalUnits           int                        `json:"totalUnits"`
	TaskUnits            int                        `json:"taskUnits"`
	SubjectUnits         int                        `json:"subjectUnits"`
	MaxUnits             int                        `json:"maxUnits"`
	SubjectInjected      bool                       `json:"subjectInjected"`
	SubjectSkippedReason string                     `json:"subjectSkippedReason,omitempty"`
	Sections             []WorkingViewSectionMetric `json:"sections"`
	Rendered             string                     `json:"rendered"`
}

func findLastASCIICaseInsensitive(s, needle string) int {
	n := len(needle)
	if n == 0 || len(s) < n {
		return -1
	}
	for i := len(s) - n; i >= 0; i-- {
		if strings.EqualFold(s[i:i+n], needle) {
			return i
		}
	}
	return -1
}

// HasTurnPresenceModeAttr reports whether openTag is a well-formed `<turn_presence ... mode="...">` opening tag.
func HasTurnPresenceModeAttr(openTag string) bool {
	const prefix = "<turn_presence"
	if len(openTag) < len(`<turn_presence mode="a">`) || openTag[0] != '<' || openTag[len(openTag)-1] != '>' {
		return false
	}
	if !strings.EqualFold(openTag[:len(prefix)], prefix) {
		return false
	}
	ch := openTag[len(prefix)]
	if ch != ' ' && ch != '\t' {
		return false
	}
	inner := openTag[len(prefix)+1 : len(openTag)-1]
	if strings.ContainsAny(inner, "<\n\r") {
		return false
	}
	for _, quote := range []byte{'"', '\''} {
		needle := "mode=" + string(quote)
		idx := findLastASCIICaseInsensitive(inner, needle)
		if idx < 0 {
			continue
		}
		if idx > 0 && inner[idx-1] != ' ' && inner[idx-1] != '\t' {
			continue
		}
		valStart := idx + len(needle)
		if valEndRel := strings.IndexByte(inner[valStart:], quote); valEndRel > 0 {
			return true
		}
	}
	return false
}

// FindTrailingTurnPresenceBounds locates a complete trailing `<turn_presence mode="...">...</turn_presence>`
// block (at start of string or on its own trailing line) and returns its `[start, end)` byte bounds in `s`.
func FindTrailingTurnPresenceBounds(s string) (start, end int, ok bool) {
	const closeTag = "</turn_presence>"
	trimmedRight := strings.TrimRightFunc(s, unicode.IsSpace)
	trimEnd := len(trimmedRight)
	if trimEnd < len(closeTag) || !strings.EqualFold(s[trimEnd-len(closeTag):trimEnd], closeTag) {
		return 0, 0, false
	}
	closeStart := trimEnd - len(closeTag)
	openIdx := findLastASCIICaseInsensitive(s[:closeStart], "<turn_presence")
	if openIdx < 0 {
		return 0, 0, false
	}
	if openIdx > 0 && strings.TrimSpace(s[:openIdx]) != "" && s[openIdx-1] != '\n' {
		return 0, 0, false
	}
	openEndRel := strings.IndexByte(s[openIdx:closeStart], '>')
	if openEndRel < 0 {
		return 0, 0, false
	}
	openTag := s[openIdx : openIdx+openEndRel+1]
	if !HasTurnPresenceModeAttr(openTag) {
		return 0, 0, false
	}
	if findLastASCIICaseInsensitive(s[openIdx+openEndRel+1:closeStart], closeTag) >= 0 {
		return 0, 0, false
	}
	return openIdx, trimEnd, true
}

// HasLeadingTurnPresenceDirective reports whether s begins with a complete `<turn_presence mode="...">...</turn_presence>` line/block.
func HasLeadingTurnPresenceDirective(s string) bool {
	const closeTag = "</turn_presence>"
	trimmedLeft := strings.TrimLeftFunc(s, unicode.IsSpace)
	if len(trimmedLeft) < len(`<turn_presence mode="a"></turn_presence>`) {
		return false
	}
	if !strings.EqualFold(trimmedLeft[:len("<turn_presence")], "<turn_presence") {
		return false
	}
	ch := trimmedLeft[len("<turn_presence")]
	if ch != ' ' && ch != '\t' {
		return false
	}
	openEndRel := strings.IndexByte(trimmedLeft, '>')
	if openEndRel < 0 || !HasTurnPresenceModeAttr(trimmedLeft[:openEndRel+1]) {
		return false
	}
	closeRel := findLastASCIICaseInsensitiveFirst(trimmedLeft[openEndRel+1:], closeTag)
	if closeRel < 0 {
		return false
	}
	afterClose := trimmedLeft[openEndRel+1+closeRel+len(closeTag):]
	return strings.TrimSpace(afterClose) == "" || strings.HasPrefix(afterClose, "\n") || strings.HasPrefix(afterClose, "\r\n")
}

func findLastASCIICaseInsensitiveFirst(s, needle string) int {
	n := len(needle)
	if n == 0 || len(s) < n {
		return -1
	}
	for i := 0; i+n <= len(s); i++ {
		if strings.EqualFold(s[i:i+n], needle) {
			return i
		}
	}
	return -1
}
