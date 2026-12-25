package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBuildIDECLIArgsAndFallback(t *testing.T) {
	fakeCLI := func(scheme string) string { return "/usr/local/bin/" + scheme }

	// Local VS Code family with workspace + file + line:col reuses workspace window.
	bin, args, _ := buildIDECLIArgs(OpenIDERequest{
		Scheme:        "cursor",
		Mode:          "local",
		WorkspaceRoot: "/home/orbit/repo",
		FilePath:      "/home/orbit/repo/src/app.ts",
		Line:          42,
		Column:        7,
	}, fakeCLI)
	if bin != "/usr/local/bin/cursor" || !reflect.DeepEqual(args, []string{"/home/orbit/repo", "--goto", "/home/orbit/repo/src/app.ts:42:7"}) {
		t.Fatalf("unexpected local cursor args: bin=%q args=%v", bin, args)
	}

	// Remote SSH uses frontend-provided remoteAuthority without Go-side URI/hex duplication.
	bin, args, _ = buildIDECLIArgs(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		WorkspaceRoot:   "/home/orbit/repo",
		FilePath:        "/home/orbit/repo/main.go",
		Line:            10,
		SSHHost:         "aux-node",
		RemoteAuthority: "ssh-remote+aux-node",
	}, fakeCLI)
	if bin != "/usr/local/bin/vscode" || !reflect.DeepEqual(args, []string{"--remote", "ssh-remote+aux-node", "/home/orbit/repo", "--goto", "/home/orbit/repo/main.go:10"}) {
		t.Fatalf("unexpected ssh vscode args: bin=%q args=%v", bin, args)
	}

	// Zed local & SSH pass workspace + file:line directly.
	_, args, needsTmp := buildIDECLIArgs(OpenIDERequest{
		Scheme:        "zed",
		Mode:          "local",
		WorkspaceRoot: "/home/orbit/repo",
		FilePath:      "/home/orbit/repo/lib.rs",
		Line:          8,
	}, fakeCLI)
	if !needsTmp || !reflect.DeepEqual(args, []string{"/home/orbit/repo", "/home/orbit/repo/lib.rs:8"}) {
		t.Fatalf("unexpected zed args: needsTmp=%v args=%v", needsTmp, args)
	}

	// When CLI is unavailable, openIDEWithLookup delegates directly to frontend fallbackUri.
	var openedURI string
	res, err := openIDEWithLookup(context.Background(), OpenIDERequest{
		Scheme:      "cursor",
		Mode:        "local",
		FilePath:    "/home/orbit/repo/README.md",
		FallbackURI: "cursor://file/home/orbit/repo/README.md",
	}, func(string) string { return "" }, func(u string) error {
		openedURI = u
		return nil
	})
	if err != nil || !res.OK || res.Launched != "uri" || openedURI != "cursor://file/home/orbit/repo/README.md" {
		t.Fatalf("unexpected fallback result: res=%+v uri=%q err=%v", res, openedURI, err)
	}

	// Disallowed fallback URI schemes are rejected.
	if _, err := openIDEWithLookup(context.Background(), OpenIDERequest{
		Scheme:      "cursor",
		FallbackURI: "javascript:alert(1)",
	}, func(string) string { return "" }, func(string) error { return nil }); err == nil {
		t.Fatalf("expected invalid fallbackUri scheme to be rejected")
	}
}

func TestLocalIDEOpenSelfSSHShortCircuit(t *testing.T) {
	cfgDir := t.TempDir()
	wsDir := t.TempDir()
	localFile := filepath.Join(wsDir, "my notes.go")
	if err := os.WriteFile(localFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		hubURL          = "https://orbit.example.ts.net"
		setupOrigin     = "http://127.0.0.1:4321"
		workbenchOrigin = "http://127.0.0.1:4322"
	)
	if err := SaveClientConfig(cfgDir, ClientConfig{
		HubURL:         hubURL,
		Mode:           "remote",
		MachineID:      "mac-node",
		RunLocalRunner: true,
	}); err != nil {
		t.Fatal(err)
	}

	var seenReq OpenIDERequest
	var openedURI string
	handler := newLocalIDEOpenHandler(
		func() string { return hubURL },
		setupOrigin,
		workbenchOrigin,
		func(ctx context.Context, req OpenIDERequest) (OpenIDEResponse, error) {
			req = downgradeSelfSSHIDERequest(req, resolveLocalRunnerMachineID(cfgDir, hubURL))
			seenReq = req
			return openIDEWithLookup(ctx, req, func(string) string { return "" }, func(u string) error {
				openedURI = u
				return nil
			})
		},
	)

	postOpen := func(req OpenIDERequest) *httptest.ResponseRecorder {
		t.Helper()
		seenReq = OpenIDERequest{}
		openedURI = ""
		body, _ := json.Marshal(req)
		httpReq := httptest.NewRequest(http.MethodPost, "/api/local-ide/open", bytes.NewReader(body))
		httpReq.Header.Set("Origin", workbenchOrigin)
		httpReq.Header.Set("X-Orbit-Request", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httpReq)
		return rec
	}

	// 1. TargetMachine == localMachineID and file exists locally -> short-circuits SSH to direct local open.
	rec := postOpen(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		TargetMachine:   "mac-node",
		WorkspaceRoot:   wsDir,
		FilePath:        localFile,
		Line:            12,
		Column:          4,
		SSHHost:         "mac-node.example.ts.net",
		RemoteAuthority: "ssh-remote+mac-node.example.ts.net",
		FallbackURI:     "vscode://vscode-remote/ssh-remote+mac-node.example.ts.net" + encodeIDEURIPathSegments(localFile) + ":12:4",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("self-SSH open status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantLocalURI := "vscode://file" + encodeIDEURIPathSegments(localFile) + ":12:4"
	if seenReq.Mode != "local" || seenReq.SSHHost != "" || seenReq.RemoteAuthority != "" || seenReq.FallbackURI != wantLocalURI || openedURI != wantLocalURI {
		t.Fatalf("expected downgrade to local open: seen=%+v openedURI=%q wantURI=%q", seenReq, openedURI, wantLocalURI)
	}

	// 2. Different target machine sharing the exact same local path MUST NEVER short-circuit.
	remoteFallback := "vscode://vscode-remote/ssh-remote+aux-node" + encodeIDEURIPathSegments(localFile) + ":12:4"
	rec = postOpen(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		TargetMachine:   "aux-node",
		WorkspaceRoot:   wsDir,
		FilePath:        localFile,
		Line:            12,
		Column:          4,
		SSHHost:         "aux-node",
		RemoteAuthority: "ssh-remote+aux-node",
		FallbackURI:     remoteFallback,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("remote-SSH open status=%d body=%s", rec.Code, rec.Body.String())
	}
	if seenReq.Mode != "ssh" || seenReq.SSHHost != "aux-node" || seenReq.RemoteAuthority != "ssh-remote+aux-node" || openedURI != remoteFallback {
		t.Fatalf("remote machine with matching path must not short-circuit: seen=%+v openedURI=%q", seenReq, openedURI)
	}

	// 3. Empty TargetMachine MUST NOT short-circuit.
	rec = postOpen(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		WorkspaceRoot:   wsDir,
		FilePath:        localFile,
		SSHHost:         "aux-node",
		RemoteAuthority: "ssh-remote+aux-node",
		FallbackURI:     remoteFallback,
	})
	if rec.Code != http.StatusOK || seenReq.Mode != "ssh" || openedURI != remoteFallback {
		t.Fatalf("empty targetMachine must not short-circuit: code=%d seen=%+v openedURI=%q", rec.Code, seenReq, openedURI)
	}

	// 4. Missing file but existing workspaceRoot on localMachineID still downgrades cleanly to workspace URI.
	missingFile := filepath.Join(wsDir, "does-not-exist.go")
	rec = postOpen(OpenIDERequest{
		Scheme:          "cursor",
		Mode:            "ssh",
		TargetMachine:   "mac-node",
		WorkspaceRoot:   wsDir,
		FilePath:        missingFile,
		Line:            5,
		SSHHost:         "mac-node",
		RemoteAuthority: "ssh-remote+mac-node",
		FallbackURI:     "cursor://vscode-remote/ssh-remote+mac-node" + encodeIDEURIPathSegments(missingFile),
	})
	wantWsURI := "cursor://file" + encodeIDEURIPathSegments(wsDir)
	if rec.Code != http.StatusOK || seenReq.Mode != "local" || openedURI != wantWsURI {
		t.Fatalf("existing workspaceRoot should downgrade to workspace URI: code=%d seen=%+v openedURI=%q want=%q", rec.Code, seenReq, openedURI, wantWsURI)
	}

	// 5. Neither filePath nor workspaceRoot exists locally -> stays SSH.
	nonExistentDir := filepath.Join(wsDir, "absent-dir")
	absentFallback := "vscode://vscode-remote/ssh-remote+mac-node" + encodeIDEURIPathSegments(nonExistentDir)
	rec = postOpen(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		TargetMachine:   "mac-node",
		WorkspaceRoot:   nonExistentDir,
		SSHHost:         "mac-node",
		RemoteAuthority: "ssh-remote+mac-node",
		FallbackURI:     absentFallback,
	})
	if rec.Code != http.StatusOK || seenReq.Mode != "ssh" || openedURI != absentFallback {
		t.Fatalf("absent local path must not short-circuit: code=%d seen=%+v openedURI=%q", rec.Code, seenReq, openedURI)
	}

	// 6. Viewer-only profile (RunLocalRunner=false) MUST NOT short-circuit even when MachineID matches.
	if err := SaveClientConfig(cfgDir, ClientConfig{
		HubURL:         hubURL,
		Mode:           "remote",
		MachineID:      "mac-node",
		RunLocalRunner: false,
	}); err != nil {
		t.Fatal(err)
	}
	rec = postOpen(OpenIDERequest{
		Scheme:          "vscode",
		Mode:            "ssh",
		TargetMachine:   "mac-node",
		WorkspaceRoot:   wsDir,
		FilePath:        localFile,
		SSHHost:         "mac-node",
		RemoteAuthority: "ssh-remote+mac-node",
		FallbackURI:     remoteFallback,
	})
	if rec.Code != http.StatusOK || seenReq.Mode != "ssh" || openedURI != remoteFallback {
		t.Fatalf("viewer-only profile must not short-circuit: code=%d seen=%+v openedURI=%q", rec.Code, seenReq, openedURI)
	}
}
