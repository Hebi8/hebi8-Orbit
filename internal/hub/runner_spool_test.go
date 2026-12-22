package hub

import (
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSpoolRejectsStaleConnectionsAndWrongInstance(t *testing.T) {
	t.Parallel()
	gateway := NewRunnerGateway()
	first := newRunnerConn("mac-node", "same", nil, nil, nil)
	second := newRunnerConn("mac-node", "same", nil, nil, nil)
	gateway.register(first)
	pending := 7
	gateway.recordSpool(first, "same", &pending, nil)
	gateway.register(second)
	gateway.recordSpool(first, "same", nil, &pending)
	gateway.recordSpool(second, "wrong", &pending, nil)
	latest := protocol.MachineView{MachineID: "mac-node", TransportMode: protocol.TransportRemoteWS}
	gateway.enrichSpool(&latest)
	if latest.Spool != nil || gateway.unregister(first) {
		t.Fatal("stale connection or instance affected the new connection")
	}
	gateway.recordSpool(second, "same", nil, &pending)
	gateway.unregister(second)
	gateway.recordSpool(second, "same", &pending, nil)
	gateway.enrichSpool(&latest)
	if latest.Spool == nil || latest.Spool.BusSpoolPending != nil || latest.Spool.OutboxPending == nil ||
		*latest.Spool.OutboxPending != pending || latest.Spool.Connected {
		t.Fatalf("bad offline partial sample: %+v", latest.Spool)
	}
}
