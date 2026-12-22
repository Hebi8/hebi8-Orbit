package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestRunnerSpoolSamples(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := OpenLocalOutbox(ctx, filepath.Join(t.TempDir(), "outbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := &Runner{cfg: Config{MachineID: "mac-node"}, outbox: db}
	hello := r.buildRunnerHello(ctx)
	if hello.OutboxPending == nil || *hello.OutboxPending != 0 || hello.BusSpoolPending == nil || *hello.BusSpoolPending != 0 {
		t.Fatalf("missing zero sample: %+v", hello)
	}
	for i, attempt := range []string{"a", "a", "a", "b", "b"} {
		if _, err := db.Enqueue(ctx, attempt, "lease", string(rune('A'+i)), protocol.OutboxFrameEvents, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Retain an acknowledged row to verify the watermark predicate independently of pruning.
	if _, err := db.db.ExecContext(ctx, `UPDATE attempt_cursors SET acked_seq = 1 WHERE attempt_id = 'a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueBusSpool(ctx, BusSpoolItem{SpoolID: "item", IdempotencyKey: "key", Action: "say", PayloadJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	hb := r.buildHeartbeat(ctx)
	if hb.OutboxPending == nil || *hb.OutboxPending != 4 || hb.BusSpoolPending == nil || *hb.BusSpoolPending != 1 {
		t.Fatalf("wrong pending counts: %+v", hb)
	}
	hello = r.buildRunnerHello(ctx)
	if hello.OutboxPending == nil || *hello.OutboxPending != 4 || hello.BusSpoolPending == nil || *hello.BusSpoolPending != 1 {
		t.Fatalf("hello and heartbeat disagree: %+v", hello)
	}

	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	testCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	hb = r.buildHeartbeat(testCtx)
	_ = tx.Rollback()
	if time.Since(start) > time.Second || hb.OutboxPending != nil || hb.BusSpoolPending != nil {
		t.Fatalf("busy writer held up lease renewal or fabricated a count: %+v", hb)
	}
	if _, err := db.db.ExecContext(ctx, `DROP TABLE bus_spool`); err != nil {
		t.Fatal(err)
	}
	hb = r.buildHeartbeat(ctx)
	raw, err := json.Marshal(hb)
	if err != nil || strings.Contains(string(raw), "busSpoolPending") || hb.OutboxPending == nil || *hb.OutboxPending != 4 {
		t.Fatalf("independent failed sample: %s %v", raw, err)
	}
}
