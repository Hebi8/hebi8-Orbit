package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestForkNewSessionInheritsLocationIsolationAndRefsAndInPlaceRemoteNo426(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Create a reference conversation
	refResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Ref Discussion",
		Goal:  "Important design decision ABC-999",
	}, devHdrs)
	var refCreated protocol.CreateTaskResponse
	_ = json.NewDecoder(refResp.Body).Decode(&refCreated)
	refResp.Body.Close()

	// Create a dynamic project and an in-place task
	proj, _, err := st.CreateDynamicProject(ctx, "proj_fork", protocol.ProjectConfig{
		DisplayName:       "Fork Proj",
		RepoIdentity:      "github.com/example/fork",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}, dataDir+"/git/proj_fork.git", "tester")
	if err != nil {
		t.Fatal(err)
	}
	useWTFalse := false
	parentResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_fork/tasks", protocol.CreateTaskRequest{
		Title:       "Parent Task",
		Goal:        "Initial parent goal",
		MachineID:   "primary-box",
		PartID:      proj.Parts[0].PartID,
		LocationID:  proj.Parts[0].Locations[0].LocationID,
		UseWorktree: &useWTFalse,
	}, devHdrs)
	var parentCreated protocol.CreateTaskResponse
	_ = json.NewDecoder(parentResp.Body).Decode(&parentCreated)
	parentResp.Body.Close()
	if parentResp.StatusCode != http.StatusCreated {
		t.Fatalf("create parent status=%d", parentResp.StatusCode)
	}

	// Fork while active attempt is running, passing ReferencedTaskIDs
	forkResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+parentCreated.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:           "Explore alternate approach",
		Mode:              protocol.FollowupModeForkNewSession,
		ReferencedTaskIDs: []string{refCreated.Task.TaskID},
	}, devHdrs)
	var forked protocol.FollowupTaskResponse
	_ = json.NewDecoder(forkResp.Body).Decode(&forked)
	forkResp.Body.Close()
	if forkResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for fork_new_session, got %d", forkResp.StatusCode)
	}
	if forked.Attempt == nil {
		t.Fatalf("expected forked attempt created")
	}
	if forked.Attempt.PartID != proj.Parts[0].PartID || forked.Attempt.LocationID != proj.Parts[0].Locations[0].LocationID {
		t.Fatalf("forked attempt lost part/location: got part=%q loc=%q", forked.Attempt.PartID, forked.Attempt.LocationID)
	}
	if forked.Attempt.Isolation != protocol.IsolationInPlace {
		t.Fatalf("forked attempt lost isolation: got %q want in_place", forked.Attempt.Isolation)
	}
	if len(forked.Attempt.RefTasks) != 1 || forked.Attempt.RefTasks[0].TaskID != refCreated.Task.TaskID {
		t.Fatalf("forked attempt lost refTasks: got %+v", forked.Attempt.RefTasks)
	}
}

func TestFollowupCapabilitySwitchPropagatesPartLocationIsolation(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Create project with primary-box (in_place) and remote-mac (worktree) on two distinct parts
	proj, _, err := st.CreateDynamicProject(ctx, "proj_cap_switch", protocol.ProjectConfig{
		DisplayName:       "Cap Switch",
		RepoIdentity:      "github.com/example/cap-switch",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}, dataDir+"/git/proj_cap_switch.git", "tester")
	if err != nil {
		t.Fatal(err)
	}
	part1 := proj.Parts[0]
	loc1 := part1.Locations[0]
	// Set primary-box location to in_place
	isoInPlace := protocol.IsolationInPlace
	if _, _, err := st.UpdateProjectLocation(ctx, "proj_cap_switch", part1.PartID, loc1.LocationID, protocol.UpdateProjectLocationRequest{
		Isolation: &isoInPlace,
	}, "tester"); err != nil {
		t.Fatal(err)
	}
	// Create a second part on remote-mac with worktree isolation
	proj2, part2, _, err := st.CreateProjectPart(ctx, "proj_cap_switch", "macos-ios", protocol.ProjectPartGit, "", "", "", nil, "tester")
	if err != nil {
		t.Fatal(err)
	}
	_ = proj2
	_, loc2, _, err := st.CreateProjectLocation(ctx, "proj_cap_switch", part2.PartID, protocol.CreateProjectLocationRequest{
		MachineID: "remote-mac",
		AbsPath:   "/Users/dev/cap-switch",
		Isolation: protocol.IsolationWorktree,
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "", "tester")
	if err != nil {
		t.Fatal(err)
	}

	// Start Task 1 on primary-box (active attempt stays leased/busy)
	tResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_cap_switch/tasks", protocol.CreateTaskRequest{
		Goal:       "initial work on linux",
		MachineID:  "primary-box",
		PartID:     part1.PartID,
		LocationID: loc1.LocationID,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(tResp.Body).Decode(&created)
	tResp.Body.Close()
	if tResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status=%d", tResp.StatusCode)
	}

	// 1. Queued follow-up switching capability to macos-env (remote-mac)
	qResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:            "run macOS check",
		Mode:               protocol.FollowupModeQueue,
		RequiredCapability: "macos-env",
	}, devHdrs)
	var qOut protocol.FollowupTaskResponse
	_ = json.NewDecoder(qResp.Body).Decode(&qOut)
	qResp.Body.Close()
	if qResp.StatusCode != http.StatusAccepted || qOut.PendingInput == nil {
		t.Fatalf("expected 202 queued followup, got status=%d resp=%+v", qResp.StatusCode, qOut)
	}

	// Mark attempt 1 succeeded and consume queued input -> MUST inherit remote-mac's part2/loc2/worktree!
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	_, att2, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:    created.Task.TaskID,
		MachineID: "primary-box",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil || att2 == nil {
		t.Fatalf("ConsumeNextPendingInput failed: att=%v err=%v", att2, err)
	}
	if att2.MachineID != "remote-mac" || att2.PartID != part2.PartID || att2.LocationID != loc2.LocationID || att2.Isolation != protocol.IsolationWorktree {
		t.Fatalf("queued capability switch lost route: machine=%q part=%q loc=%q iso=%q (want remote-mac/%s/%s/worktree)",
			att2.MachineID, att2.PartID, att2.LocationID, att2.Isolation, part2.PartID, loc2.LocationID)
	}

	// 2. Idle follow-up switching capability back to primary-dev (primary-box)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000001000 WHERE attempt_id = ?`, att2.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	immResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:            "back to linux",
		Mode:               protocol.FollowupModeQueue,
		RequiredCapability: "primary-dev",
	}, devHdrs)
	var immOut protocol.FollowupTaskResponse
	_ = json.NewDecoder(immResp.Body).Decode(&immOut)
	immResp.Body.Close()
	if immResp.StatusCode != http.StatusCreated || immOut.Attempt == nil {
		t.Fatalf("expected 201 idle followup, got status=%d resp=%+v", immResp.StatusCode, immOut)
	}
	if immOut.Attempt.MachineID != "primary-box" || immOut.Attempt.PartID != part1.PartID || immOut.Attempt.LocationID != loc1.LocationID || immOut.Attempt.Isolation != protocol.IsolationInPlace {
		t.Fatalf("idle capability switch lost route: machine=%q part=%q loc=%q iso=%q (want primary-box/%s/%s/in_place)",
			immOut.Attempt.MachineID, immOut.Attempt.PartID, immOut.Attempt.LocationID, immOut.Attempt.Isolation, part1.PartID, loc1.LocationID)
	}
}

func TestCapabilitySwitchWithExplicitRepoPathDoesNotBorrowUnrelatedLocation(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Project with primary-box worktree location, AND an unrelated plain-folder (in_place) location on remote-mac,
	// while its `macos-env` anchor points to a DIFFERENT RepoPath `/Users/dev/real-git-repo`!
	proj, _, err := st.CreateDynamicProject(ctx, "proj_no_borrow", protocol.ProjectConfig{
		DisplayName:       "No Borrow Proj",
		RepoIdentity:      "github.com/example/no-borrow",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}, dataDir+"/git/proj_no_borrow.git", "tester")
	if err != nil {
		t.Fatal(err)
	}
	// Add an unrelated plain folder part on remote-mac (which forces in_place!)
	_, folderPart, _, err := st.CreateProjectPart(ctx, "proj_no_borrow", "docs-folder", protocol.ProjectPartFolder, "", "", "", nil, "tester")
	if err != nil {
		t.Fatal(err)
	}
	_, folderLoc, _, err := st.CreateProjectLocation(ctx, "proj_no_borrow", folderPart.PartID, protocol.CreateProjectLocationRequest{
		MachineID: "remote-mac",
		AbsPath:   "/Users/dev/unrelated-docs",
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: false}, "", "tester")
	if err != nil {
		t.Fatal(err)
	}
	// Inject a macos-env anchor in projects.config_json pointing to `/Users/dev/real-git-repo` (not bound in project_locations)
	var rawCfg string
	if err := st.WriteDB().QueryRowContext(ctx, `SELECT config_json FROM projects WHERE project_id = 'proj_no_borrow'`).Scan(&rawCfg); err != nil {
		t.Fatal(err)
	}
	var cfg protocol.ProjectConfig
	_ = json.Unmarshal([]byte(rawCfg), &cfg)
	cfg.Anchors["macos-env"] = protocol.ProjectAnchorConfig{
		Machine:  "remote-mac",
		RepoPath: "/Users/dev/real-git-repo",
	}
	newCfgBytes, _ := json.Marshal(cfg)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE projects SET config_json = ? WHERE project_id = 'proj_no_borrow'`, string(newCfgBytes)); err != nil {
		t.Fatal(err)
	}

	// Create task on primary-box, complete it, then follow-up with requiredCapability="macos-env"
	r1 := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_no_borrow/tasks", protocol.CreateTaskRequest{
		Goal:       "initial on linux",
		MachineID:  "primary-box",
		PartID:     proj.Parts[0].PartID,
		LocationID: proj.Parts[0].Locations[0].LocationID,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(r1.Body).Decode(&created)
	r1.Body.Close()
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID)

	fResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:            "switch to macos-env",
		Mode:               protocol.FollowupModeQueue,
		RequiredCapability: "macos-env",
	}, devHdrs)
	var fOut protocol.FollowupTaskResponse
	_ = json.NewDecoder(fResp.Body).Decode(&fOut)
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusCreated || fOut.Attempt == nil {
		t.Fatalf("followup status=%d resp=%+v", fResp.StatusCode, fOut)
	}
	if fOut.Attempt.LocationID == folderLoc.LocationID || fOut.Attempt.LocationID != "" {
		t.Fatalf("MUST NOT borrow unrelated location %s, got locationId=%q", folderLoc.LocationID, fOut.Attempt.LocationID)
	}
	if fOut.Attempt.Isolation != protocol.IsolationWorktree {
		t.Fatalf("expected project Git isolation worktree (NOT unrelated folder in_place), got %q", fOut.Attempt.Isolation)
	}
}

func TestGetQueueInputByIDReturnsDispatchedAttemptID(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	cResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_pa/tasks", protocol.CreateTaskRequest{
		Goal: "initial pa turn",
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	cResp.Body.Close()

	// Queue a follow-up while attempt 1 is active
	qResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "queued pa msg",
		Mode:    protocol.FollowupModeQueue,
	}, devHdrs)
	var qOut protocol.FollowupTaskResponse
	_ = json.NewDecoder(qResp.Body).Decode(&qOut)
	qResp.Body.Close()
	if qResp.StatusCode != http.StatusAccepted || qOut.PendingInput == nil {
		t.Fatalf("expected queued input, got status=%d", qResp.StatusCode)
	}
	inputID := qOut.PendingInput.InputID

	// GET /api/tasks/{taskId}/queue/{inputId} returns state=queued
	g1 := doOnbJSONReq(t, ts, http.MethodGet, "/api/tasks/"+created.Task.TaskID+"/queue/"+inputID, nil, devHdrs)
	var pi1 protocol.PendingInput
	_ = json.NewDecoder(g1.Body).Decode(&pi1)
	g1.Body.Close()
	if g1.StatusCode != http.StatusOK || pi1.State != protocol.PendingInputQueued || pi1.DispatchedAttemptID != "" {
		t.Fatalf("unexpected queued get: status=%d pi=%+v", g1.StatusCode, pi1)
	}

	// Finish attempt 1 and consume pending input
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID)
	_, att2, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:    created.Task.TaskID,
		MachineID: "primary-box",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil || att2 == nil {
		t.Fatalf("consume failed: %v", err)
	}

	// GET /api/tasks/{taskId}/queue/{inputId} now returns state=dispatched and exact dispatchedAttemptId!
	g2 := doOnbJSONReq(t, ts, http.MethodGet, "/api/tasks/"+created.Task.TaskID+"/queue/"+inputID, nil, devHdrs)
	var pi2 protocol.PendingInput
	_ = json.NewDecoder(g2.Body).Decode(&pi2)
	g2.Body.Close()
	if g2.StatusCode != http.StatusOK || pi2.State != protocol.PendingInputDispatched || pi2.DispatchedAttemptID != att2.AttemptID {
		t.Fatalf("expected dispatched with attemptId=%s, got status=%d pi=%+v", att2.AttemptID, g2.StatusCode, pi2)
	}

	// Unknown inputId returns 404
	g404 := doOnbJSONReq(t, ts, http.MethodGet, "/api/tasks/"+created.Task.TaskID+"/queue/inp_nonexistent", nil, devHdrs)
	g404.Body.Close()
	if g404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown inputId, got %d", g404.StatusCode)
	}
}

func TestSameMachineCapabilitySwitchDoesNotInheritFolderPartID(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Pair a real runner on same-box so we can inspect BOTH AttemptView AND dispatched AttemptDispatchFrame!
	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "same-box")
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.CloseNow()
	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_same_box",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
		Capabilities:     []string{protocol.RunnerCapBundleV1},
	})
	_ = rc.Write(dialCtx, websocket.MessageText, helloBytes)
	_, _, _ = rc.Read(dialCtx) // hub.welcome

	// Project has:
	// - part 1 (git, worktree) on primary-box
	// - part 2 (plain folder, in_place) bound on same-box at /srv/same-box/notes
	// - anchor `alt-git` ALSO on same-box pointing to /srv/same-box/real-git-repo (NOT bound in project_locations)
	if _, _, err := st.CreateDynamicProject(ctx, "proj_same_mach", protocol.ProjectConfig{
		DisplayName:       "Same Machine Switch",
		RepoIdentity:      "github.com/example/same-mach",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}, dataDir+"/git/proj_same_mach.git", "tester"); err != nil {
		t.Fatal(err)
	}
	_, folderPart, _, err := st.CreateProjectPart(ctx, "proj_same_mach", "same-box-notes", protocol.ProjectPartFolder, "", "", "", nil, "tester")
	if err != nil {
		t.Fatal(err)
	}
	_, folderLoc, _, err := st.CreateProjectLocation(ctx, "proj_same_mach", folderPart.PartID, protocol.CreateProjectLocationRequest{
		MachineID: machID,
		AbsPath:   "/srv/same-box/notes",
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: false}, "", "tester")
	if err != nil {
		t.Fatal(err)
	}

	var rawCfg string
	if err := st.WriteDB().QueryRowContext(ctx, `SELECT config_json FROM projects WHERE project_id = 'proj_same_mach'`).Scan(&rawCfg); err != nil {
		t.Fatal(err)
	}
	var cfg protocol.ProjectConfig
	_ = json.Unmarshal([]byte(rawCfg), &cfg)
	cfg.Anchors["alt-git"] = protocol.ProjectAnchorConfig{
		Machine:  machID,
		RepoPath: "/srv/same-box/real-git-repo",
	}
	newCfgBytes, _ := json.Marshal(cfg)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE projects SET config_json = ? WHERE project_id = 'proj_same_mach'`, string(newCfgBytes)); err != nil {
		t.Fatal(err)
	}

	// Turn 1: starts on same-box's plain-folder part (in_place)
	r1 := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_same_mach/tasks", protocol.CreateTaskRequest{
		Goal:       "turn 1 in folder",
		MachineID:  machID,
		PartID:     folderPart.PartID,
		LocationID: folderLoc.LocationID,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(r1.Body).Decode(&created)
	r1.Body.Close()
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("create turn 1 status=%d", r1.StatusCode)
	}
	_, _, _ = rc.Read(dialCtx) // drain turn 1 dispatch

	// Complete turn 1, then follow up switching capability to `alt-git` on the SAME machine!
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID)

	fResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:            "turn 2 on alt-git",
		Mode:               protocol.FollowupModeQueue,
		RequiredCapability: "alt-git",
	}, devHdrs)
	var fOut protocol.FollowupTaskResponse
	_ = json.NewDecoder(fResp.Body).Decode(&fOut)
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusCreated || fOut.Attempt == nil {
		t.Fatalf("followup status=%d resp=%+v", fResp.StatusCode, fOut)
	}
	if fOut.Attempt.PartID != "" || fOut.Attempt.LocationID != "" {
		t.Fatalf("same-machine explicit capability switch inherited stale folder part/location! part=%q loc=%q", fOut.Attempt.PartID, fOut.Attempt.LocationID)
	}
	if fOut.Attempt.Isolation != protocol.IsolationWorktree {
		t.Fatalf("expected isolation=worktree, got %q", fOut.Attempt.Isolation)
	}

	_, rawDisp, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatalf("read turn 2 dispatch: %v", err)
	}
	var disp protocol.AttemptDispatchFrame
	_ = json.Unmarshal(rawDisp, &disp)
	if disp.IsPlainFolder || disp.Isolation != protocol.IsolationWorktree {
		t.Fatalf("expected dispatched frame IsPlainFolder=false Isolation=worktree, got isPlain=%v iso=%q", disp.IsPlainFolder, disp.Isolation)
	}
}
