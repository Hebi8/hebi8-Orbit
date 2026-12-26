//go:build unix

package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func assertProcessReaped(t *testing.T, pid int) {
	t.Helper()
	// Give kernel a brief moment if needed, though cmd.Wait() should already have reaped it synchronously.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			var statInfo string
			if runtime.GOOS == "linux" {
				if raw, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); rerr == nil {
					statInfo = fmt.Sprintf(" (/proc/%d/stat=%q)", pid, strings.TrimSpace(string(raw)))
				}
			}
			t.Fatalf("expected child pid %d to be reaped (ESRCH), still present (kill err=%v)%s", pid, err, statInfo)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			t.Fatalf("expected /proc/%d/stat to be gone after reap, got %q", pid, strings.TrimSpace(string(raw)))
		}
	}
}

func TestAgyAcpDriverStartReapsChildWhenInitializeFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ErrorReplyAndLingeringChildIsKilledAndReaped", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		pidFile := filepath.Join(tmp, "child.pid")
		binPath := filepath.Join(tmp, "fake-agy-init-err")
		script := fmt.Sprintf(`#!/bin/sh
echo $$ > %q
IFS= read -r line
id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"simulated init failure"}}\n' "$id"
sleep 30
`, pidFile)
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		drv := NewAdapterDriver(protocol.AdapterAgy, AgyDriverConfig{
			Adapter: protocol.AdapterAgy,
			Bin:     binPath,
			Args:    []string{"acp", "--stdio"},
		})
		err := drv.Start(ctx, func(context.Context, acp.SessionNotification) error { return nil },
			func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
			})
		if err == nil {
			_ = drv.Close(context.Background())
			t.Fatal("expected Start to fail on initialize error")
		}

		rawPID, rerr := os.ReadFile(pidFile)
		if rerr != nil {
			t.Fatalf("expected child to write pid file: %v", rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if perr != nil || pid <= 0 {
			t.Fatalf("invalid child pid %q: %v", string(rawPID), perr)
		}
		assertProcessReaped(t, pid)
	})

	t.Run("ImmediateCrashChildIsReapedWithoutZombie", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		pidFile := filepath.Join(tmp, "crash.pid")
		binPath := filepath.Join(tmp, "fake-agy-init-crash")
		script := fmt.Sprintf(`#!/bin/sh
echo $$ > %q
echo "boom on startup" >&2
exit 1
`, pidFile)
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		drv := NewAdapterDriver(protocol.AdapterAgy, AgyDriverConfig{
			Adapter: protocol.AdapterAgy,
			Bin:     binPath,
			Args:    []string{"acp", "--stdio"},
		})
		err := drv.Start(ctx, func(context.Context, acp.SessionNotification) error { return nil },
			func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
			})
		if err == nil {
			_ = drv.Close(context.Background())
			t.Fatal("expected Start to fail when child exits immediately")
		}
		if !strings.Contains(err.Error(), "boom on startup") {
			t.Fatalf("expected stderr captured safely after cmd.Wait(), got err=%v", err)
		}

		rawPID, rerr := os.ReadFile(pidFile)
		if rerr != nil {
			t.Fatalf("expected child to write pid file: %v", rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if perr != nil || pid <= 0 {
			t.Fatalf("invalid child pid %q: %v", string(rawPID), perr)
		}
		assertProcessReaped(t, pid)
	})

	t.Run("DetachedGrandchildHoldingStderrDoesNotBlockStart", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		childPIDFile := filepath.Join(tmp, "child.pid")
		grandPIDFile := filepath.Join(tmp, "grand.pid")
		binPath := filepath.Join(tmp, "fake-agy-detached-stderr")
		// Spawn a grandchild in a NEW session (separate PGID, immune to killProcessGroup) that inherits
		// stderr open for 4s, while the direct child immediately fails ACP initialize.
		script := fmt.Sprintf(`#!/bin/sh
echo $$ > %q
if command -v setsid >/dev/null 2>&1; then
  setsid sh -c 'echo $$ > "$1"; sleep 4' _ %q </dev/null >/dev/null &
elif command -v python3 >/dev/null 2>&1; then
  python3 -c 'import os,sys,time; os.setsid(); open(sys.argv[1],"w").write(str(os.getpid())); time.sleep(4)' %q </dev/null >/dev/null &
else
  exit 2
fi
# Wait briefly until grandchild has recorded its pid so the test can verify it is still holding stderr.
i=0
while [ ! -s %q ] && [ "$i" -lt 40 ]; do
  sleep 0.02
  i=$((i + 1))
done
IFS= read -r line
id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"init failed with detached grandchild"}}\n' "$id"
exit 1
`, childPIDFile, grandPIDFile, grandPIDFile, grandPIDFile)
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if raw, rerr := os.ReadFile(grandPIDFile); rerr == nil {
				if gpid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && gpid > 0 {
					_ = syscall.Kill(-gpid, syscall.SIGKILL)
					_ = syscall.Kill(gpid, syscall.SIGKILL)
				}
			}
		})

		drv := NewAdapterDriver(protocol.AdapterAgy, AgyDriverConfig{
			Adapter: protocol.AdapterAgy,
			Bin:     binPath,
			Args:    []string{"acp", "--stdio"},
		})
		start := time.Now()
		err := drv.Start(ctx, func(context.Context, acp.SessionNotification) error { return nil },
			func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
			})
		elapsed := time.Since(start)
		if err == nil {
			_ = drv.Close(context.Background())
			t.Fatal("expected Start to fail on initialize error")
		}
		if elapsed >= 1500*time.Millisecond {
			t.Fatalf("Start blocked waiting on detached grandchild stderr pipe: elapsed=%v (want < 1.5s)", elapsed)
		}

		rawChild, rerr := os.ReadFile(childPIDFile)
		if rerr != nil {
			t.Fatalf("expected child pid file: %v", rerr)
		}
		childPID, perr := strconv.Atoi(strings.TrimSpace(string(rawChild)))
		if perr != nil || childPID <= 0 {
			t.Fatalf("invalid child pid %q: %v", string(rawChild), perr)
		}
		assertProcessReaped(t, childPID)

		rawGrand, gerr := os.ReadFile(grandPIDFile)
		if gerr != nil {
			t.Fatalf("expected detached grandchild pid file: %v", gerr)
		}
		grandPID, gperr := strconv.Atoi(strings.TrimSpace(string(rawGrand)))
		if gperr != nil || grandPID <= 0 {
			t.Fatalf("invalid grandchild pid %q: %v", string(rawGrand), gperr)
		}
		if kerr := syscall.Kill(grandPID, 0); kerr != nil {
			t.Fatalf("expected detached grandchild pid %d to still be alive holding stderr when Start returned promptly, got kill err=%v", grandPID, kerr)
		}
	})
}
