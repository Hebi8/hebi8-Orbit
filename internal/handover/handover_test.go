package handover

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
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

func TestBundleExtractIncludesBusDBAndConfigurePreservesLocalBusSettings(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	srcData := filepath.Join(srcRoot, "data")
	srcConfig := filepath.Join(srcRoot, "config")
	if err := os.MkdirAll(filepath.Join(srcData, "busd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcConfig, 0o700); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(srcData, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	writer, err := st.WriteDB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// Create a real WAL-mode SQLite database at <DataDir>/busd/bus.db.
	busDBPath := filepath.Join(srcData, "busd", "bus.db")
	busDB, err := sql.Open("sqlite3", busDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busDB.ExecContext(ctx, `PRAGMA journal_mode=WAL; CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT NOT NULL); INSERT INTO kv(k, v) VALUES ('schedule', 'survives-handover');`); err != nil {
		t.Fatal(err)
	}
	if err := busDB.Close(); err != nil {
		t.Fatal(err)
	}

	srcCfg := protocol.HubConfig{
		ConfigDir:      srcConfig,
		DataDir:        srcData,
		ListenAddr:     "127.0.0.1:7780",
		HubOrigin:      "https://hub-a.example.ts.net",
		BusBin:         "/opt/source/h8o-busd",
		BusSocketPath:  "/tmp/source-busd.sock",
		BusHTTPURL:     "http://127.0.0.1:17777",
		BusHTTPToken:   "source-token",
		DisableAutoBus: true,
	}

	// 1. Cold fallback path (no extraBusDB passed) automatically snapshots <DataDir>/busd/bus.db.
	bundleTmp := t.TempDir()
	bundleFile, digest, err := Bundle(ctx, writer, srcCfg, bundleTmp)
	if err != nil {
		t.Fatalf("Bundle cold bus.db failed: %v", err)
	}
	dstGen := filepath.Join(t.TempDir(), "gen-cold")
	if err := os.MkdirAll(dstGen, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Extract(bundleFile, dstGen, digest); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	extractedBusDB := filepath.Join(dstGen, "data", "busd", "bus.db")
	verifyDB, err := sql.Open("sqlite3", extractedBusDB)
	if err != nil {
		t.Fatal(err)
	}
	var gotVal string
	if err := verifyDB.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'schedule'`).Scan(&gotVal); err != nil {
		verifyDB.Close()
		t.Fatalf("query extracted bus.db: %v", err)
	}
	verifyDB.Close()
	if gotVal != "survives-handover" {
		t.Fatalf("unexpected extracted bus.db row: %q", gotVal)
	}

	// 2. Configure preserves device-local Bus* overrides rather than inheriting source host paths.
	localCfg := protocol.HubConfig{
		ListenAddr:     "127.0.0.1:7780",
		BusBin:         "/usr/local/bin/h8o-busd",
		BusSocketPath:  "/var/run/target-busd.sock",
		BusHTTPURL:     "http://127.0.0.1:18888",
		BusHTTPToken:   "target-token",
		DisableAutoBus: false,
	}
	if err := Configure(ctx, dstGen, "aux-node", "https://hub-b.example.ts.net", localCfg); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	migratedCfg, err := protocol.LoadHubConfig(filepath.Join(dstGen, "config", "hub.yaml"))
	if err != nil {
		t.Fatalf("LoadHubConfig migrated: %v", err)
	}
	if migratedCfg.BusBin != localCfg.BusBin ||
		migratedCfg.BusSocketPath != localCfg.BusSocketPath ||
		migratedCfg.BusHTTPURL != localCfg.BusHTTPURL ||
		migratedCfg.BusHTTPToken != localCfg.BusHTTPToken ||
		migratedCfg.DisableAutoBus != localCfg.DisableAutoBus {
		t.Fatalf("expected Configure to preserve target-local bus settings, got %+v", migratedCfg)
	}
}
