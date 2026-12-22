package hub

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHebi8Line_SameDayL1ThrottleAndTagClamp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ls := newHebi8LineStore(dir)
	loc := time.FixedZone("UTC+8", 8*3600)
	day1Morning := time.Date(2026, 12, 17, 10, 0, 0, 0, loc)
	day1Evening := time.Date(2026, 12, 17, 22, 30, 0, 0, loc)
	day2Morning := time.Date(2026, 12, 18, 9, 15, 0, 0, loc)

	// Write 11 L0 segments directly, including one legacy on-disk JSON file containing >6 raw tags.
	rawOversizedPath := ""
	var rawOversizedBefore []byte
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("seg_%08x", i)
		created := day1Morning.Add(time.Duration(i) * time.Minute)
		node := protocol.Hebi8LineNode{
			V:              1,
			ID:             id,
			Kind:           protocol.Hebi8NodeSegment,
			Seq:            i,
			CoversFrom:     created.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
			CoversTo:       created.UTC().Format(time.RFC3339),
			CoversFromMs:   created.Add(-5 * time.Minute).UnixMilli(),
			CoversToMs:     created.UnixMilli(),
			Level:          0,
			Title:          "段标题",
			Tags:           []string{"Orbit", "orbit", "ADE", "t3", "t4", "t5", "t6", "t7", "t8"},
			SummaryQuality: protocol.Hebi8SummaryWritten,
			CreatedAt:      created.UTC().Format(time.RFC3339),
			CreatedAtMs:    created.UnixMilli(),
		}
		if err := ls.WriteImmutableNode(node, "子段完整摘要内容。"); err != nil {
			t.Fatalf("WriteImmutableNode %d: %v", i, err)
		}
		if i == 1 {
			// Simulate pre-existing historical disk JSON with 8 distinct tags (>6) to verify read clamping never rewrites disk.
			p := ls.nodeJSONPath(id)
			var rawDoc map[string]any
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &rawDoc); err != nil {
				t.Fatal(err)
			}
			rawDoc["tags"] = []string{"hist1", "hist2", "hist3", "hist4", "hist5", "hist6", "hist7", "hist8"}
			patched, _ := json.MarshalIndent(rawDoc, "", "  ")
			if err := os.WriteFile(p, patched, 0o600); err != nil {
				t.Fatal(err)
			}
			rawOversizedPath = p
			rawOversizedBefore = patched
		}
	}

	loaded, _, err := ls.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	for _, n := range loaded {
		if len(n.Tags) > protocol.MaxRolloverNodeTags {
			t.Fatalf("node %s tags exceeded %d on load: %v", n.ID, protocol.MaxRolloverNodeTags, n.Tags)
		}
	}
	rawOversizedAfterLoad, err := os.ReadFile(rawOversizedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawOversizedAfterLoad) != string(rawOversizedBefore) {
		t.Fatalf("historical Hebi8Line JSON file on disk was unexpectedly modified")
	}

	// Add 2 more L0 segments so total L0 = 13 (after 1st L1 fold merges 5, 8 L0 remain eligible >= 8).
	for i := 12; i <= 13; i++ {
		id := fmt.Sprintf("seg_%08x", i)
		created := day1Morning.Add(time.Duration(i) * time.Minute)
		if err := ls.WriteImmutableNode(protocol.Hebi8LineNode{
			V:              1,
			ID:             id,
			Kind:           protocol.Hebi8NodeSegment,
			Seq:            i,
			CoversFrom:     created.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
			CoversTo:       created.UTC().Format(time.RFC3339),
			Level:          0,
			Title:          "补充段",
			Tags:           []string{"tagA", "tagB"},
			SummaryQuality: protocol.Hebi8SummaryWritten,
			CreatedAt:      created.UTC().Format(time.RFC3339),
			CreatedAtMs:    created.UnixMilli(),
		}, "补充摘要。"); err != nil {
			t.Fatalf("WriteImmutableNode %d: %v", i, err)
		}
	}

	// Pass 1 on day1Morning: creates at most ONE L1 fold despite 8 remaining eligible L0 nodes!
	createdDay1, err := ls.FoldExcessLevels(day1Morning)
	if err != nil {
		t.Fatalf("FoldExcessLevels day1Morning: %v", err)
	}
	if len(createdDay1) != 1 || createdDay1[0].Level != 1 {
		t.Fatalf("expected exactly 1 L1 fold on day1Morning, got %+v", createdDay1)
	}
	if len(createdDay1[0].Tags) > protocol.MaxRolloverNodeTags {
		t.Fatalf("expected L1 fold tags <= %d, got %v", protocol.MaxRolloverNodeTags, createdDay1[0].Tags)
	}

	// Simulate Hub restart on the same local calendar day (day1Evening): L0 -> L1 remains throttled.
	restartedLS := newHebi8LineStore(dir)
	createdSameDayRestart, err := restartedLS.FoldExcessLevels(day1Evening)
	if err != nil {
		t.Fatalf("FoldExcessLevels day1Evening after restart: %v", err)
	}
	if len(createdSameDayRestart) != 0 {
		t.Fatalf("expected 0 L1 folds on same calendar day after restart, got %+v", createdSameDayRestart)
	}

	// Verify manual L0 creation and higher-level L1 -> L2 promotion remain completely unimpeded on day1Evening!
	if err := restartedLS.WriteImmutableNode(protocol.Hebi8LineNode{
		V:              1,
		ID:             "seg_00000099",
		Kind:           protocol.Hebi8NodeSegment,
		Seq:            50,
		CoversFrom:     day1Evening.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		CoversTo:       day1Evening.UTC().Format(time.RFC3339),
		Level:          0,
		Title:          "当日手动新段",
		SummaryQuality: protocol.Hebi8SummaryWritten,
		CreatedAt:      day1Evening.UTC().Format(time.RFC3339),
		CreatedAtMs:    day1Evening.UnixMilli(),
	}, "手动折叠不受当日 L1 节流阻塞。"); err != nil {
		t.Fatalf("manual L0 WriteImmutableNode blocked: %v", err)
	}

	// Seed 7 historical L1 nodes from prior days (plus today's 1 L1 = 8 L1 nodes) -> L1 -> L2 must still promote today!
	for i := 1; i <= 7; i++ {
		priorDay := day1Morning.AddDate(0, 0, -i)
		id := fmt.Sprintf("fld_%08x", 0xa0+i)
		if err := restartedLS.WriteImmutableNode(protocol.Hebi8LineNode{
			V:              1,
			ID:             id,
			Kind:           protocol.Hebi8NodeFold,
			Seq:            100 + i,
			Covers:         []string{fmt.Sprintf("seg_%08x", 0xb0+i)},
			CoversFrom:     priorDay.Add(-time.Hour).UTC().Format(time.RFC3339),
			CoversTo:       priorDay.UTC().Format(time.RFC3339),
			Level:          1,
			Title:          "往日一级折叠",
			SummaryQuality: protocol.Hebi8SummaryWritten,
			CreatedAt:      priorDay.UTC().Format(time.RFC3339),
			CreatedAtMs:    priorDay.UnixMilli(),
		}, "往日一级折叠摘要。"); err != nil {
			t.Fatalf("seed prior L1 %d: %v", i, err)
		}
	}
	createdHigherLevel, err := restartedLS.FoldExcessLevels(day1Evening)
	if err != nil {
		t.Fatalf("FoldExcessLevels L1->L2 on day1Evening: %v", err)
	}
	if len(createdHigherLevel) != 1 || createdHigherLevel[0].Level != 2 {
		t.Fatalf("expected L1->L2 fold to proceed unimpeded while L0->L1 stays throttled, got %+v", createdHigherLevel)
	}

	// Next local calendar day (day2Morning): accumulated >=8 L0 nodes now promote 1 L1 fold!
	createdDay2, err := restartedLS.FoldExcessLevels(day2Morning)
	if err != nil {
		t.Fatalf("FoldExcessLevels day2Morning: %v", err)
	}
	if len(createdDay2) != 1 || createdDay2[0].Level != 1 {
		t.Fatalf("expected 1 L1 fold on next calendar day, got %+v", createdDay2)
	}
}

func TestDeriveRolloverSpineMeta_DedupTagsAndFallback(t *testing.T) {
	t.Parallel()
	data := store.TaskRolloverContextData{
		Task: protocol.TaskSummary{
			TaskID: "tsk_roll_1",
			Title:  "换代测试任务",
			Tags:   []string{"Orbit", "orbit", "ADE", "Reactions", "Bus", "Context", "Goals", "OverflowTag"},
		},
	}
	card := store.SessionRolloverStateCard{
		GoalAndPlan: "推进上下文圆环与双向表态",
		OpenAndNext: "完成前端单测与审查收敛",
	}
	title, tags, summary := deriveRolloverSpineMeta(data, card, "换代完成摘要", "用户附加提示", 1, 4, protocol.AdapterAgy)
	if title == "" {
		t.Fatalf("expected non-empty derived rollover title")
	}
	if len(tags) != protocol.MaxRolloverNodeTags {
		t.Fatalf("expected deduplicated tags clamped to %d, got %d (%v)", protocol.MaxRolloverNodeTags, len(tags), tags)
	}
	if summary == "" {
		t.Fatalf("expected non-empty derived rollover summary")
	}
}
