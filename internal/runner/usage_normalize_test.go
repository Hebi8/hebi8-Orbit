package runner

import (
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

func TestNormalizePromptUsage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   *acp.Usage
		want protocol.TokenUsage
	}{
		{
			name: "nil usage",
			in:   nil,
			want: protocol.TokenUsage{},
		},
		{
			name: "claude already uncached",
			in: &acp.Usage{
				InputTokens:       100,
				OutputTokens:      40,
				CachedReadTokens:  acp.Ptr(int64(800)),
				CachedWriteTokens: acp.Ptr(int64(200)),
				TotalTokens:       1140,
			},
			want: protocol.TokenUsage{Input: 100, Output: 40, CachedRead: 800, CachedWrite: 200},
		},
		{
			name: "codex already uncached output includes thought",
			in: &acp.Usage{
				InputTokens:      50,
				OutputTokens:     90,
				CachedReadTokens: acp.Ptr(int64(500)),
				ThoughtTokens:    acp.Ptr(int64(30)),
				TotalTokens:      640,
			},
			want: protocol.TokenUsage{Input: 50, Output: 90, CachedRead: 500, Thought: 30},
		},
		{
			name: "openai raw input includes cached read",
			in: &acp.Usage{
				InputTokens:      1000,
				OutputTokens:     50,
				CachedReadTokens: acp.Ptr(int64(800)),
				TotalTokens:      1050,
			},
			want: protocol.TokenUsage{Input: 200, Output: 50, CachedRead: 800},
		},
		{
			name: "raw input includes cached read and write with thought",
			in: &acp.Usage{
				InputTokens:       1000,
				OutputTokens:      50,
				CachedReadTokens:  acp.Ptr(int64(600)),
				CachedWriteTokens: acp.Ptr(int64(150)),
				ThoughtTokens:     acp.Ptr(int64(25)),
				TotalTokens:       1075,
			},
			want: protocol.TokenUsage{Input: 250, Output: 50, CachedRead: 600, CachedWrite: 150, Thought: 25},
		},
		{
			name: "zero total tokens passes through",
			in: &acp.Usage{
				InputTokens:      1000,
				OutputTokens:     50,
				CachedReadTokens: acp.Ptr(int64(800)),
				TotalTokens:      0,
			},
			want: protocol.TokenUsage{Input: 1000, Output: 50, CachedRead: 800},
		},
		{
			name: "negative values clamped to zero",
			in: &acp.Usage{
				InputTokens:      -10,
				OutputTokens:     20,
				CachedReadTokens: acp.Ptr(int64(-5)),
				ThoughtTokens:    acp.Ptr(int64(-3)),
				TotalTokens:      20,
			},
			want: protocol.TokenUsage{Input: 0, Output: 20},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizePromptUsage(tc.in)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
