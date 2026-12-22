package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

func TestDefaultPermissionPolicyAllowlistMatrix(t *testing.T) {
	t.Parallel()
	wt := t.TempDir()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(wt, "app.go"), []byte("package main\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644)
	_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(wt, "escape_link.txt"))
	linkPath := filepath.Join(wt, "escape_dir")
	_ = os.Symlink(outside, linkPath)
	_ = os.MkdirAll(filepath.Join(wt, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(wt, ".git", "config"), []byte("[core]\n"), 0o644)

	opts := []acp.PermissionOption{
		{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
		{OptionId: "reject_once", Name: "Reject Once", Kind: acp.PermissionOptionKindRejectOnce},
	}

	makeReq := func(kind *acp.ToolKind, locations []acp.ToolCallLocation, rawInput string) acp.RequestPermissionRequest {
		tc := acp.ToolCallUpdate{
			ToolCallId: "tc_1",
		}
		if kind != nil {
			tc.Kind = acp.PatchSet(*kind)
		}
		if locations != nil {
			tc.Locations = acp.PatchSet(locations)
		}
		if rawInput != "" {
			tc.RawInput = acp.PatchSet(json.RawMessage(rawInput))
		}
		return acp.RequestPermissionRequest{
			SessionId: "sid_1",
			ToolCall:  tc,
			Options:   opts,
		}
	}

	kRead := acp.ToolKindRead
	kEdit := acp.ToolKindEdit
	kThink := acp.ToolKindThink
	kExec := acp.ToolKindExecute
	kOther := acp.ToolKindOther
	kDelete := acp.ToolKindDelete

	cases := []struct {
		name      string
		mode      string
		req       acp.RequestPermissionRequest
		wantAllow bool
	}{
		{
			name:      "default mode forwards permission to human",
			mode:      "default",
			req:       makeReq(&kRead, []acp.ToolCallLocation{{Path: filepath.Join(wt, "app.go")}}, ""),
			wantAllow: false,
		},
		{
			name:      "auto mode forwards ACP permission requests to human (ACP agent decides when to ask)",
			mode:      "auto",
			req:       makeReq(&kEdit, []acp.ToolCallLocation{{Path: "app.go"}}, ""),
			wantAllow: false,
		},
		{
			name:      "accept-edits mode forwards ACP permission requests to human",
			mode:      "accept-edits",
			req:       makeReq(&kExec, nil, `{"command":"git status"}`),
			wantAllow: false,
		},
		{
			name:      "codex agent mode forwards ACP permission requests to human",
			mode:      "agent",
			req:       makeReq(&kExec, nil, `{"command":"rm -rf /tmp/x"}`),
			wantAllow: false,
		},
		{
			name:      "empty mode forwards permission requests to human",
			mode:      "",
			req:       makeReq(&kThink, nil, ""),
			wantAllow: false,
		},
		{
			name:      "explicit full mode auto-allows",
			mode:      "full",
			req:       makeReq(&kExec, nil, `{"command":"go test ./..."}`),
			wantAllow: true,
		},
		{
			name:      "explicit bypassPermissions mode auto-allows",
			mode:      "bypassPermissions",
			req:       makeReq(&kEdit, []acp.ToolCallLocation{{Path: "app.go"}}, ""),
			wantAllow: true,
		},
		{
			name:      "explicit agent-full-access mode auto-allows",
			mode:      "agent-full-access",
			req:       makeReq(&kDelete, []acp.ToolCallLocation{{Path: filepath.Join(wt, "app.go")}}, ""),
			wantAllow: true,
		},
	}
	_ = kOther

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			optID, allowed := defaultPermissionPolicy(wt, tc.mode, tc.req)
			if allowed != tc.wantAllow {
				t.Fatalf("allowed=%v (opt=%q), want %v", allowed, optID, tc.wantAllow)
			}
			if allowed && optID != "allow_once" {
				t.Fatalf("expected allow_once, got %q", optID)
			}
		})
	}
}
