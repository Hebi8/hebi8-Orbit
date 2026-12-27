package protocol

import (
	"regexp"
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

// ContextInjectionKind classifies a ground-truth context injection block actually dispatched to the model.
type ContextInjectionKind string

const (
	ContextInjectionCrossAdapter    ContextInjectionKind = "cross_adapter"
	ContextInjectionSessionRecovery ContextInjectionKind = "session_recovery"
	ContextInjectionHebi8Fold       ContextInjectionKind = "hebi8_fold"
)

var AllContextInjectionKinds = []ContextInjectionKind{
	ContextInjectionCrossAdapter,
	ContextInjectionSessionRecovery,
	ContextInjectionHebi8Fold,
}

func (v ContextInjectionKind) IsValid() bool { return slices.Contains(AllContextInjectionKinds, v) }

// ContextInjectionMeta records ground-truth context actually injected into an attempt's dispatched prompt.
type ContextInjectionMeta struct {
	Kind          ContextInjectionKind `json:"kind"`
	Reason        string               `json:"reason,omitempty"`
	TargetAdapter Adapter              `json:"targetAdapter,omitempty"`
	Units         int                  `json:"units"`
	Content       string               `json:"content"`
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

// TaskContextInputsResponse returns attributed inputs for a task with exact human/machine split parts.
type TaskContextInputsResponse struct {
	TaskID string               `json:"taskId"`
	Inputs []ContextInputRecord `json:"inputs"`
}

const turnPresenceCloseTag = "</turn_presence>"

var turnPresenceValidOpenRe = regexp.MustCompile(`(?i)<turn_presence[\t ]+(?:[^\n\r<>]*[\t ])?mode=(?:"[^"\n\r<>]+"|'[^'\n\r<>]+')[^\n\r<>]*>`)

// HasTurnPresenceModeAttr reports whether openTag is a well-formed `<turn_presence ... mode="...">` opening tag.
func HasTurnPresenceModeAttr(openTag string) bool {
	loc := turnPresenceValidOpenRe.FindStringIndex(openTag)
	return loc != nil && loc[0] == 0 && loc[1] == len(openTag)
}

// FindTrailingTurnPresenceBounds locates a complete trailing `<turn_presence mode="...">...</turn_presence>`
// block (at start of string or on its own trailing line) and returns its `[start, end)` byte bounds in `s`.
func FindTrailingTurnPresenceBounds(s string) (start, end int, ok bool) {
	trimEnd := len(strings.TrimRightFunc(s, unicode.IsSpace))
	if trimEnd < len(turnPresenceCloseTag) || !strings.EqualFold(s[trimEnd-len(turnPresenceCloseTag):trimEnd], turnPresenceCloseTag) {
		return 0, 0, false
	}
	closeStart := trimEnd - len(turnPresenceCloseTag)
	locs := turnPresenceValidOpenRe.FindAllStringIndex(s[:closeStart], -1)
	if len(locs) == 0 {
		return 0, 0, false
	}
	openIdx, openEnd := locs[len(locs)-1][0], locs[len(locs)-1][1]
	if openIdx > 0 && strings.TrimSpace(s[:openIdx]) != "" && s[openIdx-1] != '\n' {
		return 0, 0, false
	}
	if strings.Contains(strings.ToLower(s[openEnd:closeStart]), turnPresenceCloseTag) {
		return 0, 0, false
	}
	return openIdx, trimEnd, true
}

// HasLeadingTurnPresenceDirective reports whether s begins with a complete `<turn_presence mode="...">...</turn_presence>` line/block.
func HasLeadingTurnPresenceDirective(s string) bool {
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	loc := turnPresenceValidOpenRe.FindStringIndex(trimmed)
	if loc == nil || loc[0] != 0 {
		return false
	}
	closeRel := strings.Index(strings.ToLower(trimmed[loc[1]:]), turnPresenceCloseTag)
	if closeRel < 0 {
		return false
	}
	after := trimmed[loc[1]+closeRel+len(turnPresenceCloseTag):]
	return strings.TrimSpace(after) == "" || strings.HasPrefix(after, "\n") || strings.HasPrefix(after, "\r\n")
}
