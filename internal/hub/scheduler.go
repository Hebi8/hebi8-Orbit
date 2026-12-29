package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type resolvedRoute struct {
	MachineID     string
	MachineCfg    protocol.MachineConfig
	Capability    string
	Adapter       protocol.Adapter
	Anchor        protocol.ProjectAnchorConfig
	HasAnchor     bool
	PartID        string
	LocationID    string
	Isolation     protocol.LocationIsolation
	IsPlainFolder bool
}

// resolveExecutionRoute resolves capability, anchor, machine, and adapter from project & machine registries.
func (s *Server) resolveExecutionRoute(
	proj protocol.ProjectView,
	reqCap string,
	reqAdapter protocol.Adapter,
	reqMachineID ...string,
) (resolvedRoute, error) {
	mid := ""
	if len(reqMachineID) > 0 {
		mid = reqMachineID[0]
	}
	return s.resolveExecutionRouteWithLocation(proj, reqCap, reqAdapter, mid, "", "")
}

func (s *Server) resolveExecutionRouteWithLocation(
	proj protocol.ProjectView,
	reqCap string,
	reqAdapter protocol.Adapter,
	reqMachineID string,
	reqPartID string,
	reqLocationID string,
) (resolvedRoute, error) {
	s.mu.RLock()
	machines := make(map[string]protocol.MachineConfig, len(s.machines.Machines))
	for k, v := range s.machines.Machines {
		machines[k] = v
	}
	s.mu.RUnlock()

	explicitMachine := strings.TrimSpace(reqMachineID)
	explicitPart := strings.TrimSpace(reqPartID)
	explicitLoc := strings.TrimSpace(reqLocationID)

	// 3-level Part -> Location resolution when explicit part/location is requested, or for standard non-deploy tasks with bound parts.
	if !protocol.IsVirtualProjectID(proj.ProjectID) && strings.TrimSpace(reqCap) != "deploy-node" {
		if len(proj.Parts) == 0 {
			if explicitLoc != "" {
				return resolvedRoute{}, fmt.Errorf("location %q not found in project %q", explicitLoc, proj.ProjectID)
			}
			if explicitPart != "" {
				return resolvedRoute{}, fmt.Errorf("part %q not found in project %q", explicitPart, proj.ProjectID)
			}
		}
	}
	if !protocol.IsVirtualProjectID(proj.ProjectID) && len(proj.Parts) > 0 && strings.TrimSpace(reqCap) != "deploy-node" {
		var matchedPart *protocol.ProjectPartView
		var matchedLoc *protocol.ProjectLocationView

		if explicitLoc != "" {
			for i := range proj.Parts {
				for j := range proj.Parts[i].Locations {
					if proj.Parts[i].Locations[j].LocationID == explicitLoc {
						matchedPart = &proj.Parts[i]
						matchedLoc = &proj.Parts[i].Locations[j]
						break
					}
				}
				if matchedLoc != nil {
					break
				}
			}
			if matchedLoc == nil {
				return resolvedRoute{}, fmt.Errorf("location %q not found in project %q", explicitLoc, proj.ProjectID)
			}
		} else if explicitPart != "" {
			for i := range proj.Parts {
				if proj.Parts[i].PartID == explicitPart {
					matchedPart = &proj.Parts[i]
					break
				}
			}
			if matchedPart == nil {
				return resolvedRoute{}, fmt.Errorf("part %q not found in project %q", explicitPart, proj.ProjectID)
			}
			for j := range matchedPart.Locations {
				if explicitMachine != "" && matchedPart.Locations[j].MachineID == explicitMachine {
					matchedLoc = &matchedPart.Locations[j]
					break
				}
				if explicitMachine == "" && matchedPart.Locations[j].IsDefault {
					matchedLoc = &matchedPart.Locations[j]
					break
				}
			}
			if matchedLoc == nil && len(matchedPart.Locations) > 0 && explicitMachine == "" {
				matchedLoc = &matchedPart.Locations[0]
			}
			if matchedLoc == nil {
				return resolvedRoute{}, fmt.Errorf("part %q has no bound location for machine %q", matchedPart.Name, explicitMachine)
			}
		} else if strings.TrimSpace(reqCap) == "" {
			if explicitMachine != "" {
				for i := range proj.Parts {
					for j := range proj.Parts[i].Locations {
						if proj.Parts[i].Locations[j].MachineID == explicitMachine {
							matchedPart = &proj.Parts[i]
							matchedLoc = &proj.Parts[i].Locations[j]
							break
						}
					}
					if matchedLoc != nil {
						break
					}
				}
			} else if len(proj.Parts[0].Locations) > 0 {
				matchedPart = &proj.Parts[0]
				for j := range matchedPart.Locations {
					if matchedPart.Locations[j].IsDefault {
						matchedLoc = &matchedPart.Locations[j]
						break
					}
				}
				if matchedLoc == nil {
					matchedLoc = &matchedPart.Locations[0]
				}
			}
		}

		if matchedPart != nil && matchedLoc != nil {
			mCfg, hasM := machines[matchedLoc.MachineID]
			if !hasM && len(machines) > 0 && (explicitLoc != "" || explicitPart != "") {
				return resolvedRoute{}, fmt.Errorf("unknown machine %q", matchedLoc.MachineID)
			}
			capName := strings.TrimSpace(reqCap)
			if capName == "" {
				capName = proj.DefaultCapability
			}
			if capName == "" {
				capName = "primary-dev"
			}
			adapter := reqAdapter
			if adapter == "" {
				if proj.DefaultAdapter != "" {
					adapter = proj.DefaultAdapter
				} else if reported := s.runners.ReportedAdapters(matchedLoc.MachineID); len(reported) > 0 {
					adapter = reported[0]
				} else {
					adapter = protocol.AdapterAgy
				}
			}
			iso := matchedLoc.Isolation
			isPlain := matchedPart.Kind == protocol.ProjectPartFolder
			if isPlain {
				iso = protocol.IsolationInPlace
			} else if iso == "" {
				iso = protocol.IsolationWorktree
			}
			return resolvedRoute{
				MachineID:  matchedLoc.MachineID,
				MachineCfg: mCfg,
				Capability: capName,
				Adapter:    adapter,
				Anchor: protocol.ProjectAnchorConfig{
					Machine:  matchedLoc.MachineID,
					RepoPath: matchedLoc.AbsPath,
				},
				HasAnchor:     true,
				PartID:        matchedPart.PartID,
				LocationID:    matchedLoc.LocationID,
				Isolation:     iso,
				IsPlainFolder: isPlain,
			}, nil
		}
	}

	capName := strings.TrimSpace(reqCap)
	if capName == "" {
		capName = proj.DefaultCapability
	}
	if capName == "" {
		capName = "primary-dev"
	}

	anchor, hasAnchor := proj.Anchors[capName]

	machineID := ""
	var mCfg protocol.MachineConfig

	if explicitMachine != "" {
		cfg, ok := machines[explicitMachine]
		if !ok {
			return resolvedRoute{}, fmt.Errorf("unknown machine %q", explicitMachine)
		}
		machineID = explicitMachine
		mCfg = cfg
		if !protocol.IsVirtualProjectID(proj.ProjectID) && len(proj.Anchors) > 0 {
			if strings.TrimSpace(reqCap) != "" {
				a, ok := proj.Anchors[capName]
				if !ok || a.Machine != explicitMachine {
					return resolvedRoute{}, fmt.Errorf("project %q has no anchor for capability %q on machine %q", proj.ProjectID, capName, explicitMachine)
				}
				anchor = a
				hasAnchor = true
			} else if hasAnchor && anchor.Machine == explicitMachine {
				// Default capability already targets explicitMachine; keep it.
			} else {
				// Deterministic search across sorted capability names for an anchor on explicitMachine
				capNames := make([]string, 0, len(proj.Anchors))
				for cName := range proj.Anchors {
					capNames = append(capNames, cName)
				}
				sort.Strings(capNames)
				matched := false
				for _, cName := range capNames {
					a := proj.Anchors[cName]
					if a.Machine == explicitMachine {
						capName = cName
						anchor = a
						hasAnchor = true
						matched = true
						break
					}
				}
				if !matched {
					return resolvedRoute{}, fmt.Errorf("project %q is not anchored on machine %q", proj.ProjectID, explicitMachine)
				}
			}
		}
	}

	if machineID == "" && hasAnchor && anchor.Machine != "" {
		machineID = anchor.Machine
		if cfg, ok := machines[machineID]; ok {
			mCfg = cfg
		}
	}

	sortedIDs := make([]string, 0, len(machines))
	for id := range machines {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)

	// Prefer connected online machines supporting the requested adapter when routing dynamically.
	if machineID == "" && reqAdapter != "" {
		for _, id := range sortedIDs {
			m := machines[id]
			if m.Transport == protocol.TransportSSHOutbound || !s.runners.IsConnected(id) {
				continue
			}
			if slices.Contains(s.runners.ReportedAdapters(id), reqAdapter) {
				machineID = id
				mCfg = m
				break
			}
		}
	}

	// For virtual projects (_scratch / _pa), prefer online machines with at least one ready adapter (local_ws first).
	if machineID == "" && protocol.IsVirtualProjectID(proj.ProjectID) {
		for _, preferLocal := range []bool{true, false} {
			for _, id := range sortedIDs {
				m := machines[id]
				if m.Transport == protocol.TransportSSHOutbound || !s.runners.IsConnected(id) {
					continue
				}
				if preferLocal && m.Transport != protocol.TransportLocalWS {
					continue
				}
				if len(s.runners.ReportedAdapters(id)) > 0 {
					machineID = id
					mCfg = m
					break
				}
			}
			if machineID != "" {
				break
			}
		}
	}

	if machineID == "" {
		// Find first machine advertising capName (prefer online)
		for _, onlyOnline := range []bool{true, false} {
			for _, id := range sortedIDs {
				m := machines[id]
				if onlyOnline && !s.runners.IsConnected(id) {
					continue
				}
				if slices.Contains(m.Capabilities, capName) {
					machineID = id
					mCfg = m
					break
				}
			}
			if machineID != "" {
				break
			}
		}
	}
	if machineID == "" {
		for _, id := range sortedIDs {
			m := machines[id]
			if m.Transport == protocol.TransportLocalWS {
				machineID = id
				mCfg = m
				break
			}
		}
	}
	if machineID == "" {
		for _, id := range sortedIDs {
			m := machines[id]
			if m.Transport != protocol.TransportSSHOutbound {
				machineID = id
				mCfg = m
				break
			}
		}
	}
	if machineID == "" && len(sortedIDs) > 0 {
		machineID = sortedIDs[0]
		mCfg = machines[machineID]
	}
	if machineID == "" {
		machineID = "hub-node"
	}

	adapter := reqAdapter
	if adapter == "" {
		if hasAnchor && anchor.DeployStrategy != nil {
			adapter = protocol.AdapterSSHDeploy
		} else if mCfg.Transport == protocol.TransportSSHOutbound || capName == "deploy-node" {
			adapter = protocol.AdapterSSHDeploy
		} else if protocol.IsVirtualProjectID(proj.ProjectID) {
			reported := s.runners.ReportedAdapters(machineID)
			if len(reported) > 0 {
				if proj.DefaultAdapter != "" && slices.Contains(reported, proj.DefaultAdapter) {
					adapter = proj.DefaultAdapter
				} else {
					adapter = reported[0]
				}
			} else if proj.DefaultAdapter != "" {
				adapter = proj.DefaultAdapter
			} else {
				adapter = protocol.AdapterAgy
			}
		} else if proj.DefaultAdapter != "" {
			adapter = proj.DefaultAdapter
		} else if reported := s.runners.ReportedAdapters(machineID); len(reported) > 0 {
			adapter = reported[0]
		} else {
			adapter = protocol.AdapterAgy
		}
	}
	// If route explicitly points at an ssh_outbound deploy target, executor is unconditionally ssh_deploy
	if mCfg.Transport == protocol.TransportSSHOutbound || (hasAnchor && anchor.DeployStrategy != nil) {
		adapter = protocol.AdapterSSHDeploy
	}

	route := resolvedRoute{
		MachineID:  machineID,
		MachineCfg: mCfg,
		Capability: capName,
		Adapter:    adapter,
		Anchor:     anchor,
		HasAnchor:  hasAnchor,
	}
	// Populate matching PartID/LocationID/Isolation from project_parts when routing via capability/anchor.
	if !protocol.IsVirtualProjectID(proj.ProjectID) && len(proj.Parts) > 0 {
		var matchedPart *protocol.ProjectPartView
		var matchedLoc *protocol.ProjectLocationView
		wantPath := ""
		if hasAnchor && strings.TrimSpace(anchor.RepoPath) != "" {
			wantPath = filepath.Clean(protocol.ExpandPath(anchor.RepoPath))
		}
		for i := range proj.Parts {
			for j := range proj.Parts[i].Locations {
				loc := &proj.Parts[i].Locations[j]
				if loc.MachineID != machineID {
					continue
				}
				if wantPath != "" {
					// When target anchor specifies an explicit RepoPath, ONLY match locations with
					// that exact normalized path — never borrow an unrelated location on the same machine.
					if filepath.Clean(protocol.ExpandPath(loc.AbsPath)) == wantPath {
						matchedPart = &proj.Parts[i]
						matchedLoc = loc
						break
					}
					continue
				}
				if matchedLoc == nil || loc.IsDefault {
					matchedPart = &proj.Parts[i]
					matchedLoc = loc
				}
			}
			if matchedLoc != nil && wantPath != "" {
				break
			}
		}
		if matchedPart != nil && matchedLoc != nil {
			iso := matchedLoc.Isolation
			isPlain := matchedPart.Kind == protocol.ProjectPartFolder
			if isPlain {
				iso = protocol.IsolationInPlace
			} else if iso == "" {
				iso = protocol.IsolationWorktree
			}
			route.PartID = matchedPart.PartID
			route.LocationID = matchedLoc.LocationID
			route.Isolation = iso
			route.IsPlainFolder = isPlain
			if !route.HasAnchor {
				route.Anchor = protocol.ProjectAnchorConfig{
					Machine:  matchedLoc.MachineID,
					RepoPath: matchedLoc.AbsPath,
				}
				route.HasAnchor = true
			}
		} else if wantPath != "" {
			// Anchor had an explicit path with no matching bound location on machineID:
			// keep PartID/LocationID empty and use project-level Git isolation preference (default worktree).
			iso := protocol.IsolationWorktree
			for i := range proj.Parts {
				if proj.Parts[i].Kind == protocol.ProjectPartFolder {
					continue
				}
				for j := range proj.Parts[i].Locations {
					if proj.Parts[i].Locations[j].Isolation.IsValid() {
						iso = proj.Parts[i].Locations[j].Isolation
						break
					}
				}
				if iso != protocol.IsolationWorktree {
					break
				}
			}
			route.Isolation = iso
		}
	}
	return route, nil
}

// enforcePostRouteGuard blocks non-human callers (such as PA) from directly launching ssh_deploy.
func enforcePostRouteGuard(actorKind protocol.ActorKind, route resolvedRoute) error {
	if route.Adapter == protocol.AdapterSSHDeploy || route.MachineCfg.Transport == protocol.TransportSSHOutbound {
		if actorKind != protocol.ActorHuman {
			return fmt.Errorf("non-human actor %q is forbidden from directly executing ssh_deploy; request human deploy approval instead", actorKind)
		}
	}
	return nil
}

// validateAdapterSupport enforces B18: rejects unimplemented Phase 3 adapters (claude/codex) with 501
// and checks machine/runner-advertised adapters so unimplemented adapters can never silently run agy.
func (s *Server) validateAdapterSupport(route resolvedRoute) (int, string, error) {
	if !protocol.SessionAdapter(route.Adapter).IsValid() {
		return http.StatusOK, "", nil
	}
	if !protocol.IsSessionAdapterImplemented(route.Adapter) {
		return http.StatusNotImplemented, "ERR_ADAPTER_NOT_IMPLEMENTED", fmt.Errorf(
			"adapter %q is not implemented in Phase 1 (supported session adapters: agy)", route.Adapter,
		)
	}
	reported := s.runners.ReportedAdapters(route.MachineID)
	if len(reported) > 0 || s.runners.HasExplicitAdapterReport(route.MachineID) {
		if !slices.Contains(reported, route.Adapter) {
			if len(reported) == 0 {
				return http.StatusBadRequest, "ERR_ADAPTER_UNSUPPORTED", fmt.Errorf(
					"machine %s currently has no ready agents; configure or enable an agent first",
					route.MachineID,
				)
			}
			return http.StatusBadRequest, "ERR_ADAPTER_UNSUPPORTED", fmt.Errorf(
				"connected runner on machine %s does not advertise adapter %q (advertised: %v)",
				route.MachineID, route.Adapter, reported,
			)
		}
	} else if len(route.MachineCfg.Adapters) > 0 {
		if _, ok := route.MachineCfg.Adapters[string(route.Adapter)]; !ok {
			return http.StatusBadRequest, "ERR_ADAPTER_UNSUPPORTED", fmt.Errorf(
				"machine %s does not configure adapter %q", route.MachineID, route.Adapter,
			)
		}
	}
	return http.StatusOK, "", nil
}

func (s *Server) resolveWorktreeRoot(proj protocol.ProjectView, anchor protocol.ProjectAnchorConfig) string {
	if strings.TrimSpace(anchor.WorktreeRoot) != "" {
		return protocol.ExpandPath(anchor.WorktreeRoot)
	}
	cfg := s.hubConfigSnapshot()
	if proj.ProjectID == protocol.ScratchProjectID {
		return filepath.Join(cfg.DataDir, "scratch")
	}
	if proj.ProjectID == protocol.PAProjectID {
		return filepath.Join(cfg.DataDir, "pa")
	}
	return filepath.Join(cfg.DataDir, "worktrees", proj.ProjectID)
}

const topLevelConversationalUIHint = "\n\nSay vs Detail & 4-Tier Visual UI:\n" +
	"- bus_say(to=\"user\"): keep body short (1-3 sentences; spoken by TTS in Voice Mode); put tables, code, breakdowns, diagrams, or UI in repeatable full-width detail (skip orbit-ui/orbit-html in Voice Mode).\n" +
	"- 1) Inline choice (body/detail): {{ui:seg id=m options=\"A|B*\" label=M}}, {{ui:toggle id=f label=F value=true}}, {{ui:num id=n min=1 max=9 step=1 value=4 unit=x}}, {{ui:action id=go label=Go mode=sync}} (async=stage,sync=followup,inbox=no-wake).\n" +
	"- 2) Multi-field tuning (detail): ```orbit-ui id=\"g\" mode=\"async\" NDJSON<=24 (seg[req options],switch,checks[req options],slider[min,max,step],input,metric[items:[{label,expr}] $id arith/?:+min/max/round/floor/ceil/abs; no && || !],action).\n" +
	"- 3) Static diagram (detail): ```mermaid (flow/sequence/state/ER).\n" +
	"- 4) Interactive HTML (detail; data/explainers, never mock UI artboards for repo code): ```orbit-html id=\"s\" title=\"T\" slot=\"right\" (slot=\"right|top\" only; --bg,--paper,--fg,--muted,--line,--acc; window.orbit.{getState,setState,onState,select({label,text})}; connect-src 'none', no external URLs)."

func buildOrbitSystemPromptAppend(taskID, projectID string, isPlainFolder bool, projectSystemPrompt, parentTaskID, delegatedRole string) string {
	return buildOrbitSystemPromptAppendForAdapter(taskID, projectID, isPlainFolder, projectSystemPrompt, parentTaskID, delegatedRole, "")
}

func buildOrbitSystemPromptAppendForAdapter(taskID, projectID string, isPlainFolder bool, projectSystemPrompt, parentTaskID, delegatedRole string, adapter protocol.Adapter) string {
	isTopLevel := strings.TrimSpace(parentTaskID) == ""
	isPA := projectID == protocol.PAProjectID && isTopLevel
	var base string
	switch {
	case projectID == protocol.ScratchProjectID:
		base = fmt.Sprintf(
			"hebi8-Orbit Chat Session: task=%s. "+
				"Answer directly and concisely. You are in a standalone scratch workspace (not bound to a Git project).",
			taskID,
		)
	case isPA:
		base = fmt.Sprintf(
			"hebi8-Orbit Hebi8 Main Assistant: task=%s. "+
				"You are Hebi8, the user's single continuous assistant inside Orbit. "+
				"When a Fold-Rollover opening (<hebi8_fold_opening>), referenced conversations (<referenced_conversations>), or workspace context (<orbit_workspace>) are provided, "+
				"treat summaries as cache and original transcripts as evidence, synthesize them faithfully, cite specific facts/decisions/files, and answer in the user's language.",
			taskID,
		)
	case isPlainFolder:
		base = fmt.Sprintf(
			"hebi8-Orbit Execution Context: project=%s task=%s. "+
				"Your working directory is synced directly with the user's local project directory (in-place mode). "+
				"Edit or read files directly as requested; Orbit automatically tracks file changes when your turn finishes.",
			projectID, taskID,
		)
	default:
		base = fmt.Sprintf(
			"hebi8-Orbit Execution Context: project=%s task=%s. "+
				"Your working directory is an isolated Git worktree. "+
				"Orbit automatically packages and syncs any file changes when your turn finishes—no manual delivery command is required.",
			projectID, taskID,
		)
	}
	mcpProfile := resolveOrbitMCPProfile(projectID, parentTaskID, delegatedRole)
	switch {
	case isPA:
		base += "\n\nHebi8 Cross-Directory Routing:\n" +
			"- Everyday chat, quick answers, and lightweight lookups: reply directly via `bus_say(to=\"user\", ...)`.\n" +
			"- Background legwork the user does not need to personally drive (deep searches, log/status checks, cross-repo lookups): first dispatch a hidden background child via `orbit_spawn_child` (`notify_parent=true`; call `orbit_list_children(include_targets=true)` if you need available projects/machines), then send a brief `bus_say(to=\"user\", ...)` acknowledgement and end the turn immediately so chat stays free. When `child_result` wakes you, summarize findings concisely via `bus_say(to=\"user\", ...)`.\n" +
			"- Substantial work where the user wants to personally interact, inspect diffs, or review (feature builds, multi-step code edits, long-form reports): create a visible top-level session via `h8o tasks new --project <projectId> --title \"...\" --goal \"...\"` and link it with `[Title](#/t/<taskId>)`."
	case !isTopLevel:
		roleNote := ""
		if r := strings.TrimSpace(delegatedRole); r != "" {
			roleNote = fmt.Sprintf(" (role=%s)", r)
		}
		siblingTools := "`orbit_list_children`, `orbit_send_child`, `orbit_read_child`"
		if mcpProfile == "reviewer" {
			siblingTools = "`orbit_list_children`, `orbit_read_child`"
		}
		base += fmt.Sprintf(
			"\n\nDelegated Child Context:\n"+
				"- You are a delegated child session of parent task %s%s (maximum sub-session depth = 1).\n"+
				"- Do NOT spawn grandchild sessions; only sibling collaboration is allowed (%s).\n"+
				"- Stay focused on your assigned scope and summarize your findings/changes clearly in your final reply; Orbit will automatically report it back to the parent session.",
			strings.TrimSpace(parentTaskID), roleNote, siblingTools,
		)
		if roleGuide := buildDelegatedRoleGuidance(delegatedRole); roleGuide != "" {
			base += "\n" + roleGuide
		}
	default:
		base += "\n\nOrbit Sub-Session Delegation:\n" +
			"- When splitting independent/parallel subtasks or delegating work to another machine, model, or project, prefer Orbit sub-session tools (`orbit_spawn_child`).\n" +
			"- Delegated sub-sessions are live-observable in the Orbit UI so the user can inspect, take over, steer, or approve them directly.\n" +
			"- When a child session finishes, Orbit automatically delivers its summary back to you; inspect child delivery diffs with `h8o deliveries diff <deliveryId>` and do not poll in a loop."
	}
	if isTopLevel {
		base += "\n\nUser Communication (`bus_say`):\n" +
			"- `bus_say(to=\"user\", body=..., detail=..., spoken=...)` is your active, user-centric communication channel: `body` carries a crisp 1-3 sentence bubble, `detail` carries repeatable full-width structured content (tables, code, breakdowns, `mermaid` diagrams, or UI blocks), and `spoken` sets the Voice Mode TTS script when spoken language differs from `body`.\n" +
			"- Use `edit_of` for silent in-place progress updates or revising an earlier claim with provenance (`~~old claim~~ → verified fact`), and `reply_to` to anchor to an inbound message (`<inbound_message id=\"...\" />` or mailbox `msg_id`).\n" +
			"- Sharing upfront hypotheses or plans is encouraged, while reporting a write or spawn action as completed requires running and confirming that tool first."
	}
	if mcpProfile == "child" || mcpProfile == "reviewer" {
		base += "\n\nSession Bus: Use `bus_say` (to `user`, `@parent`, or `taskId`) and `bus_read` for live mid-turn replies and async mail."
	} else {
		base += "\n\nSession Bus: Use `bus_say` (to `user`, `@parent`, or `taskId`), `bus_read`, `bus_news`, and `bus_subscribe` for live mid-turn replies, async mail, and wakeups—prefer event wakeups (`webhook:<source>`, RSS `add_rss`, or `github:<owner>/<repo>`) over fallback `cron`/timers (alias `bus_schedule` / `h8o bus sched`)."
	}
	base += "\nCall `bus_read` when notified of unread messages, at mid-run checkpoints during long multi-step work (adapt without cancelling and drain remaining unread pages as needed), or with bounded `wait_ms` standby when directed by `<turn_presence>`; do not blindly poll `bus_read` without `wait_ms` on short turns."
	if isTopLevel {
		base += "\nWhen phase goals advance or clearly shift, update this session's GoalTrail directly in concise Chinese via `h8o context goal --action <start|pivot|park|resume|finish> --title \"...\"`; add `--propose` only when an ambiguous or destructive pivot discarding unfinished work warrants human confirmation."
		base += topLevelConversationalUIHint
		if adapter == protocol.AdapterAgy {
			base += "\n\nRuntime note (agy): if ending a turn after tool calls with nothing to emit outside bus_say, output a single minimal token Done. (folded silently; Gemini rejects empty turn responses)."
		}
	}

	if custom := strings.TrimSpace(projectSystemPrompt); custom != "" {
		base += "\n\nProject Instructions:\n" + custom
	}
	return base
}

func isReadOnlyDelegatedRole(delegatedRole string) bool {
	r := strings.ToLower(strings.TrimSpace(delegatedRole))
	return r == "reviewer" || r == "arbiter" || r == "researcher" ||
		strings.HasSuffix(r, "-reviewer") || strings.HasSuffix(r, "_reviewer")
}

func resolveOrbitMCPProfile(projectID, parentTaskID, delegatedRole string) string {
	if strings.TrimSpace(parentTaskID) != "" {
		if isReadOnlyDelegatedRole(delegatedRole) {
			return "reviewer"
		}
		return "child"
	}
	if projectID == protocol.PAProjectID {
		return "pa"
	}
	return "top"
}

var errInputDelivery = errors.New("load input delivery")

type attemptDispatchMeta struct {
	promptOverride      string
	rawPrompt           string
	promptPreDecorated  bool
	hasHebi8Opening     bool
	presenceSeenAt      int64
	hebi8InboxShownSeqs map[string]int64
	swarmIdleTimeoutMs  int64
}

func (s *Server) buildAttemptDispatchFrame(
	ctx context.Context,
	att store.AttemptRecord,
	proj protocol.ProjectView,
	anchor protocol.ProjectAnchorConfig,
	promptOverride string,
	swarmIdleTimeoutMs int64,
	parentTaskID string,
	delegatedRole string,
) (protocol.AttemptDispatchFrame, error) {
	frame, _, _, _, err := s.buildAttemptDispatchFrameWithMeta(ctx, att, proj, anchor, attemptDispatchMeta{
		promptOverride:     promptOverride,
		swarmIdleTimeoutMs: swarmIdleTimeoutMs,
	}, parentTaskID, delegatedRole)
	return frame, err
}

const (
	humanPresenceBodyCore    = `Human is active. Communicate with the user's reception at the center via bus_say(to="user", body=..., detail=...) (1-3 sentence body; structured tables/code/diagrams/UI in repeatable detail; edit_of for silent in-place progress or ~~old claim~~ → verified fact revisions; reply_to supported; confirm write/spawn tools before reporting completion). Cadence: answer 1-2 step turns directly; on >=3-step/long work, send an upfront framing bus_say in parallel with your first tools and post a new bus_say on genuine discoveries/pivots (never narrate file-by-file reads).`
	humanPresenceTextStandby = ` On conversational/Q&A/UI-choice turns with zero uncommitted project file edits, call bus_read(wait_ms=20000) after your concluding bus_say to hold the live turn for immediate follow-ups (skip wait_ms when delivering file edits).`
	backgroundWakeupBody     = `Background wakeup (no human; timer/feed/child_result). From the user's perspective: stay silent (zero bus_say, no prose) if nothing warrants attention; else report via bus_say(to="user", body=..., detail=...).`
)

func buildTurnPresenceBaseForMode(mode string, includeTextStandby bool) string {
	switch mode {
	case protocol.TurnPresenceHumanPresent, protocol.TurnPresenceHebi8Human:
		body := humanPresenceBodyCore
		if includeTextStandby {
			body += humanPresenceTextStandby
		}
		return `<turn_presence mode="` + mode + `">` + body + `</turn_presence>`
	case protocol.TurnPresenceSubscribedWakeup, protocol.TurnPresenceHebi8Patrol:
		return `<turn_presence mode="` + mode + `">` + backgroundWakeupBody + `</turn_presence>`
	case protocol.TurnPresenceUnattended:
		return `<turn_presence mode="unattended">No human initiated this turn. Avoid chatty bus_say(to="user") progress chatter and deliver one complete final output at turn end (rendered as full-width Detail); if a human joins mid-turn via bus_read or injected input, immediately switch to interactive bus_say(to="user", body=..., detail=...) updates.</turn_presence>`
	default:
		return ""
	}
}

func buildTurnPresenceDirectiveForMode(mode string) string {
	return buildTurnPresenceBaseForMode(mode, true)
}

func buildVoiceModeDirectiveClause(spokenLang string) string {
	return buildVoiceModeDirectiveClauseForAttempt(spokenLang, false)
}

func buildVoiceModeDirectiveClauseForAttempt(spokenLang string, voicePrewarm bool) string {
	step1 := "(1) before calling tools or reading files, emit one ultra-short (<=15 chars) spoken reflex bus_say(to=\"user\", body=...);"
	if voicePrewarm {
		step1 = "(1) ONLY AFTER receiving a real human utterance from your initial standby bus_read(wait_ms=45000) (NEVER before that initial standby bus_read), before calling subsequent tools or reading files, emit one ultra-short (<=15 chars) spoken reflex bus_say(to=\"user\", body=...);"
	}
	base := " Voice Mode is active (full-duplex micro-beats): " + step1 + " (2) TTS speaks ONLY spoken/body—keep every body to 1-2 short natural spoken sentences (target <=45 spoken CJK/Japanese chars or <=25 English words per bubble; split multi-part answers into 2 short beats, zero code blocks, Markdown tables, or long paths), put visual tables, code, or structured breakdowns in detail, and call bus_read(wait_ms=45000) after your concluding bus_say (optionally with end=true so TTS finishes uninterrupted) to hold the live turn open for the next spoken utterance until bus_read returns empty."
	if lang := strings.TrimSpace(spokenLang); lang != "" {
		base += fmt.Sprintf(" (3) TTS spoken language is %s: when it differs from the written language, write concise screen text in body and natural spoken %s in spoken; omit spoken when written and spoken languages match.", lang, lang)
	}
	return base
}

func buildTurnInteractiveSurfaceCue(mode string, voiceMode bool) string {
	if voiceMode || (mode != protocol.TurnPresenceHumanPresent && mode != protocol.TurnPresenceHebi8Human) {
		return ""
	}
	return " Prefer {{ui:...}} or orbit-ui (in detail) over plain numbered text when offering choices/tuning, mermaid for static diagrams, and orbit-html (slot=\"right\") for data/explainer views (never mock HTML artboards for frontend UI edits—use real component ?preview=1)."
}

func buildTurnPresenceDirectiveForVoiceMode(mode string, voiceMode bool, spokenLang string) string {
	return buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode, voiceMode, spokenLang, false)
}

func buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode string, voiceMode bool, spokenLang string, voicePrewarm bool) string {
	isVoiceHuman := voiceMode && (mode == protocol.TurnPresenceHumanPresent || mode == protocol.TurnPresenceHebi8Human)
	dir := buildTurnPresenceBaseForMode(mode, !isVoiceHuman)
	if dir == "" {
		return ""
	}
	const closeTag = "</turn_presence>"
	if !strings.HasSuffix(dir, closeTag) {
		return dir
	}
	var clause string
	if isVoiceHuman {
		clause = buildVoiceModeDirectiveClauseForAttempt(spokenLang, voicePrewarm)
	} else {
		clause = buildTurnInteractiveSurfaceCue(mode, voiceMode)
	}
	if clause == "" {
		return dir
	}
	return strings.TrimSuffix(dir, closeTag) + clause + closeTag
}

// splitTrailingTurnPresence splits a complete trailing <turn_presence mode="...">...</turn_presence>
// block (at start of string or on its own trailing line) from s so body + trailing == s.
func splitTrailingTurnPresence(s string) (body string, trailing string, ok bool) {
	start, _, ok := protocol.FindTrailingTurnPresenceBounds(s)
	if !ok {
		return s, "", false
	}
	body = strings.TrimRight(s[:start], "\r\n")
	return body, s[len(body):], true
}

func hasTurnPresenceDirective(prompt string) bool {
	if _, _, ok := splitTrailingTurnPresence(prompt); ok {
		return true
	}
	return protocol.HasLeadingTurnPresenceDirective(prompt)
}

func maxTurnPresenceReserveUnits() int {
	maxUnits := 0
	for _, mode := range []string{
		protocol.TurnPresenceHumanPresent,
		protocol.TurnPresenceSubscribedWakeup,
		protocol.TurnPresenceUnattended,
		protocol.TurnPresenceHebi8Human,
		protocol.TurnPresenceHebi8Patrol,
	} {
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForMode(mode) + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceMode(mode, false, "") + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceMode(mode, true, "ja-JP") + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode, true, "ja-JP", true) + "\n\n"); u > maxUnits {
			maxUnits = u
		}
	}
	return maxUnits + 1
}

func extractTrailingInboundMessageHeader(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if !strings.HasSuffix(trimmed, `" />`) {
		return ""
	}
	const open = `<inbound_message id="`
	idx := strings.LastIndex(trimmed, open)
	if idx < 0 {
		return ""
	}
	candidate := trimmed[idx:]
	if strings.ContainsAny(candidate, "\n\r") {
		return ""
	}
	id := candidate[len(open) : len(candidate)-len(`" />`)]
	if id == "" || strings.Contains(id, `"`) {
		return ""
	}
	return candidate
}

func extractXMLSpan(s, openPrefix, closeTag string) (before, block, after string, ok bool) {
	idx := 0
	for {
		rel := strings.Index(s[idx:], openPrefix)
		if rel < 0 {
			return s, "", "", false
		}
		start := idx + rel
		restAfterPrefix := s[start+len(openPrefix):]
		if len(restAfterPrefix) > 0 &&
			restAfterPrefix[0] != '>' &&
			restAfterPrefix[0] != ' ' &&
			restAfterPrefix[0] != '\t' &&
			restAfterPrefix[0] != '\n' &&
			restAfterPrefix[0] != '\r' {
			idx = start + len(openPrefix)
			continue
		}
		endRel := strings.Index(s[start:], closeTag)
		if endRel < 0 {
			return s, "", "", false
		}
		end := start + endRel + len(closeTag)
		return s[:start], s[start:end], s[end:], true
	}
}

func removeXMLBlockFromPrefix(prefix, openPrefix, closeTag string) (block, rest string) {
	before, blk, after, ok := extractXMLSpan(prefix, openPrefix, closeTag)
	if !ok {
		return "", prefix
	}
	bTrim := strings.TrimSpace(before)
	aTrim := strings.TrimSpace(after)
	switch {
	case bTrim != "" && aTrim != "":
		return blk, bTrim + "\n\n" + aTrim
	case bTrim != "":
		return blk, bTrim
	case aTrim != "":
		return blk, aTrim
	default:
		return blk, ""
	}
}

func cloneHebi8InboxSeqs(m map[string]int64) map[string]int64 {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func intersectHebi8InboxShownSeqs(a, b map[string]int64) map[string]int64 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make(map[string]int64, len(a))
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			continue
		}
		if vb < va {
			va = vb
		}
		out[k] = va
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// budgetDecoratedPromptEnvelope computes the remaining Working View unit budget after subtracting
// the opening wrapper tags, machine-generated prefix decorations (such as <hebi8_participated_inbox>),
// and trailing <turn_presence> — never trimming raw user text or slicing XML blocks.
// When preserveRefs is true (live dispatch prompts), explicit user <referenced_conversations>
// attachments are treated as user input payload (preserved intact outside the 5,000-unit machine
// continuity envelope). Any shrunk or dropped <hebi8_participated_inbox> updates the returned
// shownSeqs map so omitted inbox items are never falsely acknowledged.
func (s *Server) budgetDecoratedPromptEnvelope(
	ctx context.Context,
	openTag, closeTag, decorated, raw, turnPresence, bargeInLine string,
	preserveRefs bool,
	shownSeqs map[string]int64,
) (int, string, map[string]int64) {
	budget := WorkingViewMaxTotalUnits - EstimateContextUnits(openTag+closeTag) - 2
	withoutTurnPresence, trailingTurnPresence, hasTrailing := splitTrailingTurnPresence(decorated)
	if !hasTrailing && turnPresence != "" && !protocol.HasLeadingTurnPresenceDirective(decorated) {
		if strings.TrimSpace(decorated) != "" {
			trailingTurnPresence = "\n\n" + turnPresence
		} else {
			trailingTurnPresence = turnPresence
		}
		decorated += trailingTurnPresence
	}
	rawBody, _, _ := splitTrailingTurnPresence(raw)
	prefix := withoutTurnPresence
	if rawBody != "" {
		if strings.HasSuffix(withoutTurnPresence, rawBody) {
			prefix = strings.TrimSuffix(withoutTurnPresence, rawBody)
		} else if trimmedNoTP := strings.TrimRightFunc(withoutTurnPresence, unicode.IsSpace); strings.HasSuffix(trimmedNoTP, rawBody) {
			prefix = strings.TrimSuffix(trimmedNoTP, rawBody)
		}
	}
	trailingUnits := 0
	if trailingTurnPresence != "" {
		trailingUnits = EstimateContextUnits(trailingTurnPresence) + 1
	}

	refBlock, machinePrefix := removeXMLBlockFromPrefix(prefix, "<referenced_conversations", "</referenced_conversations>")
	machineUnits := 0
	if strings.TrimSpace(machinePrefix) != "" {
		machineUnits = EstimateContextUnits(strings.TrimSpace(machinePrefix)+"\n\n") + 1
	}

	if preserveRefs {
		if budget-machineUnits-trailingUnits >= 600 {
			return budget - machineUnits - trailingUnits, decorated, cloneHebi8InboxSeqs(shownSeqs)
		}
	} else {
		prefixUnits := EstimateContextUnits(prefix)
		if budget-prefixUnits-trailingUnits >= 600 {
			return budget - prefixUnits - trailingUnits, decorated, cloneHebi8InboxSeqs(shownSeqs)
		}
		// In FallbackFreshPrompt, drop oversized <referenced_conversations> first before touching inbox.
		if refBlock != "" && budget-machineUnits-trailingUnits >= 600 {
			var parts []string
			if strings.TrimSpace(machinePrefix) != "" {
				parts = append(parts, strings.TrimSpace(machinePrefix))
			}
			if rawBody != "" {
				parts = append(parts, rawBody)
			}
			rebuilt := strings.Join(parts, "\n\n")
			effTP := strings.TrimSpace(trailingTurnPresence)
			if effTP == "" {
				effTP = turnPresence
			}
			if effTP != "" && !hasTurnPresenceDirective(rebuilt) {
				if strings.TrimSpace(rebuilt) != "" {
					rebuilt += "\n\n" + effTP
				} else {
					rebuilt = effTP
				}
			}
			return budget - machineUnits - trailingUnits, rebuilt, cloneHebi8InboxSeqs(shownSeqs)
		}
	}

	// Machine prefix itself exceeds the remaining Working View envelope: retain lightweight anchors,
	// re-budget <hebi8_participated_inbox> via whole-item truncation (syncing shownSeqs), and preserve
	// <referenced_conversations> whenever preserveRefs is true.
	prefixForAnchors := strings.TrimSpace(machinePrefix)
	ownerPresence := ""
	if strings.HasPrefix(prefixForAnchors, "[Owner Presence:") {
		if nl := strings.IndexByte(prefixForAnchors, '\n'); nl >= 0 {
			ownerPresence = strings.TrimSpace(prefixForAnchors[:nl])
			prefixForAnchors = strings.TrimSpace(prefixForAnchors[nl+1:])
		} else {
			ownerPresence = prefixForAnchors
			prefixForAnchors = ""
		}
	}
	if bargeInLine != "" && strings.HasSuffix(prefixForAnchors, bargeInLine) {
		prefixForAnchors = strings.TrimSpace(strings.TrimSuffix(prefixForAnchors, bargeInLine))
	}
	inbound := extractTrailingInboundMessageHeader(prefixForAnchors)
	_, hasInbox := "", strings.Contains(prefixForAnchors, "<hebi8_participated_inbox")

	effTP := strings.TrimSpace(trailingTurnPresence)
	if effTP == "" {
		effTP = turnPresence
	}

	fixedUnits := 0
	for _, anchor := range []string{ownerPresence, inbound, bargeInLine} {
		if anchor != "" {
			fixedUnits += EstimateContextUnits(anchor+"\n\n") + 1
		}
	}
	if effTP != "" {
		fixedUnits += EstimateContextUnits("\n\n"+effTP) + 1
	}

	var shrunkInbox string
	var effSeqs map[string]int64
	if hasInbox && s != nil && s.store != nil {
		remAfterFixed := budget - fixedUnits
		reserveWV := 1200
		if remAfterFixed-reserveWV < 80 && remAfterFixed-600 >= 80 {
			reserveWV = 600
		}
		if remForInbox := remAfterFixed - reserveWV - 2; remForInbox >= 80 {
			shrunkInbox, effSeqs = s.buildHebi8ParticipatedInboxBlockWithMaxUnits(ctx, remForInbox)
			if len(shownSeqs) > 0 {
				effSeqs = intersectHebi8InboxShownSeqs(shownSeqs, effSeqs)
			}
		}
	}
	if shrunkInbox == "" {
		effSeqs = nil
	} else {
		fixedUnits += EstimateContextUnits(shrunkInbox+"\n\n") + 1
	}

	var parts []string
	if ownerPresence != "" {
		parts = append(parts, ownerPresence)
	}
	if shrunkInbox != "" {
		parts = append(parts, shrunkInbox)
	}
	if preserveRefs && refBlock != "" {
		parts = append(parts, refBlock)
	}
	if inbound != "" {
		parts = append(parts, inbound)
	}
	if bargeInLine != "" {
		parts = append(parts, bargeInLine)
	}
	if rawBody != "" {
		parts = append(parts, rawBody)
	}
	rebuilt := strings.Join(parts, "\n\n")
	if effTP != "" && !hasTurnPresenceDirective(rebuilt) {
		if strings.TrimSpace(rebuilt) != "" {
			rebuilt += "\n\n" + effTP
		} else {
			rebuilt = effTP
		}
	}
	return budget - fixedUnits, rebuilt, effSeqs
}

// Budget the entire opening, including existing decorations, without trimming user text or XML.
func (s *Server) buildSessionRecoveryPrompt(
	ctx context.Context, att store.AttemptRecord, systemPrompt, decorated, raw, turnPresence, bargeInLine, reason string, rec store.SessionRecovery,
) (string, error) {
	p, _, err := s.buildSessionRecoveryPromptWithInbox(ctx, att, systemPrompt, decorated, raw, turnPresence, bargeInLine, reason, rec, nil)
	return p, err
}

func (s *Server) buildSessionRecoveryPromptWithInbox(
	ctx context.Context,
	att store.AttemptRecord,
	systemPrompt, decorated, raw, turnPresence, bargeInLine, reason string,
	rec store.SessionRecovery,
	shownSeqs map[string]int64,
) (string, map[string]int64, error) {
	open := fmt.Sprintf("<session_recovery_opening task_id=\"%s\" reason=\"%s\" view=\"working_view_v1\">\n", att.TaskID, reason)
	closeTag := "\n</session_recovery_opening>\n\n"
	preserveRefs := reason != "resume_fallback"
	budget, decorated, effSeqs := s.budgetDecoratedPromptEnvelope(ctx, open, closeTag, decorated, raw, turnPresence, bargeInLine, preserveRefs, shownSeqs)
	wv, err := s.AssembleWorkingView(ctx, WorkingViewRequest{
		TaskID:             att.TaskID,
		TargetAdapter:      att.Adapter,
		Purpose:            "session_fallback",
		ExcludeAttemptID:   att.AttemptID,
		ExistingPromptText: decorated + "\n" + systemPrompt,
		MinAttemptNo:       rec.DeltaFloorAttemptNo,
		MaxTotalUnits:      budget,
	})
	if err != nil {
		return "", nil, err
	}
	return open + strings.TrimSpace(wv.Rendered) + closeTag + decorated, effSeqs, nil
}

func (s *Server) buildAttemptDispatchFrameWithMeta(
	ctx context.Context,
	att store.AttemptRecord,
	proj protocol.ProjectView,
	anchor protocol.ProjectAnchorConfig,
	meta attemptDispatchMeta,
	parentTaskID string,
	delegatedRole string,
) (protocol.AttemptDispatchFrame, int64, map[string]int64, string, error) {
	prompt := strings.TrimSpace(meta.promptOverride)
	usedOverride := prompt != ""
	undecoratedPrompt := strings.TrimSpace(meta.rawPrompt)
	swarmIdleTimeoutMs := meta.swarmIdleTimeoutMs
	explicitFullPermission := false
	forceNewProviderSession := false
	preserveWorktree := false
	temporaryThoughtLevel := ""
	hasHebi8Opening := meta.hasHebi8Opening
	seenPresenceAt := meta.presenceSeenAt
	hebi8InboxShownSeqs := meta.hebi8InboxShownSeqs
	hasExplicitPromptKey := false
	if att.TriggerPayloadJSON != "" {
		var tp map[string]any
		if err := json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp); err == nil {
			if p, ok := tp["prompt"].(string); ok {
				hasExplicitPromptKey = true
				if prompt == "" {
					prompt = p
				}
				if undecoratedPrompt == "" {
					undecoratedPrompt = strings.TrimSpace(p)
				}
			}
			if swarmIdleTimeoutMs <= 0 {
				if v, ok := tp["swarmIdleTimeoutMs"].(float64); ok && v > 0 {
					swarmIdleTimeoutMs = int64(v)
				}
			}
			if ef, ok := tp["explicitFullPermission"].(bool); ok && ef {
				explicitFullPermission = true
			}
			if fn, ok := tp["forceNewProviderSession"].(bool); ok && fn {
				forceNewProviderSession = true
			}
			if pw, ok := tp["preserveWorktree"].(bool); ok && pw {
				preserveWorktree = true
			}
			if gen, ok := tp["hebi8OpeningGeneration"].(float64); ok && gen > 0 {
				hasHebi8Opening = true
			}
		}
	}
	var loadedTask *protocol.TaskSummary
	getTask := func() (*protocol.TaskSummary, bool) {
		if loadedTask != nil {
			return loadedTask, true
		}
		if t, err := s.store.GetTask(ctx, att.TaskID); err == nil {
			loadedTask = &t
			return loadedTask, true
		}
		return nil, false
	}
	allowGoalFallback := att.TriggerKind != protocol.TriggerVoicePrewarm &&
		!(len(att.Attachments) > 0 && (att.TriggerKind == protocol.TriggerFollowup || (hasExplicitPromptKey && att.AttemptNo > 1)))
	if allowGoalFallback && (prompt == "" || (undecoratedPrompt == "" && (meta.promptPreDecorated || usedOverride))) {
		if task, ok := getTask(); ok {
			if prompt == "" {
				prompt = task.Goal
			}
			if undecoratedPrompt == "" {
				undecoratedPrompt = strings.TrimSpace(task.Goal)
			}
		}
	}
	if att.TriggerKind == protocol.TriggerVoicePrewarm && prompt == "" {
		prompt = voicePrewarmStandbyPrompt
		if undecoratedPrompt == "" {
			undecoratedPrompt = voicePrewarmStandbyPrompt
		}
	}
	promptBody, _, _ := splitTrailingTurnPresence(prompt)
	undecoratedBody, _, _ := splitTrailingTurnPresence(undecoratedPrompt)
	rawUserPrompt := promptBody
	if (meta.promptPreDecorated || usedOverride) && undecoratedBody != "" {
		if strings.HasSuffix(promptBody, undecoratedBody) {
			rawUserPrompt = undecoratedBody
		} else if trimmedBody := strings.TrimRightFunc(promptBody, unicode.IsSpace); strings.HasSuffix(trimmedBody, undecoratedBody) {
			rawUserPrompt = undecoratedBody
		}
	}
	isSlashPrompt := strings.HasPrefix(strings.TrimSpace(rawUserPrompt), "/")
	if !meta.promptPreDecorated && !usedOverride && att.TriggerKind != protocol.TriggerVoicePrewarm {
		dec, decErr := s.decorateAttemptPromptWithMeta(ctx, att, prompt, att.RefTasks)
		if decErr != nil {
			return protocol.AttemptDispatchFrame{}, 0, nil, "", decErr
		}
		prompt = dec.prompt
		if dec.presenceSeenAt > seenPresenceAt {
			seenPresenceAt = dec.presenceSeenAt
		}
		if dec.hasHebi8Opening {
			hasHebi8Opening = true
		}
		if len(dec.hebi8InboxShownSeqs) > 0 {
			hebi8InboxShownSeqs = dec.hebi8InboxShownSeqs
		}
	}
	expectedCWD := strings.TrimSpace(att.SessionCWD)
	provSID := strings.TrimSpace(att.ProviderSessionID)
	reuseWorktree := false
	if att.SessionLocked || forceNewProviderSession {
		// Never reuse a session locked after needs_verification / swarm_idle_timeout or explicit fresh session
		provSID = ""
		expectedCWD = ""
	}
	// A preparing failure can leave the workbench session bound to its worktree
	// before the provider has allocated an ID. A reset has no such binding.
	wt := strings.TrimSpace(att.WorktreePath)
	if wt != "" && (expectedCWD == wt || (forceNewProviderSession && preserveWorktree)) {
		expectedCWD = wt
		reuseWorktree = true
	}

	humanSubscribed := false
	if att.ProjectID != protocol.PAProjectID {
		if task, ok := getTask(); ok {
			humanSubscribed = task.HumanSubscribed
		}
	}
	turnMode := store.ResolveTurnPresenceMode(att.AttemptView, att.TriggerPayloadJSON, parentTaskID, humanSubscribed, rawUserPrompt)
	voiceHumanTurn := att.VoiceMode && (turnMode == protocol.TurnPresenceHumanPresent || turnMode == protocol.TurnPresenceHebi8Human)
	voiceSpokenLang := ""
	if voiceHumanTurn {
		if vs, vsErr := s.store.GetVoiceSettings(ctx); vsErr == nil {
			voiceSpokenLang = vs.TTSSpokenLang
		}
		// Downward-only temporary medium effort clamp for non-AGY voice turns to cut first-sound TTFT
		// without ever raising an explicit low/minimal effort or mutating DesiredConfig.
		// Never toggle thought_level on AdapterAgy: changing it rewrites Gemini's system-line model ID
		// and busts Prefix KV Cache.
		if att.Adapter != protocol.AdapterAgy && temporaryThoughtLevel == "" {
			eff := strings.ToLower(strings.TrimSpace(att.DesiredConfig["effort"]))
			if eff == "" {
				eff = strings.ToLower(strings.TrimSpace(att.DesiredConfig["thought_level"]))
			}
			if eff == "" {
				eff = strings.ToLower(strings.TrimSpace(att.DesiredConfig["reasoning_effort"]))
			}
			switch eff {
			case "", "high", "xhigh", "max":
				temporaryThoughtLevel = "medium"
			}
		}
	}
	turnPresence := ""
	bargeInLine := ""
	if !isSlashPrompt && !strings.HasPrefix(strings.TrimSpace(prompt), "/") {
		if strings.TrimSpace(att.TriggerPayloadJSON) != "" {
			var tp map[string]any
			if json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp) == nil {
				if line := formatVoiceBargeInPrefix(store.ExtractVoiceInterruptNote(tp)); line != "" {
					bargeInLine = line
					if rawUserPrompt != "" && strings.HasSuffix(prompt, rawUserPrompt) {
						prefix := strings.TrimSuffix(prompt, rawUserPrompt)
						if prefix != "" && !strings.HasSuffix(prefix, "\n\n") {
							prefix = strings.TrimRight(prefix, "\n") + "\n\n"
						}
						prompt = prefix + bargeInLine + "\n\n" + rawUserPrompt
					} else {
						prompt = bargeInLine + "\n\n" + prompt
					}
				}
			}
		}
		turnPresence = buildTurnPresenceDirectiveForVoiceModeWithPrewarm(turnMode, voiceHumanTurn, voiceSpokenLang, att.TriggerKind == protocol.TriggerVoicePrewarm)
		if turnPresence != "" && !hasTurnPresenceDirective(prompt) {
			if strings.TrimSpace(prompt) == "" {
				prompt = turnPresence
			} else {
				prompt = prompt + "\n\n" + turnPresence
			}
		}
	}

	baseDecoratedPrompt := prompt
	hadInboxSeqs := len(hebi8InboxShownSeqs) > 0
	canSync := !isSlashPrompt && !hasHebi8Opening &&
		!strings.HasPrefix(strings.TrimSpace(prompt), "/") && !forceNewProviderSession &&
		att.WBSessionID != ""
	hasHandover := false
	if canSync && att.AttemptNo > 1 {
		prompt, hebi8InboxShownSeqs, hasHandover = s.buildCrossAdapterDeltaPrompt(ctx, att, proj.SystemPrompt, prompt, rawUserPrompt, turnPresence, bargeInLine, hebi8InboxShownSeqs)
	}

	fallbackFreshPrompt := ""
	if canSync && att.AttemptNo > 1 && provSID != "" {
		// The Runner uses this alternate prompt only when resuming the provider fails.
		var fbShownSeqs map[string]int64
		fallbackFreshPrompt, fbShownSeqs, _ = s.buildSessionRecoveryPromptWithInbox(ctx, att, proj.SystemPrompt, baseDecoratedPrompt, rawUserPrompt, turnPresence, bargeInLine, "resume_fallback", store.SessionRecovery{}, hebi8InboxShownSeqs)
		if hadInboxSeqs && fallbackFreshPrompt != "" {
			hebi8InboxShownSeqs = intersectHebi8InboxShownSeqs(hebi8InboxShownSeqs, fbShownSeqs)
		}
	} else if canSync && att.AttemptNo > 1 && provSID == "" && !hasHandover {
		// A preparing failure can leave the workbench session without an initialized provider.
		// Rebuild the working view directly on the next prompt when post-floor prior work exists.
		rec, err := s.store.LoadSessionRecovery(ctx, att)
		if err != nil {
			return protocol.AttemptDispatchFrame{}, 0, nil, "", err
		}
		if att.AttemptNo > rec.DeltaFloorAttemptNo+1 && rec.HasPriorTurn {
			prompt, hebi8InboxShownSeqs, err = s.buildSessionRecoveryPromptWithInbox(ctx, att, proj.SystemPrompt, baseDecoratedPrompt, rawUserPrompt, turnPresence, bargeInLine, "uninitialized_session_recovery", rec, hebi8InboxShownSeqs)
			if err != nil {
				return protocol.AttemptDispatchFrame{}, 0, nil, "", err
			}
		}
	}

	var inputDlv *protocol.InputDeliveryRef
	if att.InputDeliveryID != "" {
		dlv, _, _, _, err := s.store.GetDeliveryDetail(ctx, att.InputDeliveryID)
		if err != nil {
			return protocol.AttemptDispatchFrame{}, 0, nil, "", fmt.Errorf("%w %q: %w", errInputDelivery, att.InputDeliveryID, err)
		}
		if dlv.ProjectID != att.ProjectID {
			return protocol.AttemptDispatchFrame{}, 0, nil, "", fmt.Errorf("%w %q: belongs to project %q, expected %q", errInputDelivery, dlv.DeliveryID, dlv.ProjectID, att.ProjectID)
		}
		inputDlv = &protocol.InputDeliveryRef{
			DeliveryID:    dlv.DeliveryID,
			GitRef:        dlv.GitRef,
			HeadSHA:       dlv.HeadSHA,
			ReviewBaseSHA: dlv.BaseSHA,
			Blobs:         dlv.Manifest.Blobs,
		}
		if !att.PinnedInputDelivery && reuseWorktree {
			inputDlv.AllowWorktreeDrift, err = s.store.WorktreeCarriesVerifiedDelivery(ctx, att)
			if err != nil {
				return protocol.AttemptDispatchFrame{}, 0, nil, "", fmt.Errorf("%w %q: verify worktree: %w", errInputDelivery, att.InputDeliveryID, err)
			}
		}
	}

	// S2: Prefer the anchor frozen on the AttemptRecord at creation time when available.
	effAnchor := anchor
	if att.Anchor != nil {
		effAnchor = *att.Anchor
	}

	s.mu.RLock()
	targetMachineCfg := s.machines.Machines[att.MachineID]
	s.mu.RUnlock()
	isRemoteMachine := targetMachineCfg.Transport != "" && targetMachineCfg.Transport != protocol.TransportLocalWS

	var worktreeRoot, worktreePath string
	if isRemoteMachine {
		// Remote runners compute their own OS-native worktree directory under their local dataDir
		// unless an explicit anchor WorktreeRoot was configured for that machine.
		worktreeRoot = strings.TrimSpace(effAnchor.WorktreeRoot)
		worktreePath = att.WorktreePath
		if worktreePath == "" && provSID != "" && expectedCWD != "" {
			worktreePath = expectedCWD
		}
	} else {
		worktreeRoot = s.resolveWorktreeRoot(proj, effAnchor)
		worktreePath = att.WorktreePath
		if worktreePath == "" {
			if provSID != "" && expectedCWD != "" {
				worktreePath = expectedCWD
			} else {
				worktreePath = filepath.Join(worktreeRoot, att.TaskID, att.AttemptID)
			}
		}
	}

	selectedPart := selectProjectPart(proj, att.PartID, att.LocationID)

	isPlainFolder := strings.HasPrefix(strings.ToLower(strings.TrimSpace(proj.RepoIdentity)), "folder:")
	repoIdentity := strings.TrimSpace(proj.RepoIdentity)
	if selectedPart != nil {
		if selectedPart.Kind == protocol.ProjectPartFolder || strings.HasPrefix(strings.ToLower(strings.TrimSpace(selectedPart.RepoIdentity)), "folder:") {
			isPlainFolder = true
			repoIdentity = ""
		} else {
			isPlainFolder = false
			repoIdentity = strings.TrimSpace(selectedPart.RepoIdentity)
		}
	}
	isolation := att.Isolation
	if isPlainFolder {
		isolation = protocol.IsolationInPlace
	} else if isolation == "" {
		isolation = protocol.IsolationWorktree
	}
	isInPlace := isPlainFolder || isolation == protocol.IsolationInPlace

	repoPath := strings.TrimSpace(effAnchor.RepoPath)
	if !isRemoteMachine {
		repoPath = protocol.ExpandPath(repoPath)
	}
	mirrorBarePath := proj.MirrorBarePath
	if isInPlace {
		mirrorBarePath = ""
		if repoPath != "" {
			worktreePath = repoPath
		}
	} else if isRemoteMachine && !protocol.IsVirtualProjectID(proj.ProjectID) && strings.TrimSpace(proj.MirrorBarePath) != "" {
		// Only switch to Hub HTTP bundle transport when the connected Runner negotiates bundle.v1,
		// so older Runners with pre-configured remote mirror paths continue working cleanly.
		if s.runners.HasCapability(att.MachineID, protocol.RunnerCapBundleV1) {
			mirrorBarePath = "orbit-hub://" + proj.ProjectID
		}
	}

	var projectEnv map[string]string
	if len(proj.SharedEnv) > 0 {
		projectEnv = make(map[string]string, len(proj.SharedEnv))
		for _, item := range proj.SharedEnv {
			if k := strings.TrimSpace(item.Key); k != "" {
				projectEnv[k] = item.Value
			}
		}
	}

	sysPromptAppend := buildOrbitSystemPromptAppendForAdapter(att.TaskID, att.ProjectID, isInPlace, proj.SystemPrompt, parentTaskID, delegatedRole, att.Adapter)
	if strings.TrimSpace(parentTaskID) != "" {
		if groupCtx := s.buildGroupSharedContext(ctx, parentTaskID, att.TaskID); groupCtx != "" {
			sysPromptAppend += "\n\n" + groupCtx
		}
	}
	if presence, pErr := s.store.GetWorkspacePresence(ctx); pErr == nil && presence.Status != protocol.WorkspacePresenceOnline {
		if line := formatWorkspacePresenceLine(presence); line != "" {
			sysPromptAppend += "\n\n" + line
		}
	}

	return protocol.AttemptDispatchFrame{
		Type:                    protocol.RunnerMsgAttemptDispatch,
		AttemptID:               att.AttemptID,
		TaskID:                  att.TaskID,
		ProjectID:               att.ProjectID,
		LeaseToken:              att.LeaseToken,
		Adapter:                 att.Adapter,
		TriggerKind:             att.TriggerKind,
		WBSessionID:             att.WBSessionID,
		ProviderSessionID:       provSID,
		ExpectedSessionCWD:      expectedCWD,
		ForceNewProviderSession: forceNewProviderSession,
		ReuseWorktree:           reuseWorktree,
		TemporaryThoughtLevel:   temporaryThoughtLevel,
		RepoPath:                repoPath,
		RepoIdentity:            repoIdentity,
		LocationID:              att.LocationID,
		Isolation:               isolation,
		IsPlainFolder:           isPlainFolder,
		WorktreeRoot:            worktreeRoot,
		WorktreePath:            worktreePath,
		MirrorBarePath:          mirrorBarePath,
		BaseSHA:                 att.BaseSHA,
		DefaultBranch:           proj.DefaultBranch,
		DesiredConfig:           att.DesiredConfig,
		ExplicitFullPermission:  explicitFullPermission,
		ProjectEnv:              projectEnv,
		SystemPromptAppend:      sysPromptAppend,
		MCPProfile:              resolveOrbitMCPProfile(att.ProjectID, parentTaskID, delegatedRole),
		InputDelivery:           inputDlv,
		Attachments:             att.Attachments,
		Prompt:                  prompt,
		FallbackFreshPrompt:     fallbackFreshPrompt,
		RequiredResources:       att.RequiredResources,
		SwarmIdleTimeoutMs:      swarmIdleTimeoutMs,
	}, seenPresenceAt, hebi8InboxShownSeqs, turnMode, nil
}

func (s *Server) dispatchAttemptRecord(ctx context.Context, att store.AttemptRecord, promptOverride string, swarmIdleTimeoutMs int64) bool {
	return s.dispatchAttemptRecordWithMeta(ctx, att, attemptDispatchMeta{
		promptOverride:     promptOverride,
		swarmIdleTimeoutMs: swarmIdleTimeoutMs,
	})
}

func (s *Server) dispatchAttemptRecordWithMeta(ctx context.Context, att store.AttemptRecord, meta attemptDispatchMeta) bool {
	if s.fenced.Load() {
		return false
	}
	if att.CancelRequested {
		return false
	}
	instID := s.runners.ActiveRunnerInstanceID(att.MachineID)
	if instID == "" {
		return false
	}
	proj, err := s.store.GetProject(ctx, att.ProjectID)
	if err != nil {
		return false
	}
	task, err := s.store.GetTask(ctx, att.TaskID)
	if err != nil {
		return false
	}
	var anchor protocol.ProjectAnchorConfig
	if att.Anchor != nil {
		anchor = *att.Anchor
	} else {
		capName := att.AnchorCapability
		if capName == "" {
			capName = task.RequiredCapability
		}
		route, err := s.resolveExecutionRoute(proj, capName, att.Adapter)
		if err != nil {
			return false
		}
		anchor = route.Anchor
	}
	if upgradedProj, uErr := s.maybeUpgradeLocalRepoIdentityForRoute(ctx, proj, att.MachineID, att.PartID, att.LocationID, anchor.RepoPath); errors.Is(uErr, store.ErrRepoIdentityConflict) {
		log.Printf("hub scheduler: aborting dispatch for attempt %s (ERR_REPO_IDENTITY_MISMATCH): %v", att.AttemptID, uErr)
		if failErr := s.failUndispatchedAttemptDetached(ctx, att.AttemptID, "ERR_REPO_IDENTITY_MISMATCH", uErr.Error()); failErr != nil {
			log.Printf("hub scheduler: failed to mark undispatched attempt %s failed: %v", att.AttemptID, failErr)
		}
		return false
	} else if uErr == nil {
		proj = upgradedProj
	}
	frame, seenPresenceAt, hebi8InboxShownSeqs, turnMode, err := s.buildAttemptDispatchFrameWithMeta(ctx, att, proj, anchor, meta, task.ParentTaskID, task.DelegatedRole)
	if err != nil {
		code := "ERR_HEBI8_OPENING"
		if errors.Is(err, errInputDelivery) {
			code = "ERR_INPUT_DELIVERY"
		}
		log.Printf("hub scheduler: aborting dispatch for attempt %s (%s): %v", att.AttemptID, code, err)
		if failErr := s.failUndispatchedAttemptDetached(ctx, att.AttemptID, code, err.Error()); failErr != nil {
			log.Printf("hub scheduler: failed to mark undispatched attempt %s failed: %v", att.AttemptID, failErr)
		}
		return false
	}
	// B10 + Wave 3 + Wave 3C-1: Atomically bind runner_instance_id, lock turn_presence_mode, record dispatched_at,
	// refresh lease_expires_at, and stamp authoritative ServerTime/DispatchedAt/LeaseExpiresAt onto AttemptDispatchFrame inside the write pump.
	var dispatchedEv *protocol.EventRecord
	if _, err := s.runners.DispatchAttemptWithLeaseHook(att.MachineID, frame, func(activeInstID string, wireFrame *protocol.AttemptDispatchFrame) error {
		dispNow := time.Now().UnixMilli()
		bound, finalLeaseExp, ev, err := s.store.TryBindAttemptDispatchedWithLeaseAndPresenceEvent(
			ctx, att.AttemptID, activeInstID, hebi8InboxShownSeqs, turnMode, dispNow, s.leaseTTL.Milliseconds(),
		)
		if err != nil {
			return err
		}
		if !bound {
			return fmt.Errorf("attempt %s already cancelled, expired, or bound", att.AttemptID)
		}
		dispatchedEv = ev
		wireFrame.ServerTime = dispNow
		wireFrame.DispatchedAt = dispNow
		wireFrame.LeaseExpiresAt = finalLeaseExp
		return nil
	}, func(failedInstID string, failedFrame protocol.AttemptDispatchFrame) {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rbCancel()
		_, rbEv, _ := s.store.RollbackDispatchedAttemptLeaseWithEvent(rbCtx, att.AttemptID, failedInstID, failedFrame.DispatchedAt)
		if dispatchedEv != nil {
			s.broker.Broadcast(*dispatchedEv)
			dispatchedEv = nil
		}
		if rbEv != nil {
			s.broker.Broadcast(*rbEv)
		}
	}); err != nil {
		return false
	}
	if dispatchedEv != nil {
		s.broker.Broadcast(*dispatchedEv)
	}
	if s.bus != nil {
		s.bus.bindAttemptSession(att.AttemptID, att.WBSessionID, att.TaskID)
		if seenPresenceAt > 0 {
			s.bus.stageAttemptPresenceReminder(att.WBSessionID, att.TaskID, att.AttemptID, seenPresenceAt)
		}
	}
	s.syncBusTaskPresenceFromStore(ctx, att.TaskID)
	return true
}

func (s *Server) dispatchPendingLeasedForMachine(ctx context.Context, machineID string) {
	atts, err := s.store.ListLeasedAttemptsForMachine(ctx, machineID)
	if err != nil {
		return
	}
	for _, att := range atts {
		s.dispatchAttemptRecord(ctx, att, "", 0)
	}
}

func (s *Server) recoverFinalizedExpiredAndOrchestrationAsync() {
	s.startBG(func() {
		if !s.enterWrite() {
			return
		}
		defer s.writeGate.RUnlock()
		ctx, cancel := context.WithTimeout(s.lifeCtx, 20*time.Second)
		defer cancel()
		s.mirrorUnsettledExpiredFailuresToHebi8(ctx)
		s.RecoverPendingOrchestration(ctx)
	})
}

func (s *Server) mirrorUnsettledExpiredFailuresToHebi8(ctx context.Context) {
	if s.bus == nil || !s.bus.Enabled() || s.fenced.Load() {
		return
	}
	unsettled, err := s.store.ListUnsettledAttempts(ctx)
	if err != nil || len(unsettled) == 0 {
		return
	}
	var evs []protocol.EventRecord
	for _, u := range unsettled {
		if u.State != protocol.AttemptExpired || u.ProjectID == protocol.PAProjectID {
			continue
		}
		evs = append(evs, protocol.EventRecord{
			ProjectID: u.ProjectID,
			TaskID:    u.TaskID,
			AttemptID: u.AttemptID,
			Kind:      protocol.EventAttemptFinished,
			Payload: map[string]any{
				"state":     protocol.AttemptExpired,
				"errorCode": "RUNNER_FINALIZED_EXPIRED",
			},
		})
	}
	if len(evs) > 0 {
		s.mirrorHebi8ParticipatedEventsToBus(ctx, evs)
	}
}

func (s *Server) drainPendingQueues(ctx context.Context) {
	notices, err := s.store.ListTasksPendingQueueDrain(ctx)
	if err != nil {
		return
	}
	for _, n := range notices {
		s.consumeAndDispatchNextPendingInput(ctx, n.TaskID, n.SteerInputID)
	}
}

func (s *Server) reconcileTaskQueueAfterEdit(ctx context.Context, taskID string) {
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil || task.ArchivedAt != nil || task.ActiveAttemptID != "" {
		return
	}
	headPI, _, err := s.store.PeekNextPendingInput(ctx, taskID, "")
	if err != nil {
		return
	}
	if headPI == nil {
		if task.State == protocol.TaskStateWaitingResource {
			if ev, rErr := s.store.RecoverIdleBlockedTask(ctx, taskID); rErr == nil && ev != nil {
				s.broker.Broadcast(*ev)
			}
		}
		return
	}
	if task.State == protocol.TaskStateWaitingResource {
		s.consumeAndDispatchNextPendingInput(ctx, taskID, "")
	}
}

func (s *Server) consumeAndDispatchNextPendingInput(ctx context.Context, taskID, preferredInputID string) bool {
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return false
	}
	proj, err := s.store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return false
	}
	headPI, headRoute, err := s.store.PeekNextPendingInput(ctx, taskID, preferredInputID)
	if err != nil {
		return false
	}
	if headPI == nil {
		_ = s.store.ClearPendingQueueDrain(ctx, taskID)
		return false
	}

	taskPartID, taskLocationID, _ := s.store.GetTaskLocationTarget(ctx, taskID)
	prefMachineID := ""
	prefPartID := taskPartID
	prefLocationID := taskLocationID
	prefAdapter := task.PreferredAdapter
	prefCap := task.RequiredCapability
	pinnedPart := false
	pinnedLocation := false
	var prefIsolation protocol.LocationIsolation

	if headRoute != nil {
		if strings.TrimSpace(headRoute.MachineID) != "" {
			prefMachineID = strings.TrimSpace(headRoute.MachineID)
		}
		if headRoute.Adapter != "" {
			prefAdapter = headRoute.Adapter
		}
		if strings.TrimSpace(headRoute.AnchorCapability) != "" {
			prefCap = strings.TrimSpace(headRoute.AnchorCapability)
		}
		if strings.TrimSpace(headRoute.PartID) != "" {
			prefPartID = strings.TrimSpace(headRoute.PartID)
			pinnedPart = true
		}
		if strings.TrimSpace(headRoute.LocationID) != "" {
			prefLocationID = strings.TrimSpace(headRoute.LocationID)
			pinnedLocation = true
		}
		if headRoute.RouteExplicit {
			prefPartID = strings.TrimSpace(headRoute.PartID)
			prefLocationID = strings.TrimSpace(headRoute.LocationID)
			pinnedPart = prefPartID != ""
			pinnedLocation = prefLocationID != ""
		}
		if headRoute.Isolation != "" {
			prefIsolation = headRoute.Isolation
		}
	}

	route, routeErr := s.resolveExecutionRouteWithLocation(proj, prefCap, prefAdapter, prefMachineID, prefPartID, prefLocationID)
	// If only the task's fallback location/part became stale (not explicitly pinned by the queued item),
	// retry resolution without the stale fallback target.
	if routeErr != nil && !pinnedLocation && prefLocationID != "" {
		if r2, err2 := s.resolveExecutionRouteWithLocation(proj, prefCap, prefAdapter, prefMachineID, prefPartID, ""); err2 == nil {
			route = r2
			routeErr = nil
		} else if !pinnedPart && prefPartID != "" {
			if r3, err3 := s.resolveExecutionRouteWithLocation(proj, prefCap, prefAdapter, prefMachineID, "", ""); err3 == nil {
				route = r3
				routeErr = nil
			}
		}
	}
	if routeErr != nil {
		reason := fmt.Sprintf("排队输入无法出队：%v", routeErr)
		if ev, bErr := s.store.RecordPendingQueueBlocked(ctx, taskID, headPI.InputID, reason); bErr == nil && ev != nil {
			s.broker.Broadcast(*ev)
			s.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{*ev})
		}
		return false
	}

	effectiveIsolation := route.Isolation
	if prefIsolation != "" && !route.IsPlainFolder {
		effectiveIsolation = prefIsolation
	}
	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	_, att, events, err := s.store.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:           taskID,
		PreferredInputID: preferredInputID,
		MachineID:        route.MachineID,
		Adapter:          route.Adapter,
		PartID:           route.PartID,
		LocationID:       route.LocationID,
		Isolation:        effectiveIsolation,
		Anchor:           anchorPtr,
		AnchorCapability: route.Capability,
		LeaseTTLMs:       s.leaseTTL.Milliseconds(),
		// NEW-1: Validate the FINAL resolved route (machine, adapter, anchor, actor) inside the consume tx.
		ValidateRoute: func(finalMachineID string, finalAdapter protocol.Adapter, finalAnchor *protocol.ProjectAnchorConfig, finalActor protocol.ActorKind) error {
			s.mu.RLock()
			mCfg, hasMachine := s.machines.Machines[finalMachineID]
			s.mu.RUnlock()
			if !hasMachine && len(s.machines.Machines) > 0 {
				return fmt.Errorf("%w: unknown machine %q", store.ErrInvalidInput, finalMachineID)
			}
			finalRoute := resolvedRoute{
				MachineID:  finalMachineID,
				MachineCfg: mCfg,
				Adapter:    finalAdapter,
			}
			if finalAnchor != nil {
				finalRoute.Anchor = *finalAnchor
				finalRoute.HasAnchor = true
			}
			if finalRoute.Adapter == protocol.AdapterSSHDeploy || finalRoute.MachineCfg.Transport == protocol.TransportSSHOutbound ||
				(finalRoute.HasAnchor && finalRoute.Anchor.DeployStrategy != nil) {
				return fmt.Errorf("%w: ssh_deploy cannot be auto-consumed from queue", store.ErrForbidden)
			}
			if err := enforcePostRouteGuard(finalActor, finalRoute); err != nil {
				return fmt.Errorf("%w: %v", store.ErrForbidden, err)
			}
			if _, _, err := s.validateAdapterSupport(finalRoute); err != nil {
				return fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
			}
			return nil
		},
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) || errors.Is(err, store.ErrForbidden) {
			reason := fmt.Sprintf("排队输入无法出队：%v", err)
			if ev, bErr := s.store.RecordPendingQueueBlocked(ctx, taskID, headPI.InputID, reason); bErr == nil && ev != nil {
				s.broker.Broadcast(*ev)
				s.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{*ev})
			}
		}
		return false
	}
	if att == nil {
		return false
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
	}
	consumedInputID := headPI.InputID
	for _, ev := range events {
		if ev.Kind == protocol.EventQueueUpdated && ev.Payload != nil {
			if id, _ := ev.Payload["inputId"].(string); strings.TrimSpace(id) != "" {
				consumedInputID = strings.TrimSpace(id)
				break
			}
		}
	}
	s.ackPendingInputMirrorAsync(taskID, consumedInputID)
	s.syncBusTaskPresenceFromStore(ctx, taskID)
	s.dispatchAttemptRecord(ctx, *att, "", 0)
	return true
}

// StartMaintenance launches the background lease expiration, approval expiry (B7),
// durable queue-drain recovery (B9), and co-located session bus daemon (strictly after Standby Gate).
func (s *Server) StartMaintenance(ctx context.Context, wg *sync.WaitGroup) {
	if s.bus != nil {
		if err := s.bus.Start(ctx); err != nil {
			log.Printf("hub bus: failed to start session bus bridge: %v", err)
		}
	}
	interval := s.maintenanceInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		runPass := func() {
			approvalNotices := func() []store.ExpiredApprovalNotice {
				if !s.enterWrite() {
					return nil
				}
				defer s.writeGate.RUnlock()
				if s.bus != nil {
					s.bus.RetryStartAndFlushSyncs(ctx)
				}
				now := time.Now().UnixMilli()
				if _, events, err := s.store.ScanExpiredAttempts(ctx, now); err == nil && len(events) > 0 {
					s.broker.Broadcast(events...)
					s.notifyChildTaskProgressAsync(events)
					seenExpiredTasks := map[string]bool{}
					for _, ev := range events {
						if ev.TaskID != "" && !seenExpiredTasks[ev.TaskID] {
							seenExpiredTasks[ev.TaskID] = true
							s.syncBusTaskPresenceFromStore(ctx, ev.TaskID)
						}
					}
				}
				// B7: Proactively expire timed-out pending approvals even without human click; send WS frames outside writeGate.
				var expiredNotices []store.ExpiredApprovalNotice
				if notices, events, err := s.store.ScanExpiredApprovals(ctx, now); err == nil {
					if len(events) > 0 {
						s.broker.Broadcast(events...)
						s.notifyChildTaskProgressAsync(events)
					}
					expiredNotices = notices
				}
				// B9: Recover any durable pending_queue_drain tasks across Hub restarts.
				s.drainPendingQueues(ctx)
				// Recover interrupted Wave 2 pipeline handoffs, review-gate steps, and undelivered busd wakeups.
				s.mirrorUnsettledExpiredFailuresToHebi8(ctx)
				s.RecoverPendingOrchestration(ctx)
				// P1 #5: Recover & retry any durable pending child_parent_notifications across restarts / transient errors.
				s.ProcessPendingChildNotifications(ctx)
				return expiredNotices
			}()
			for _, n := range approvalNotices {
				if ctx.Err() != nil {
					break
				}
				if n.MachineID != "" {
					_ = s.runners.SendApprovalDecision(n.MachineID, protocol.ApprovalDecisionFrame{
						Type:          protocol.RunnerMsgApprovalDecide,
						ApprovalID:    n.Decision.ApprovalID,
						DecisionID:    n.Decision.DecisionID,
						AttemptID:     n.Decision.AttemptID,
						PayloadSHA256: n.Decision.PayloadSHA256,
						DecidedBy:     n.Decision.DecidedBy,
						Expired:       true,
					})
				}
			}
			if _, err := s.MaybeAutoFoldIdleHebi8(ctx, time.Now()); err != nil {
				log.Printf("hub maintenance: auto-fold idle hebi8: %v", err)
			}
			s.pollDueGitHubSourcesAsync(ctx)
		}
		// Run an immediate startup recovery pass
		runPass()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runPass()
			}
		}
	}()
}
