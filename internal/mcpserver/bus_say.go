package mcpserver

import "strings"

// MaxBusSayItems caps the total number of short Say bubbles emitted in a single bus_say(to="user") call.
const MaxBusSayItems = 8

func extractBusSayItemsArg(args map[string]any) (items []string, hasKey bool, errMsg string) {
	raw, ok := args["items"]
	if !ok || raw == nil {
		return nil, false, ""
	}
	switch v := raw.(type) {
	case []string:
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				items = append(items, t)
			}
		}
		return items, true, ""
	case []any:
		for _, elem := range v {
			s, isStr := elem.(string)
			if !isStr {
				return nil, true, "items must be an array of strings"
			}
			if t := strings.TrimSpace(s); t != "" {
				items = append(items, t)
			}
		}
		return items, true, ""
	default:
		return nil, true, "items must be an array of strings"
	}
}

func validateAndApplyBusSayItems(to, body, detail, editOf string, args map[string]any) ([]string, string) {
	items, hasKey, errMsg := extractBusSayItemsArg(args)
	if errMsg != "" {
		return nil, errMsg
	}
	if !hasKey {
		return nil, ""
	}
	if to != "user" {
		return nil, "items requires to=user"
	}
	if editOf != "" {
		return nil, "items cannot be combined with edit_of"
	}
	if detail != "" {
		return nil, "items cannot be combined with detail"
	}
	total := len(items)
	if body != "" {
		total++
	}
	if total > MaxBusSayItems {
		return nil, "items supports at most 8 non-empty messages"
	}
	return items, ""
}
