package handover

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// UpdateDesktop changes only profiles pointing to the migrated workspace.
func UpdateDesktop(path, oldURL, newURL, clientToken string) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err = yaml.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	update := func(p map[string]any) bool {
		if strings.TrimRight(fmt.Sprint(p["hubUrl"]), "/") != strings.TrimRight(oldURL, "/") {
			return false
		}
		// The retiring Hub installs the remote credential for a local desktop.
		// A Runner recovering the decision first must leave that profile claimable.
		if p["mode"] == "local" && clientToken == "" && p["clientToken"] == nil {
			return false
		}
		p["hubUrl"] = newURL
		if p["mode"] == "local" {
			p["mode"] = "remote"
			p["runLocalRunner"] = true
			delete(p, "devToken")
			if clientToken != "" {
				p["clientToken"] = clientToken
			}
		}
		return true
	}
	changed := update(cfg)
	if profiles, ok := cfg["networks"].([]any); ok {
		for _, v := range profiles {
			if p, ok := v.(map[string]any); ok {
				changed = update(p) || changed
			}
		}
	}
	if !changed {
		return nil
	}
	return writeYAML(path, cfg)
}
