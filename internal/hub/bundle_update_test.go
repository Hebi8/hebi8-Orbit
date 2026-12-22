package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func TestFleetAppBundle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		target          protocol.UpdateTarget
		changedManifest bool
	}{
		{"fleet", protocol.UpdateTargetAll, false},
		{"machine", protocol.UpdateTargetMachine, false},
		{"changed manifest", protocol.UpdateTargetAll, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tag = "v0.4.0"
			const id = "mac-node"
			const prefix = "/Hebi8/hebi8-Orbit/releases/download/" + tag + "/"
			const name = "h8o-client-v0.4.0-darwin-arm64.zip"
			sha := fmt.Sprintf("%x", sha256.Sum256([]byte("bundle")))
			manifestSHA := sha
			if tc.changedManifest {
				manifestSHA = strings.Repeat("a", 64)
			}
			releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != prefix+"SHA256SUMS.txt" {
					t.Errorf("unexpected Hub download %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				fmt.Fprintln(w, manifestSHA, name)
			}))
			defer releases.Close()
			srv, st, cancel := newUpdateTestServer(t, tag, "", nil)
			defer func() { cancel(); srv.Shutdown(); st.Close() }()
			srv.updates.mu.Lock()
			srv.updates.config.AutoCheck = false
			srv.updates.client = updater.Client{BaseURL: releases.URL, HTTP: releases.Client()}
			srv.updates.reconnectInterval = 5 * time.Millisecond
			srv.updates.reconnectTimeout = 2 * time.Second
			srv.updates.mu.Unlock()
			if err := st.SyncRegistry(t.Context(), t.TempDir(), protocol.ProjectsConfig{SchemaVersion: 1}, protocol.MachinesConfig{
				SchemaVersion: 1, Machines: map[string]protocol.MachineConfig{id: {DisplayName: "Mac", Transport: protocol.TransportRemoteWS}},
			}); err != nil {
				t.Fatal(err)
			}
			connect := func(instance, version, arch string) *runnerConn {
				caps := []string{protocol.RunnerCapAppBundle}
				if _, err := st.ReconcileRunnerHello(t.Context(), protocol.RunnerHelloFrame{
					ProtocolVersion: 1, MachineID: id, RunnerInstanceID: instance, RunnerVersion: version, OS: "darwin", Arch: arch, Capabilities: caps,
				}, 45000); err != nil {
					t.Fatal(err)
				}
				rc := newRunnerConn(id, instance, nil, caps, nil)
				rc.goos, rc.arch = "darwin", arch
				srv.runners.register(rc)
				return rc
			}
			node := func() protocol.NodeUpdateStatus {
				for _, n := range srv.updateStatus(t.Context()).Nodes {
					if n.MachineID == id {
						return n
					}
				}
				t.Fatal("missing Mac")
				return protocol.NodeUpdateStatus{}
			}
			if node().CanSelfUpdate {
				t.Fatal("offline Mac is eligible")
			}
			intel := connect("intel", "v0.3.9", "amd64")
			if n := node(); n.CanSelfUpdate || !n.AppBundle {
				t.Fatalf("unsupported app platform: %+v", n)
			}
			srv.runners.unregister(intel)
			old := connect("old", "v0.3.9", "arm64")
			defer srv.runners.unregister(old)
			if n := node(); !n.CanSelfUpdate || !n.AppBundle || !n.Online || n.IsPrimaryHub {
				t.Fatalf("expected online app Runner: %+v", n)
			}
			base := releases.URL + prefix
			rel := &protocol.ReleaseInfo{Tag: tag, ChecksumsURL: base + "SHA256SUMS.txt", Assets: []protocol.ReleaseAsset{
				{Name: updater.AssetName("core", tag, "darwin", "arm64"), URL: base + "core.tar.gz"},
			}}
			srv.updates.mu.Lock()
			srv.updates.latest = rel
			srv.updates.mu.Unlock()
			if node().CanSelfUpdate {
				t.Fatal("app Runner must not use a standalone core archive")
			}
			srv.updates.mu.Lock()
			rel.Assets = append(rel.Assets, protocol.ReleaseAsset{Name: name, URL: base + name, SHA256: sha})
			srv.updates.mu.Unlock()
			if n := node(); !n.UpdateAvailable || !n.CanSelfUpdate {
				t.Fatalf("missing app update: %+v", n)
			}
			req := protocol.TriggerUpdateRequest{Target: tc.target, Version: tag}
			if tc.target == protocol.UpdateTargetMachine {
				req.MachineID = id
			}
			body, _ := json.Marshal(req)
			w := httptest.NewRecorder()
			srv.handleUpdateApply(w, httptest.NewRequest("POST", "/api/v1/updates/apply", bytes.NewReader(body)))
			var accepted protocol.TriggerUpdateResponse
			if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &accepted) != nil || accepted.Job.MachineID != req.MachineID {
				t.Fatalf("unexpected response %d %s", w.Code, w.Body)
			}
			if !tc.changedManifest {
				for _, want := range []string{"self_update", "self_update_restart"} {
					select {
					case frame := <-old.sendCh:
						var rpc protocol.RunnerRPCFrame
						if err := json.Unmarshal(frame.data, &rpc); err != nil || rpc.Op != want {
							t.Fatalf("expected %s, got %s", want, frame.data)
						}
						if want == "self_update" && (rpc.Args["assetUrl"] != base+name || rpc.Args["assetName"] != name ||
							rpc.Args["bundleUpdate"] != true || rpc.Args["skipHub"] != false || rpc.Args["sha256"] != sha ||
							rpc.Args["checksumsUrl"] != rel.ChecksumsURL || rpc.Args["version"] != tag) {
							t.Fatalf("wrong app RPC: %+v", rpc)
						}
						old.resolveRPC(protocol.RunnerRPCResultFrame{RequestID: rpc.RequestID, OK: true})
					case <-time.After(2 * time.Second):
						t.Fatalf("missing %s: %+v", want, node())
					}
				}
				srv.runners.unregister(old)
				deadline := time.Now().Add(time.Second)
				for node().State != protocol.UpdateRestarting && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if n := node(); !n.AppBundle || n.Online || n.State != protocol.UpdateRestarting {
					t.Fatalf("lost bundle identity during restart: %+v", n)
				}
				fresh := connect("new", tag, "arm64")
				defer srv.runners.unregister(fresh)
			}
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				status := srv.updateStatus(t.Context())
				job := status.FleetJob
				if job.State == protocol.UpdateSucceeded || job.State == protocol.UpdateFailed {
					n := node()
					if tc.changedManifest {
						if job.State != protocol.UpdateFailed || n.State != protocol.UpdateFailed ||
							!strings.Contains(n.Detail, "checksum changed") || len(old.sendCh) != 0 {
							t.Fatalf("changed checksum dispatched an RPC: %+v %+v", job, n)
						}
					} else if job.State != protocol.UpdateSucceeded || n.State != protocol.UpdateSucceeded || n.UpdateAvailable || n.CurrentVersion != tag {
						t.Fatalf("app update did not finish: %+v %+v", job, n)
					}
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("job did not finish: %+v", node())
		})
	}
}
