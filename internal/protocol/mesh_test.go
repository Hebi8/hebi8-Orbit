package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
)

func TestMeshSpecHeaderRoundTrip(t *testing.T) {
	t.Parallel()
	in := MeshDialSpec{
		Target: "studio",
		Kind:   MeshStreamExec,
		Argv:   []string{"uname", "-a"},
		CWD:    "/tmp",
		Env:    map[string]string{"FOO": "bar"},
		Cols:   120,
		Rows:   40,
	}
	encoded, err := EncodeMeshSpecHeader(in)
	if err != nil {
		t.Fatalf("EncodeMeshSpecHeader: %v", err)
	}
	out, err := DecodeMeshSpecHeader(encoded)
	if err != nil {
		t.Fatalf("DecodeMeshSpecHeader: %v", err)
	}
	if out.Target != in.Target || out.Kind != in.Kind || len(out.Argv) != 2 || out.Cols != 120 || out.Rows != 40 {
		t.Fatalf("unexpected decoded spec: %+v", out)
	}

	bad := MeshDialSpec{Target: "studio", Kind: MeshStreamKind("invalid")}
	badEnc, err := EncodeMeshSpecHeader(bad)
	if err != nil {
		t.Fatalf("EncodeMeshSpecHeader(bad): %v", err)
	}
	if _, err := DecodeMeshSpecHeader(badEnc); err == nil {
		t.Fatal("expected error for invalid mesh stream kind")
	}
	if _, err := DecodeMeshSpecHeader(""); err == nil {
		t.Fatal("expected error for empty mesh spec")
	}
}

func TestMeshFrameCodecAndLimits(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := WriteMeshFrame(&buf, MeshChanData, []byte("hello")); err != nil {
		t.Fatalf("WriteMeshFrame data: %v", err)
	}
	if err := WriteMeshFrame(&buf, MeshChanEOF, nil); err != nil {
		t.Fatalf("WriteMeshFrame eof: %v", err)
	}
	exitBytes, _ := json.Marshal(MeshExitPayload{ExitCode: 42, Message: "done"})
	if err := WriteMeshFrame(&buf, MeshChanExit, exitBytes); err != nil {
		t.Fatalf("WriteMeshFrame exit: %v", err)
	}

	f1, err := ReadMeshFrame(&buf)
	if err != nil || f1.Channel != MeshChanData || string(f1.Payload) != "hello" {
		t.Fatalf("unexpected f1: %+v err=%v", f1, err)
	}
	f2, err := ReadMeshFrame(&buf)
	if err != nil || f2.Channel != MeshChanEOF || len(f2.Payload) != 0 {
		t.Fatalf("unexpected f2: %+v err=%v", f2, err)
	}
	f3, err := ReadMeshFrame(&buf)
	if err != nil || f3.Channel != MeshChanExit {
		t.Fatalf("unexpected f3: %+v err=%v", f3, err)
	}
	var exit MeshExitPayload
	if err := json.Unmarshal(f3.Payload, &exit); err != nil || exit.ExitCode != 42 || exit.Message != "done" {
		t.Fatalf("unexpected exit payload: %+v err=%v", exit, err)
	}

	// Oversized write rejected.
	tooBig := make([]byte, MeshMaxFramePayload+1)
	if err := WriteMeshFrame(io.Discard, MeshChanData, tooBig); !errors.Is(err, ErrMeshFrameTooLarge) {
		t.Fatalf("expected ErrMeshFrameTooLarge on write, got %v", err)
	}

	// Oversized read rejected.
	var hdr [MeshFrameHeaderSize]byte
	hdr[0] = MeshChanData
	binary.BigEndian.PutUint32(hdr[1:MeshFrameHeaderSize], MeshMaxFramePayload+1)
	if _, err := ReadMeshFrame(bytes.NewReader(hdr[:])); !errors.Is(err, ErrMeshFrameTooLarge) {
		t.Fatalf("expected ErrMeshFrameTooLarge on read, got %v", err)
	}
}

func TestMeshConnChunkingAndConcurrency(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	type rwc struct {
		io.Reader
		io.Writer
		io.Closer
	}
	writer := NewMeshConn(rwc{Reader: bytes.NewReader(nil), Writer: pw, Closer: pw})
	reader := NewMeshConn(rwc{Reader: pr, Writer: io.Discard, Closer: pr})

	payload := make([]byte, 1<<20+12345)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(payload)

	errCh := make(chan error, 1)
	go func() {
		defer pw.Close()
		w := writer.DataWriter(MeshChanData)
		if _, err := w.Write(payload); err != nil {
			errCh <- err
			return
		}
		errCh <- writer.WriteEOF()
	}()

	h := sha256.New()
	frames := 0
	for {
		f, err := reader.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if f.Channel == MeshChanEOF {
			break
		}
		if f.Channel != MeshChanData {
			t.Fatalf("unexpected channel %d", f.Channel)
		}
		if len(f.Payload) > MeshMaxFramePayload {
			t.Fatalf("frame exceeded max payload: %d", len(f.Payload))
		}
		h.Write(f.Payload)
		frames++
	}
	if err := <-errCh; err != nil {
		t.Fatalf("writer error: %v", err)
	}
	if frames < 16 {
		t.Fatalf("expected chunked frames, got %d", frames)
	}
	var gotSum [32]byte
	copy(gotSum[:], h.Sum(nil))
	if gotSum != wantSum {
		t.Fatalf("sha256 mismatch: got %x want %x", gotSum, wantSum)
	}

	// Verify concurrent WriteFrame calls do not race or corrupt framing.
	pr2, pw2 := io.Pipe()
	cWrite := NewMeshConn(rwc{Reader: bytes.NewReader(nil), Writer: pw2, Closer: pw2})
	cRead := NewMeshConn(rwc{Reader: pr2, Writer: io.Discard, Closer: pr2})

	const workers = 4
	const perWorker = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			msg := []byte{byte(id), 1, 2, 3}
			for j := 0; j < perWorker; j++ {
				if err := cWrite.WriteFrame(MeshChanData, msg); err != nil {
					t.Errorf("concurrent WriteFrame: %v", err)
					return
				}
			}
		}(i)
	}
	go func() {
		wg.Wait()
		_ = pw2.Close()
	}()

	count := 0
	for {
		f, err := cRead.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("concurrent ReadFrame: %v", err)
		}
		if f.Channel != MeshChanData || len(f.Payload) != 4 {
			t.Fatalf("corrupt frame: %+v", f)
		}
		count++
	}
	if count != workers*perWorker {
		t.Fatalf("got %d frames, want %d", count, workers*perWorker)
	}
}
