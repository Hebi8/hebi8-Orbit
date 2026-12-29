package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"github.com/oklog/ulid/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Serialize the initial usage snapshot with prompt completion. The upload itself
// runs outside att.mu and may outlive the attempt.
func (r *Runner) savePendingDelivery(ctx context.Context, att *attemptContext, pd *PendingDelivery) error {
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.tokenUsage != nil {
		usage := *att.tokenUsage
		pd.TokenUsage = &usage
	}
	return r.outbox.SavePendingDelivery(ctx, *pd)
}

func (r *Runner) finalizeExplicitDelivery(att *attemptContext, slot *sessionSlot, sid acp.SessionId, explicitDlvID string) {
	att.ackPendingWG.Wait()
	r.coalescer.FlushAttempt(att.dispatch.AttemptID)
	activeWorkers := att.tracker.ActiveWorkerCount()
	sessionLocked := false
	if activeWorkers > 0 {
		r.isolateAndCloseSessionIfOwnedByAttempt(att.dispatch.AttemptID, slot, sid)
		sessionLocked = true
	}
	_, _, rejCount, nonZeroCount := att.tracker.Stats()
	unresRej, unresNonZero := att.tracker.UnresolvedCounts()
	payload := map[string]any{
		"state":                       string(protocol.AttemptSucceeded),
		"stopReason":                  string(acp.StopReasonEndTurn),
		"completionSource":            string(protocol.CompletionExplicitDeliver),
		"promptObserved":              true,
		"deliveryId":                  explicitDlvID,
		"sessionLocked":               sessionLocked,
		"rejectedToolCount":           rejCount,
		"nonZeroExitCount":            nonZeroCount,
		"unresolvedRejectedToolCount": unresRej,
		"unresolvedNonZeroExitCount":  unresNonZero,
	}
	r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, payload)
}

// Publish the final request under the same lock as prompt adjudication.
// Whichever arrives second is responsible for enqueueing the terminal frame.
func (r *Runner) finishPublishedDelivery(ctx context.Context, att *attemptContext, pd PendingDelivery) bool {
	att.mu.Lock()
	att.hasDelivery = true
	if pd.IsFinal && !att.finalized && !att.finalizing && !att.cancelRequested && !att.leaseLost {
		att.finalRequested = true
		att.explicitFinalDeliveryID = pd.DeliveryID
		if att.promptAdjudicatedClean {
			slot, sid := att.slot, att.providerSessionID
			att.mu.Unlock()
			r.finalizeExplicitDelivery(att, slot, sid, pd.DeliveryID)
			att.mu.Lock()
			succeeded := att.finalized && att.state == protocol.AttemptSucceeded
			att.mu.Unlock()
			return succeeded
		}
	}
	att.mu.Unlock()
	if fp, _ := commitTreeHash(ctx, pd.RepoRoot, pd.HeadSHA); fp != "" {
		att.mu.Lock()
		att.lastDeliveredFingerprint = fp
		att.mu.Unlock()
	}
	return false
}

// HandleLocalDeliver handles `orbit deliver --summary "..." [--final] [--resume] [--delivery-id ...]` over ORBIT_RUNNER_SOCK.
// B2: Never tears down sessionOwner while Prompt() is still in-flight; defers --final until Prompt() returns,
// and isolates old SID if --final occurs with active swarm workers.
// B12: Stages and uploads pkg.Blobs to Hub /api/blobs/:sha256 before emitting delivery_published.
// B13: Reuses existing PendingDelivery on --resume/--delivery-id retry without re-committing, and emits
// delivery_published (+ optional terminal state) + emitted=1 atomically inside one local SQLite tx.
func (r *Runner) HandleLocalDeliver(ctx context.Context, req LocalDeliverRequest) (LocalDeliverResponse, error) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	var resp LocalDeliverResponse
	att, err := r.findAttemptForLocalDeliver(ctx, req)
	if err != nil {
		return resp, err
	}

	att.mu.Lock()
	dispatch := att.dispatch
	worktreePath := att.worktreePath
	baseSHA := att.baseSHA
	sid := att.providerSessionID
	slot := att.slot
	closing := att.finalized || att.finalizing || att.cancelRequested
	att.mu.Unlock()

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = "Agent delivery"
	}

	if protocol.IsVirtualProjectID(dispatch.ProjectID) || dispatch.MirrorBarePath == "" {
		if closing || r.checkAndMarkLeaseLost(att) {
			return resp, fmt.Errorf("attempt %s lease expired or already finalized; refusing new delivery", dispatch.AttemptID)
		}
		dlvID := strings.TrimSpace(req.DeliveryID)
		if dlvID == "" {
			dlvID = "dlv_" + ulid.Make().String()
		}
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		att.mu.Lock()
		if att.finalized || att.finalizing || att.cancelRequested {
			att.mu.Unlock()
			return resp, fmt.Errorf("attempt %s is closing", dispatch.AttemptID)
		}
		if _, err := r.enqueueOutbox(ctx, dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventDeliveryPublished),
			"visibility": string(protocol.VisibilityTimeline),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    dispatch.Adapter,
			"payload": map[string]any{
				"deliveryId": dlvID,
				"summary":    summary,
				"final":      req.Final,
			},
		}); err != nil {
			att.mu.Unlock()
			return resp, fmt.Errorf("enqueue scratch delivery event: %w", err)
		}

		att.hasDelivery = true
		noInFlightPrompt := att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0
		if !noInFlightPrompt && req.Final {
			att.finalRequested = true
			att.explicitFinalDeliveryID = dlvID
		}
		att.mu.Unlock()

		activeWorkers := att.tracker.ActiveWorkerCount()
		att.mu.Lock()
		cancelled := att.cancelRequested
		att.mu.Unlock()
		finalized := false
		if !cancelled && noInFlightPrompt && (req.Final || activeWorkers == 0) {
			sessionLocked := false
			if activeWorkers > 0 {
				r.isolateAndCloseSession(slot, sid)
				sessionLocked = true
			}
			_, _, rejCount, nonZeroCount := att.tracker.Stats()
			unresRej, unresNonZero := att.tracker.UnresolvedCounts()
			if err := r.finalizeAttempt(att, protocol.AttemptSucceeded, map[string]any{
				"state":                       string(protocol.AttemptSucceeded),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"completionSource":            string(protocol.CompletionExplicitDeliver),
				"deliveryId":                  dlvID,
				"sessionLocked":               sessionLocked,
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			}); err != nil {
				return resp, fmt.Errorf("finalize scratch attempt: %w", err)
			}
			att.mu.Lock()
			finalized = att.finalized && att.state == protocol.AttemptSucceeded
			att.mu.Unlock()
		}

		return LocalDeliverResponse{
			DeliveryID:  dlvID,
			AttemptID:   dispatch.AttemptID,
			TaskID:      dispatch.TaskID,
			ProjectID:   dispatch.ProjectID,
			BaseSHA:     baseSHA,
			HeadSHA:     "scratch",
			Finalized:   finalized,
			ActiveSwarm: activeWorkers,
		}, nil
	}

	// B13: Reuse previously saved PendingDelivery on --resume / matching --delivery-id without re-committing!
	var pd PendingDelivery
	reusedPending := false
	reqDlvID := strings.TrimSpace(req.DeliveryID)
	if reqDlvID != "" {
		if existing, found, err := r.outbox.GetPendingDelivery(ctx, reqDlvID); err != nil {
			return resp, fmt.Errorf("lookup pending delivery %s: %w", reqDlvID, err)
		} else if found {
			if existing.AttemptID != dispatch.AttemptID {
				return resp, fmt.Errorf("delivery %s belongs to attempt %s, not %s", reqDlvID, existing.AttemptID, dispatch.AttemptID)
			}
			pd = existing
			reusedPending = true
			if req.Final && !pd.IsFinal {
				pd.IsFinal = true
				_ = r.outbox.UpdatePendingDeliveryFinal(ctx, pd.DeliveryID, true)
			}
		}
	} else if req.Resume {
		list, err := r.outbox.ListUnemittedDeliveries(ctx)
		if err != nil {
			return resp, fmt.Errorf("list unemitted deliveries: %w", err)
		}
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].AttemptID == dispatch.AttemptID {
				pd = list[i]
				reusedPending = true
				if req.Final && !pd.IsFinal {
					pd.IsFinal = true
					_ = r.outbox.UpdatePendingDeliveryFinal(ctx, pd.DeliveryID, true)
				}
				break
			}
		}
		if !reusedPending {
			return resp, fmt.Errorf("no pending unemitted delivery found to resume for attempt %s", dispatch.AttemptID)
		}
	}

	if !reusedPending {
		if closing || r.checkAndMarkLeaseLost(att) {
			return resp, fmt.Errorf("attempt %s lease expired or already finalized; refusing new checkpoint delivery", dispatch.AttemptID)
		}
		dlvID := reqDlvID
		if dlvID == "" {
			dlvID = "dlv_" + ulid.Make().String()
		}
		pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
			RepoDir:       worktreePath,
			DeliveryID:    dlvID,
			TaskID:        dispatch.TaskID,
			AttemptID:     dispatch.AttemptID,
			ReviewBaseSHA: baseSHA,
			Attachments:   req.Attachments,
		})
		if err != nil {
			return resp, fmt.Errorf("package checkpoint: %w", err)
		}
		stagedBlobs, err := r.stagePackagedBlobs(pkg.Blobs)
		if err != nil {
			return resp, fmt.Errorf("stage delivery attachments: %w", err)
		}
		pd = PendingDelivery{
			DeliveryID:     dlvID,
			AttemptID:      dispatch.AttemptID,
			LeaseToken:     dispatch.LeaseToken,
			TaskID:         dispatch.TaskID,
			ProjectID:      dispatch.ProjectID,
			RepoRoot:       pkg.RepoRoot,
			MirrorBarePath: dispatch.MirrorBarePath,
			ReviewBaseSHA:  pkg.ReviewBaseSHA,
			HeadSHA:        pkg.HeadSHA,
			Summary:        summary,
			Manifest:       pkg.Manifest,
			StagedBlobs:    stagedBlobs,
			IsFinal:        req.Final,
		}
		if err := r.savePendingDelivery(ctx, att, &pd); err != nil {
			return resp, fmt.Errorf("save pending delivery: %w", err)
		}
	}

	resp = LocalDeliverResponse{
		DeliveryID:   pd.DeliveryID,
		AttemptID:    dispatch.AttemptID,
		TaskID:       dispatch.TaskID,
		ProjectID:    dispatch.ProjectID,
		BaseSHA:      pd.ReviewBaseSHA,
		HeadSHA:      pd.HeadSHA,
		FilesChanged: pd.Manifest.FilesChanged,
		Insertions:   pd.Manifest.Insertions,
		Deletions:    pd.Manifest.Deletions,
	}

	// B12: Upload all packaged blobs to Hub /api/blobs/:sha256 BEFORE emitting delivery_published!
	if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
		return resp, fmt.Errorf("upload delivery blobs (saved locally as %s for retry): %w", pd.DeliveryID, err)
	}

	// Push delivery ref to bare mirror (local mirror or Hub git bundle endpoint for remote_ws)
	if !pd.Pushed {
		if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
			return resp, fmt.Errorf("push delivery ref (saved locally as %s for retry): %w", pd.DeliveryID, err)
		}
		if err := r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID); err != nil {
			return resp, fmt.Errorf("mark delivery pushed: %w", err)
		}
		pd.Pushed = true
	}

	// Flush any buffered chunks before publishing delivery
	r.coalescer.FlushAttempt(dispatch.AttemptID)

	activeWorkers := att.tracker.ActiveWorkerCount()
	snap := r.snapshotHubClockSync()
	nowCheck := time.Now()
	att.mu.Lock()
	noInFlightPrompt := att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0
	leaseLost := att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck)
	shouldFinalizeNow := noInFlightPrompt && !att.cancelRequested && !att.finalized && !att.finalizing && !leaseLost && (req.Final || pd.IsFinal || activeWorkers == 0)
	if shouldFinalizeNow {
		att.finalizing = true
	}
	att.mu.Unlock()

	dlvPayload := map[string]any{
		"deliveryId": pd.DeliveryID,
		"baseSha":    pd.ReviewBaseSHA,
		"headSha":    pd.HeadSHA,
		"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
		"summary":    pd.Summary,
		"manifest":   pd.Manifest,
	}
	if obs := observedOriginRepoIdentity(ctx, dispatch, worktreePath); obs != "" {
		dlvPayload["observedRepoIdentity"] = obs
	}

	var finalPayload map[string]any
	sessionLocked := false
	if shouldFinalizeNow {
		att.ackPendingWG.Wait()
		if activeWorkers > 0 {
			// B2: --final while swarm workers are still active -> isolate & close old SID before releasing!
			r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
			sessionLocked = true
		}
		_, _, rejCount, nonZeroCount := att.tracker.Stats()
		unresRej, unresNonZero := att.tracker.UnresolvedCounts()
		finalPayload = map[string]any{
			"state":                       string(protocol.AttemptSucceeded),
			"stopReason":                  string(acp.StopReasonEndTurn),
			"completionSource":            string(protocol.CompletionExplicitDeliver),
			"deliveryId":                  pd.DeliveryID,
			"sessionLocked":               sessionLocked,
			"rejectedToolCount":           rejCount,
			"nonZeroExitCount":            nonZeroCount,
			"unresolvedRejectedToolCount": unresRej,
			"unresolvedNonZeroExitCount":  unresNonZero,
		}
		if usage := att.cloneTokenUsage(); usage != nil {
			finalPayload["tokenUsage"] = usage
		}
	}

	// B13 & B19: Atomically persist delivery_published (+ final state if finalizing now) + emitted=1 in ONE SQLite tx!
	terminalSuperseded := false
	if !pd.Emitted {
		emitted, finalEmitted, err := r.outbox.EmitPendingDeliveryAtomically(
			context.Background(),
			pd.DeliveryID,
			dispatch.AttemptID,
			dispatch.LeaseToken,
			"evt_"+ulid.Make().String(),
			dlvPayload,
			shouldFinalizeNow,
			"evt_"+ulid.Make().String(),
			finalPayload,
		)
		if err != nil {
			if shouldFinalizeNow {
				att.mu.Lock()
				att.finalizing = false
				att.mu.Unlock()
			}
			return resp, fmt.Errorf("emit delivery atomically: %w", err)
		}
		if shouldFinalizeNow && !finalEmitted {
			terminalSuperseded = emitted
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			shouldFinalizeNow = false
		}
		if emitted {
			r.wakeOutboxPump()
		}
	} else if shouldFinalizeNow {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		item, err := r.enqueueOutbox(context.Background(), dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameState, finalPayload)
		if err != nil {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			return resp, fmt.Errorf("finalize attempt: %w", err)
		}
		if item.OutboxSeq == 0 {
			terminalSuperseded = true
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			shouldFinalizeNow = false
		}
	}

	finalized := false
	if shouldFinalizeNow {
		// Atomic transaction already persisted terminal state -> now safely finalize in-memory state & release resources!
		r.completeInMemoryFinalize(att, protocol.AttemptSucceeded)
		finalized = true
	} else if terminalSuperseded {
		dlvNonFinal := pd
		dlvNonFinal.IsFinal = false
		_ = r.finishPublishedDelivery(ctx, att, dlvNonFinal)
	} else {
		finalized = r.finishPublishedDelivery(ctx, att, pd)
	}

	resp = LocalDeliverResponse{
		DeliveryID:   pd.DeliveryID,
		AttemptID:    dispatch.AttemptID,
		TaskID:       dispatch.TaskID,
		ProjectID:    dispatch.ProjectID,
		BaseSHA:      pd.ReviewBaseSHA,
		HeadSHA:      pd.HeadSHA,
		Finalized:    finalized,
		ActiveSwarm:  activeWorkers,
		FilesChanged: pd.Manifest.FilesChanged,
		Insertions:   pd.Manifest.Insertions,
		Deletions:    pd.Manifest.Deletions,
	}
	return resp, nil
}

// A synthetic checkpoint can have a different commit ID from HEAD even
// when the packable tree has no net changes. Only publish a new tree.
func worktreeHasChanges(ctx context.Context, worktreePath, baseSHA string, before worktreeSnapshot) (bool, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return false, nil
	}
	if strings.TrimSpace(baseSHA) != "" {
		after, err := snapshotWorktree(ctx, worktreePath)
		if err != nil || after == before {
			return false, err
		}
		baseTree, err := commitTreeHash(ctx, worktreePath, baseSHA)
		if err != nil {
			return false, err
		}
		return after.tree != baseTree, nil
	}
	status, err := runGitCmdTrim(ctx, worktreePath, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false, err
	}
	return status != "", nil
}

// autoDeliverWorktree automatically packages, uploads, pushes, and emits a checkpoint delivery
// for an isolated Git worktree turn when files changed (either with no manual deliver or after a mid-turn deliver).
// Returns (deliveryID, pendingRetry, finalizedAtomically, err):
// - When pendingRetry is true, the checkpoint has been saved durably in pending_deliveries with its target terminalState.
// - When finalizedAtomically is true, BOTH delivery_published AND the terminal state frame were written in ONE atomic outbox tx.
func (r *Runner) autoDeliverWorktree(
	ctx context.Context,
	att *attemptContext,
	slot *sessionSlot,
	sid acp.SessionId,
	hasMidDelivery bool,
	termState protocol.AttemptState,
	termErrCode, termErrDetail string,
	finalPayload map[string]any,
) (string, bool, bool, error) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	att.mu.Lock()
	dispatch := att.dispatch
	worktreePath := att.worktreePath
	baseSHA := att.baseSHA
	att.mu.Unlock()

	dlvID := "dlv_" + ulid.Make().String()
	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:       worktreePath,
		DeliveryID:    dlvID,
		TaskID:        dispatch.TaskID,
		AttemptID:     dispatch.AttemptID,
		ReviewBaseSHA: baseSHA,
	})
	if err != nil {
		return "", false, false, fmt.Errorf("package checkpoint: %w", err)
	}
	// When no mid-turn delivery occurred and working tree matches baseSHA with zero diff, skip publishing.
	// When a mid-turn delivery ALREADY occurred and the working tree was later reverted back to baseSHA,
	// we MUST still publish this final empty-diff snapshot so latest_delivery_id reflects the clean final state!
	if !hasMidDelivery && pkg.Manifest.FilesChanged == 0 && len(pkg.Manifest.Blobs) == 0 && len(pkg.Manifest.RyugiArtifacts) == 0 && pkg.HeadSHA == pkg.ReviewBaseSHA {
		return "", false, false, nil
	}

	stagedBlobs, err := r.stagePackagedBlobs(pkg.Blobs)
	if err != nil {
		return "", false, false, fmt.Errorf("stage delivery attachments: %w", err)
	}
	summary := fmt.Sprintf("自动保存变更（%d 个文件）", pkg.Manifest.FilesChanged)
	if pkg.Manifest.FilesChanged == 0 {
		if hasMidDelivery && pkg.HeadSHA == pkg.ReviewBaseSHA {
			summary = "自动保存工作树最终状态（已恢复基线）"
		} else {
			summary = "自动保存工作树变更"
		}
	}
	if termState == "" {
		termState = protocol.AttemptSucceeded
	}
	pd := PendingDelivery{
		DeliveryID:          dlvID,
		AttemptID:           dispatch.AttemptID,
		LeaseToken:          dispatch.LeaseToken,
		TaskID:              dispatch.TaskID,
		ProjectID:           dispatch.ProjectID,
		RepoRoot:            pkg.RepoRoot,
		MirrorBarePath:      dispatch.MirrorBarePath,
		ReviewBaseSHA:       pkg.ReviewBaseSHA,
		HeadSHA:             pkg.HeadSHA,
		Summary:             summary,
		Manifest:            pkg.Manifest,
		StagedBlobs:         stagedBlobs,
		IsFinal:             true,
		TerminalState:       termState,
		TerminalErrorCode:   termErrCode,
		TerminalErrorDetail: termErrDetail,
	}
	if err := r.savePendingDelivery(ctx, att, &pd); err != nil {
		return "", false, false, fmt.Errorf("save pending delivery: %w", err)
	}
	if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
		if isPermanentBundleErr(err) {
			_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
			return "", false, false, fmt.Errorf("upload delivery blobs: %w", err)
		}
		return pd.DeliveryID, true, false, nil
	}
	if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
		if isPermanentBundleErr(err) || !isHubBundleMirror(pd.MirrorBarePath) {
			_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
			return "", false, false, fmt.Errorf("push delivery ref: %w", err)
		}
		return pd.DeliveryID, true, false, nil
	}
	if err := r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID); err != nil {
		return "", false, false, fmt.Errorf("mark delivery pushed: %w", err)
	}

	dlvPayload := map[string]any{
		"deliveryId": pd.DeliveryID,
		"baseSha":    pd.ReviewBaseSHA,
		"headSha":    pd.HeadSHA,
		"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
		"summary":    pd.Summary,
		"manifest":   pd.Manifest,
	}
	if obs := observedOriginRepoIdentity(ctx, dispatch, worktreePath); obs != "" {
		dlvPayload["observedRepoIdentity"] = obs
	}

	if termState == protocol.AttemptNeedsVerification {
		r.isolateAndCloseSession(slot, sid)
	}
	if finalPayload == nil {
		finalPayload = map[string]any{
			"state": string(termState),
		}
	}
	finalPayload["deliveryId"] = pd.DeliveryID
	if pd.TokenUsage != nil {
		finalPayload["tokenUsage"] = pd.TokenUsage
	}

	emitted, finalEmitted, err := r.outbox.EmitPendingDeliveryAtomically(
		context.Background(),
		pd.DeliveryID,
		dispatch.AttemptID,
		dispatch.LeaseToken,
		"evt_"+ulid.Make().String(),
		dlvPayload,
		true,
		"evt_"+ulid.Make().String(),
		finalPayload,
	)
	if err != nil {
		return "", false, false, fmt.Errorf("emit delivery atomically: %w", err)
	}
	if emitted {
		r.wakeOutboxPump()
	}
	deliveredFP, _ := commitTreeHash(ctx, pd.RepoRoot, pd.HeadSHA)
	att.mu.Lock()
	att.hasDelivery = true
	if deliveredFP != "" {
		att.lastDeliveredFingerprint = deliveredFP
	}
	att.mu.Unlock()
	if finalEmitted {
		r.completeInMemoryFinalize(att, termState)
	}
	return pd.DeliveryID, false, finalEmitted, nil
}

func (r *Runner) stagePackagedBlobs(blobs []gitops.PackagedBlob) ([]gitops.PackagedBlob, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	stageDir := filepath.Join(r.cfg.DataDir, "runner-staged-blobs")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return nil, err
	}
	out := make([]gitops.PackagedBlob, 0, len(blobs))
	for _, b := range blobs {
		dest := filepath.Join(stageDir, b.Item.SHA256)
		if fi, err := os.Stat(dest); err == nil && fi.Size() == b.Item.Size {
			out = append(out, gitops.PackagedBlob{Item: b.Item, LocalPath: dest})
			continue
		}
		src, err := os.Open(b.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("open attachment %s: %w", b.LocalPath, err)
		}
		tmp := dest + ".tmp-" + ulid.Make().String()
		dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = src.Close()
			return nil, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), src)
		_ = src.Close()
		closeErr := dst.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return nil, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return nil, closeErr
		}
		actual := hex.EncodeToString(h.Sum(nil))
		if actual != b.Item.SHA256 || n != b.Item.Size {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("attachment %s changed during staging", b.LocalPath)
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			return nil, err
		}
		out = append(out, gitops.PackagedBlob{Item: b.Item, LocalPath: dest})
	}
	return out, nil
}

func (r *Runner) uploadStagedBlobs(ctx context.Context, blobs []gitops.PackagedBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	hubHTTP := strings.TrimRight(strings.TrimSpace(r.currentHubHTTPURL()), "/")
	if hubHTTP == "" {
		return errors.New("runner HubHTTPURL not configured; cannot upload delivery blobs")
	}
	seen := map[string]bool{}
	for _, b := range blobs {
		if seen[b.Item.SHA256] {
			continue
		}
		seen[b.Item.SHA256] = true

		blobURL := hubHTTP + "/api/blobs/" + b.Item.SHA256
		headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, blobURL, nil)
		if err != nil {
			return err
		}
		r.setRunnerHTTPAuthHeaders(headReq)
		headResp, err := r.httpClient.Do(headReq)
		if err != nil {
			return fmt.Errorf("head blob %s: %w", b.Item.SHA256, err)
		}
		_ = headResp.Body.Close()
		if headResp.StatusCode == http.StatusOK {
			continue
		}
		if headResp.StatusCode == http.StatusBadRequest || headResp.StatusCode == http.StatusForbidden || headResp.StatusCode == http.StatusRequestEntityTooLarge || headResp.StatusCode == http.StatusConflict {
			return errBundlePermanent{
				status: headResp.StatusCode,
				msg:    fmt.Sprintf("head blob %s rejected (%d)", b.Item.SHA256, headResp.StatusCode),
			}
		}

		f, err := os.Open(b.LocalPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errBundlePermanent{
					status: http.StatusGone,
					msg:    fmt.Sprintf("staged blob missing %s: %v", b.LocalPath, err),
				}
			}
			return fmt.Errorf("open staged blob %s: %w", b.LocalPath, err)
		}
		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, blobURL, f)
		if err != nil {
			_ = f.Close()
			return err
		}
		putReq.ContentLength = b.Item.Size
		putReq.Header.Set("Content-Type", "application/octet-stream")
		r.setRunnerHTTPAuthHeaders(putReq)
		putResp, err := r.httpClient.Do(putReq)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("put blob %s: %w", b.Item.SHA256, err)
		}
		raw, _ := io.ReadAll(putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode == http.StatusBadRequest || putResp.StatusCode == http.StatusForbidden || putResp.StatusCode == http.StatusRequestEntityTooLarge || putResp.StatusCode == http.StatusConflict {
			return errBundlePermanent{
				status: putResp.StatusCode,
				msg:    fmt.Sprintf("put blob %s rejected (%d): %s", b.Item.SHA256, putResp.StatusCode, strings.TrimSpace(string(raw))),
			}
		}
		if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
			return fmt.Errorf("put blob %s failed (%d): %s", b.Item.SHA256, putResp.StatusCode, strings.TrimSpace(string(raw)))
		}
	}
	return nil
}

func (r *Runner) setRunnerHTTPAuthHeaders(req *http.Request) {
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	req.Header.Set("X-Orbit-Request", "1")
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

func (r *Runner) findAttemptForLocalDeliver(ctx context.Context, req LocalDeliverRequest) (*attemptContext, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if req.AttemptID != "" {
		if a, ok := r.attempts[req.AttemptID]; ok {
			return a, nil
		}
		return nil, fmt.Errorf("active attempt %s not found on runner", req.AttemptID)
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd != "" {
		if top, err := gitops.ResolveRepoRoot(ctx, cwd); err == nil {
			cwd = top
		}
		if real, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = real
		}
		cwd = filepath.Clean(cwd)
		for _, a := range r.attempts {
			a.mu.Lock()
			wt := a.worktreePath
			finalized := a.finalized
			a.mu.Unlock()
			if finalized || wt == "" {
				continue
			}
			if realWT, err := filepath.EvalSymlinks(wt); err == nil {
				wt = realWT
			}
			wt = filepath.Clean(wt)
			if cwd == wt || strings.HasPrefix(cwd, wt+string(filepath.Separator)) {
				return a, nil
			}
		}
	}

	if req.TaskID != "" {
		for _, a := range r.attempts {
			a.mu.Lock()
			finalized := a.finalized
			a.mu.Unlock()
			if !finalized && a.dispatch.TaskID == req.TaskID {
				return a, nil
			}
		}
	}
	return nil, errors.New("could not resolve active attempt from attemptId or cwd")
}

func (r *Runner) failPermanentPendingDelivery(ctx context.Context, pd PendingDelivery, errorCode string, cause error) {
	r.mu.Lock()
	attFail := r.attempts[pd.AttemptID]
	r.mu.Unlock()

	payload := map[string]any{
		"state":       string(protocol.AttemptFailed),
		"errorCode":   errorCode,
		"errorDetail": cause.Error(),
	}
	if attFail != nil {
		r.stopAndFinalizeAttempt(attFail, protocol.AttemptFailed, payload)
	} else {
		leaseToken := pd.LeaseToken
		if leaseToken == "" {
			leaseToken, _, _ = r.outbox.ReadUnacked(ctx, pd.AttemptID, 0, 1)
		}
		if leaseToken == "" {
			return
		}
		if pd.TokenUsage != nil {
			payload["tokenUsage"] = pd.TokenUsage
		}
		if _, err := r.enqueueOutbox(ctx, pd.AttemptID, leaseToken, protocol.OutboxFrameState, payload); err != nil {
			return
		}
	}
	_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
}

func (r *Runner) retryPendingDeliveries(ctx context.Context) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	list, err := r.outbox.ListUnemittedDeliveries(ctx)
	if err != nil {
		return
	}
	for _, pd := range list {
		// B12: Upload any staged blobs first before pushing / emitting.
		if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
			if isPermanentBundleErr(err) {
				r.failPermanentPendingDelivery(ctx, pd, "DELIVERY_BLOB_REJECTED", err)
			}
			continue
		}
		if !pd.Pushed {
			if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
				if isPermanentBundleErr(err) {
					// Surface permanent size/conflict failure instead of retrying forever (#8)
					r.failPermanentPendingDelivery(ctx, pd, "DELIVERY_BUNDLE_REJECTED", err)
				}
				continue
			}
			_ = r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID)
			pd.Pushed = true
		}

		r.mu.Lock()
		att := r.attempts[pd.AttemptID]
		r.mu.Unlock()

		leaseToken := pd.LeaseToken
		if leaseToken == "" && att != nil {
			leaseToken = att.dispatch.LeaseToken
		}
		if leaseToken == "" {
			leaseToken, _, _ = r.outbox.ReadUnacked(ctx, pd.AttemptID, 0, 1)
		}
		if leaseToken == "" {
			continue
		}

		dlvPayload := map[string]any{
			"deliveryId": pd.DeliveryID,
			"baseSha":    pd.ReviewBaseSHA,
			"headSha":    pd.HeadSHA,
			"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
			"summary":    pd.Summary,
			"manifest":   pd.Manifest,
		}

		emitFinal := false
		termState := pd.TerminalState
		if termState == "" {
			termState = protocol.AttemptSucceeded
		}
		var finalPayload map[string]any
		if pd.IsFinal {
			if att == nil {
				emitFinal = true
				finalPayload = map[string]any{
					"state":            string(termState),
					"completionSource": string(protocol.CompletionExplicitDeliver),
					"deliveryId":       pd.DeliveryID,
				}
				if termState == protocol.AttemptNeedsVerification {
					finalPayload["completionSource"] = string(protocol.CompletionPromptEndTurn)
					finalPayload["sessionLocked"] = true
					errCode := pd.TerminalErrorCode
					if errCode == "" {
						errCode = "UNRESOLVED_TOOL_FAILURE"
					}
					errDetail := pd.TerminalErrorDetail
					if errDetail == "" {
						errDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
					}
					finalPayload["errorCode"] = errCode
					finalPayload["errorDetail"] = errDetail
				}
			} else {
				snap := r.snapshotHubClockSync()
				nowCheck := time.Now()
				att.mu.Lock()
				noInFlightPrompt := att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0
				leaseLost := att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck)
				canClaimFinal := noInFlightPrompt && !att.cancelRequested && !att.finalized && !att.finalizing && !leaseLost
				if canClaimFinal {
					att.finalizing = true
				}
				sid := att.providerSessionID
				slot := att.slot
				att.mu.Unlock()
				if canClaimFinal {
					emitFinal = true
					sessionLocked := false
					if termState == protocol.AttemptNeedsVerification || att.tracker.ActiveWorkerCount() > 0 {
						r.isolateAndCloseSessionIfOwnedByAttempt(pd.AttemptID, slot, sid)
						sessionLocked = true
					}
					_, _, rejCount, nonZeroCount := att.tracker.Stats()
					unresRej, unresNonZero := att.tracker.UnresolvedCounts()
					compSrc := protocol.CompletionPromptEndTurn
					att.mu.Lock()
					if att.finalRequested {
						compSrc = protocol.CompletionExplicitDeliver
					}
					att.mu.Unlock()
					finalPayload = map[string]any{
						"state":                       string(termState),
						"stopReason":                  string(acp.StopReasonEndTurn),
						"completionSource":            string(compSrc),
						"deliveryId":                  pd.DeliveryID,
						"sessionLocked":               sessionLocked,
						"rejectedToolCount":           rejCount,
						"nonZeroExitCount":            nonZeroCount,
						"unresolvedRejectedToolCount": unresRej,
						"unresolvedNonZeroExitCount":  unresNonZero,
					}
					if termState == protocol.AttemptNeedsVerification {
						errCode := pd.TerminalErrorCode
						if errCode == "" {
							errCode = "UNRESOLVED_TOOL_FAILURE"
						}
						errDetail := pd.TerminalErrorDetail
						if errDetail == "" {
							errDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
						}
						finalPayload["errorCode"] = errCode
						finalPayload["errorDetail"] = errDetail
					}
				}
			}
		}

		if emitFinal {
			usage := pd.TokenUsage
			if att != nil {
				usage = att.cloneTokenUsage()
			}
			if usage != nil {
				finalPayload["tokenUsage"] = usage
			}
		}
		emitted, finalEmitted, err := r.outbox.EmitPendingDeliveryAtomically(
			context.Background(),
			pd.DeliveryID,
			pd.AttemptID,
			leaseToken,
			"evt_"+ulid.Make().String(),
			dlvPayload,
			emitFinal,
			"evt_"+ulid.Make().String(),
			finalPayload,
		)
		if err != nil {
			if att != nil && emitFinal {
				att.mu.Lock()
				att.finalizing = false
				att.mu.Unlock()
			}
			continue
		}
		if emitFinal && !finalEmitted && att != nil {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
		}
		if emitted {
			r.wakeOutboxPump()
		}
		if att != nil {
			if finalEmitted {
				r.completeInMemoryFinalize(att, termState)
			} else if emitFinal && emitted {
				dlvNonFinal := pd
				dlvNonFinal.IsFinal = false
				r.finishPublishedDelivery(ctx, att, dlvNonFinal)
			} else {
				r.finishPublishedDelivery(ctx, att, pd)
			}
		}
	}
}

func (r *Runner) deliveryRetryLoop() {
	defer r.wg.Done()
	deliveryRetryTicker := time.NewTicker(r.cfg.DeliveryRetryInterval)
	defer deliveryRetryTicker.Stop()
	runPass := func() {
		r.retryPendingDeliveries(r.runCtx)
		r.wakeBusSpoolDrain()
		r.wakeOutboxPump()
	}
	for {
		select {
		case <-r.runCtx.Done():
			return
		case <-r.deliveryRetryWakeCh:
			runPass()
		case <-deliveryRetryTicker.C:
			runPass()
		}
	}
}
