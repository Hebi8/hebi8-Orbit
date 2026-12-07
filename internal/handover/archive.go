// Package handover transports a single Hub generation between authenticated peers.
package handover

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"gopkg.in/yaml.v3"
)

// Bundle runs on the reserved single writer after intake has drained.
// An optional pre-snapshotted busd SQLite path may be passed via extraBusDB; if omitted,
// Bundle automatically snapshots <DataDir>/busd/bus.db when present on disk.
func Bundle(ctx context.Context, writer *sql.Conn, cfg protocol.HubConfig, tmp string, extraBusDB ...string) (string, string, error) {
	db := filepath.Join(tmp, "orbit.sqlite")
	if _, err := writer.ExecContext(ctx, "VACUUM INTO ?", db); err != nil {
		return "", "", err
	}
	file := filepath.Join(tmp, "bundle.zip")
	f, err := os.Create(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h := sha256.New()
	z := zip.NewWriter(io.MultiWriter(f, h))
	add := func(name, path string) error {
		return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(path, p)
			if err != nil {
				return err
			}
			n := filepath.ToSlash(filepath.Join(name, rel))
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() && !info.IsDir() {
				return fmt.Errorf("unsupported snapshot entry %s", n)
			}
			header, err := zip.FileInfoHeader(info)
			if err != nil {
				return err
			}
			header.Name = n
			if info.IsDir() {
				header.Name += "/"
			}
			w, err := z.CreateHeader(header)
			if err != nil || info.IsDir() {
				return err
			}
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			_, err = io.Copy(w, in)
			return err
		})
	}
	if err = add("data/orbit.sqlite", db); err != nil {
		return "", "", err
	}
	busSnapPath := ""
	if len(extraBusDB) > 0 {
		busSnapPath = strings.TrimSpace(extraBusDB[0])
	}
	if busSnapPath == "" && strings.TrimSpace(cfg.DataDir) != "" {
		coldBusDB := filepath.Join(cfg.DataDir, "busd", "bus.db")
		if fi, statErr := os.Stat(coldBusDB); statErr == nil && fi.Mode().IsRegular() {
			snapTarget := filepath.Join(tmp, "bus.db")
			if err = snapshotColdSQLite(ctx, coldBusDB, snapTarget); err != nil {
				return "", "", fmt.Errorf("snapshot busd database: %w", err)
			}
			busSnapPath = snapTarget
		}
	}
	if busSnapPath != "" {
		if err = add("data/busd/bus.db", busSnapPath); err != nil {
			return "", "", err
		}
	}
	for _, dir := range []string{"git", "blobs", "deliveries", "hebi8-line", "pa", "scratch"} {
		p := filepath.Join(cfg.DataDir, dir)
		if _, err = os.Lstat(p); os.IsNotExist(err) {
			continue
		}
		if err = add("data/"+dir, p); err != nil {
			return "", "", err
		}
	}
	for _, name := range []string{"machines.yaml", "projects.yaml"} {
		p := filepath.Join(cfg.ConfigDir, name)
		if _, err = os.Stat(p); os.IsNotExist(err) {
			continue
		}
		if err = add("config/"+name, p); err != nil {
			return "", "", err
		}
	}
	w, err := z.Create("config/hub.yaml")
	if err != nil {
		return "", "", err
	}
	if err = yaml.NewEncoder(w).Encode(cfg); err != nil {
		return "", "", err
	}
	if err = z.Close(); err != nil {
		return "", "", err
	}
	return file, fmt.Sprintf("%x", h.Sum(nil)), f.Close()
}

func Extract(file, dir, digest string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != digest {
		return fmt.Errorf("handover SHA-256 mismatch")
	}
	z, err := zip.NewReader(f, size)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, entry := range z.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !fs.ValidPath(name) || (!strings.HasPrefix(name, "data/") && !strings.HasPrefix(name, "config/")) {
			return fmt.Errorf("invalid snapshot path")
		}
		if entry.FileInfo().IsDir() {
			if err = root.MkdirAll(name, 0700); err != nil {
				return err
			}
			continue
		}
		if !entry.Mode().IsRegular() {
			return fmt.Errorf("unsupported snapshot entry")
		}
		if err = root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		err = extractFile(root, entry)
		if err != nil {
			return err
		}
	}
	return nil
}

func extractFile(root *os.Root, e *zip.File) error {
	in, err := e.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(e.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|e.Mode().Perm()&0100)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// Record atomically publishes a decision and syncs it before the next network message.
func Record(path, value string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".decision-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(value); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// SyncGeneration makes extracted files and their directory entries durable
// before acknowledging preparation. Directories are flushed after their children.
func SyncGeneration(dir string) error {
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return syncPath(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = syncPath(dirs[i]); err != nil {
			return err
		}
	}
	return syncPath(filepath.Dir(dir))
}
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func snapshotColdSQLite(ctx context.Context, srcPath, dstPath string) error {
	db, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}
