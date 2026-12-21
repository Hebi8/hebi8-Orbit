package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/oklog/ulid/v2"
)

func (s *Server) enterWrite() bool {
	s.writeGate.RLock()
	if s.fenced.Load() {
		s.writeGate.RUnlock()
		return false
	}
	return true
}

func (s *Server) fenceRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (isWriteMethod(r.Method) || strings.HasPrefix(r.URL.Path, "/api/hebi8/")) && r.URL.Path != "/api/network/handover" {
			if !s.enterWrite() {
				writeAPIError(w, 503, "ERR_HANDOVER_FENCED", "Hub handover in progress")
				return
			}
			defer s.writeGate.RUnlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) blockers(ctx context.Context) ([]protocol.HandoverBlocker, error) {
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT DISTINCT t.task_id,t.title,coalesce(a.state,t.state) FROM tasks t LEFT JOIN attempts a ON a.task_id=t.task_id AND a.state IN ('leased','preparing','running','waiting_resource','waiting_approval','swarm_monitoring') WHERE a.attempt_id IS NOT NULL OR t.state IN ('queued','running','waiting_resource','waiting_approval') ORDER BY t.task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.HandoverBlocker
	for rows.Next() {
		var b protocol.HandoverBlocker
		if err = rows.Scan(&b.TaskID, &b.Title, &b.State); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if b, ok := s.activeFleetUpdateBlocker(); ok {
		out = append(out, b)
	}
	return out, nil
}

func (s *Server) handleHubHandover(w http.ResponseWriter, r *http.Request) {
	var req protocol.HubHandoverRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&req) != nil || req.TargetMachineID == "" {
		writeAPIError(w, 400, "ERR_INVALID_HANDOVER", "targetMachineId required")
		return
	}
	if !s.handoverMu.TryLock() {
		writeAPIError(w, 409, "ERR_HANDOVER_BUSY", "handover in progress")
		return
	}
	defer s.handoverMu.Unlock()
	if s.fenced.Load() {
		writeAPIError(w, 409, "ERR_HANDOVER_FENCED", "source is fenced")
		return
	}
	ctx := r.Context()
	reply := protocol.HubHandoverResponse{TargetMachineID: req.TargetMachineID}
	localID := ""
	validate := func() bool {
		boot, err := s.store.Bootstrap(ctx, s.effectiveYAMLMachines())
		if err != nil {
			writeAPIError(w, 500, "ERR_HANDOVER_PREFLIGHT", err.Error())
			return false
		}
		localID = ""
		reply.Reason = "target is not registered"
		for _, m := range boot.Machines {
			if m.TransportMode == protocol.TransportLocalWS {
				localID = m.MachineID
			}
			if m.MachineID == req.TargetMachineID {
				switch {
				case m.TransportMode == protocol.TransportLocalWS:
					reply.Reason = "target is the current Hub"
				case m.TransportMode == protocol.TransportSSHOutbound:
					reply.Reason = "ssh_outbound cannot host the Hub"
				case m.Role != protocol.MachineRoleFull:
					reply.Reason = "target is not a full node"
				case !s.runners.IsConnected(m.MachineID):
					reply.Reason = "target Runner is offline"
				default:
					reply.Reason = ""
				}
			}
		}
		if reply.Reason != "" {
			writeJSON(w, 409, reply)
			return false
		}
		reply.Blockers, err = s.blockers(ctx)
		if err != nil {
			writeAPIError(w, 500, "ERR_HANDOVER_PREFLIGHT", err.Error())
			return false
		}
		if len(reply.Blockers) > 0 {
			reply.Reason = "active work"
			writeJSON(w, 409, reply)
			return false
		}
		return true
	}
	if !validate() {
		return
	}
	id := ulid.Make().String()
	call := func(ctx context.Context, op, phase string, args map[string]any) (map[string]any, error) {
		if args == nil {
			args = map[string]any{}
		}
		args["handoverId"] = id
		args["phase"] = phase
		res, err := s.runners.CallRPC(ctx, req.TargetMachineID, op, args, time.Minute)
		if err != nil {
			return nil, err
		}
		if !res.OK {
			return nil, fmt.Errorf("%s: %s", phase, res.Error)
		}
		return res.Data, nil
	}
	meta, err := call(ctx, protocol.RPCHandoverPrepare, "inspect", nil)
	origin, _ := meta["newHubUrl"].(string)
	if err == nil {
		origin, err = protocol.MigrationOrigin(origin)
	}
	if err != nil {
		writeAPIError(w, 409, "ERR_HANDOVER_TARGET", err.Error())
		return
	}
	reply.NewHubURL = origin
	if req.DryRun {
		reply.Ready = true
		writeJSON(w, 200, reply)
		return
	}

	// Close intake first, then drain admitted operations before reserving the WAL writer.
	s.fenced.Store(true)
	s.writeGate.Lock()
	s.writeGate.Unlock()
	s.ryugi.DrainInFlight()
	s.ryugi.registrationMu.Lock()
	s.ryugi.registrationMu.Unlock()
	committed := false
	busFenced := false
	defer func() {
		if !committed {
			if busFenced && s.bus != nil {
				unfenceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = s.bus.SetFence(unfenceCtx, false)
				cancel()
			}
			s.fenced.Store(false)
		}
	}()
	if s.bus != nil && s.bus.Enabled() {
		if fErr := s.bus.SetFence(ctx, true); fErr != nil {
			writeAPIError(w, 500, "ERR_HANDOVER_SNAPSHOT", fmt.Sprintf("fence session bus: %v", fErr))
			return
		}
		busFenced = true
	}
	writer, err := s.store.WriteDB().Conn(ctx)
	if err != nil {
		writeAPIError(w, 500, "ERR_HANDOVER_SNAPSHOT", err.Error())
		return
	}
	defer writer.Close()
	if !validate() {
		return
	}
	s.runners.mu.RLock()
	var ids []string
	for mid := range s.runners.conns {
		ids = append(ids, mid)
	}
	s.runners.mu.RUnlock()

	tmp, err := os.MkdirTemp("", "orbit-handover-")
	if err != nil {
		writeAPIError(w, 500, "ERR_HANDOVER_SNAPSHOT", err.Error())
		return
	}
	defer os.RemoveAll(tmp)
	var busSnapPath string
	if s.bus != nil {
		candidate := filepath.Join(tmp, "bus.db")
		ok, bErr := s.bus.SnapshotTo(ctx, candidate)
		if bErr != nil {
			writeAPIError(w, 500, "ERR_HANDOVER_SNAPSHOT", fmt.Sprintf("snapshot session bus: %v", bErr))
			return
		}
		if ok {
			busSnapPath = candidate
		}
	}
	file, digest, err := handover.Bundle(ctx, writer, s.hubConfigSnapshot(), tmp, busSnapPath)
	if err != nil {
		writeAPIError(w, 500, "ERR_HANDOVER_SNAPSHOT", err.Error())
		return
	}
	key, digestKey, err := handover.NewCapability()
	if err != nil {
		writeAPIError(w, 500, "ERR_HANDOVER_PREPARE", err.Error())
		return
	}
	_, err = call(ctx, protocol.RPCHandoverPrepare, "begin", map[string]any{"newHubUrl": origin, "commitDigest": digestKey})
	if err == nil {
		err = transferChunks(file, func(raw []byte) error {
			_, e := call(ctx, protocol.RPCHandoverPrepare, "chunk", map[string]any{"data": base64.StdEncoding.EncodeToString(raw)})
			return e
		})
	}
	cfg := s.hubConfigSnapshot()
	desktopDir := s.sourceRunnerDir
	if filepath.Base(filepath.Dir(desktopDir)) == "remotes" {
		desktopDir = filepath.Dir(filepath.Dir(desktopDir))
	}
	clientPath := filepath.Join(desktopDir, "client.yaml")
	desktopID := ""
	if _, e := os.Stat(clientPath); e == nil {
		desktopID = localID
	} else if !os.IsNotExist(e) {
		err = e
	}
	var sealed map[string]any
	if err == nil {
		sealed, err = call(ctx, protocol.RPCHandoverPrepare, "seal", map[string]any{"sha256": digest, "desktopMachine": desktopID})
	}
	if err == nil {
		_, err = call(ctx, protocol.RPCHandoverActivate, "start", nil)
	}
	frame := protocol.HubMigratedFrame{Type: protocol.RunnerMsgHubMigrated, HandoverID: id, TargetMachineID: req.TargetMachineID, NewHubURL: origin}
	token, _ := sealed["clientToken"].(string)
	decision := handover.Decision{Migration: frame, Capability: key, DesktopToken: token, OldURL: cfg.HubOrigin, RunnerOnly: localID == ""}
	if err == nil && localID != "" && !s.runners.IsConnected(localID) {
		decision.StartRunner = true
		decision.SourceRunnerDir = s.sourceRunnerDir
		decision.SourceMachineID = localID
		if _, e := os.Stat(filepath.Join(s.sourceRunnerDir, "runner.token")); e != nil {
			err = fmt.Errorf("local runner cannot be restarted: %w", e)
		}
	}
	if cfg.ConfigDir == s.sourceRunnerDir {
		decision.OldURL = "http://" + cfg.ListenAddr
	}
	if desktopID != "" {
		decision.ClientPath = clientPath
	}
	if err == nil {
		for _, mid := range ids {
			res, e := s.runners.CallRPC(ctx, mid, protocol.RPCHandoverPrepare, map[string]any{"handoverId": id, "phase": "follow", "newHubUrl": origin, "targetMachineId": req.TargetMachineID}, 10*time.Second)
			if e != nil {
				err = e
				break
			}
			if !res.OK {
				err = fmt.Errorf("runner %s cannot follow migration: %s", mid, res.Error)
				break
			}
		}
	}
	if err == nil {
		err = decision.Save(cfg.DataDir)
		// A directory fsync error can follow a successful rename. Leave the source
		// fenced until restart can determine whether the decision survived.
		if err != nil && handover.IsRetired(cfg.DataDir) {
			committed = true
			_ = s.store.WriteDB().Close()
			writeAPIError(w, 503, "ERR_HANDOVER_COMMIT_PENDING", err.Error())
			return
		}
	}
	if err != nil {
		rollback, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, rbErr := call(rollback, protocol.RPCHandoverRollback, "discard", nil)
		if rbErr != nil {
			err = fmt.Errorf("%w (standby cleanup pending: %v)", err, rbErr)
		}
		writeAPIError(w, 502, "ERR_HANDOVER_FAILED", err.Error())
		return
	}
	committed = true
	// The durable decision precedes target writes. Lost acknowledgements cannot un-fence this generation.
	if s.bus != nil {
		s.bus.Stop()
	}
	_ = s.store.WriteDB().Close()
	_, err = call(context.Background(), protocol.RPCHandoverActivate, "commit", nil)
	if err != nil {
		// A lost acknowledgement must never reopen the retired generation.
		err = s.confirmViaRunners(decision, ids)
	}
	if err == nil {
		err = decision.Complete(cfg.DataDir)
	} else if !decision.RunnerOnly {
		err = decision.Replay(s.lifeCtx, cfg.DataDir)
	}
	if err != nil {
		if decision.RunnerOnly {
			s.awaitRunnerConfirmation(decision)
		}
		writeAPIError(w, 503, "ERR_HANDOVER_COMMIT_PENDING", err.Error())
		return
	}
	reply.Ready = true
	reply.HandoverID = id
	writeJSON(w, 200, reply)
	s.demote(frame)
}

func (s *Server) demote(frame protocol.HubMigratedFrame) {
	s.demoteOnce.Do(func() {
		s.commitRelay.Store(nil)
		s.broadcastMigration(frame)
		close(s.demoted)
	})
}

const handoverConfirmWindow = 15 * time.Second

// NewRetiredRelay restores only Runner authentication and the pending confirmation.
// The retired generation never initializes a router for normal Hub traffic or starts services.
func NewRetiredRelay(ctx context.Context, cfg protocol.HubConfig, st *store.Store, decision handover.Decision) (*Server, error) {
	machines, err := protocol.LoadMachinesConfig(filepath.Join(cfg.ConfigDir, "machines.yaml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s := &Server{
		hubCfg: cfg, store: st, yamlMachines: machines,
		demoted: make(chan struct{}), runners: NewRunnerGateway(),
	}
	s.fenced.Store(true)
	if err := s.refreshEffectiveRegistry(ctx); err != nil {
		return nil, err
	}
	s.lifeCtx, s.lifeCancel = context.WithCancel(ctx)
	s.awaitRunnerConfirmation(decision)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/runner", s.handleRunnerWS)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_HANDOVER_FENCED", "Hub generation retired")
	})
	s.router = mux
	return s, nil
}

// Reconnecting Runners may confirm a durable decision even after the HTTP caller leaves.
type handoverRelay struct {
	ctx       context.Context
	args      map[string]any
	confirmed chan struct{}
}

func (s *Server) installCommitRelay(decision handover.Decision) *handoverRelay {
	f := decision.Migration
	relay := &handoverRelay{
		ctx: s.lifeCtx, confirmed: make(chan struct{}, 1),
		args: map[string]any{
			"phase": "confirm", "handoverId": f.HandoverID, "newHubUrl": f.NewHubURL,
			"targetMachineId": f.TargetMachineID, "capability": decision.Capability,
		},
	}
	s.commitRelay.Store(relay)
	return relay
}

func (s *Server) confirmViaRunners(decision handover.Decision, ids []string) error {
	relay := s.installCommitRelay(decision)
	ctx, cancel := context.WithTimeout(s.lifeCtx, handoverConfirmWindow)
	defer cancel()
	for _, id := range ids {
		s.startBG(func() {
			res, err := s.runners.CallRPC(ctx, id, protocol.RPCHandoverActivate, relay.args, handoverConfirmWindow)
			if err == nil && res.OK {
				relay.acknowledge()
			}
		})
	}
	select {
	case <-relay.confirmed:
		return nil
	case <-ctx.Done():
		if !decision.RunnerOnly {
			s.commitRelay.Store(nil)
		}
		return fmt.Errorf("no Runner confirmed the handover: %w", ctx.Err())
	}
}

// The HTTP wait and this worker consume the same buffered acknowledgement in
// sequence. A confirmation racing the deadline must survive the transition.
func (s *Server) awaitRunnerConfirmation(decision handover.Decision) {
	relay := s.commitRelay.Load()
	if relay == nil {
		relay = s.installCommitRelay(decision)
	}
	s.startBG(func() {
		for {
			select {
			case <-relay.ctx.Done():
				return
			case <-relay.confirmed:
				if err := decision.Complete(s.hubConfigSnapshot().DataDir); err != nil {
					log.Printf("persist confirmed handover: %v", err)
					continue
				}
				s.demote(decision.Migration)
				return
			}
		}
	})
}

func (r *handoverRelay) acknowledge() {
	select {
	case r.confirmed <- struct{}{}:
	default: // Another Runner has already confirmed the same generation.
	}
}

func (r *handoverRelay) confirm(conn *websocket.Conn) {
	ctx, cancel := context.WithTimeout(r.ctx, handoverConfirmWindow)
	defer cancel()
	req := protocol.RunnerRPCFrame{
		Type: protocol.RunnerMsgRPC, RequestID: "rpc_" + ulid.Make().String(),
		Op: protocol.RPCHandoverActivate, Args: r.args,
	}
	if err := wsjson.Write(ctx, conn, req); err != nil {
		return
	}
	var reply protocol.RunnerRPCResultFrame
	if err := wsjson.Read(ctx, conn, &reply); err == nil && reply.Type == protocol.RunnerMsgRPCResult && reply.RequestID == req.RequestID && reply.OK {
		r.acknowledge()
	}
}

func transferChunks(path string, send func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 512<<10)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if e := send(buf[:n]); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
func (s *Server) broadcastMigration(f protocol.HubMigratedFrame) {
	s.runners.mu.RLock()
	var runners []*runnerConn
	for _, r := range s.runners.conns {
		runners = append(runners, r)
	}
	s.runners.mu.RUnlock()
	for _, r := range runners {
		_ = r.sendJSONSync(f, nil, nil)
	}
	s.clientWSMu.Lock()
	var clients []*clientWSConn
	for c := range s.clientWSConns {
		clients = append(clients, c)
	}
	s.clientWSMu.Unlock()
	for _, c := range clients {
		_ = c.writeData(f, nil)
	}
}
func (s *Server) Demoted() <-chan struct{} { return s.demoted }
