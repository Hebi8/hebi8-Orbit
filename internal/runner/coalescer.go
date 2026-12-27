package runner

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ChunkMeta is part of the coalescing key. Two adjacent ACP messages can
// arrive in one timer window without a tool or thought between them.
type ChunkMeta struct {
	Unsolicited bool
	MessageID   string
	Phase       protocol.AssistantPhase
}

func messageChunkMeta(m *acp.SessionUpdateAgentMessageChunk, unsolicited bool) ChunkMeta {
	meta := ChunkMeta{Unsolicited: unsolicited}
	if m.MessageId != nil {
		meta.MessageID = string(*m.MessageId)
	}
	for _, fields := range []acp.Meta{m.Meta, m.Content.Text.Meta} {
		var phase protocol.AssistantPhase
		if raw := fields["phase"]; len(raw) > 0 && json.Unmarshal(raw, &phase) == nil && slices.Contains(protocol.AllAssistantPhases, phase) {
			meta.Phase = phase
			break
		}
	}
	return meta
}

type attemptChunkBuffer struct {
	leaseToken string
	kind       protocol.EventKind
	meta       ChunkMeta
	text       strings.Builder
	gen        uint64
	timer      *time.Timer
}

// ChunkFlushFunc is invoked whenever a coalesced chunk window expires or is explicitly flushed.
type ChunkFlushFunc func(attemptID, leaseToken string, kind protocol.EventKind, text string, meta ChunkMeta)

// ChunkCoalescer merges consecutive same-kind agent_message_chunk or agent_thought_chunk updates
// over a fixed 60ms deadline window while guaranteeing strict per-attempt chronological order
// across kind switches, unsolicited switches, tool calls, state transitions, and shutdown (B15).
type ChunkCoalescer struct {
	window  time.Duration
	onFlush ChunkFlushFunc

	mu      sync.Mutex
	closed  bool
	gen     uint64
	buffers map[string]*attemptChunkBuffer
}

func NewChunkCoalescer(window time.Duration, onFlush ChunkFlushFunc) *ChunkCoalescer {
	if window <= 0 {
		window = 60 * time.Millisecond
	}
	return &ChunkCoalescer{
		window:  window,
		onFlush: onFlush,
		buffers: map[string]*attemptChunkBuffer{},
	}
}

func (c *ChunkCoalescer) Append(attemptID, leaseToken string, kind protocol.EventKind, text string, meta ChunkMeta) {
	if text == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}

	buf := c.buffers[attemptID]
	if buf != nil && (buf.kind != kind || buf.meta != meta) {
		delete(c.buffers, attemptID)
		if buf.timer != nil {
			buf.timer.Stop()
		}
		if buf.text.Len() > 0 && c.onFlush != nil {
			c.onFlush(attemptID, buf.leaseToken, buf.kind, buf.text.String(), buf.meta)
		}
		buf = nil
	}

	if buf == nil {
		c.gen++
		gen := c.gen
		buf = &attemptChunkBuffer{
			leaseToken: leaseToken,
			kind:       kind,
			meta:       meta,
			gen:        gen,
		}
		// Fixed deadline from segment start (NEVER reset on subsequent appends -> prevents starvation).
		buf.timer = time.AfterFunc(c.window, func() {
			c.flushAttemptGen(attemptID, gen)
		})
		c.buffers[attemptID] = buf
	}
	buf.text.WriteString(text)
}

func (c *ChunkCoalescer) flushAttemptGen(attemptID string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	buf := c.buffers[attemptID]
	if buf == nil || buf.gen != gen {
		return
	}
	delete(c.buffers, attemptID)
	if buf.timer != nil {
		buf.timer.Stop()
	}
	if buf.text.Len() > 0 && c.onFlush != nil {
		c.onFlush(attemptID, buf.leaseToken, buf.kind, buf.text.String(), buf.meta)
	}
}

// FlushAttempt synchronously flushes any buffered message/thought chunk for attemptID
// so no raw_acp chunks reorder past tool calls, approvals, state transitions, or delivery publication.
func (c *ChunkCoalescer) FlushAttempt(attemptID string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	buf := c.buffers[attemptID]
	if buf == nil {
		return
	}
	delete(c.buffers, attemptID)
	if buf.timer != nil {
		buf.timer.Stop()
	}
	if buf.text.Len() > 0 && c.onFlush != nil {
		c.onFlush(attemptID, buf.leaseToken, buf.kind, buf.text.String(), buf.meta)
	}
}

// Close stops all pending timers and synchronously flushes ALL remaining buffered segments
// so tail output is never dropped on shutdown.
func (c *ChunkCoalescer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	type pending struct {
		attemptID string
		buf       *attemptChunkBuffer
	}
	drained := make([]pending, 0, len(c.buffers))
	c.closed = true
	for attemptID, buf := range c.buffers {
		if buf.timer != nil {
			buf.timer.Stop()
		}
		drained = append(drained, pending{attemptID: attemptID, buf: buf})
		delete(c.buffers, attemptID)
	}

	sort.Slice(drained, func(i, j int) bool {
		return drained[i].attemptID < drained[j].attemptID
	})
	if c.onFlush == nil {
		return
	}
	for _, item := range drained {
		if item.buf.text.Len() > 0 {
			c.onFlush(item.attemptID, item.buf.leaseToken, item.buf.kind, item.buf.text.String(), item.buf.meta)
		}
	}
}
