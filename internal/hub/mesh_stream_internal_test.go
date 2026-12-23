package hub

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestMesh_PendingAbortAndStaleRoleFallbackR2(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// R2 #2: pendingMeshStream direct pointer abort after claim blocks takeConn.
	pReg := newMeshPendingRegistry()
	p := &pendingMeshStream{
		streamID:        "r2-abort-stream",
		joinToken:       "r2-abort-token",
		callerMachineID: "studio-full",
		targetMachineID: "vps-worker",
		kind:            protocol.MeshStreamPing,
		expiresAt:       time.Now().Add(10 * time.Second),
		ready:           make(chan struct{}),
	}
	pReg.register(p)
	claimed, ok := pReg.claim("r2-abort-stream", "r2-abort-token")
	if !ok || claimed != p {
		t.Fatalf("expected pending claim to succeed")
	}
	pReg.remove("r2-abort-stream")
	p.abort()
	select {
	case <-p.ready:
	default:
		t.Fatal("expected p.ready closed after p.abort()")
	}
	if _, ok := p.takeConn(); ok {
		t.Fatal("expected takeConn to fail after p.abort()")
	}

	// R2 #3: Stale s.machines.Machines entry for a non-YAML machine must NOT bypass fail-closed lookup after SQLite removal.
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "orbit.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := &Server{
		store:        st,
		meshGate:     newMeshElevationGate(),
		yamlMachines: protocol.MachinesConfig{Machines: map[string]protocol.MachineConfig{}},
		machines:     protocol.MachinesConfig{Machines: map[string]protocol.MachineConfig{"ghost-paired": {DisplayName: "ghost-paired", Transport: protocol.TransportRemoteWS}}},
	}
	if _, err := srv.lookupMachineRole(ctx, "ghost-paired"); !errors.Is(err, errMeshMachineUnknown) {
		t.Fatalf("expected errMeshMachineUnknown for non-YAML machine absent from boot.Machines, got %v", err)
	}

	// R2 #4: Mid-handshake cancellation hook aborts pending stream immediately when target is removed.
	pMid := &pendingMeshStream{
		streamID:        "r2-mid-handshake",
		joinToken:       "r2-mid-token",
		callerMachineID: "studio-full",
		targetMachineID: "r2-temp-target",
		kind:            protocol.MeshStreamPing,
		expiresAt:       time.Now().Add(10 * time.Second),
		ready:           make(chan struct{}),
	}
	midCtx, midCancel := context.WithCancel(ctx)
	unregMid := srv.meshGate.RegisterStream(pMid.callerMachineID, pMid.targetMachineID, pMid.streamID, midCancel)
	defer unregMid()
	stopMid := context.AfterFunc(midCtx, func() { pMid.abort() })
	defer stopMid()
	if n := srv.meshGate.CloseStreamsForMachine("r2-temp-target"); n != 1 {
		t.Fatalf("expected 1 pending stream cancelled for r2-temp-target, got %d", n)
	}
	select {
	case <-pMid.ready:
	case <-time.After(1 * time.Second):
		t.Fatal("pending stream was not aborted on CloseStreamsForMachine")
	}
}
