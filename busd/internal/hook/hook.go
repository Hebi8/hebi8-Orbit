package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
)

const (
	FormatText       = "text"
	FormatClaudeHook = "claude-hook"
	DefaultTimeout   = 150 * time.Millisecond
	MaxTimeout       = 150 * time.Millisecond
)

// Options configures a single fail-open hook-check probe.
type Options struct {
	ClientCfg client.Config
	MailboxID string
	Format    string
	Timeout   time.Duration
}

type claudeHookOutput struct {
	HookSpecificOutput claudeHookSpecific `json:"hookSpecificOutput"`
}

type claudeHookSpecific struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// Check executes the fail-open unread probe (local Unix Socket IPC <1ms; hard timeout
// strictly clamped to (0, 150ms]).
// Contract:
//   - Any transport error, missing daemon, timeout, missing mailbox_id,
//     zero unread messages, or active cooldown with no brand-new messages writes
//     EXACTLY 0 bytes to out and succeeds (fail-open, exit 0).
//   - Only when ShouldRemind == true does it emit a single line of text or Claude Hook JSON.
func Check(ctx context.Context, opts Options, out io.Writer) {
	mailboxID := strings.TrimSpace(opts.MailboxID)
	if mailboxID == "" || out == nil {
		return
	}

	timeout := opts.Timeout
	if timeout <= 0 || timeout > MaxTimeout {
		timeout = MaxTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cfg := opts.ClientCfg
	cfg.Timeout = timeout
	cli := client.New(cfg)

	resp, err := cli.HookCheck(probeCtx, mailboxID, false)
	if err != nil || !resp.ShouldRemind || strings.TrimSpace(resp.Reminder) == "" {
		return
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	switch format {
	case FormatClaudeHook:
		payload := claudeHookOutput{
			HookSpecificOutput: claudeHookSpecific{
				HookEventName:     "PostToolUse",
				AdditionalContext: resp.Reminder,
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = out.Write(append(raw, '\n'))
	default:
		_, _ = fmt.Fprintln(out, resp.Reminder)
	}
}
