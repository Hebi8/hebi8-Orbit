package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestArchivedTasksServerFilterSortAndFullCounts(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSubsessionHub(t)
	ctx := context.Background()

	// Create 215 archived top-level tasks across demo-app (130) and _scratch (85), plus 5 archived child tasks
	// so we exceed the 200-row LIMIT and verify SQL-level filtering/sorting + untruncated top-level counts.
	baseTS := time.Now().UnixMilli() - 500_000
	tx, err := st.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 215; i++ {
		pid := "demo-app"
		if i > 130 {
			pid = protocol.ScratchProjectID
		}
		tid := fmt.Sprintf("tsk_arch_%03d", i)
		title := fmt.Sprintf("Archived Item %03d", i)
		if i == 1 {
			title = "AAA Needle Oldest 001"
		}
		if i == 215 {
			title = "ZZZ Newest 215"
		}
		archAt := baseTS + int64(i*1000)
		updAt := baseTS + int64((216-i)*1000) // Reverse updated_at relative to archived_at!
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks (
				task_id, project_id, title, goal,
				required_capability, required_resources, preferred_adapter,
				desired_config_json, state, created_by, version, created_at, updated_at, archived_at
			) VALUES (?, ?, ?, ?, 'primary-dev', '[]', 'agy', '{}', 'done', 'human', 1, ?, ?, ?)
		`, tid, pid, title, "goal "+tid, baseTS, updAt, archAt); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	// Also insert 5 archived child tasks (must NOT inflate top-level projectCounts or totalCount)
	for c := 1; c <= 5; c++ {
		cid := fmt.Sprintf("tsk_arch_child_%d", c)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks (
				task_id, project_id, parent_task_id, title, goal,
				required_capability, required_resources, preferred_adapter,
				desired_config_json, state, created_by, version, created_at, updated_at, archived_at
			) VALUES (?, 'demo-app', 'tsk_arch_001', ?, 'child goal', 'primary-dev', '[]', 'agy', '{}', 'done', 'human', 1, ?, ?, ?)
		`, cid, fmt.Sprintf("Archived Child %d", c), baseTS, baseTS+999999, baseTS+999999); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 1. Default archived=only&topLevelOnly=1&limit=200 returns 200 items, totalCount=215, exact projectCounts={demo-app:130, _scratch:85}
	resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=200", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET archived tasks failed (%d): %s", resp.StatusCode, string(body))
	}
	var listRes protocol.ListTasksResponse
	if err := json.Unmarshal(body, &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tasks) != 200 {
		t.Fatalf("expected 200 tasks capped by limit, got %d", len(listRes.Tasks))
	}
	if listRes.TotalCount != 215 || listRes.ProjectCounts["demo-app"] != 130 || listRes.ProjectCounts[protocol.ScratchProjectID] != 85 {
		t.Fatalf("expected untruncated top-level counts total=215 demo=130 scratch=85, got total=%d counts=%+v", listRes.TotalCount, listRes.ProjectCounts)
	}
	if listRes.Tasks[0].TaskID != "tsk_arch_215" {
		t.Fatalf("expected newest archived_at first (tsk_arch_215), got %s", listRes.Tasks[0].TaskID)
	}

	// 2. Searching for the 215th-oldest task ("Needle Oldest 001", outside top-200!) MUST find it!
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=200&q=Needle+Oldest+001", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search archived failed (%d): %s", resp.StatusCode, string(body))
	}
	listRes = protocol.ListTasksResponse{}
	_ = json.Unmarshal(body, &listRes)
	if len(listRes.Tasks) != 1 || listRes.Tasks[0].TaskID != "tsk_arch_001" {
		t.Fatalf("expected server-side search before LIMIT to find tsk_arch_001, got %+v", listRes.Tasks)
	}
	if listRes.TotalCount != 215 || listRes.ProjectCounts["demo-app"] != 130 {
		t.Fatalf("expected full projectCounts preserved during search, got total=%d counts=%+v", listRes.TotalCount, listRes.ProjectCounts)
	}

	// 3. Server-side sort=title puts "AAA Needle Oldest 001" first even though its archived_at is #215!
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=10&sort=title", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sort=title failed (%d): %s", resp.StatusCode, string(body))
	}
	listRes = protocol.ListTasksResponse{}
	_ = json.Unmarshal(body, &listRes)
	if len(listRes.Tasks) != 10 || listRes.Tasks[0].TaskID != "tsk_arch_001" {
		t.Fatalf("expected sort=title to place tsk_arch_001 first, got %+v", listRes.Tasks)
	}

	// 4. Server-side sort=updated_at puts tsk_arch_001 first (highest updated_at)
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=10&sort=updated_at", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sort=updated_at failed (%d): %s", resp.StatusCode, string(body))
	}
	listRes = protocol.ListTasksResponse{}
	_ = json.Unmarshal(body, &listRes)
	if len(listRes.Tasks) != 10 || listRes.Tasks[0].TaskID != "tsk_arch_001" {
		t.Fatalf("expected sort=updated_at to place tsk_arch_001 first, got %+v", listRes.Tasks)
	}

	// 5. Server-side projectId=_scratch returns all 85 scratch items while preserving full projectCounts
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=200&projectId=_scratch", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("projectId filter failed (%d): %s", resp.StatusCode, string(body))
	}
	listRes = protocol.ListTasksResponse{}
	_ = json.Unmarshal(body, &listRes)
	if len(listRes.Tasks) != 85 || listRes.TotalCount != 215 || listRes.ProjectCounts["demo-app"] != 130 {
		t.Fatalf("expected 85 scratch tasks + full counts, got len=%d total=%d counts=%+v", len(listRes.Tasks), listRes.TotalCount, listRes.ProjectCounts)
	}
}
