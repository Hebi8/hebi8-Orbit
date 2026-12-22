//go:build !windows

package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type runnerOriginKey struct{}

type handoverTarget struct {
	http *httptest.Server
	hub  *hub.Server
	gate handover.Standby
}

type handoverTransport struct {
	base   http.RoundTripper
	env    *testEnv
	mode   string
	target atomic.Pointer[handoverTarget]

	sourceDials     atomic.Int32
	discoveryProbes atomic.Int32
	publicProbes    atomic.Int32
	followerProbes  atomic.Int32
	confirms        atomic.Int32
	allowConfirm    atomic.Bool
	localProbes     atomic.Int32
}

// Only the test client and outbound Runner sockets can reach the source. The
// target's loopback and private HTTPS names are routed to an isolated standby.
func (n *handoverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == n.env.ts.Listener.Addr().String() {
		return n.base.RoundTrip(req)
	}
	machine, _ := req.Context().Value(runnerOriginKey{}).(string)
	if machine == "" {
		n.sourceDials.Add(1)
		return nil, errors.New("source Hub attempted an outbound request")
	}
	target := n.target.Load()
	if target == nil {
		if req.URL.Hostname() == "127.0.0.1" {
			n.localProbes.Add(1)
		}
		n.discoveryProbes.Add(1)
		return nil, errors.New("no other Hub in the fixture")
	}
	switch req.URL.Host {
	case protocol.DefaultHubConfig().ListenAddr:
		if handover.IsRetired(n.env.dataDir) && n.mode != "normal" {
			if n.mode == "reconnect" {
				n.env.srv.RunnerGateway().DisconnectMachine("hub-node", "test reconnect")
			}
			n.env.srv.RunnerGateway().DisconnectMachine("mac-node", "lost commit acknowledgement")
			return nil, errors.New("interrupted local commit")
		}
	case "orbit.example.ts.net":
		if req.URL.Path == "/api/health" {
			if machine == "mac-node" && n.publicProbes.Add(1) == 1 {
				return nil, errors.New("Serve is still starting")
			}
			if machine == "hub-node" {
				n.followerProbes.Add(1)
			}
		}
		if strings.HasPrefix(req.URL.Path, "/api/network/handover/commit/") {
			n.confirms.Add(1)
			if n.mode == "pending" && !n.allowConfirm.Load() {
				return nil, errors.New("confirmation unavailable")
			}
		}
	default:
		return nil, fmt.Errorf("unexpected destination %q", req.URL.Host)
	}
	next := req.Clone(req.Context())
	next.URL.Scheme = "http"
	next.URL.Host = target.http.Listener.Addr().String()
	return n.base.RoundTrip(next)
}

func TestPureHubHandover(t *testing.T) {
	// Isolate the transport audit from every other HTTP client in the test suite.
	const key = "ORBIT_TEST_PURE_HANDOVER"
	mode := os.Getenv(key)
	if mode == "" {
		t.Parallel()
		for _, scenario := range []string{"normal", "relay", "reconnect", "pending"} {
			scenario := scenario
			t.Run(scenario, func(t *testing.T) {
				t.Parallel()
				cmd := exec.Command(os.Args[0], "-test.run=^TestPureHubHandover$", "-test.timeout=45s")
				cmd.Env = append(os.Environ(), key+"="+scenario)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			})
		}
		return
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$1 $2" in
  "status --json") echo '{"BackendState":"Running","Self":{"DNSName":"orbit.example.ts.net."}}' ;;
  "serve status") echo '{}' ;;
  "serve --bg") exit 0 ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t)
	if res, _ := env.apiReq("PUT", "/api/v1/updates/config", map[string]bool{"autoCheck": false}, nil); res.StatusCode != 200 {
		t.Fatal("could not disable release checks")
	}
	net := &handoverTransport{base: http.DefaultTransport, env: env, mode: mode}
	http.DefaultTransport = net
	cfgPath := filepath.Join(env.cfgDir, "machines.yaml")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(raw), "local_ws", "remote_ws")), 0600); err != nil {
		t.Fatal(err)
	}
	if err = protocol.SaveRunnerLocalConfig(filepath.Join(env.cfgDir, "runner.yaml"), protocol.RunnerLocalConfig{MachineID: "pure-hub-node"}); err != nil {
		t.Fatal(err)
	}
	if _, err = env.srv.ReloadConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	var local int
	if err = env.st.ReadDB().QueryRow("SELECT count(*) FROM machines WHERE transport_mode='local_ws'").Scan(&local); err != nil || local != 0 {
		t.Fatalf("unexpected local machine count %d: %v", local, err)
	}
	res, body := env.apiReq("PATCH", "/api/network/settings", map[string]string{"hubDisplayAlias": "Source"}, nil)
	if res.StatusCode != 200 {
		t.Fatalf("rename: %d %s", res.StatusCode, body)
	}
	launcher := func(gen, pointer string) (func() error, <-chan struct{}, error) {
		cfg, err := protocol.LoadHubConfig(filepath.Join(gen, "config", "hub.yaml"))
		if err != nil {
			return nil, nil, err
		}
		st, err := store.Open(t.Context(), filepath.Join(gen, "data", "orbit.sqlite"))
		if err != nil {
			return nil, nil, err
		}
		h, err := hub.NewServer(t.Context(), hub.ServerOptions{HubConfig: cfg, Store: st, DisableAutoBus: true})
		if err != nil {
			st.Close()
			return nil, nil, err
		}
		gate := handover.Standby{Dir: gen, Pointer: pointer, DB: st.ReadDB()}
		ts := httptest.NewServer(gate.Handler(h.Handler()))
		net.target.Store(&handoverTarget{ts, h, gate})
		done := make(chan struct{})
		stop := func() error { h.Shutdown(); ts.Close(); close(done); return st.Close() }
		t.Cleanup(func() {
			select {
			case <-done:
			default:
				_ = stop()
			}
		})
		return stop, done, nil
	}
	dirs := map[string]string{}
	for machine, token := range map[string]string{"mac-node": env.remoteTok, "hub-node": env.hubTok} {
		configDir := t.TempDir()
		dirs[machine] = configDir
		data := t.TempDir()
		if err := protocol.SaveRunnerLocalConfig(filepath.Join(configDir, "runner.yaml"), protocol.RunnerLocalConfig{MachineID: machine, HubURL: env.ts.URL, DataDir: data}); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), runnerOriginKey{}, machine)
		node, err := runner.New(ctx, runner.Config{
			MachineID: machine, HubWSURL: env.hubWSURL, HubHTTPURL: env.ts.URL, BearerToken: token,
			DataDir: data, ConfigDir: configDir, SocketPath: "none", Driver: NewFakeAcpDriver(), HubLauncher: launcher,
			ReconnectInitialDelay: 100 * time.Millisecond, ReconnectMaxDelay: 200 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = node.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = node.Close(context.Background()) })
		eventually(t, 5*time.Second, func() bool { return env.srv.RunnerGateway().IsConnected(machine) }, "Runner offline")
	}
	if mode == "normal" {
		res, _ := env.apiReq("GET", "/api/network/discover", nil, nil)
		if net.localProbes.Load() != 0 {
			t.Fatal("delegated discovery probed the Runner's loopback")
		}
		if res.StatusCode != http.StatusOK || net.discoveryProbes.Load() == 0 {
			t.Fatal("manual discovery did not run on an internal Runner")
		}
	}
	ws, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(env.ts.URL, "http")+"/ws/client", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	start := time.Now()
	res, body = env.apiReq("POST", "/api/network/handover", protocol.HubHandoverRequest{TargetMachineID: "mac-node"}, nil)
	if !handover.IsRetired(env.dataDir) {
		t.Fatalf("source not retired: %d %s", res.StatusCode, body)
	}
	if fence, _ := env.apiReq("PATCH", "/api/network/settings", map[string]string{"workspaceName": "rejected"}, nil); fence.StatusCode != 503 {
		t.Fatal("retired generation accepted writes")
	}
	for _, cfg := range dirs {
		if _, err := os.Stat(filepath.Join(cfg, "hub.yaml")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unexpected local hub.yaml")
		}
	}
	if net.publicProbes.Load() < 3 || net.followerProbes.Load() < 1 {
		t.Fatal("missing gateway retry or follower health check")
	}
	if mode != "normal" && net.confirms.Load() == 0 {
		t.Fatal("missing confirmation RPC")
	}
	var reply protocol.HubHandoverResponse
	if mode == "pending" {
		if time.Since(start) < 15*time.Second {
			t.Fatal("the HTTP wait ended before the reconnect window")
		}
		if res.StatusCode != 503 || !strings.Contains(string(body), "ERR_HANDOVER_COMMIT_PENDING") {
			t.Fatalf("pending: %d %s", res.StatusCode, body)
		}
		var d handover.Decision
		raw, err := os.ReadFile(filepath.Join(env.dataDir, handover.Retired))
		if err != nil || json.Unmarshal(raw, &d) != nil || !d.RunnerOnly || d.Capability == "" {
			t.Fatal("missing pending decision")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if d.Replay(ctx, env.dataDir) == nil {
			t.Fatal("retired pure Hub attempted direct replay")
		}
		select {
		case <-env.srv.Demoted():
			t.Fatal("source demoted before confirmation")
		default:
		}
		// The HTTP request has ended. Let the next reconnect acknowledge the
		// durable decision and finish the same migration without another POST.
		reply.HandoverID, reply.NewHubURL = d.Migration.HandoverID, d.Migration.NewHubURL
		net.allowConfirm.Store(true)
	} else if res.StatusCode != 200 || json.Unmarshal(body, &reply) != nil || !reply.Ready || reply.NewHubURL != "https://orbit.example.ts.net" {
		t.Fatalf("handover: %d %s", res.StatusCode, body)
	}
	select {
	case <-env.srv.Demoted():
	case <-time.After(5 * time.Second):
		t.Fatal("missing demotion")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var frame protocol.HubMigratedFrame
		if json.Unmarshal(data, &frame) == nil && frame.Type == protocol.RunnerMsgHubMigrated {
			if frame.HandoverID != reply.HandoverID || strings.Contains(string(data), "capability") {
				t.Fatal("incorrect broadcast")
			}
			break
		}
	}
	target := net.target.Load()
	if !target.gate.Active() {
		t.Fatal("target not activated")
	}
	var alias string
	if err := target.gate.DB.QueryRow("SELECT COALESCE(json_extract(value_json, '$.hubDisplayAlias'), '') FROM hub_settings WHERE key='network_settings'").Scan(&alias); err != nil || alias != "" {
		t.Fatalf("retiring host alias carried into new generation: %q, %v", alias, err)
	}
	for machine, cfg := range dirs {
		eventually(t, 5*time.Second, func() bool {
			c, e := protocol.LoadRunnerLocalConfig(filepath.Join(cfg, "runner.yaml"))
			return e == nil && c.HubURL == reply.NewHubURL && target.hub.RunnerGateway().IsConnected(machine)
		}, "runner did not follow: "+machine)
	}
	if got := net.sourceDials.Load(); got != 0 {
		t.Fatalf("source Hub made %d outbound requests", got)
	}
}
