package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

// AdapterSpec declares the table-driven metadata for one ACP session adapter.
type AdapterSpec struct {
	Adapter                 protocol.Adapter
	SingleTrack             bool
	DefaultMainCLI          string
	DefaultBridgeBin        string
	DefaultArgs             []string
	DefaultMaxWorkers       int
	InstallPackages         []string
	UpgradePackages         []string
	ManagedBridgePkgRelDir  string
	BundledMainCLIPkgRelDir string
	MainCLIEnvKey           string
	MainCLIPackageName      string
}

// CanInstall reports whether this adapter supports managed npm installation into <dataDir>/acp-adapters.
func (s AdapterSpec) CanInstall() bool {
	return len(s.InstallPackages) > 0
}

var adapterSpecs = map[protocol.Adapter]AdapterSpec{
	protocol.AdapterAgy: {
		Adapter:           protocol.AdapterAgy,
		SingleTrack:       true,
		DefaultMainCLI:    "agy",
		DefaultBridgeBin:  "agy",
		DefaultArgs:       []string{"acp", "--stdio", "--process-per-session"},
		DefaultMaxWorkers: 6,
	},
	protocol.AdapterClaude: {
		Adapter:                protocol.AdapterClaude,
		SingleTrack:            false,
		DefaultMainCLI:         "claude",
		DefaultBridgeBin:       "claude-agent-acp",
		DefaultMaxWorkers:      4,
		InstallPackages:        []string{"@agentclientprotocol/claude-agent-acp@0.112.0"},
		UpgradePackages:        []string{"@agentclientprotocol/claude-agent-acp@^0.112.0"},
		ManagedBridgePkgRelDir: "@agentclientprotocol/claude-agent-acp",
	},
	protocol.AdapterCodex: {
		Adapter:                 protocol.AdapterCodex,
		SingleTrack:             false,
		DefaultMainCLI:          "codex",
		DefaultBridgeBin:        "codex-acp",
		DefaultMaxWorkers:       4,
		InstallPackages:         []string{"@agentclientprotocol/codex-acp@2.16.0"},
		UpgradePackages:         []string{"@agentclientprotocol/codex-acp@^2.16.0"},
		ManagedBridgePkgRelDir:  "@agentclientprotocol/codex-acp",
		BundledMainCLIPkgRelDir: "@openai/codex",
		MainCLIEnvKey:           "CODEX_PATH",
	},
	protocol.AdapterOpenCode: {
		Adapter:                protocol.AdapterOpenCode,
		SingleTrack:            true,
		DefaultMainCLI:         "opencode",
		DefaultBridgeBin:       "opencode",
		DefaultArgs:            []string{"acp"},
		DefaultMaxWorkers:      4,
		InstallPackages:        []string{"opencode-ai@1.19.6"},
		UpgradePackages:        []string{"opencode-ai@^1.19.6"},
		ManagedBridgePkgRelDir: "opencode-ai",
	},
	protocol.AdapterPi: {
		Adapter:                protocol.AdapterPi,
		SingleTrack:            false,
		DefaultMainCLI:         "pi",
		DefaultBridgeBin:       "pi-acp",
		DefaultMaxWorkers:      4,
		InstallPackages:        []string{"@earendil-works/pi-coding-agent@1.12.0", "@wenzewoo/pi-acp@0.3.6"},
		UpgradePackages:        []string{"@earendil-works/pi-coding-agent@^1.12.0", "@wenzewoo/pi-acp@^0.3.6"},
		ManagedBridgePkgRelDir: "@wenzewoo/pi-acp",
		MainCLIEnvKey:          "PI_ACP_PI_PACKAGE_DIR",
		MainCLIPackageName:     "@earendil-works/pi-coding-agent",
	},
}

func adapterSpecFor(adp protocol.Adapter) AdapterSpec {
	if spec, ok := adapterSpecs[adp]; ok {
		return spec
	}
	return adapterSpecs[protocol.AdapterAgy]
}

func defaultBridgeBin(adp protocol.Adapter) string {
	return adapterSpecFor(adp).DefaultBridgeBin
}

func defaultMainCLIBin(adp protocol.Adapter) string {
	return adapterSpecFor(adp).DefaultMainCLI
}

func effectiveAdapterArgs(adp protocol.Adapter, overrideArgs []string) []string {
	if len(overrideArgs) > 0 {
		return append([]string(nil), overrideArgs...)
	}
	spec := adapterSpecFor(adp)
	if len(spec.DefaultArgs) > 0 {
		return append([]string(nil), spec.DefaultArgs...)
	}
	return nil
}

func (m *AgentManager) managedAdaptersDir() string {
	if strings.TrimSpace(m.cfg.DataDir) == "" {
		return ""
	}
	return filepath.Join(m.cfg.DataDir, "acp-adapters")
}

func (m *AgentManager) managedBinDir() string {
	dir := m.managedAdaptersDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "node_modules", ".bin")
}

func (m *AgentManager) findInManagedBin(name string) string {
	binDir := m.managedBinDir()
	if name == "" || binDir == "" {
		return ""
	}
	return findExecutableInPATH(name, binDir)
}

func (m *AgentManager) findInSystemPATH(name string) string {
	if name == "" || m.mergedPATH == "" {
		return ""
	}
	managedClean := ""
	if binDir := m.managedBinDir(); binDir != "" {
		managedClean = filepath.Clean(binDir)
	}
	var sysDirs []string
	for _, seg := range filepath.SplitList(m.mergedPATH) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if managedClean != "" && filepath.Clean(seg) == managedClean {
			continue
		}
		sysDirs = append(sysDirs, seg)
	}
	if len(sysDirs) == 0 {
		return ""
	}
	return findExecutableInPATH(name, strings.Join(sysDirs, string(os.PathListSeparator)))
}

func (m *AgentManager) isManagedInstalled(spec AdapterSpec) bool {
	if !spec.CanInstall() {
		return false
	}
	if m.findInManagedBin(spec.DefaultBridgeBin) != "" {
		return true
	}
	if dir := m.managedAdaptersDir(); dir != "" && spec.ManagedBridgePkgRelDir != "" {
		pkgPath := filepath.Join(dir, "node_modules", filepath.FromSlash(spec.ManagedBridgePkgRelDir), "package.json")
		if _, err := os.Stat(pkgPath); err == nil {
			return true
		}
	}
	return false
}

// resolveMainCLI resolves the main CLI executable according to Closed Decision #2:
// CLI flag (SingleTrack) > machines.yaml (MainCLIBin; SingleTrack fallback Bin) >
// Hub settings (MainCLIBin; SingleTrack fallback Bin) > System Login-Shell PATH (excl managed) >
// Private <dataDir>/acp-adapters/node_modules/.bin.
func (m *AgentManager) resolveMainCLI(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig) (resolved, source, explicitMissing string) {
	spec := adapterSpecFor(adp)
	fileCfg, hasFile := m.cfg.FileConfigs[adp]

	// 1. CLI flag override (SingleTrack adapters only).
	if spec.SingleTrack {
		if fb := strings.TrimSpace(m.cfg.FlagBins[adp]); fb != "" {
			if p := m.resolveExecutable(fb); p != "" {
				return p, "flag", ""
			}
			return "", "flag", fb
		}
	}

	// 2. Local machines.yaml explicit MainCLIBin (SingleTrack falls back to Bin).
	if hasFile {
		raw := strings.TrimSpace(fileCfg.MainCLIBin)
		if raw == "" && spec.SingleTrack {
			raw = strings.TrimSpace(fileCfg.Bin)
		}
		if raw != "" {
			if p := m.resolveExecutable(raw); p != "" {
				return p, "file", ""
			}
			return "", "file", raw
		}
	}

	// 3. Hub dynamic settings MainCLIBin (SingleTrack falls back to Bin).
	rawHub := strings.TrimSpace(hubCfg.MainCLIBin)
	if rawHub == "" && spec.SingleTrack {
		rawHub = strings.TrimSpace(hubCfg.Bin)
	}
	if rawHub != "" {
		if p := m.resolveExecutable(rawHub); p != "" {
			return p, "settings", ""
		}
		return "", "settings", rawHub
	}

	// 4. System Login-Shell PATH (excluding managed acp-adapters/node_modules/.bin).
	if p := m.findInSystemPATH(spec.DefaultMainCLI); p != "" {
		return p, "path", ""
	}

	// 5. Private <dataDir>/acp-adapters/node_modules/.bin.
	if p := m.findInManagedBin(spec.DefaultMainCLI); p != "" {
		return p, "managed", ""
	}

	return "", "none", ""
}

// resolveBridgeBinary resolves the ACP bridge executable:
// - SingleTrack (agy, opencode): identical to resolveMainCLI.
// - DualTrack (claude, codex, pi): CLI flag > machines.yaml Bin > Hub Bin >
//   Private <dataDir>/acp-adapters/node_modules/.bin > System Login-Shell PATH.
func (m *AgentManager) resolveBridgeBinary(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig) (resolved string, args []string, source string, explicitMissing string) {
	spec := adapterSpecFor(adp)
	fileCfg, hasFile := m.cfg.FileConfigs[adp]
	if hasFile && len(fileCfg.DefaultArgs) > 0 {
		args = append([]string(nil), fileCfg.DefaultArgs...)
	} else if len(hubCfg.Args) > 0 {
		args = append([]string(nil), hubCfg.Args...)
	}

	if spec.SingleTrack {
		p, src, missing := m.resolveMainCLI(adp, hubCfg)
		return p, args, src, missing
	}

	// 1. CLI flag override.
	if fb := strings.TrimSpace(m.cfg.FlagBins[adp]); fb != "" {
		if p := m.resolveExecutable(fb); p != "" {
			return p, args, "flag", ""
		}
		return "", args, "flag", fb
	}

	// 2. Local machines.yaml explicit bin.
	if hasFile && strings.TrimSpace(fileCfg.Bin) != "" {
		if p := m.resolveExecutable(fileCfg.Bin); p != "" {
			return p, args, "file", ""
		}
		return "", args, "file", fileCfg.Bin
	}

	// 3. Hub dynamic settings override.
	if sb := strings.TrimSpace(hubCfg.Bin); sb != "" {
		if p := m.resolveExecutable(sb); p != "" {
			return p, args, "settings", ""
		}
		return "", args, "settings", sb
	}

	// 4. Managed bridge dir (<dataDir>/acp-adapters/node_modules/.bin/<bridge>).
	if p := m.findInManagedBin(spec.DefaultBridgeBin); p != "" {
		return p, args, "managed", ""
	}

	// 5. System Login-Shell PATH.
	if p := m.findInSystemPATH(spec.DefaultBridgeBin); p != "" {
		return p, args, "path", ""
	}

	return "", args, "none", ""
}

func (m *AgentManager) effectiveMaxWorkers(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig) int {
	if fc, ok := m.cfg.FileConfigs[adp]; ok && fc.MaxLiveWorkers > 0 {
		return fc.MaxLiveWorkers
	}
	if hubCfg.MaxLiveWorkers > 0 {
		return hubCfg.MaxLiveWorkers
	}
	return adapterSpecFor(adp).DefaultMaxWorkers
}

func (m *AgentManager) readManagedPackageVersion(adp protocol.Adapter) string {
	spec := adapterSpecFor(adp)
	dir := m.managedAdaptersDir()
	if dir == "" || spec.ManagedBridgePkgRelDir == "" {
		return ""
	}
	pkgPath := filepath.Join(dir, "node_modules", filepath.FromSlash(spec.ManagedBridgePkgRelDir), "package.json")
	return readPackageVersion(pkgPath)
}

func (m *AgentManager) bundledMainCLIVersion(adp protocol.Adapter, binPath string) string {
	spec := adapterSpecFor(adp)
	dir := m.managedAdaptersDir()
	if dir == "" || spec.BundledMainCLIPkgRelDir == "" {
		return ""
	}
	if !strings.HasPrefix(filepath.Clean(binPath), dir+string(os.PathSeparator)) {
		return ""
	}
	return readPackageVersion(filepath.Join(dir, "node_modules", filepath.FromSlash(spec.BundledMainCLIPkgRelDir), "package.json"))
}

// resolvePiPackageDir locates the @earendil-works/pi-coding-agent package root from a resolved pi CLI
// binary (EvalSymlinks + walk up <= 5 directories) or falls back to the managed acp-adapters copy.
func (m *AgentManager) resolvePiPackageDir(mainCLI string) string {
	wantPkg := adapterSpecFor(protocol.AdapterPi).MainCLIPackageName
	if mainCLI != "" {
		target := mainCLI
		if real, err := filepath.EvalSymlinks(mainCLI); err == nil && real != "" {
			target = real
		}
		dir := filepath.Dir(target)
		for depth := 0; depth < 5; depth++ {
			if packageJSONMatchesName(filepath.Join(dir, "package.json"), wantPkg) {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if managed := m.managedAdaptersDir(); managed != "" {
		fallback := filepath.Join(managed, "node_modules", filepath.FromSlash(wantPkg))
		if packageJSONMatchesName(filepath.Join(fallback, "package.json"), wantPkg) {
			return fallback
		}
	}
	return ""
}

func packageJSONMatchesName(path, wantName string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc struct {
		Name string `json:"name"`
	}
	return json.Unmarshal(raw, &doc) == nil && strings.TrimSpace(doc.Name) == wantName
}

var semverTokenRe = regexp.MustCompile(`v?(\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?)`)

func parseCLIVersionOutput(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	firstLine := trimmed
	if idx := strings.IndexAny(firstLine, "\r\n"); idx >= 0 {
		firstLine = strings.TrimSpace(firstLine[:idx])
	}
	if m := semverTokenRe.FindStringSubmatch(firstLine); len(m) == 2 {
		return m[1]
	}
	return ""
}

// mainCLIVersion runs `<cli> --version` at most once per (cliPath, executableFingerprint(cliPath))
// and caches the parsed version in memory under m.cliVerMu (single-flight across concurrent callers).
func (m *AgentManager) mainCLIVersion(cli string) string {
	if cli == "" {
		return ""
	}
	fp, ok := executableFingerprint(cli)
	if !ok {
		return ""
	}
	key := cli + "\x00" + fp

	m.cliVerMu.Lock()
	defer m.cliVerMu.Unlock()
	if m.cliVerCache != nil {
		if ver, cached := m.cliVerCache[key]; cached {
			return ver
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "--version")
	cmd.Env = setEnvVar(os.Environ(), "PATH", m.mergedPATH)
	cmd.WaitDelay = 200 * time.Millisecond
	ver := ""
	if out, err := cmd.Output(); err == nil {
		ver = parseCLIVersionOutput(string(out))
	}

	if m.cliVerCache == nil {
		m.cliVerCache = map[string]string{}
	}
	m.cliVerCache[key] = ver
	return ver
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	return slices.ContainsFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, prefix)
	})
}

// codexPath resolves CODEX_PATH for Codex bridge execution:
// Project/Machine Env > explicit MainCLIBin (machines.yaml/settings) > host OS CODEX_PATH > auto PATH vs bundled.
func (m *AgentManager) codexPath(adp protocol.Adapter, binPath string, extraEnv []string) string {
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	m.mu.RUnlock()
	return m.codexPathForConfig(adp, hubCfg, binPath, extraEnv)
}

func (m *AgentManager) codexPathForConfig(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig, binPath string, extraEnv []string) string {
	if adp != protocol.AdapterCodex {
		return ""
	}
	if envHasKey(extraEnv, "CODEX_PATH") {
		return ""
	}
	cli, mainSrc, _ := m.resolveMainCLI(adp, hubCfg)
	if cli == "" {
		return ""
	}
	// Explicit MainCLIBin (machines.yaml or Hub settings) overrides host OS CODEX_PATH and bundled version gating.
	if mainSrc == "file" || mainSrc == "settings" {
		return cli
	}
	if _, set := os.LookupEnv("CODEX_PATH"); set {
		return ""
	}
	if mainSrc == "managed" && strings.HasPrefix(filepath.Clean(binPath), m.managedAdaptersDir()+string(os.PathSeparator)) {
		return ""
	}
	local := m.mainCLIVersion(cli)
	if bundled := m.bundledMainCLIVersion(adp, binPath); bundled != "" {
		if cmp, ok := updater.CompareVersion(local, bundled); !ok || cmp < 0 {
			return ""
		}
	}
	return cli
}

// adapterBindingEnv computes the adapter-specific Main CLI binding env pair (e.g. CODEX_PATH or
// PI_ACP_PI_PACKAGE_DIR): Machine/Project Env > explicit MainCLIBin > host OS env > auto-discovered CLI.
func (m *AgentManager) adapterBindingEnv(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig, mainCLI, mainSrc, binPath string, currentEnv []string) (key, val string) {
	spec := adapterSpecFor(adp)
	switch spec.MainCLIEnvKey {
	case "CODEX_PATH":
		if p := m.codexPathForConfig(adp, hubCfg, binPath, currentEnv); p != "" {
			return "CODEX_PATH", p
		}
	case "PI_ACP_PI_PACKAGE_DIR":
		if envHasKey(currentEnv, "PI_ACP_PI_PACKAGE_DIR") {
			return "", ""
		}
		if mainSrc != "file" && mainSrc != "settings" {
			if _, set := os.LookupEnv("PI_ACP_PI_PACKAGE_DIR"); set {
				return "", ""
			}
		}
		if pkgDir := m.resolvePiPackageDir(mainCLI); pkgDir != "" {
			return "PI_ACP_PI_PACKAGE_DIR", pkgDir
		}
	}
	return "", ""
}

func sanitizedAgentEnvPairs(env map[string]string) []string {
	keys := protocol.SortedValidAgentEnvKeys(env)
	if len(keys) == 0 {
		return nil
	}
	lookup := make(map[string]string, len(env))
	for rawKey, val := range env {
		k := strings.TrimSpace(rawKey)
		if protocol.ValidateAgentEnvKey(k) == nil && protocol.ValidateAgentEnvValue(val) == nil {
			lookup[k] = val
		}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+lookup[k])
	}
	return out
}

func hashAgentEnv(env map[string]string) string {
	pairs := sanitizedAgentEnvPairs(env)
	if len(pairs) == 0 {
		return ""
	}
	h := sha256.New()
	for _, kv := range pairs {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(kv), kv)
	}
	return hex.EncodeToString(h.Sum(nil))
}
