package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestArmAndDisarmCLIFlow(t *testing.T) {
	var (
		mu       sync.Mutex
		state    = "pending"
		approved = make(chan struct{})
		disarmed bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/arm/requests":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(protocol.CreateArmRequestResponse{
				RequestID:   "arm_test_1",
				PollToken:   "poll_secret_1",
				MachineID:   "worker-1",
				MachineName: "Worker 1",
				ApproveURL:  "https://example.ts.net/arm/arm_test_1",
				ExpiresAt:   time.Now().Add(90 * time.Second).UnixMilli(),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/arm/requests/arm_test_1":
			if r.Header.Get("X-Orbit-Arm-Poll-Token") != "poll_secret_1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			select {
			case <-approved:
			case <-time.After(2 * time.Second):
			}
			mu.Lock()
			st := state
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(protocol.ArmRequestView{
				RequestID:   "arm_test_1",
				MachineID:   "worker-1",
				MachineName: "Worker 1",
				State:       st,
				ExpiresAt:   time.Now().Add(90 * time.Second).UnixMilli(),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/arm/disarm":
			mu.Lock()
			disarmed = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(protocol.ArmDisarmResponse{
				OK:        true,
				MachineID: "worker-1",
				Disarmed:  true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	go func() {
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		state = "approved"
		mu.Unlock()
		close(approved)
	}()

	var stdout, stderr bytes.Buffer
	err := runArm(context.Background(), []string{"--hub", srv.URL, "--token", "ock_worker", "--timeout", "3s", "worker-1"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runArm failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "https://example.ts.net/arm/arm_test_1") {
		t.Fatalf("expected approveUrl on stderr, got %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Armed worker-1") {
		t.Fatalf("expected Armed confirmation on stdout, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runDisarm(context.Background(), []string{"--hub", srv.URL, "--token", "ock_worker", "worker-1"}, &stdout, &stderr); err != nil {
		t.Fatalf("runDisarm failed: %v", err)
	}
	mu.Lock()
	ok := disarmed
	mu.Unlock()
	if !ok || !strings.Contains(stdout.String(), "Disarmed worker-1") {
		t.Fatalf("expected disarmed confirmation, ok=%v stdout=%q", ok, stdout.String())
	}
}

func TestArmTimeoutBoundsStalledServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	start := time.Now()
	var stdout, stderr bytes.Buffer
	err := runArm(context.Background(), []string{"--hub", srv.URL, "--token", "ock_worker", "--timeout", "150ms", "worker-1"}, &stdout, &stderr)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timed out") {
		t.Fatalf("expected timeout error from stalled server, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("expected runArm to abort within <1s for --timeout 150ms, took %s", elapsed)
	}
}

func TestDialMeshStreamNonInteractiveFailsFast(t *testing.T) {
	var armRequested bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/mesh/dial" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"ERR_ELEVATION_REQUIRED","message":"worker node requires elevation"}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/arm/") {
			armRequested = true
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	auth := meshCLIAuth{hubURL: srv.URL, wsBaseURL: "ws" + strings.TrimPrefix(srv.URL, "http"), bearerToken: "ock_worker"}
	var stderr bytes.Buffer
	_, _, err := dialMeshStreamWithInteractive(context.Background(), auth, protocol.MeshDialSpec{Target: "mini", Kind: protocol.MeshStreamPing}, false, &stderr)
	if err == nil || !strings.Contains(err.Error(), "h8o arm") {
		t.Fatalf("expected ERR_ELEVATION_REQUIRED error mentioning h8o arm, got %v", err)
	}
	if armRequested {
		t.Fatal("non-interactive dialMeshStream must NOT create an /api/v1/arm/requests ticket")
	}
}

func TestDisarmTimeoutAndDoArmJSONErrors(t *testing.T) {
	// 1. runDisarm --timeout 100ms aborts against a stalled server.
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer stalledSrv.Close()

	var stdout, stderr bytes.Buffer
	start := time.Now()
	err := runDisarm(context.Background(), []string{
		"--hub", stalledSrv.URL,
		"--token", "ock_worker",
		"--timeout", "100ms",
	}, &stdout, &stderr)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded from stalled disarm server, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("expected runDisarm --timeout 100ms to abort within <1s, took %s", elapsed)
	}

	// 2. doArmJSON rejects empty 200 OK body when expecting JSON.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer emptySrv.Close()

	auth := meshCLIAuth{hubURL: emptySrv.URL, bearerToken: "ock_worker"}
	var out protocol.ArmDisarmResponse
	_, _, err = doArmJSON(context.Background(), emptySrv.Client(), auth, http.MethodPost, emptySrv.URL+"/api/v1/arm/disarm", nil, &out, nil)
	if err == nil || !strings.Contains(err.Error(), "empty JSON response") {
		t.Fatalf("expected empty JSON response error, got %v", err)
	}

	// 3. doArmJSON surfaces io.ReadAll error when server aborts mid-body after 200 OK headers.
	abortSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":tr`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, hErr := hj.Hijack(); hErr == nil {
				_ = conn.Close()
			}
		}
	}))
	defer abortSrv.Close()

	_, _, err = doArmJSON(context.Background(), abortSrv.Client(), meshCLIAuth{hubURL: abortSrv.URL, bearerToken: "ock_worker"}, http.MethodPost, abortSrv.URL+"/api/v1/arm/disarm", nil, &out, nil)
	if err == nil {
		t.Fatal("expected read error when server aborts mid-body after 200 OK headers")
	}
}


