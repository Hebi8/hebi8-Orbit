package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// S10: Dual-round combined Diff + Ryugi annotation dispatch -> v2 addressed, v1 preserved
// ============================================================================
func TestDualRoundCombinedDiffAndRyugiAnnotations(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	var runPtr atomic.Pointer[runner.Runner]
	attIDCh := make(chan string, 2)
	var round2Prompt atomic.Value
	var roundNum atomic.Int32

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		n := roundNum.Add(1)
		var aid string
		select {
		case aid = <-attIDCh:
		case <-ctx.Done():
			return acp.PromptResponse{}, ctx.Err()
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for attempt ID in round %d OnPrompt", n)
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		var worktree string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if rec, err := env.st.GetAttemptRecord(context.Background(), aid); err == nil && rec.WorktreePath != "" && runPtr.Load() != nil {
				worktree = rec.WorktreePath
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if worktree == "" {
			t.Errorf("attempt worktree not ready for %s in round %d", aid, n)
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		if n == 1 {
			_ = os.WriteFile(filepath.Join(worktree, "app.go"), []byte("package main\n\nfunc Greet() string { return \"v1\" }\n"), 0o644)
			_ = os.MkdirAll(filepath.Join(worktree, "docs"), 0o755)
			_ = os.WriteFile(filepath.Join(worktree, "docs", "spec.ryugi.md"), []byte("# Spec v1\n"), 0o644)
			_, err := runPtr.Load().HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
				AttemptID: aid, Summary: "Round 1 delivery", Final: true,
			})
			if err != nil {
				t.Errorf("round 1 deliver failed: %v", err)
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		round2Prompt.Store(promptText)
		_ = os.WriteFile(filepath.Join(worktree, "app.go"), []byte("package main\n\nfunc Greet() string { return \"v2-fixed\" }\n"), 0o644)
		_ = os.WriteFile(filepath.Join(worktree, "docs", "spec.ryugi.md"), []byte("# Spec v2 updated\n"), 0o644)
		_, err := runPtr.Load().HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: aid, Summary: "Round 2 fixes Diff + Ryugi", Final: true,
		})
		if err != nil {
			t.Errorf("round 2 deliver failed: %v", err)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	runPtr.Store(env.startRunner("hub-node", "", "", drv, nil))

	// Round 1
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "Build v1"}, nil)
	var c1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c1)
	tid := c1.Task.TaskID
	attIDCh <- c1.Attempt.AttemptID

	eventually(t, 10*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c1.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded && rec.OutputDeliveryID != ""
	}, "round 1 did not succeed with delivery")
	att1Rec, _ := env.st.GetAttemptRecord(context.Background(), c1.Attempt.AttemptID)
	dlv1ID := att1Rec.OutputDeliveryID

	// Create BOTH a Diff annotation AND a Ryugi annotation anchored on dlv1!
	respD, rawD := env.apiReq(http.MethodPost, "/api/deliveries/"+dlv1ID+"/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "app.go", StartLine: 3, EndLine: 3},
		Body:   "Return v2-fixed instead of v1",
	}, nil)
	if respD.StatusCode != http.StatusCreated {
		t.Fatalf("create diff ann failed: %s", string(rawD))
	}
	var annDiff protocol.CreateAnnotationResponse
	_ = json.Unmarshal(rawD, &annDiff)

	respR, rawR := env.apiReq(http.MethodPost, "/api/deliveries/"+dlv1ID+"/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceRyugi,
		Anchor: protocol.AnnotationAnchor{Artifact: "docs/spec.ryugi.md", Section: "Intro"},
		Body:   "Update spec heading to v2",
	}, nil)
	if respR.StatusCode != http.StatusCreated {
		t.Fatalf("create ryugi ann failed: %s", string(rawR))
	}
	var annRyugi protocol.CreateAnnotationResponse
	_ = json.Unmarshal(rawR, &annRyugi)

	// Dispatch BOTH Diff + Ryugi annotations in ONE batch -> starts Round 2!
	respDisp, rawDisp := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{annDiff.Annotation.AnnotationID, annRyugi.Annotation.AnnotationID},
		Mode:          protocol.FollowupModeQueue,
	}, nil)
	if respDisp.StatusCode != http.StatusOK {
		t.Fatalf("combined dispatch-annotations failed (%d): %s", respDisp.StatusCode, string(rawDisp))
	}
	var disp protocol.DispatchAnnotationsResponse
	_ = json.Unmarshal(rawDisp, &disp)
	if disp.QueuedCount != 2 || disp.Attempt == nil {
		t.Fatalf("expected 2 annotations dispatched into Round 2 attempt, got %+v", disp)
	}
	attIDCh <- disp.Attempt.AttemptID

	eventually(t, 4*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), disp.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded && rec.OutputDeliveryID != ""
	}, "round 2 did not succeed with delivery")
	att2Rec, _ := env.st.GetAttemptRecord(context.Background(), disp.Attempt.AttemptID)
	dlv2ID := att2Rec.OutputDeliveryID

	// Verify Round 2 prompt combined BOTH Diff and Ryugi feedback
	p2, _ := round2Prompt.Load().(string)
	if !strings.Contains(p2, "Return v2-fixed") || !strings.Contains(p2, "Update spec heading") {
		t.Fatalf("round 2 prompt missing combined Diff+Ryugi annotations: %q", p2)
	}

	// Verify BOTH annotations on v1 are now addressed with resolutionDeliveryId == dlv2ID!
	tl, _ := env.st.GetTaskTimeline(context.Background(), tid, 0, false)
	if len(tl.Annotations) != 2 {
		t.Fatalf("expected 2 annotations on timeline, got %+v", tl.Annotations)
	}
	for _, a := range tl.Annotations {
		if a.Status != protocol.AnnotationAddressed || a.ResolutionDeliveryID != dlv2ID {
			t.Fatalf("annotation %s not addressed by dlv2 %s: %+v", a.AnnotationID, dlv2ID, a)
		}
	}

	// Verify v1 frozen delivery & diff remain intact and reopenable!
	respV1, rawV1 := env.apiReq(http.MethodGet, "/api/deliveries/"+dlv1ID+"/diff", nil, nil)
	if respV1.StatusCode != http.StatusOK || !strings.Contains(string(rawV1), `return \"v1\"`) {
		t.Fatalf("v1 delivery diff not preserved/reopenable (%d): %s", respV1.StatusCode, string(rawV1))
	}
}
