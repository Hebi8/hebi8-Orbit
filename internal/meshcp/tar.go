package meshcp

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ioChunkSize = 32 << 10

// ExtractOptions controls how Extract interprets destPath and tar entries.
type ExtractOptions struct {
	DestEndsSlash  bool
	SingleFileHint bool
	ExpectDir      bool
}

// IsSafeRelativeName validates a tar entry name and returns a cleaned slash-separated relative path.
// Rejects empty names, NUL bytes, absolute paths, Windows drive prefixes, and any ".." traversal segment.
func IsSafeRelativeName(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("invalid tar entry name %q", raw)
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", fmt.Errorf("tar entry path must be relative: %q", raw)
	}
	if len(norm) >= 2 && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) && norm[1] == ':' {
		return "", fmt.Errorf("tar entry path must not include drive prefix: %q", raw)
	}
	var cleanParts []string
	for _, seg := range strings.Split(norm, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("tar entry path escapes root: %q", raw)
		default:
			cleanParts = append(cleanParts, seg)
		}
	}
	if len(cleanParts) == 0 {
		return ".", nil
	}
	return strings.Join(cleanParts, "/"), nil
}

func isAbsoluteOrDrivePath(p string) bool {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return true
	}
	if len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' {
		return true
	}
	return false
}

// ensureNoSymlinkDirComponents verifies that neither absRoot itself (if it already exists)
// nor any existing path component strictly below absRoot up to targetPath's parent is a symlink.
// If checkLeaf is true, targetPath itself must also not be a symlink.
func ensureNoSymlinkDirComponents(absRoot, targetPath string, checkLeaf bool) error {
	rel, err := filepath.Rel(absRoot, targetPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("target path escapes root: %s", targetPath)
	}
	if info, err := os.Lstat(absRoot); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to extract into symlink root %q", absRoot)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	limit := len(parts) - 1
	if checkLeaf {
		limit = len(parts)
	}
	cur := absRoot
	for i := 0; i < limit; i++ {
		cur = filepath.Join(cur, parts[i])
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to traverse symlink %q during tar extraction", cur)
		}
	}
	return nil
}

// ensureSymlinkTargetSafe checks both lexical bounds and existing intermediate symlink prefixes
// so a symlink entry or symlink chain inside the archive cannot escape absRoot.
func ensureSymlinkTargetSafe(absRoot, linkPath, linkTarget string) error {
	if isAbsoluteOrDrivePath(linkTarget) {
		return fmt.Errorf("unsafe symlink target %q", linkTarget)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(linkPath), filepath.FromSlash(linkTarget)))
	rel, err := filepath.Rel(absRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("unsafe symlink target %q escapes root", linkTarget)
	}
	// Check existing directory components of the resolved target inside absRoot.
	if err := ensureNoSymlinkDirComponents(absRoot, resolved, false); err != nil {
		return fmt.Errorf("unsafe symlink target %q: %w", linkTarget, err)
	}
	return nil
}

// verifyArchiveSymlinkChains re-checks recorded symlinks after extraction using bounded
// link resolution inside absRoot to reject chained escapes (e.g. a -> b, b -> ../outside).
func verifyArchiveSymlinkChains(absRoot string, links []string) error {
	for _, linkPath := range links {
		cur := linkPath
		for hops := 0; hops < 40; hops++ {
			info, err := os.Lstat(cur)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					break
				}
				return err
			}
			if info.Mode()&os.ModeSymlink == 0 {
				break
			}
			target, err := os.Readlink(cur)
			if err != nil {
				return err
			}
			if isAbsoluteOrDrivePath(target) {
				return fmt.Errorf("symlink %q points to unsafe target %q", cur, target)
			}
			next := filepath.Clean(filepath.Join(filepath.Dir(cur), filepath.FromSlash(target)))
			rel, err := filepath.Rel(absRoot, next)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("symlink chain from %q escapes root via %q", linkPath, target)
			}
			cur = next
		}
	}
	return nil
}

// WriteFileAtomically writes r to a sibling temporary file in dstPath's directory,
// applies the exact POSIX permission bits mode (including 0000), syncs, and renames onto dstPath.
func WriteFileAtomically(dstPath string, mode fs.FileMode, r io.Reader) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".h8o-cp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, r); err != nil {
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		return fmt.Errorf("chmod %s: %w", dstPath, err)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type deferredDirMode struct {
	path string
	mode fs.FileMode
}

// Extract safely extracts a tar stream from r into destPath according to opts.
func Extract(r io.Reader, destPath string, opts ExtractOptions) error {
	absDest, err := filepath.Abs(destPath)
	if err != nil {
		return err
	}

	destLstat, lstatErr := os.Lstat(absDest)
	destExists := lstatErr == nil
	if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}
	if destExists && destLstat.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to extract into symlink destination %q", destPath)
	}
	destIsExistingDir := destExists && destLstat.IsDir()

	if opts.ExpectDir {
		if destExists && !destIsExistingDir {
			return fmt.Errorf("target %q is not a directory", destPath)
		}
		if !destExists && !opts.DestEndsSlash {
			return fmt.Errorf("target %q is not a directory", destPath)
		}
	}

	directFileMode := opts.SingleFileHint && !opts.ExpectDir && !opts.DestEndsSlash && !destIsExistingDir

	tr := tar.NewReader(r)
	fileCount := 0
	var dirModes []deferredDirMode
	var createdSymlinks []string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar stream: %w", err)
		}
		relSlash, err := IsSafeRelativeName(hdr.Name)
		if err != nil {
			return err
		}

		// Never allow "." to be anything other than a directory (prevents replacing root with a symlink or file).
		if relSlash == "." && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("tar entry '.' must be a directory (got type %q)", hdr.Typeflag)
		}

		mode := fs.FileMode(hdr.Mode).Perm()

		entrySingleFile := directFileMode ||
			(!opts.ExpectDir && !opts.DestEndsSlash && !destIsExistingDir &&
				fileCount == 0 && hdr.PAXRecords != nil && hdr.PAXRecords["ORBIT.single_file"] == "1")

		if entrySingleFile {
			if hdr.Typeflag == tar.TypeSymlink {
				return fmt.Errorf("refusing symlink entry %q for single-file destination", hdr.Name)
			}
			if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
				fileCount++
				if fileCount > 1 {
					return errors.New("multiple entries received for single-file destination")
				}
				if err := WriteFileAtomically(absDest, mode, tr); err != nil {
					return err
				}
				continue
			}
		}

		// Dynamic single-file fallback when caller did not set SingleFileHint (e.g. RemoteA -> RemoteB single file overwrite).
		if !opts.ExpectDir && !opts.DestEndsSlash && !destIsExistingDir && fileCount == 0 &&
			(hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA) && !strings.Contains(relSlash, "/") && destExists {
			fileCount++
			if err := WriteFileAtomically(absDest, mode, tr); err != nil {
				return err
			}
			continue
		}

		if err := os.MkdirAll(absDest, 0o755); err != nil {
			return err
		}
		destIsExistingDir = true
		destExists = true

		targetPath := absDest
		if relSlash != "." {
			targetPath = filepath.Join(absDest, filepath.FromSlash(relSlash))
		}
		if err := ensureNoSymlinkDirComponents(absDest, targetPath, false); err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			dirModes = append(dirModes, deferredDirMode{path: targetPath, mode: mode})
		case tar.TypeReg, tar.TypeRegA:
			if err := WriteFileAtomically(targetPath, mode, tr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if relSlash == "." {
				return errors.New("refusing symlink at extraction root")
			}
			if err := ensureSymlinkTargetSafe(absDest, targetPath, hdr.Linkname); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return err
			}
			if err := ensureNoSymlinkDirComponents(absDest, targetPath, false); err != nil {
				return err
			}
			if info, err := os.Lstat(targetPath); err == nil {
				if info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					return fmt.Errorf("cannot replace directory %q with symlink", targetPath)
				}
				if err := os.Remove(targetPath); err != nil {
					return err
				}
			}
			if err := os.Symlink(hdr.Linkname, targetPath); err != nil {
				return err
			}
			createdSymlinks = append(createdSymlinks, targetPath)
		default:
			// Ignore unsupported special entries (PAX headers are handled automatically by archive/tar).
		}
	}

	if err := verifyArchiveSymlinkChains(absDest, createdSymlinks); err != nil {
		return err
	}

	// Apply directory modes deepest-first so restrictive modes (e.g. 0500/0000) never block child extraction.
	sort.Slice(dirModes, func(i, j int) bool {
		return len(dirModes[i].path) > len(dirModes[j].path)
	})
	for _, dm := range dirModes {
		if err := os.Chmod(dm.path, dm.mode); err != nil {
			return fmt.Errorf("chmod %s: %w", dm.path, err)
		}
	}
	return nil
}

// WritePaths streams one or more local files/directories into tw preserving relative names and modes.
func WritePaths(ctx context.Context, tw *tar.Writer, paths []string) error {
	for _, srcPath := range paths {
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		singleFile := len(paths) == 1 && info.Mode().IsRegular()
		if err := writePath(ctx, tw, srcPath, info, singleFile); err != nil {
			return err
		}
	}
	return nil
}

func writePath(ctx context.Context, tw *tar.Writer, srcPath string, info fs.FileInfo, singleFile bool) error {
	baseName := filepath.Base(filepath.Clean(srcPath))
	if !info.IsDir() {
		return writeSingleEntry(tw, srcPath, baseName, info, singleFile)
	}
	cleanSrc := filepath.Clean(srcPath)
	return filepath.WalkDir(cleanSrc, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(cleanSrc, p)
		if err != nil {
			return err
		}
		var tarName string
		if rel == "." {
			tarName = baseName
		} else {
			tarName = filepath.ToSlash(filepath.Join(baseName, rel))
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return writeSingleEntry(tw, p, tarName, fi, false)
	})
}

func writeSingleEntry(tw *tar.Writer, fullPath, tarName string, info fs.FileInfo, singleFile bool) error {
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		linkTarget, err := os.Readlink(fullPath)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return err
		}
		hdr.Name = tarName
		return tw.WriteHeader(hdr)
	case info.IsDir():
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		if !strings.HasSuffix(tarName, "/") {
			tarName += "/"
		}
		hdr.Name = tarName
		return tw.WriteHeader(hdr)
	case info.Mode().IsRegular():
		f, err := os.Open(fullPath)
		if err != nil {
			return err
		}
		defer f.Close()
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = tarName
		if singleFile {
			hdr.Format = tar.FormatPAX
			hdr.PAXRecords = map[string]string{"ORBIT.single_file": "1"}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		buf := make([]byte, ioChunkSize)
		_, err = io.CopyBuffer(tw, f, buf)
		return err
	default:
		return nil
	}
}
