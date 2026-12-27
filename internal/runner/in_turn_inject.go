package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

// SteerOutcome describes the result of an upstream ACP _session/steering request.
type SteerOutcome string

const (
	SteerOutcomeInjected       SteerOutcome = "injected"
	SteerOutcomePromptRequired SteerOutcome = "promptRequired"
	SteerOutcomeUnsupported    SteerOutcome = "unsupported"
)

// SteeringAcpDriver is an optional capability implemented by ACP drivers that support
// native lossless in-turn steering (_session/steering), such as codex-acp and claude-agent-acp.
type SteeringAcpDriver interface {
	SupportsSteering() bool
	Steer(ctx context.Context, sid acp.SessionId, text string) (SteerOutcome, error)
}

// AgyHookDrainRequest is sent by `h8o bus agy-hook` over ORBIT_RUNNER_SOCK (/in-turn/agy-drain).
type AgyHookDrainRequest struct {
	HookEventName     string `json:"hookEventName"`
	ConversationID    string `json:"conversationId,omitempty"`
	CWD               string `json:"cwd,omitempty"`
	TaskID            string `json:"taskId,omitempty"`
	InvocationNum     int    `json:"invocationNum,omitempty"`
	TerminationReason string `json:"terminationReason,omitempty"`
	Error             string `json:"error,omitempty"`
}

// AgyHookDrainItem is one atomically drained in-turn injection payload for AGY PreInvocation/Stop hooks.
type AgyHookDrainItem struct {
	Source string `json:"source"`
	Body   string `json:"body"`
}

// AgyHookDrainResponse is returned by /in-turn/agy-drain. Empty Items means no-op.
type AgyHookDrainResponse struct {
	Items []AgyHookDrainItem `json:"items,omitempty"`
}

// EnsureAgyBridgeDir creates/refreshes <dataDir>/runtime/agy-bridge/.agents/hooks.json
// for process-private `agy acp --add-dir` mounting without touching ~/.gemini/config or any worktree.
func EnsureAgyBridgeDir(dataDir, orbitBinPath string) (string, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return "", nil
	}
	bridgeDir := filepath.Join(dataDir, "runtime", "agy-bridge")
	hooksDir := filepath.Join(bridgeDir, ".agents")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir agy bridge dir: %w", err)
	}
	bin := strings.TrimSpace(orbitBinPath)
	if bin == "" {
		bin = "h8o"
	}
	cmdStr := shellQuoteExecutable(bin) + " bus agy-hook"
	hooksDoc := map[string]any{
		"orbit-in-turn-inject": map[string]any{
			"PreInvocation": []map[string]any{
				{
					"type":    "command",
					"command": cmdStr,
					"timeout": 2,
				},
			},
			"PreToolUse": []map[string]any{
				{
					"matcher": "invoke_subagent|define_subagent|swarm|schedule",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": cmdStr,
							"timeout": 2,
						},
					},
				},
			},
			"Stop": []map[string]any{
				{
					"type":    "command",
					"command": cmdStr,
					"timeout": 2,
				},
			},
		},
	}
	encoded, err := json.MarshalIndent(hooksDoc, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	hooksPath := filepath.Join(hooksDir, "hooks.json")
	if existing, err := os.ReadFile(hooksPath); err == nil && bytes.Equal(existing, encoded) {
		return bridgeDir, nil
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", hooksPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, encoded, 0o600); err != nil {
		return "", fmt.Errorf("write agy bridge hooks.json: %w", err)
	}
	if err := os.Rename(tmpPath, hooksPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("rename agy bridge hooks.json: %w", err)
	}
	return bridgeDir, nil
}

func shellQuoteExecutable(bin string) string {
	if runtime.GOOS == "windows" {
		escaped := strings.ReplaceAll(bin, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
}

func hasAddDirArg(args []string, dir string) bool {
	for i := 0; i < len(args); i++ {
		if args[i] == "--add-dir" && i+1 < len(args) && args[i+1] == dir {
			return true
		}
		if args[i] == "--add-dir="+dir {
			return true
		}
	}
	return false
}

func driverSupportsSteering(drv AcpAdapterDriver) bool {
	if drv == nil {
		return false
	}
	s, ok := drv.(SteeringAcpDriver)
	return ok && s.SupportsSteering()
}

// HandleInject processes a Hub attempt.inject frame for steering-capable adapters
// (codex-acp / claude-agent-acp) using ACP _session/steering with idleBehavior="promptRequired".
func (r *Runner) HandleInject(frame protocol.AttemptInjectFrame) {
	injectID := strings.TrimSpace(frame.InjectID)
	if injectID == "" {
		injectID = strings.TrimSpace(frame.InputID)
	}
	if injectID == "" && strings.TrimSpace(frame.BusMsgID) != "" {
		injectID = "bus:" + strings.TrimSpace(frame.BusMsgID)
	}
	frame.InjectID = injectID
	if strings.TrimSpace(frame.Body) == "" || injectID == "" {
		return
	}

	r.mu.Lock()
	att := r.attempts[frame.AttemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}
	if frame.LeaseToken != "" && att.dispatch.LeaseToken != frame.LeaseToken {
		return
	}

	att.mu.Lock()
	if att.finalized || att.finalizing || att.cancelRequested || att.leaseLost || att.promptReturned {
		att.mu.Unlock()
		return
	}
	if att.dispatch.Adapter == protocol.AdapterAgy {
		att.mu.Unlock()
		return
	}
	if att.steeringSeen == nil {
		att.steeringSeen = map[string]bool{}
	}
	if att.steeringSeen[injectID] {
		att.mu.Unlock()
		return
	}
	att.steeringSeen[injectID] = true
	att.steeringQueue = append(att.steeringQueue, frame)
	shouldDrain := att.promptSent && att.providerSessionID != "" && driverSupportsSteering(att.driver) && !att.steeringDraining
	if shouldDrain {
		att.steeringDraining = true
		att.steeringDone = make(chan struct{})
	}
	att.mu.Unlock()

	if shouldDrain {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.drainSteeringQueue(att)
		}()
	}
}

func (r *Runner) flushPendingSteeringOnFirstUpdate(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	shouldDrain := !att.finalized && !att.finalizing && !att.cancelRequested && !att.leaseLost && !att.promptReturned &&
		att.promptSent && att.providerSessionID != "" && len(att.steeringQueue) > 0 &&
		driverSupportsSteering(att.driver) && !att.steeringDraining
	if shouldDrain {
		att.steeringDraining = true
		att.steeringDone = make(chan struct{})
	}
	att.mu.Unlock()
	if shouldDrain {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.drainSteeringQueue(att)
		}()
	}
}

// waitInFlightSteering waits briefly for any already-started _session/steering RPC to finish
// enqueuing its OutboxFrameInputInjected before a terminal state frame enters the Outbox.
func (r *Runner) waitInFlightSteering(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	ch := att.steeringDone
	draining := att.steeringDraining
	att.mu.Unlock()
	if !draining || ch == nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
	}
}

func (r *Runner) drainSteeringQueue(att *attemptContext) {
	defer func() {
		att.mu.Lock()
		ch := att.steeringDone
		att.steeringDraining = false
		att.steeringDone = nil
		att.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	for {
		att.mu.Lock()
		if att.finalized || att.finalizing || att.cancelRequested || att.leaseLost || att.promptReturned || len(att.steeringQueue) == 0 {
			att.steeringQueue = nil
			att.mu.Unlock()
			return
		}
		item := att.steeringQueue[0]
		att.steeringQueue = att.steeringQueue[1:]
		drv := att.driver
		sid := att.providerSessionID
		attemptID := att.dispatch.AttemptID
		leaseToken := att.dispatch.LeaseToken
		att.mu.Unlock()

		sdrv, ok := drv.(SteeringAcpDriver)
		if !ok || !sdrv.SupportsSteering() || sid == "" {
			if item.Source == "human" && item.InputID != "" {
				r.recordInputDeferredOutbox(attemptID, leaseToken, item)
			}
			return
		}
		sctx, cancel := context.WithTimeout(r.runCtx, 5*time.Second)
		textToModel := item.PromptBody
		if strings.TrimSpace(textToModel) == "" {
			textToModel = item.Body
		}
		outcome, err := sdrv.Steer(sctx, sid, textToModel)
		cancel()
		if err != nil {
			slog.Warn("acp steering failed; keeping input queued for next turn", "attempt", attemptID, "injectId", item.InjectID, "err", err)
			if item.Source == "human" && item.InputID != "" {
				r.recordInputDeferredOutbox(attemptID, leaseToken, item)
			}
			continue
		}
		if outcome == SteerOutcomeInjected {
			r.coalescer.FlushAttempt(attemptID)
			r.recordInputInjectedOutbox(attemptID, leaseToken, item, "steering")
		} else if item.Source == "human" && item.InputID != "" {
			r.recordInputDeferredOutbox(attemptID, leaseToken, item)
		}
	}
}

func (r *Runner) recordInputDeferredOutbox(attemptID, leaseToken string, item protocol.AttemptInjectFrame) {
	payload := map[string]any{
		"injectId": item.InjectID,
		"source":   "human",
		"inputId":  item.InputID,
		"outcome":  "deferred",
	}
	evID := fmt.Sprintf("evt_inj_def_%s_%s", attemptID, item.InjectID)
	if _, err := r.outbox.Enqueue(context.Background(), attemptID, leaseToken, evID, protocol.OutboxFrameInputInjected, payload); err == nil {
		r.wakeOutboxPump()
	}
}

func (r *Runner) recordInputInjectedOutbox(attemptID, leaseToken string, item protocol.AttemptInjectFrame, mechanism string) {
	payload := map[string]any{
		"injectId":  item.InjectID,
		"source":    item.Source,
		"mechanism": mechanism,
		"body":      item.Body,
	}
	if item.InputID != "" {
		payload["inputId"] = item.InputID
	}
	if item.BodySHA256 != "" {
		payload["bodySha256"] = item.BodySHA256
	}
	if item.BusMsgID != "" {
		payload["busMsgId"] = item.BusMsgID
		payload["busAckMode"] = item.BusAckMode
		if item.BusAutoHopCount > 0 {
			payload["busAutoHopCount"] = item.BusAutoHopCount
		}
		if item.BusTraceID != "" {
			payload["busTraceId"] = item.BusTraceID
		}
	}
	if item.CreatedAt > 0 {
		payload["createdAt"] = item.CreatedAt
	}
	evID := fmt.Sprintf("evt_inj_%s_%s", attemptID, item.InjectID)
	if _, err := r.outbox.Enqueue(context.Background(), attemptID, leaseToken, evID, protocol.OutboxFrameInputInjected, payload); err == nil {
		r.wakeOutboxPump()
	}
}

// HandleAgyHookDrain resolves the active AGY attempt for `h8o bus agy-hook` and performs a single
// authenticated atomic drain against Hub (`POST /api/runner/in-turn/drain`), keeping Hub SQLite + busd
// as the sole queue source of truth. Any error or timeout fails open with empty items.
func (r *Runner) HandleAgyHookDrain(ctx context.Context, req AgyHookDrainRequest) AgyHookDrainResponse {
	eventName := strings.TrimSpace(req.HookEventName)
	switch eventName {
	case "PreInvocation":
		if req.InvocationNum < 1 {
			return AgyHookDrainResponse{}
		}
	case "Stop":
		if strings.TrimSpace(req.Error) != "" {
			return AgyHookDrainResponse{}
		}
		if term := strings.TrimSpace(req.TerminationReason); term != "" && !strings.EqualFold(term, "NO_TOOL_CALL") {
			return AgyHookDrainResponse{}
		}
	default:
		return AgyHookDrainResponse{}
	}

	att := r.resolveActiveAgyAttemptForHook(req.ConversationID, req.CWD, req.TaskID)
	if att == nil {
		return AgyHookDrainResponse{}
	}
	att.mu.Lock()
	if att.finalized || att.finalizing || att.cancelRequested || att.leaseLost || att.promptReturned ||
		(att.dispatch.Adapter != "" && att.dispatch.Adapter != protocol.AdapterAgy) {
		att.mu.Unlock()
		return AgyHookDrainResponse{}
	}
	taskID := att.dispatch.TaskID
	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	att.mu.Unlock()

	hubHTTP := strings.TrimRight(strings.TrimSpace(r.currentHubHTTPURL()), "/")
	if hubHTTP == "" {
		return AgyHookDrainResponse{}
	}

	r.coalescer.FlushAttempt(attemptID)

	reqBody, err := json.Marshal(map[string]string{
		"taskId":     taskID,
		"attemptId":  attemptID,
		"leaseToken": leaseToken,
	})
	if err != nil {
		return AgyHookDrainResponse{}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, hubHTTP+"/api/runner/in-turn/drain", bytes.NewReader(reqBody))
	if err != nil {
		return AgyHookDrainResponse{}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return AgyHookDrainResponse{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return AgyHookDrainResponse{}
	}
	var out AgyHookDrainResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return AgyHookDrainResponse{}
	}
	return out
}

func (r *Runner) resolveActiveAgyAttemptForHook(conversationID, cwd, taskID string) *attemptContext {
	if convID := strings.TrimSpace(conversationID); convID != "" {
		r.mu.Lock()
		aid := r.sessionOwner[acp.SessionId(convID)]
		att := r.attempts[aid]
		r.mu.Unlock()
		if att != nil {
			return att
		}
	}
	_, aid, ok := r.findUniqueActiveAttemptForHookCheck(cwd, taskID)
	if !ok || aid == "" {
		return nil
	}
	r.mu.Lock()
	att := r.attempts[aid]
	r.mu.Unlock()
	return att
}
