package protocol

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
)

// RPCMeshOpenStream asks a target Runner to open a dedicated binary WebSocket stream back to Hub.
const RPCMeshOpenStream = "mesh.open_stream"

// MeshSpecHeader carries a base64url-encoded JSON MeshDialSpec on /api/v1/mesh/dial.
const MeshSpecHeader = "X-Orbit-Mesh-Spec"

// MeshStreamKind identifies the logical protocol carried inside a dedicated mesh stream.
type MeshStreamKind string

const (
	MeshStreamExec   MeshStreamKind = "exec"
	MeshStreamPTY    MeshStreamKind = "pty"
	MeshStreamCPPush MeshStreamKind = "cp_push"
	MeshStreamCPPull MeshStreamKind = "cp_pull"
	MeshStreamTCP    MeshStreamKind = "tcp"
	MeshStreamPing   MeshStreamKind = "ping"
)

var AllMeshStreamKinds = []MeshStreamKind{
	MeshStreamExec,
	MeshStreamPTY,
	MeshStreamCPPush,
	MeshStreamCPPull,
	MeshStreamTCP,
	MeshStreamPing,
}

func (k MeshStreamKind) IsValid() bool {
	return slices.Contains(AllMeshStreamKinds, k)
}

// MeshDialSpec describes the stream a caller wants to open to a target node.
type MeshDialSpec struct {
	Target  string            `json:"target,omitempty"`
	Kind    MeshStreamKind    `json:"kind"`
	Argv    []string          `json:"argv,omitempty"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cols    int               `json:"cols,omitempty"`
	Rows    int               `json:"rows,omitempty"`
	Path    string            `json:"path,omitempty"`
	Host    string            `json:"host,omitempty"`
	Port    int               `json:"port,omitempty"`
	Mode    uint32            `json:"mode,omitempty"`
	Options map[string]any    `json:"options,omitempty"`
}

// MaxMeshDialSpecBytes caps decoded MeshDialSpec JSON payload size before forwarding over control WS RPC.
const MaxMeshDialSpecBytes = 8 * 1024

// ErrMeshSpecTooLarge is returned when a MeshDialSpec exceeds MaxMeshDialSpecBytes.
var ErrMeshSpecTooLarge = errors.New("mesh spec exceeds maximum allowed size")

// EncodeMeshSpecHeader serializes spec as a base64url-encoded JSON header value.
func EncodeMeshSpecHeader(spec MeshDialSpec) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeMeshSpecHeader parses a base64url-encoded JSON MeshDialSpec header/query value.
func DecodeMeshSpecHeader(encoded string) (MeshDialSpec, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return MeshDialSpec{}, errors.New("empty mesh spec")
	}
	maxEncoded := ((MaxMeshDialSpecBytes + 2) / 3) * 4
	if len(encoded) > maxEncoded+4 {
		return MeshDialSpec{}, fmt.Errorf("%w (%d bytes max)", ErrMeshSpecTooLarge, MaxMeshDialSpecBytes)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		// Accept padded base64url as well.
		raw, err = base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			return MeshDialSpec{}, fmt.Errorf("invalid base64url mesh spec: %w", err)
		}
	}
	if len(raw) > MaxMeshDialSpecBytes {
		return MeshDialSpec{}, fmt.Errorf("%w (%d bytes max)", ErrMeshSpecTooLarge, MaxMeshDialSpecBytes)
	}
	var spec MeshDialSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return MeshDialSpec{}, fmt.Errorf("invalid mesh spec json: %w", err)
	}
	if !spec.Kind.IsValid() {
		return MeshDialSpec{}, fmt.Errorf("unsupported mesh stream kind %q", spec.Kind)
	}
	return spec, nil
}

// MeshOpenStreamRPC is the payload Hub sends over control WS RPC "mesh.open_stream".
type MeshOpenStreamRPC struct {
	StreamID  string         `json:"streamId"`
	JoinToken string         `json:"joinToken"`
	Kind      MeshStreamKind `json:"kind"`
	Spec      MeshDialSpec   `json:"spec"`
}

// MeshOpenStreamResult is the immediate acknowledgement returned by the target Runner.
type MeshOpenStreamResult struct {
	Accepted bool   `json:"accepted"`
	Message  string `json:"message,omitempty"`
}

// Binary multiplexed frame channels: [1-byte channel][4-byte big-endian length][payload].
const (
	MeshChanData   byte = 0x01
	MeshChanStderr byte = 0x02
	MeshChanResize byte = 0x03
	MeshChanSignal byte = 0x04
	MeshChanEOF    byte = 0x05
	MeshChanExit   byte = 0x06

	MeshFrameHeaderSize = 5
	MeshMaxFramePayload = 64 << 10 // 64 KiB max payload per multiplexed frame
)

// ErrMeshFrameTooLarge is returned when encoding or decoding a frame exceeding MeshMaxFramePayload.
var ErrMeshFrameTooLarge = fmt.Errorf("mesh frame payload exceeds %d bytes", MeshMaxFramePayload)

// MeshResizePayload describes a terminal resize event sent on MeshChanResize.
type MeshResizePayload struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// MeshExitPayload describes stream termination sent on MeshChanExit.
type MeshExitPayload struct {
	ExitCode int    `json:"exitCode"`
	Message  string `json:"message,omitempty"`
}

// MeshFrame is one decoded multiplexed frame.
type MeshFrame struct {
	Channel byte
	Payload []byte
}

// WriteMeshFrame writes a single framed message to w.
func WriteMeshFrame(w io.Writer, channel byte, payload []byte) error {
	if len(payload) > MeshMaxFramePayload {
		return ErrMeshFrameTooLarge
	}
	buf := make([]byte, MeshFrameHeaderSize+len(payload))
	buf[0] = channel
	binary.BigEndian.PutUint32(buf[1:MeshFrameHeaderSize], uint32(len(payload)))
	copy(buf[MeshFrameHeaderSize:], payload)
	_, err := w.Write(buf)
	return err
}

// ReadMeshFrame reads a single framed message from r, rejecting oversized payloads.
func ReadMeshFrame(r io.Reader) (MeshFrame, error) {
	var hdr [MeshFrameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return MeshFrame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[1:MeshFrameHeaderSize])
	if n > MeshMaxFramePayload {
		return MeshFrame{}, ErrMeshFrameTooLarge
	}
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return MeshFrame{}, err
		}
	}
	return MeshFrame{
		Channel: hdr[0],
		Payload: payload,
	}, nil
}

// MeshConn wraps a bidirectional byte stream with mutex-serialized multiplexed mesh framing.
type MeshConn struct {
	rwc     io.ReadWriteCloser
	writeMu sync.Mutex
}

// NewMeshConn constructs a MeshConn around rwc.
func NewMeshConn(rwc io.ReadWriteCloser) *MeshConn {
	return &MeshConn{rwc: rwc}
}

// WriteFrame writes a single frame safely under writeMu.
func (c *MeshConn) WriteFrame(channel byte, payload []byte) error {
	if len(payload) > MeshMaxFramePayload {
		return ErrMeshFrameTooLarge
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return WriteMeshFrame(c.rwc, channel, payload)
}

// ReadFrame reads the next frame from the underlying stream.
func (c *MeshConn) ReadFrame() (MeshFrame, error) {
	return ReadMeshFrame(c.rwc)
}

// WriteData writes raw bytes on MeshChanData, automatically chunking at MeshMaxFramePayload.
func (c *MeshConn) WriteData(p []byte) (int, error) {
	return c.writeChunked(MeshChanData, p)
}

// WriteStderr writes raw bytes on MeshChanStderr, automatically chunking at MeshMaxFramePayload.
func (c *MeshConn) WriteStderr(p []byte) (int, error) {
	return c.writeChunked(MeshChanStderr, p)
}

func (c *MeshConn) writeChunked(channel byte, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(p) {
		end := total + MeshMaxFramePayload
		if end > len(p) {
			end = len(p)
		}
		if err := c.WriteFrame(channel, p[total:end]); err != nil {
			return total, err
		}
		total = end
	}
	return total, nil
}

// WriteResize writes a JSON terminal resize event on MeshChanResize.
func (c *MeshConn) WriteResize(cols, rows int) error {
	raw, err := json.Marshal(MeshResizePayload{Cols: cols, Rows: rows})
	if err != nil {
		return err
	}
	return c.WriteFrame(MeshChanResize, raw)
}

// WriteSignal writes a signal name/identifier on MeshChanSignal.
func (c *MeshConn) WriteSignal(sig string) error {
	return c.WriteFrame(MeshChanSignal, []byte(sig))
}

// WriteEOF sends a clean half-close marker on MeshChanEOF.
func (c *MeshConn) WriteEOF() error {
	return c.WriteFrame(MeshChanEOF, nil)
}

// WriteExit sends a terminal exit status on MeshChanExit.
func (c *MeshConn) WriteExit(exitCode int, message string) error {
	raw, err := json.Marshal(MeshExitPayload{ExitCode: exitCode, Message: message})
	if err != nil {
		return err
	}
	return c.WriteFrame(MeshChanExit, raw)
}

// DataWriter returns an io.Writer that chunks writes onto channel.
func (c *MeshConn) DataWriter(channel byte) io.Writer {
	return meshChannelWriter{conn: c, channel: channel}
}

type meshChannelWriter struct {
	conn    *MeshConn
	channel byte
}

func (w meshChannelWriter) Write(p []byte) (int, error) {
	return w.conn.writeChunked(w.channel, p)
}

// Close closes the underlying stream.
func (c *MeshConn) Close() error {
	return c.rwc.Close()
}
