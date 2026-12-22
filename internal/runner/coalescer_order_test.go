package runner

import (
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestChunkCoalescerDeadlineOrderAndCloseDrain(t *testing.T) {
	t.Parallel()
	type emitted struct {
		kind        protocol.EventKind
		text        string
		unsolicited bool
		at          time.Time
	}
	var mu sync.Mutex
	var got []emitted

	c := NewChunkCoalescer(60*time.Millisecond, func(attemptID, leaseToken string, kind protocol.EventKind, text string, meta ChunkMeta) {
		mu.Lock()
		got = append(got, emitted{kind: kind, text: text, unsolicited: meta.Unsolicited, at: time.Now()})
		mu.Unlock()
	})

	// 1. Continuous streaming faster than 60ms window MUST still flush at fixed 60ms deadline (no timer starvation!)
	start := time.Now()
	for i := 0; i < 6; i++ {
		c.Append("att_1", "tok", protocol.EventACPMessageBatch, "x", ChunkMeta{})
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	flushedDuringStream := len(got)
	mu.Unlock()
	if flushedDuringStream == 0 {
		t.Fatalf("coalescer starved during continuous streaming over %v", time.Since(start))
	}

	// 2. Kind switch + unsolicited switch preserves strict chronological order
	c.FlushAttempt("att_1")
	mu.Lock()
	got = nil
	mu.Unlock()

	c.Append("att_1", "tok", protocol.EventACPThoughtBatch, "think-1", ChunkMeta{})
	c.Append("att_1", "tok", protocol.EventACPMessageBatch, "msg-1", ChunkMeta{})
	c.Append("att_1", "tok", protocol.EventACPMessageBatch, "msg-unsol", ChunkMeta{Unsolicited: true})
	c.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("expected 3 ordered segments after Close drain, got %+v", got)
	}
	if got[0].kind != protocol.EventACPThoughtBatch || got[0].text != "think-1" ||
		got[1].kind != protocol.EventACPMessageBatch || got[1].text != "msg-1" || got[1].unsolicited ||
		got[2].kind != protocol.EventACPMessageBatch || got[2].text != "msg-unsol" || !got[2].unsolicited {
		t.Fatalf("ordering/unsolicited mismatch: %+v", got)
	}
}
