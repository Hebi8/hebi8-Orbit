package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func worktreeTurn(t *testing.T, env *testEnv, taskID, capability, message string) store.AttemptRecord {
	t.Helper()
	var att *protocol.AttemptView
	if taskID == "" {
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: message}, nil)
		var cr protocol.CreateTaskResponse
		if err := json.Unmarshal(raw, &cr); err != nil || cr.Attempt == nil {
			t.Fatalf("create task: %s", raw)
		}
		att = cr.Attempt
	} else {
		_, raw := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
			Message: message, Mode: protocol.FollowupModeQueue, RequiredCapability: capability,
		}, nil)
		var res protocol.FollowupTaskResponse
		if err := json.Unmarshal(raw, &res); err != nil || res.Attempt == nil {
			t.Fatalf("followup: %s", raw)
		}
		att = res.Attempt
	}
	var rec store.AttemptRecord
	eventually(t, 6*time.Second, func() bool {
		var err error
		rec, err = env.st.GetAttemptRecord(t.Context(), att.AttemptID)
		return err == nil && !protocol.IsActiveAttemptState(rec.State)
	}, "worktree turn did not settle")
	return rec
}

func editOnPrompt(_ context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
	d.mu.Lock()
	dir := d.sessionCWD[sid]
	d.mu.Unlock()
	var err error
	switch {
	case strings.HasSuffix(prompt, "publish"):
		err = os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("delivered"), 0o644)
	case strings.HasSuffix(prompt, "fail prompt"):
		err = errors.New("prompt rejected before output")
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
}

func TestReadOnlyFollowupKeepsSharedWorktreeAndSession(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	drv.OnPrompt = editOnPrompt
	env.startRunner("hub-node", "", "", drv, nil)
	first := worktreeTurn(t, env, "", "", "publish")
	if first.OutputDeliveryID == "" || first.ProviderSessionID == "" {
		t.Fatalf("initial delivery: %s %s", first.State, first.ErrorDetail)
	}
	draft := filepath.Join(first.WorktreePath, "draft.txt")
	if err := os.WriteFile(draft, []byte("external work"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"read dirty tree", "read local commit"} {
		if message == "read local commit" {
			deliveryGit(t, first.WorktreePath, "add", "draft.txt")
			deliveryGit(t, first.WorktreePath, "commit", "-m", "Local edit")
		}
		got := worktreeTurn(t, env, first.TaskID, "", message)
		if got.State != protocol.AttemptSucceeded || got.WorktreePath != first.WorktreePath ||
			got.ProviderSessionID != first.ProviderSessionID || got.OutputDeliveryID != "" || got.PinnedInputDelivery {
			t.Fatalf("%s: state=%s path=%q sid=%q output=%q error=%s", message, got.State, got.WorktreePath, got.ProviderSessionID, got.OutputDeliveryID, got.ErrorDetail)
		}
	}
}

type failNewSession struct {
	*FakeAcpDriver
	failAt int
	calls  int
}

func (d *failNewSession) NewSession(ctx context.Context, cwd, prompt string) (acp.NewSessionResponse, error) {
	d.mu.Lock()
	d.calls++
	fail := d.calls == d.failAt
	d.mu.Unlock()
	if fail {
		return acp.NewSessionResponse{}, errors.New("cannot start new provider")
	}
	return d.FakeAcpDriver.NewSession(ctx, cwd, prompt)
}

func TestReturningToStaleWorktreeAfterRemoteDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failInit bool
	}{{"prompt failure retains prepared directory", false}, {"session failure preserves prior binding", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestEnv(t)
			local, remote := NewFakeAcpDriver(), NewFakeAcpDriver()
			local.OnPrompt, remote.OnPrompt = editOnPrompt, editOnPrompt
			r := env.startRunner("hub-node", "", "", local, func(cfg *runner.Config) {
				if tc.failInit {
					cfg.Driver = &failNewSession{FakeAcpDriver: local, failAt: 2}
				}
			})
			env.startRunner("mac-node", "", "", remote, nil)
			first := worktreeTurn(t, env, "", "", "read")
			if err := os.WriteFile(filepath.Join(first.WorktreePath, "draft.txt"), []byte("external work"), 0o644); err != nil {
				t.Fatal(err)
			}
			published := worktreeTurn(t, env, first.TaskID, "macos-env", "publish")
			if published.MachineID != "mac-node" || published.OutputDeliveryID == "" {
				t.Fatalf("remote delivery: %s %s", published.State, published.ErrorDetail)
			}
			failed := worktreeTurn(t, env, first.TaskID, "primary-dev", "fail prompt")
			if data, err := os.ReadFile(filepath.Join(first.WorktreePath, "draft.txt")); err != nil || string(data) != "external work" {
				t.Fatalf("old worktree changed: %q, %v", data, err)
			}
			if tc.failInit {
				if failed.ErrorCode != "SESSION_PREPARE_FAILED" || failed.WorktreePath != "" ||
					failed.ProviderSessionID != first.ProviderSessionID || failed.SessionCWD != first.WorktreePath {
					t.Fatalf("failed session polluted old binding: %+v", failed)
				}
				state, sid, cwd, _ := r.SessionStateSnapshot(first.WBSessionID)
				if state != protocol.SessionLive || string(sid) != first.ProviderSessionID || cwd != first.WorktreePath || !local.IsSessionLiveInMemory(sid) {
					t.Fatalf("lost old session: %s %s %s", state, sid, cwd)
				}
				next := worktreeTurn(t, env, first.TaskID, "primary-dev", "read")
				if next.State != protocol.AttemptSucceeded || next.WorktreePath == first.WorktreePath || next.ProviderSessionID == first.ProviderSessionID || next.InputDeliveryID != published.OutputDeliveryID {
					t.Fatalf("failed to rebind after retry: %+v", next)
				}
				return
			}
			if failed.ErrorCode != "ACP_PROMPT_FAILED" || failed.PromptDispatched || failed.WorktreePath == first.WorktreePath ||
				failed.InputDeliveryID != published.OutputDeliveryID || failed.ProviderSessionID == first.ProviderSessionID {
				t.Fatalf("remote delivery did not get a fresh checkout: %+v", failed)
			}
			path := filepath.Join(failed.WorktreePath, "draft.txt")
			if data, err := os.ReadFile(path); err != nil || string(data) != "delivered" {
				t.Fatalf("new checkout: %q, %v", data, err)
			}
			if err := os.WriteFile(path, []byte("unfinished"), 0o644); err != nil {
				t.Fatal(err)
			}
			next := worktreeTurn(t, env, first.TaskID, "", "read")
			if next.State != protocol.AttemptSucceeded || next.WorktreePath != failed.WorktreePath ||
				next.ProviderSessionID != failed.ProviderSessionID || next.OutputDeliveryID != "" {
				t.Fatalf("lost prepared directory after prompt failure: %+v", next)
			}
		})
	}
}

func TestWorktreeFirstSessionFailurePreservesCheckoutForRetry(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	env.startRunner("hub-node", "", "", drv, func(cfg *runner.Config) {
		cfg.Driver = &failNewSession{FakeAcpDriver: drv, failAt: 1}
	})
	first := worktreeTurn(t, env, "", "", "read")
	if first.ErrorCode != "SESSION_PREPARE_FAILED" || first.ProviderSessionID != "" || first.WorktreePath == "" || first.SessionCWD != first.WorktreePath || first.BaseSHA == "" {
		t.Fatalf("missing prepared checkout: %+v", first)
	}
	if err := os.WriteFile(filepath.Join(first.WorktreePath, "draft.txt"), []byte("external work"), 0o644); err != nil {
		t.Fatal(err)
	}
	next := worktreeTurn(t, env, first.TaskID, "", "read")
	if next.State != protocol.AttemptSucceeded || next.WorktreePath != first.WorktreePath || next.ProviderSessionID == "" || next.OutputDeliveryID != "" {
		t.Fatalf("retry lost prepared checkout: %+v", next)
	}
}
