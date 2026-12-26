package runner

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestBundleTransferTimeoutAndDownloadRetries(t *testing.T) {
	t.Parallel()
	var gets, puts atomic.Int32
	have := strings.Repeat("a", 40)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			puts.Add(1)
			_, _ = io.Copy(io.Discard, req.Body)
			return
		}
		if strings.HasSuffix(req.URL.Path, "/mirror-heads") {
			return
		}
		if req.URL.Query().Get("have") != have || req.Header.Get("X-Orbit-Machine-Id") != "mac-node" {
			t.Error("missing negotiation or runner identity on retry")
		}
		switch gets.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-req.Context().Done()
		case 3:
			_, _ = io.WriteString(w, "complete")
		}
	}))
	defer hub.Close()
	r, err := New(t.Context(), Config{
		HubHTTPURL: hub.URL, MachineID: "mac-node", DataDir: t.TempDir(), SocketPath: "none", Driver: &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	if r.bundleClient.Timeout != 5*time.Minute || r.bundleClient.Transport.(*http.Transport).ResponseHeaderTimeout != 90*time.Second {
		t.Fatal("expected independent streaming and response header timeouts")
	}
	r.httpClient.Timeout = time.Nanosecond
	r.bundleClient.Timeout = 150 * time.Millisecond
	path, cleanup, err := r.downloadInputDeliveryBundle(t.Context(), "demo-app", "dlv_retry", []string{have})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	cleanup()
	if err != nil || string(data) != "complete" || gets.Load() != 3 {
		t.Fatalf("GET attempts=%d data=%q err=%v", gets.Load(), data, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary bundle not removed: %v", err)
	}

	repo, _, head := initTestGitRepoAndMirror(t)
	if err := r.pushDeliveryRefOrBundle(t.Context(), "demo-app", repo, "orbit-hub://demo-app", "dlv_put", head); err != nil || puts.Load() != 1 {
		t.Fatalf("PUT used the control timeout: calls=%d err=%v", puts.Load(), err)
	}
}

func TestDownloadBundleRetryLimits(t *testing.T) {
	t.Parallel()
	for _, status := range []int{400, 401, 403, 404, 409, 413, 503, 200} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if status == http.StatusOK {
					w.Header().Set("Content-Length", "200")
					_, _ = io.WriteString(w, "truncated")
					return
				}
				w.WriteHeader(status)
			}))
			defer hub.Close()
			r := &Runner{hubHTTPURL: hub.URL, bundleClient: newBundleClient()}
			_, _, err := r.downloadInputDeliveryBundle(t.Context(), "demo-app", "dlv_missing", nil)
			want := int32(1)
			if status == 503 || status == http.StatusOK {
				want = 3
			}
			if err == nil || calls.Load() != want {
				t.Fatalf("calls=%d, want %d, err=%v", calls.Load(), want, err)
			}
		})
	}
}

func TestDownloadBundleParentCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer hub.Close()
	r := &Runner{hubHTTPURL: hub.URL, bundleClient: newBundleClient()}
	_, _, err := r.downloadInputDeliveryBundle(ctx, "demo-app", "dlv_cancel", nil)
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("cancelled GET calls=%d err=%v", calls.Load(), err)
	}
}

func TestInputDeliveryRejectsRevisionExpressions(t *testing.T) {
	t.Parallel()
	repo, _, head := initTestGitRepoAndMirror(t)
	for _, id := range []string{"HEAD", "--all", head[:39], head + "^", strings.Repeat("a", 65)} {
		_, _, err := PrepareWorktree(t.Context(), protocol.AttemptDispatchFrame{
			ProjectID: "demo-app", TaskID: "tsk_invalid", AttemptID: "att_invalid", RepoPath: repo,
			InputDelivery: &protocol.InputDeliveryRef{HeadSHA: id}, MirrorBarePath: "orbit-hub://demo-app",
		}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "invalid input delivery commit ID") {
			t.Fatalf("unexpected result for %q: %v", id, err)
		}
	}
}
