package protocol

// DefaultCompanionDisplayName is the fallback display name for the personal companion identity.
const DefaultCompanionDisplayName = "Hebi8"

// DefaultCompanionWakeBatchThreshold is the default number of normal watched-task
// completions coalesced before waking the companion session.
const DefaultCompanionWakeBatchThreshold = 3

// CompanionSettingsView describes the user-customizable companion identity persisted in hub_settings.
type CompanionSettingsView struct {
	DisplayName        string `json:"displayName"`
	AvatarSha256       string `json:"avatarSha256,omitempty"`
	WakeBatchThreshold int    `json:"wakeBatchThreshold,omitempty"`
}

// UpdateCompanionSettingsRequest partially updates Hub companion settings.
type UpdateCompanionSettingsRequest struct {
	DisplayName        *string `json:"displayName,omitempty"`
	AvatarSha256       *string `json:"avatarSha256,omitempty"`
	WakeBatchThreshold *int    `json:"wakeBatchThreshold,omitempty"`
}

// ResolveBusAlertRequest resolves open bus safety alerts matching alertKey and/or taskId.
type ResolveBusAlertRequest struct {
	AlertKey string `json:"alertKey,omitempty"`
	TaskID   string `json:"taskId,omitempty"`
}

// ResolveBusAlertResponse reports how many open bus safety alerts were resolved.
type ResolveBusAlertResponse struct {
	ResolvedCount int `json:"resolvedCount"`
}
