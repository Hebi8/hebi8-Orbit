package runner

import (
	"encoding/json"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestCoalescePreservesMessageIDsAndExplicitAnswerPhase(t *testing.T) {
	t.Parallel()
	var chunks []string
	c := NewChunkCoalescer(time.Minute, func(_, _ string, _ protocol.EventKind, text string, meta ChunkMeta) {
		chunks = append(chunks, meta.MessageID+":"+string(meta.Phase)+":"+text)
	})
	for _, fixture := range []string{
		`{"messageId":"m1","content":{"type":"text","text":"status"},"_meta":{"phase":"commentary"}}`,
		`{"messageId":"m2","content":{"type":"text","text":"first "},"_meta":{"phase":"final_answer"}}`,
		`{"messageId":"m2","content":{"type":"text","text":"second","_meta":{"phase":"final_answer"}}}`,
		`{"messageId":"m3","content":{"type":"text","text":"other"},"_meta":{"phase":"not-a-phase"}}`,
	} {
		var msg acp.SessionUpdateAgentMessageChunk
		if err := json.Unmarshal([]byte(fixture), &msg); err != nil {
			t.Fatal(err)
		}
		c.Append("a", "l", protocol.EventACPMessageBatch, msg.Content.Text.Text, messageChunkMeta(&msg, false))
	}
	c.Close()
	if len(chunks) != 3 || chunks[0] != "m1:commentary:status" || chunks[1] != "m2:final_answer:first second" || chunks[2] != "m3::other" {
		t.Fatalf("chunks: %q", chunks)
	}
}
