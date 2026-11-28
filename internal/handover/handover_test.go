package handover

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestReplayCommittedDecision(t *testing.T) {
	dir := t.TempDir()
	generation := filepath.Join(dir, "aux-node")
	if err := os.MkdirAll(filepath.Join(generation, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	key, digest, err := NewCapability()
	if err != nil {
		t.Fatal(err)
	}
	if err = Record(filepath.Join(generation, "commit-digest"), digest); err != nil {
		t.Fatal(err)
	}
	gate := Standby{Dir: generation, Pointer: filepath.Join(dir, Pointer)}
	ts := httptest.NewServer(gate.Handler(http.NotFoundHandler()))
	defer ts.Close()
	d := Decision{Migration: protocol.HubMigratedFrame{HandoverID: "aux-node", NewHubURL: ts.URL}, Capability: "wrong"}
	if err = d.Confirm(context.Background()); err == nil || gate.Active() {
		t.Fatal("accepted wrong commit capability")
	}
	d.Capability = key
	if err = d.Save(dir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = d.Replay(context.Background(), dir); err != nil || !gate.Active() {
			t.Fatalf("commit replay %v", err)
		}
	}
}
func TestExtractRejectsCorruptionAndTraversal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transfer")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	w, err := z.Create("data/../../outside")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("test"))
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{"bad", fmt.Sprintf("%x", sha256.Sum256(raw))} {
		if err = Extract(path, dir, digest); err == nil {
			t.Fatal("accepted invalid bundle")
		}
	}
}
