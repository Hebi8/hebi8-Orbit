package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// MeshStreamHandler serves a single dedicated binary mesh stream on a target Runner.
type MeshStreamHandler func(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error

// RegisterMeshStreamHandler registers or overrides the handler for a MeshStreamKind.
func (r *Runner) RegisterMeshStreamHandler(kind protocol.MeshStreamKind, fn MeshStreamHandler) {
	r.meshMu.Lock()
	if r.meshHandlers == nil {
		r.meshHandlers = map[protocol.MeshStreamKind]MeshStreamHandler{}
	}
	if fn == nil {
		delete(r.meshHandlers, kind)
	} else {
		r.meshHandlers[kind] = fn
	}
	r.meshMu.Unlock()
}

func (r *Runner) meshHandlerFor(kind protocol.MeshStreamKind) (MeshStreamHandler, bool) {
	r.meshMu.RLock()
	fn, ok := r.meshHandlers[kind]
	r.meshMu.RUnlock()
	if ok && fn != nil {
		return fn, true
	}
	if kind == protocol.MeshStreamPing {
		return defaultMeshPingHandler, true
	}
	return nil, false
}

// defaultMeshPingHandler echoes MeshChanData frames back until MeshChanEOF, then replies MeshChanExit{0}.
func defaultMeshPingHandler(ctx context.Context, mc *protocol.MeshConn, _ protocol.MeshDialSpec) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		frame, err := mc.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch frame.Channel {
		case protocol.MeshChanData:
			if err := mc.WriteFrame(protocol.MeshChanData, frame.Payload); err != nil {
				return err
			}
		case protocol.MeshChanEOF:
			return mc.WriteExit(0, "")
		}
	}
}

func (r *Runner) deriveMeshJoinURL(streamID string) (string, error) {
	rawWS := strings.TrimSpace(r.currentHubWSURL())
	if rawWS == "" {
		return "", errors.New("runner has no configured hubWSURL")
	}
	u, err := url.Parse(rawWS)
	if err != nil {
		return "", fmt.Errorf("invalid hubWSURL: %w", err)
	}
	u.Path = "/api/v1/mesh/join/" + url.PathEscape(streamID)
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func (r *Runner) handleMeshOpenStreamRPC(args map[string]any) (protocol.MeshOpenStreamResult, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return protocol.MeshOpenStreamResult{}, fmt.Errorf("invalid mesh.open_stream args: %w", err)
	}
	var rpc protocol.MeshOpenStreamRPC
	if err := json.Unmarshal(raw, &rpc); err != nil {
		return protocol.MeshOpenStreamResult{}, fmt.Errorf("decode mesh.open_stream: %w", err)
	}
	if strings.TrimSpace(rpc.StreamID) == "" || strings.TrimSpace(rpc.JoinToken) == "" {
		return protocol.MeshOpenStreamResult{}, errors.New("mesh.open_stream missing streamId or joinToken")
	}
	if !rpc.Kind.IsValid() {
		return protocol.MeshOpenStreamResult{}, fmt.Errorf("unsupported mesh stream kind %q", rpc.Kind)
	}
	handler, ok := r.meshHandlerFor(rpc.Kind)
	if !ok {
		return protocol.MeshOpenStreamResult{}, fmt.Errorf("no runner handler registered for mesh stream kind %q", rpc.Kind)
	}
	joinURL, err := r.deriveMeshJoinURL(rpc.StreamID)
	if err != nil {
		return protocol.MeshOpenStreamResult{}, err
	}

	baseCtx := r.runCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.runMeshStream(baseCtx, joinURL, rpc, handler)
	}()

	return protocol.MeshOpenStreamResult{Accepted: true}, nil
}

func (r *Runner) runMeshStream(baseCtx context.Context, joinURL string, rpc protocol.MeshOpenStreamRPC, handler MeshStreamHandler) {
	streamCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+rpc.JoinToken)
	hdr.Set("X-Orbit-Machine-Id", r.cfg.MachineID)

	dialCtx, cancelDial := context.WithTimeout(streamCtx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, joinURL, &websocket.DialOptions{HTTPHeader: hdr})
	cancelDial()
	if err != nil {
		return
	}
	conn.SetReadLimit(-1)
	defer conn.CloseNow()

	nc := websocket.NetConn(streamCtx, conn, websocket.MessageBinary)
	mc := protocol.NewMeshConn(nc)
	_ = handler(streamCtx, mc, rpc.Spec)
	_ = mc.Close()
}
