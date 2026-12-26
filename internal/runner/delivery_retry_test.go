package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// B3: Short disconnect during which attempt finishes locally in Outbox
// ============================================================================
func TestShortDisconnectLocalFinalizeDrainsFormally(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	enteredPrompt := make(chan struct{}, 1)
	releasePrompt := make(chan struct{})
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		enteredPrompt <- struct{}{}
		<-releasePrompt
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
		c.ReconnectInitialDelay = 300 * time.Millisecond
		c.ReconnectMaxDelay = 300 * time.Millisecond
	})

	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "offline finish"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	<-enteredPrompt

	eventually(t, 2*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptRunning && rec.WorktreePath != ""
	}, "attempt did not reach running")
	rec, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)

	// Drop WS right now, wait for Hub to observe disconnect
	r.SimulateAbruptDisconnect()
	eventually(t, 2*time.Second, func() bool {
		return !env.srv.RunnerGateway().IsConnected("hub-node")
	}, "hub did not see disconnect")

	// While DISCONNECTED, deliver --final and let Prompt() return so attempt finalizes locally into SQLite Outbox!
	_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// offline completed\nfunc main() {}\n"), 0o644)
	dlv, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
		AttemptID: cr.Attempt.AttemptID, Summary: "Finished during short disconnect", Final: true,
	})
	if err != nil {
		t.Fatalf("offline HandleLocalDeliver failed: %v", err)
	}
	close(releasePrompt)

	// Runner automatically reconnects -> runner.hello reports PendingFinal=true -> Hub MUST drain formally!
	eventually(t, 5*time.Second, func() bool {
		attNow, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && attNow.State == protocol.AttemptSucceeded
	}, "attempt finalized during short disconnect did not drain to succeeded (likely misclassified as expired)")

	taskNow, _ := env.st.GetTask(context.Background(), cr.Task.TaskID)
	if taskNow.LatestDeliveryID != dlv.DeliveryID {
		t.Fatalf("expected formal latestDeliveryId=%s, got %q", dlv.DeliveryID, taskNow.LatestDeliveryID)
	}
	dlvRec, _, _, _, err := env.st.GetDeliveryDetail(context.Background(), dlv.DeliveryID)
	if err != nil || dlvRec.LateArrival {
		t.Fatalf("expected formal delivery (lateArrival=false), got %+v err=%v", dlvRec, err)
	}
}

// ============================================================================
// B12 & B13: Attachment blob upload + Push failure retry / --resume atomic emit
// ============================================================================
func TestAttachBlobUploadAndResumeRetry(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		case <-ctx.Done():
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}
	}

	r := env.startRunner("hub-node", "", "", drv, nil)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "attach + resume"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	<-entered

	eventually(t, 2*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.WorktreePath != ""
	}, "worktree path not set")
	rec, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)

	// Create external binary attachment outside worktree
	extFile := filepath.Join(t.TempDir(), "trace.bin")
	_ = os.WriteFile(extFile, []byte{0x00, 0x01, 0x02, 0x03, 0xff}, 0o644)
	_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// with attach\nfunc main() {}\n"), 0o644)

	// Temporarily replace bare mirror path with a blocking file to simulate push failure on first `orbit deliver --final`!
	proj, _ := env.st.GetProject(context.Background(), "demo-app")
	movedMirror := proj.MirrorBarePath + ".bak"
	if err := os.Rename(proj.MirrorBarePath, movedMirror); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proj.MirrorBarePath, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(movedMirror); err == nil {
			_ = os.Remove(proj.MirrorBarePath)
			_ = os.Rename(movedMirror, proj.MirrorBarePath)
		}
	})

	failResp, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
		AttemptID:   cr.Attempt.AttemptID,
		Summary:     "Delivery with blob",
		Attachments: []gitops.AttachmentInput{{TargetPath: "artifacts/trace.bin", LocalPath: extFile}},
		Final:       true,
	})
	if err == nil || failResp.DeliveryID == "" || failResp.HeadSHA == "" {
		t.Fatalf("expected push failure returning staged deliveryId+headSha, resp=%+v err=%v", failResp, err)
	}

	// Restore mirror -> retry with `--resume --delivery-id` MUST reuse EXACT deliveryId & headSha + upload blob!
	if err := os.Remove(proj.MirrorBarePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(movedMirror, proj.MirrorBarePath); err != nil {
		t.Fatal(err)
	}
	okResp, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
		AttemptID:  cr.Attempt.AttemptID,
		DeliveryID: failResp.DeliveryID,
		Resume:     true,
		Final:      true,
	})
	if err != nil {
		t.Fatalf("resume HandleLocalDeliver failed: %v", err)
	}
	if okResp.DeliveryID != failResp.DeliveryID || okResp.HeadSHA != failResp.HeadSHA {
		t.Fatalf("resume generated new delivery/SHA! want (%s, %s), got (%s, %s)",
			failResp.DeliveryID, failResp.HeadSHA, okResp.DeliveryID, okResp.HeadSHA)
	}
	close(release)

	eventually(t, 3*time.Second, func() bool {
		attNow, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && attNow.State == protocol.AttemptSucceeded
	}, "attempt did not succeed after resumed delivery")

	// Verify Hub persisted delivery with verified blob manifest!
	dlv, _, _, _, err := env.st.GetDeliveryDetail(context.Background(), okResp.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	if len(dlv.Manifest.Blobs) != 1 || dlv.Manifest.Blobs[0].Path != "artifacts/trace.bin" || dlv.Manifest.Blobs[0].Size != 5 {
		t.Fatalf("expected verified blob manifest on Hub delivery, got %+v", dlv.Manifest.Blobs)
	}
}

func TestFailedFinalPushFollowedByEndTurnSucceedsOnBackgroundRetry(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	var runRef *runner.Runner
	attReady := make(chan string, 1)
	pushErrCh := make(chan error, 1)

	proj, _ := env.st.GetProject(context.Background(), "demo-app")
	movedMirror := proj.MirrorBarePath + ".b13bak"
	if err := os.Rename(proj.MirrorBarePath, movedMirror); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proj.MirrorBarePath, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(movedMirror); err == nil {
			_ = os.Remove(proj.MirrorBarePath)
			_ = os.Rename(movedMirror, proj.MirrorBarePath)
		}
	})

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		var id string
		select {
		case id = <-attReady:
		case <-ctx.Done():
			pushErrCh <- ctx.Err()
			return acp.PromptResponse{}, ctx.Err()
		}
		var worktreePath string
		deadline := time.Now().Add(10 * time.Second)
		for {
			r, err := env.st.GetAttemptRecord(ctx, id)
			if err == nil && r.WorktreePath != "" {
				worktreePath = r.WorktreePath
				break
			}
			if time.Now().After(deadline) {
				pushErrCh <- context.DeadlineExceeded
				return acp.PromptResponse{}, context.DeadlineExceeded
			}
			select {
			case <-ctx.Done():
				pushErrCh <- ctx.Err()
				return acp.PromptResponse{}, ctx.Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
		_ = os.WriteFile(filepath.Join(worktreePath, "app.go"), []byte("package main\n// b13 bg retry\nfunc main() {}\n"), 0o644)
		// Mirror is currently blocked -> push fails, saved locally as IsFinal=true, Emitted=false!
		_, err := runRef.HandleLocalDeliver(ctx, runner.LocalDeliverRequest{
			AttemptID: id, Summary: "b13 retry delivery", Final: true,
		})
		if err == nil {
			t.Errorf("expected push failure while mirror blocked")
		}
		pushErrCh <- nil
		// Agent IMMEDIATELY returns end_turn BEFORE mirror recovers!
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	runRef = env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
		c.DeliveryRetryInterval = 80 * time.Millisecond
	})
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "b13 end_turn before recovery"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	attReady <- cr.Attempt.AttemptID

	select {
	case perr := <-pushErrCh:
		if perr != nil {
			t.Fatalf("OnPrompt worktree wait failed: %v", perr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for blocked push failure")
	}
	// Give executeAttempt a moment after end_turn — it MUST NOT fail with NO_VERIFIED_DELIVERY!
	time.Sleep(150 * time.Millisecond)
	attMid, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
	if attMid.State == protocol.AttemptFailed {
		t.Fatalf("attempt prematurely failed before pending final delivery retry: %+v", attMid)
	}

	// Restore mirror -> background delivery retry MUST push, emit delivery, and succeed formally!
	if err := os.Remove(proj.MirrorBarePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(movedMirror, proj.MirrorBarePath); err != nil {
		t.Fatal(err)
	}
	eventually(t, 4*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded && rec.OutputDeliveryID != ""
	}, "attempt did not succeed via background retry after mirror recovered")
}
