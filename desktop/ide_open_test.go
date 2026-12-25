package main

import (
	"context"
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
