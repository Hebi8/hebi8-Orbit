package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	bgLogFileMaxBytes     = 16 * 1024 * 1024
	bgTailBufferBytes     = 16 * 1024
	bgDefaultLogTailLines = 80
	bgMaxLogTailLines     = 500
	bgSummaryMaxRunes     = 1150
	bgSummaryTailMaxLines = 20
	bgSummaryTailMaxBytes = 1024
)

// boundedBgLogWriter captures combined stdout/stderr of a managed background job.
// It persists at most maxBytes to disk while ALWAYS accepting subsequent writes without error
// and updating a 16 KiB ring tail buffer so child processes never block or receive EPIPE.
type boundedBgLogWriter struct {
	mu        sync.Mutex
	file      *os.File
	maxBytes  int64
	written   int64
	total     int64
	truncated bool
	closed    bool
	tail      *boundedTailBuffer
}

func newBoundedBgLogWriter(logPath string) (*boundedBgLogWriter, error) {
	dir := filepath.Dir(logPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir bg log dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create bg log file: %w", err)
	}
	_ = os.Chmod(logPath, 0o600)
	return &boundedBgLogWriter{file: f, maxBytes: bgLogFileMaxBytes, tail: newBoundedTailBuffer(bgTailBufferBytes)}, nil
}

func (w *boundedBgLogWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	n := len(p)
	w.total += int64(n)
	_, _ = w.tail.Write(p)

	if !w.closed && w.file != nil && !w.truncated {
		if remaining := w.maxBytes - w.written; remaining <= 0 {
			w.closeFileLocked(true)
		} else if int64(n) <= remaining {
			wn, err := w.file.Write(p)
			w.written += int64(wn)
			if err != nil {
				w.closeFileLocked(true)
			}
		} else {
			wn, _ := w.file.Write(p[:remaining])
			w.written += int64(wn)
			w.closeFileLocked(true)
		}
	}
	return n, nil
}

func (w *boundedBgLogWriter) closeFileLocked(truncated bool) {
	if truncated {
		w.truncated = true
	}
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

func (w *boundedBgLogWriter) Close() {
	if w != nil {
		w.mu.Lock()
		w.closed = true
		w.closeFileLocked(false)
		w.mu.Unlock()
	}
}

func (w *boundedBgLogWriter) snapshot() (totalBytes int64, truncated bool, tail string) {
	if w == nil {
		return 0, false, ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total, w.truncated, w.tail.String()
}


func (r *Runner) bgLogPath(taskID, jobID string) (string, error) {
	if strings.ContainsAny(taskID, `/\`) || strings.Contains(taskID, "..") ||
		strings.ContainsAny(jobID, `/\`) || strings.Contains(jobID, "..") {
		return "", errors.New("invalid task or job identifier for bg log path")
	}
	baseDir := r.cfg.DataDir
	if strings.TrimSpace(baseDir) == "" {
		baseDir = os.TempDir()
	}
	return filepath.Join(baseDir, "bg", taskID, jobID+".log"), nil
}

func (r *Runner) buildBgJobEnv(projectEnv map[string]string) []string {
	env := stripEnvVarCaseInsensitive(os.Environ(), "ORBIT_DELEGATE_TOKEN")
	if sock := strings.TrimSpace(r.cfg.SocketPath); sock != "" && sock != "none" {
		if r.sockSrv != nil && r.sockSrv.sockPath != "" {
			sock = r.sockSrv.sockPath
		} else if abs, err := filepath.Abs(sock); err == nil {
			sock = abs
		}
		env = setEnvVar(env, "ORBIT_RUNNER_SOCK", sock)
	}
	keys := make([]string, 0, len(projectEnv))
	for k := range projectEnv {
		if tk := strings.TrimSpace(k); tk != "" && !strings.EqualFold(tk, "ORBIT_DELEGATE_TOKEN") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = setEnvVar(env, k, projectEnv[k])
	}
	orbitBinDir := ""
	if r.cfg.AgentManager != nil && strings.TrimSpace(r.cfg.AgentManager.cfg.OrbitBinDir) != "" {
		orbitBinDir = strings.TrimSpace(r.cfg.AgentManager.cfg.OrbitBinDir)
	} else if binPath := r.resolveOrbitBinaryPath(); binPath != "" {
		orbitBinDir = filepath.Dir(binPath)
	}
	if orbitBinDir != "" {
		cleanOrbit := filepath.Clean(orbitBinDir)
		parts := []string{orbitBinDir}
		for _, p := range filepath.SplitList(lookupEnvVar(env, "PATH")) {
			if p != "" && filepath.Clean(p) != cleanOrbit {
				parts = append(parts, p)
			}
		}
		env = setEnvVar(env, "PATH", strings.Join(parts, string(os.PathListSeparator)))
	}
	return stripEnvVarCaseInsensitive(env, "ORBIT_DELEGATE_TOKEN")
}

func isBgExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && (runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0)
}

func resolveBgExecutable(name, execCWD, pathEnv, pathExtEnv string) (string, error) {
	if name == "" {
		return "", errors.New("empty command name")
	}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		rawExt := pathExtEnv
		if rawExt == "" {
			rawExt = ".COM;.EXE;.BAT;.CMD"
		}
		if filepath.Ext(name) == "" {
			exts = exts[:0]
		}
		for _, e := range strings.Split(rawExt, ";") {
			if e = strings.TrimSpace(e); e != "" {
				exts = append(exts, strings.ToLower(e))
			}
		}
	}
	if strings.ContainsAny(name, `/\`) {
		base := name
		if !filepath.IsAbs(base) {
			base = filepath.Join(execCWD, base)
		}
		for _, ext := range exts {
			if cand := base + ext; isBgExecutableFile(cand) {
				return cand, nil
			}
		}
		return "", fmt.Errorf("executable %q not found", name)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(execCWD, dir)
		}
		for _, ext := range exts {
			if cand := filepath.Join(dir, name+ext); isBgExecutableFile(cand) {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("executable %q not found in session PATH", name)
}

func stripEnvVarCaseInsensitive(env []string, key string) []string {
	return slices.DeleteFunc(append([]string(nil), env...), func(kv string) bool {
		idx := strings.IndexByte(kv, '=')
		return idx > 0 && strings.EqualFold(kv[:idx], key)
	})
}

func lookupEnvVar(env []string, key string) string {
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx > 0 && strings.EqualFold(kv[:idx], key) {
			return kv[idx+1:]
		}
	}
	return ""
}


func buildBgExitSummary(jobID, label, command string, state protocol.BgJobState, exitCode int, durationMs int64, logPath string, totalBytes int64, truncated bool, memTail string) string {
	cmdDesc := strings.TrimSpace(label)
	if cmdDesc != "" && strings.TrimSpace(command) != "" {
		cmdDesc = fmt.Sprintf("%s (%s)", cmdDesc, truncateRunes(strings.TrimSpace(command), 100))
	} else if cmdDesc == "" {
		cmdDesc = truncateRunes(strings.TrimSpace(command), 120)
	}
	header := fmt.Sprintf(
		"Background job %s %s (exit_code=%d, duration=%s)\nCommand: %s\nLog: %s (%d bytes, log_truncated=%v)\nUse `h8o bg logs %s --tail 120` for full tail.",
		jobID, state, exitCode, formatBgDuration(durationMs), cmdDesc, logPath, totalBytes, truncated, jobID,
	)
	tail := truncateTailBytesUTF8(strings.TrimRight(takeLastLines(memTail, bgSummaryTailMaxLines), "\r\n"), bgSummaryTailMaxBytes)
	if tail == "" {
		return truncateRunes(header, bgSummaryMaxRunes)
	}
	full := header + "\nTail:\n" + tail
	if utf8.RuneCountInString(full) <= bgSummaryMaxRunes {
		return full
	}
	availRunes := bgSummaryMaxRunes - utf8.RuneCountInString(header+"\nTail:\n") - 4
	if availRunes <= 0 {
		return truncateRunes(header, bgSummaryMaxRunes)
	}
	if r := []rune(tail); availRunes < len(r) {
		tail = string(r[len(r)-availRunes:])
	}
	return header + "\nTail:\n..." + tail
}

func formatBgDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if d := time.Duration(ms) * time.Millisecond; d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	} else {
		return d.Truncate(time.Second).String()
	}
}

func truncateTailBytesUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func takeLastLines(s string, maxLines int) string {
	if s == "" || maxLines <= 0 {
		return ""
	}
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n") + "\n"
}

func readFileTailLines(path string, maxLines int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return "", err
	}
	chunkSize := min(fi.Size(), int64(2*1024*1024))
	offset := fi.Size() - chunkSize
	buf := make([]byte, chunkSize)
	n, rErr := f.ReadAt(buf, offset)
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return "", rErr
	}
	buf = buf[:n]
	if offset > 0 {
		if nl := strings.IndexByte(string(buf), '\n'); nl >= 0 && nl+1 < len(buf) {
			buf = buf[nl+1:]
		} else {
			for len(buf) > 0 && !utf8.RuneStart(buf[0]) {
				buf = buf[1:]
			}
		}
	}
	return takeLastLines(string(buf), maxLines), nil
}
