package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/server"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func TestHookCheckZeroNoiseCooldownNewMsgBypassAndFormats(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var clockMs atomic.Int64
	clockMs.Store(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli())
	st.SetClock(func() time.Time { return time.UnixMilli(clockMs.Load()).UTC() })

	cooldown := int64(15000)
	_, err = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:        "task:agent1",
		RemindCooldownMs: &cooldown,
	})
	if err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}

	const token = "hook-test-token"
	srv := server.New(server.Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	cfg := client.Config{
		BaseURL: "http://" + srv.TCPAddr(),
		Token:   token,
	}

	// 1. No unread messages -> STRICTLY 0 bytes stdout.
	var buf bytes.Buffer
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatText}, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes stdout when no unread, got %q", buf.String())
	}

	// 2. First unread message arrives -> immediate reminder (text format).
	_, err = st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:agent1",
		FromMailboxID: "user",
		Body:          "please pause and verify migration",
	})
	if err != nil {
		t.Fatalf("send msg 1: %v", err)
	}
	buf.Reset()
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatText}, &buf)
	if !strings.Contains(buf.String(), "1 unread direct message") || !strings.Contains(buf.String(), "bus_read") {
		t.Fatalf("unexpected text reminder: %q", buf.String())
	}

	// 3. Re-check inside 15s cooldown with no new messages -> STRICTLY 0 bytes stdout.
	clockMs.Add(3000)
	buf.Reset()
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatText}, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes inside cooldown, got %q", buf.String())
	}

	// 4. Brand-new unread message arrives during cooldown -> bypasses cooldown immediately!
	// Verify claude-hook JSON format.
	clockMs.Add(1000)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:agent1",
		FromMailboxID: "task:parent",
		Priority:      model.PriorityUrgent,
		Body:          "abort step 3",
	})
	buf.Reset()
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatClaudeHook}, &buf)
	var claudeOut claudeHookOutput
	if err := json.Unmarshal(buf.Bytes(), &claudeOut); err != nil {
		t.Fatalf("expected valid claude-hook JSON, got %q (err=%v)", buf.String(), err)
	}
	if claudeOut.HookSpecificOutput.HookEventName != "PostToolUse" ||
		!strings.Contains(claudeOut.HookSpecificOutput.AdditionalContext, "2 unread direct message") ||
		!strings.Contains(claudeOut.HookSpecificOutput.AdditionalContext, "1 urgent") {
		t.Fatalf("unexpected claude-hook payload: %+v", claudeOut)
	}

	// 5. After cooldown elapses (>= 15s), reminds again once.
	clockMs.Add(15000)
	buf.Reset()
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatText}, &buf)
	if buf.Len() == 0 {
		t.Fatalf("expected reminder after cooldown elapsed")
	}

	// 6. After reading all messages -> 0 bytes stdout.
	_, _ = st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:agent1"})
	buf.Reset()
	Check(ctx, Options{ClientCfg: cfg, MailboxID: "task:agent1", Format: FormatText}, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes after reading all messages, got %q", buf.String())
	}
}

func TestHookCheckFailOpenUnreachableAndTimeout(t *testing.T) {
	ctx := context.Background()

	// 1. Nonexistent socket -> 0 bytes stdout, returns immediately.
	var buf bytes.Buffer
	Check(ctx, Options{
		ClientCfg: client.Config{SocketPath: filepath.Join(t.TempDir(), "missing.sock")},
		MailboxID: "task:agent1",
		Format:    FormatText,
	}, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes on missing socket, got %q", buf.String())
	}

	// 2. Hanging server exceeds 150ms hard timeout -> returns quickly with 0 bytes stdout.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	start := time.Now()
	buf.Reset()
	Check(ctx, Options{
		ClientCfg: client.Config{BaseURL: slowSrv.URL},
		MailboxID: "task:agent1",
		Format:    FormatClaudeHook,
		Timeout:   150 * time.Millisecond,
	}, &buf)
	elapsed := time.Since(start)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes on timeout, got %q", buf.String())
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("expected fail-open timeout near 150ms, took %v", elapsed)
	}
}

func TestP2_2_HookCheckTimeoutStrictlyClampedTo150ms(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	start := time.Now()
	var buf bytes.Buffer
	Check(context.Background(), Options{
		ClientCfg: client.Config{BaseURL: slowSrv.URL},
		MailboxID: "task:clamp",
		Format:    FormatText,
		Timeout:   5 * time.Second, // Must be clamped to 150ms!
	}, &buf)
	elapsed := time.Since(start)
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes stdout on clamped timeout, got %q", buf.String())
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("expected Timeout=5s clamped to 150ms, took %v", elapsed)
	}
}
