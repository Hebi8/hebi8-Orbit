package protocol

// DefaultCompanionDisplayName is the fallback display name for the personal companion identity.
const DefaultCompanionDisplayName = "Hebi8"

// CompanionSettingsView describes the user-customizable companion identity persisted in hub_settings.
type CompanionSettingsView struct {
	DisplayName  string `json:"displayName"`
	AvatarSha256 string `json:"avatarSha256,omitempty"`
}

// UpdateCompanionSettingsRequest partially updates Hub companion settings.
type UpdateCompanionSettingsRequest struct {
	DisplayName  *string `json:"displayName,omitempty"`
	AvatarSha256 *string `json:"avatarSha256,omitempty"`
}
