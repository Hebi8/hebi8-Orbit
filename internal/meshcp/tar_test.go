package meshcp

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestIsSafeRelativeName(t *testing.T) {
	bad := []string{
		"",
		"/etc/passwd",
		"../escape.txt",
		"a/../../escape.txt",
		`..\escape.txt`,
		`C:\Windows\System32\x`,
		"foo\x00bar",
	}
	for _, name := range bad {
		if _, err := IsSafeRelativeName(name); err == nil {
			t.Errorf("expected IsSafeRelativeName(%q) to fail", name)
		}
	}
	good := map[string]string{
		"foo.txt":     "foo.txt",
		"./dir/sub":   "dir/sub",
		"dir/":        "dir",
		`a\b\c.txt`:   "a/b/c.txt",
		".":           ".",
		"./":          ".",
	}
	for raw, want := range good {
		got, err := IsSafeRelativeName(raw)
		if err != nil || got != want {
			t.Errorf("IsSafeRelativeName(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
}

func TestExtract_RejectsSymlinkEscapeAndRootReplacement(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(tmp, "dest")

	// 1. Archive with symlink `link -> ../outside` followed by `link/pwn.txt`
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"})
	_ = tw.WriteHeader(&tar.Header{Name: "link/pwn.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	_, _ = tw.Write([]byte("pwn"))
	_ = tw.Close()
	if err := Extract(&buf, dest, ExtractOptions{DestEndsSlash: true}); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pwn.txt escaped outside dest")
	}

	// 2. Archive with '.' as symlink (root replacement)
	var rootBuf bytes.Buffer
	rtw := tar.NewWriter(&rootBuf)
	_ = rtw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeSymlink, Linkname: "other"})
	_ = rtw.Close()
	if err := Extract(&rootBuf, dest, ExtractOptions{DestEndsSlash: true}); err == nil {
		t.Fatal("expected '.' symlink entry to be rejected")
	}

	// 3. Archive with '.' as regular file
	var rootFileBuf bytes.Buffer
	rftw := tar.NewWriter(&rootFileBuf)
	_ = rftw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	_, _ = rftw.Write([]byte("hi"))
	_ = rftw.Close()
	if err := Extract(&rootFileBuf, dest, ExtractOptions{DestEndsSlash: true}); err == nil {
		t.Fatal("expected '.' regular file entry to be rejected")
	}

	// 4. Pre-existing symlink directory inside dest
	realDest := filepath.Join(tmp, "real-dest")
	if err := os.MkdirAll(realDest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(realDest, "sub")); err != nil {
		t.Fatal(err)
	}
	var preBuf bytes.Buffer
	ptw := tar.NewWriter(&preBuf)
	_ = ptw.WriteHeader(&tar.Header{Name: "sub/evil.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4})
	_, _ = ptw.Write([]byte("evil"))
	_ = ptw.Close()
	if err := Extract(&preBuf, realDest, ExtractOptions{DestEndsSlash: true}); err == nil {
		t.Fatal("expected pre-existing symlink dir traversal to be rejected")
	}
	if _, err := os.Stat(filepath.Join(outside, "evil.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("evil.txt escaped via pre-existing symlink dir")
	}

	// 5. Chained symlink escape (a -> sub/b, sub/b -> ../../outside)
	chainDest := filepath.Join(tmp, "chain-dest")
	var chainBuf bytes.Buffer
	ctw := tar.NewWriter(&chainBuf)
	_ = ctw.WriteHeader(&tar.Header{Name: "sub/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = ctw.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "sub/b"})
	_ = ctw.WriteHeader(&tar.Header{Name: "sub/b", Typeflag: tar.TypeSymlink, Linkname: "../../outside"})
	_ = ctw.Close()
	if err := Extract(&chainBuf, chainDest, ExtractOptions{DestEndsSlash: true}); err == nil {
		t.Fatal("expected chained symlink escape to be rejected")
	}
}

func TestExtract_ExactPermissionsAndExpectDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits test")
	}
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "priv")

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o700})
	_ = tw.WriteHeader(&tar.Header{Name: "secret.txt", Typeflag: tar.TypeReg, Mode: 0o000, Size: 3})
	_, _ = tw.Write([]byte("abc"))
	_ = tw.Close()

	if err := Extract(&buf, dest, ExtractOptions{ExpectDir: true, DestEndsSlash: true}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	dirInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("root dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(dest, "secret.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o000 {
		t.Fatalf("secret.txt mode = %o, want 0000", fileInfo.Mode().Perm())
	}
	// Restore mode so t.TempDir cleanup succeeds cleanly.
	_ = os.Chmod(filepath.Join(dest, "secret.txt"), 0o600)

	// ExpectDir rejects non-existent path without trailing slash.
	var empty bytes.Buffer
	if err := Extract(&empty, filepath.Join(tmp, "nonexistent_file"), ExtractOptions{ExpectDir: true}); err == nil {
		t.Fatal("expected ExpectDir to reject non-existent path without trailing slash")
	}
}
