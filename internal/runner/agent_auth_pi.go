package runner

import (
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type piProviderMethodSpec struct {
	ID          string
	Name        string
	Description string
}

var piOverseasMiniMaxSpec = piProviderMethodSpec{
	ID:          "api-key:minimax",
	Name:        "MiniMax 海外站 API Key (minimax.io)",
	Description: "使用海外站 api.minimax.io 凭据写入 Pi 凭据库",
}

var piDomesticAPIKeySpecs = []piProviderMethodSpec{
	{
		ID:          "api-key:minimax-cn",
		Name:        "MiniMax 国内站 API Key (minimaxi.com)",
		Description: "使用国内站 api.minimaxi.com 凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:zai-coding-cn",
		Name:        "智谱 GLM 国内站 API Key",
		Description: "使用智谱国内站凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:moonshotai-cn",
		Name:        "Moonshot Kimi 国内站 API Key",
		Description: "使用 Moonshot 国内站凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:qwen-token-plan-cn",
		Name:        "通义千问国内站 API Key",
		Description: "使用通义千问国内站凭据写入 Pi 凭据库",
	},
}

func localizePiAuthMethod(opt protocol.AgentAuthMethod) protocol.AgentAuthMethod {
	low := strings.ToLower(strings.TrimSpace(opt.ID))
	if low == piOverseasMiniMaxSpec.ID {
		opt.Kind = "api_key"
		opt.Name = piOverseasMiniMaxSpec.Name
		opt.Description = piOverseasMiniMaxSpec.Description
		return opt
	}
	for _, spec := range piDomesticAPIKeySpecs {
		if low == spec.ID {
			opt.Kind = "api_key"
			opt.Name = spec.Name
			opt.Description = spec.Description
			return opt
		}
	}
	opt.Name = localizeGenericAuthMethodName(opt.Name)
	return opt
}

// augmentPiDomesticAPIKeyMethods synthesizes built-in domestic Pi API-key providers
// (which pi-acp accepts via Authenticate `_meta["api-key"]` even when omitted from initialize)
// right after `api-key:minimax`, registering each in apiKeyMethods so UsesAPIKeyMeta returns true.
// Synthesis only runs when initialize advertised at least one `api-key:*` method.
func augmentPiDomesticAPIKeyMethods(
	methods []protocol.AgentAuthMethod,
	apiKeyMethods map[string]acpAPIKeyMethodInfo,
) []protocol.AgentAuthMethod {
	hasAPIKeyPrefix := false
	present := make(map[string]bool, len(methods))
	minimaxIdx := -1
	lastAPIKeyIdx := -1
	for i, m := range methods {
		low := strings.ToLower(strings.TrimSpace(m.ID))
		present[low] = true
		if strings.HasPrefix(low, "api-key:") {
			hasAPIKeyPrefix = true
			lastAPIKeyIdx = i
		}
		if low == piOverseasMiniMaxSpec.ID {
			minimaxIdx = i
		}
	}
	if !hasAPIKeyPrefix {
		return methods
	}

	var missing []protocol.AgentAuthMethod
	for _, spec := range piDomesticAPIKeySpecs {
		if present[spec.ID] {
			continue
		}
		opt := protocol.AgentAuthMethod{
			ID:          spec.ID,
			Name:        spec.Name,
			Description: spec.Description,
			Kind:        "api_key",
		}
		missing = append(missing, opt)
		if apiKeyMethods != nil {
			apiKeyMethods[spec.ID] = acpAPIKeyMethodInfo{
				Name:        spec.Name,
				Description: spec.Description,
			}
		}
	}
	if len(missing) == 0 {
		return methods
	}

	insertAt := len(methods)
	if minimaxIdx >= 0 {
		insertAt = minimaxIdx + 1
	} else if lastAPIKeyIdx >= 0 {
		insertAt = lastAPIKeyIdx + 1
	}
	return slices.Insert(methods, insertAt, missing...)
}
