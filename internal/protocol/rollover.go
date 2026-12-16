package protocol

import (
	"fmt"
	"math"
	"slices"
)

const (
	DefaultRolloverEnabled        = true
	DefaultRolloverMinTokens      = 300_000
	DefaultRolloverMaxTokens      = 350_000
	DefaultRolloverWindowRatio    = 0.40
	DefaultRolloverMaxWindowRatio = 0.75
	DefaultRolloverMinDeltaTokens = 80_000
	MaxRolloverTokenLimit         = 5_000_000
)

// SessionRolloverTrigger classifies what initiated a linear session rollover run.
type SessionRolloverTrigger string

const (
	RolloverTriggerManual   SessionRolloverTrigger = "manual"
	RolloverTriggerAuto     SessionRolloverTrigger = "auto"
	RolloverTriggerRecovery SessionRolloverTrigger = "recovery"
)

var AllSessionRolloverTriggers = []SessionRolloverTrigger{
	RolloverTriggerManual,
	RolloverTriggerAuto,
	RolloverTriggerRecovery,
}

func (v SessionRolloverTrigger) IsValid() bool {
	return slices.Contains(AllSessionRolloverTriggers, v)
}

// SessionRolloverStatus tracks the lifecycle of one linear session rollover run.
type SessionRolloverStatus string

const (
	RolloverStatusSealing     SessionRolloverStatus = "sealing"
	RolloverStatusSealed      SessionRolloverStatus = "sealed"
	RolloverStatusSwitching   SessionRolloverStatus = "switching"
	RolloverStatusDone        SessionRolloverStatus = "done"
	RolloverStatusFailed      SessionRolloverStatus = "failed"
	RolloverStatusInterrupted SessionRolloverStatus = "interrupted"
)

var AllSessionRolloverStatuses = []SessionRolloverStatus{
	RolloverStatusSealing,
	RolloverStatusSealed,
	RolloverStatusSwitching,
	RolloverStatusDone,
	RolloverStatusFailed,
	RolloverStatusInterrupted,
}

func (v SessionRolloverStatus) IsValid() bool {
	return slices.Contains(AllSessionRolloverStatuses, v)
}

// SessionRolloverConfig holds global threshold configuration for proactive linear session rollover.
type SessionRolloverConfig struct {
	Enabled        bool    `json:"enabled"`
	MinTokens      int     `json:"minTokens"`
	MaxTokens      int     `json:"maxTokens"`
	WindowRatio    float64 `json:"windowRatio"`
	MaxWindowRatio float64 `json:"maxWindowRatio"`
	MinDeltaTokens int     `json:"minDeltaTokens"`
}

// DefaultSessionRolloverConfig returns the canonical default rollover threshold configuration.
func DefaultSessionRolloverConfig() SessionRolloverConfig {
	return SessionRolloverConfig{
		Enabled:        DefaultRolloverEnabled,
		MinTokens:      DefaultRolloverMinTokens,
		MaxTokens:      DefaultRolloverMaxTokens,
		WindowRatio:    DefaultRolloverWindowRatio,
		MaxWindowRatio: DefaultRolloverMaxWindowRatio,
		MinDeltaTokens: DefaultRolloverMinDeltaTokens,
	}
}

// ValidateSessionRolloverConfig verifies all threshold bounds and ordering invariants.
// Bounds are strictly shared with web/src/pages/settings/settingsHelpers.ts.
func ValidateSessionRolloverConfig(cfg SessionRolloverConfig) error {
	if cfg.MinTokens < 0 || cfg.MinTokens > MaxRolloverTokenLimit {
		return fmt.Errorf("minTokens must be within [0, %d] (got %d)", MaxRolloverTokenLimit, cfg.MinTokens)
	}
	if cfg.MaxTokens < cfg.MinTokens || cfg.MaxTokens > MaxRolloverTokenLimit {
		return fmt.Errorf("maxTokens (%d) must be within [minTokens (%d), %d]", cfg.MaxTokens, cfg.MinTokens, MaxRolloverTokenLimit)
	}
	if math.IsNaN(cfg.WindowRatio) || math.IsInf(cfg.WindowRatio, 0) || cfg.WindowRatio < 0.05 || cfg.WindowRatio > 0.95 {
		return fmt.Errorf("windowRatio must be within [0.05, 0.95] (got %v)", cfg.WindowRatio)
	}
	if math.IsNaN(cfg.MaxWindowRatio) || math.IsInf(cfg.MaxWindowRatio, 0) || cfg.MaxWindowRatio < cfg.WindowRatio || cfg.MaxWindowRatio > 0.98 {
		return fmt.Errorf("maxWindowRatio must be within [windowRatio (%v), 0.98] (got %v)", cfg.WindowRatio, cfg.MaxWindowRatio)
	}
	if cfg.MinDeltaTokens < 0 || cfg.MinDeltaTokens > MaxRolloverTokenLimit {
		return fmt.Errorf("minDeltaTokens must be within [0, %d] (got %d)", MaxRolloverTokenLimit, cfg.MinDeltaTokens)
	}
	return nil
}

// SessionRolloverThreshold computes the effective proactive context-window token threshold:
//
//	ratioTarget = floor(size * windowRatio)
//	clamped     = clamp(ratioTarget, minTokens, maxTokens)
//	threshold   = min(clamped, floor(size * maxWindowRatio))
//
// When size <= 0, falls back to maxTokens (or DefaultRolloverMaxTokens if maxTokens <= 0).
func SessionRolloverThreshold(size int64, cfg SessionRolloverConfig) int64 {
	maxTokens := int64(cfg.MaxTokens)
	if maxTokens <= 0 {
		maxTokens = DefaultRolloverMaxTokens
	}
	minTokens := int64(cfg.MinTokens)
	if minTokens < 0 {
		minTokens = 0
	}
	if minTokens > maxTokens {
		minTokens = maxTokens
	}
	ratio := cfg.WindowRatio
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 {
		ratio = DefaultRolloverWindowRatio
	}
	if ratio > 1 {
		ratio = 1
	}
	maxRatio := cfg.MaxWindowRatio
	if math.IsNaN(maxRatio) || math.IsInf(maxRatio, 0) || maxRatio <= 0 {
		maxRatio = DefaultRolloverMaxWindowRatio
	}
	if maxRatio > 1 {
		maxRatio = 1
	}
	if maxRatio < ratio {
		maxRatio = ratio
	}
	if size <= 0 {
		return maxTokens
	}
	ratioTarget := int64(math.Floor(float64(size) * ratio))
	clamped := ratioTarget
	if clamped < minTokens {
		clamped = minTokens
	}
	if clamped > maxTokens {
		clamped = maxTokens
	}
	maxCap := int64(math.Floor(float64(size) * maxRatio))
	if clamped > maxCap {
		return maxCap
	}
	return clamped
}

// FormatRolloverNodeID formats the canonical deterministic node label (n_0001, n_0002, ...).
func FormatRolloverNodeID(generation int) string {
	if generation < 1 {
		generation = 1
	}
	return fmt.Sprintf("n_%04d", generation)
}

// SessionRolloverEventPayload is the canonical payload of EventSessionRollover timeline events.
type SessionRolloverEventPayload struct {
	RunID          string                 `json:"runId"`
	Trigger        SessionRolloverTrigger `json:"trigger"`
	Status         SessionRolloverStatus  `json:"status"`
	Generation     int                    `json:"generation"`
	NodeID         string                 `json:"nodeId,omitempty"`
	Title          string                 `json:"title,omitempty"`
	Tags           []string               `json:"tags,omitempty"`
	Summary        string                 `json:"summary,omitempty"`
	UsedBefore     *int64                 `json:"usedBefore,omitempty"`
	UsedAfter      *int64                 `json:"usedAfter,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	CoveredFromSeq int64                  `json:"coveredFromSeq,omitempty"`
	CoveredToSeq   int64                  `json:"coveredToSeq,omitempty"`
	CoveredFromMs  int64                  `json:"coveredFromMs,omitempty"`
	CoveredToMs    int64                  `json:"coveredToMs,omitempty"`
}

// TaskRolloverSummary exposes lightweight rollover status on TaskTimelineResponse and FollowupTaskResponse.
type TaskRolloverSummary struct {
	Generation    int                   `json:"generation"`
	PendingSwitch bool                  `json:"pendingSwitch"`
	Status        SessionRolloverStatus `json:"status,omitempty"`
	ActiveRunID   string                `json:"activeRunId,omitempty"`
}

// SessionRolloverRunView aggregates all timeline events for one linear rollover run independently
// of the 500-event timeline page window so historical generation dividers never disappear.
type SessionRolloverRunView struct {
	RunID           string                 `json:"runId"`
	Trigger         SessionRolloverTrigger `json:"trigger"`
	Status          SessionRolloverStatus  `json:"status"`
	Generation      int                    `json:"generation"`
	NodeID          string                 `json:"nodeId,omitempty"`
	Title           string                 `json:"title,omitempty"`
	Tags            []string               `json:"tags,omitempty"`
	Summary         string                 `json:"summary,omitempty"`
	UsedBefore      *int64                 `json:"usedBefore,omitempty"`
	UsedAfter       *int64                 `json:"usedAfter,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
	AnchorCreatedAt int64                  `json:"anchorCreatedAt"`
	UpdatedAt       int64                  `json:"updatedAt"`
	FirstSeq        int64                  `json:"firstSeq"`
	LastSeq         int64                  `json:"lastSeq"`
	CoveredFromSeq  int64                  `json:"coveredFromSeq,omitempty"`
	CoveredToSeq    int64                  `json:"coveredToSeq,omitempty"`
	CoveredFromMs   int64                  `json:"coveredFromMs,omitempty"`
	CoveredToMs     int64                  `json:"coveredToMs,omitempty"`
}
