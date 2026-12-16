package runner

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
	"golang.org/x/sys/unix"
)

type bundleSwap struct {
	Target, Staged string
	RunnerPID      int
	RunnerArgs     []string
	LaunchAgent    string
}

// Run from a copy outside the signed bundle. Pass the original flags over stdin, not a file.
func startBundleUpdateHelper(exe, staged string) error {
	swap := bundleSwap{
		Target: updater.FindAppBundle(exe), Staged: staged,
		RunnerPID: os.Getpid(), RunnerArgs: os.Args[1:],
	}
	if updater.DetectSupervision("darwin", os.Getenv) == updater.SupervisionLaunchAgent {
		swap.LaunchAgent = os.Getenv("XPC_SERVICE_NAME")
	}
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(swap); err != nil {
		return err
	}
	path, err := updater.CopyUpdateHelper(exe, "h8o-bundle-helper-*")
	if err != nil {
		return err
	}
	cmd := exec.Command(path, "--bundle-update-helper")
	cmd.Stdin = &input
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(path)
		return err
	}
	go cmd.Wait()
	return nil
}

// RunBundleUpdateHelper is the detached --bundle-update-helper entry point.
func RunBundleUpdateHelper() error {
	exe, err := os.Executable()
	if err != nil || !strings.HasPrefix(filepath.Base(exe), "h8o-bundle-helper-") {
		return errors.New("invalid bundle helper executable")
	}
	_ = os.Remove(exe)
	var swap bundleSwap
	if err := json.NewDecoder(os.Stdin).Decode(&swap); err != nil {
		return err
	}
	return swap.run()
}

type bundleProcess struct {
	pid    int
	client bool
	args   []string
}

// KERN_PROCARGS2 gives the executable path and NUL-separated argv, preserving spaces in
// bundle paths and --config-dir. Stop parsing at argc, before the environment.
func processArgs(raw []byte) (string, []string) {
	if len(raw) < 4 {
		return "", nil
	}
	argc := binary.NativeEndian.Uint32(raw[:4])
	exe, rest, _ := bytes.Cut(raw[4:], []byte{0})
	rest = bytes.TrimLeft(rest, "\x00")
	var args []string
	for i := uint32(0); i < argc; i++ {
		arg, next, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			return "", nil
		}
		if i > 0 {
			args = append(args, string(arg))
		}
		rest = next
	}
	return string(exe), args
}

func (s bundleSwap) processes() ([]bundleProcess, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, err
	}
	contents := filepath.Join(s.Target, "Contents")
	var matches []bundleProcess
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if pid == s.RunnerPID || pid == os.Getpid() || !strings.HasPrefix(unix.ByteSliceToString(p.Proc.P_comm[:]), "h8o-") {
			continue
		}
		raw, err := unix.SysctlRaw("kern.procargs2", pid)
		if err != nil {
			continue // The process may already have exited.
		}
		exe, args := processArgs(raw)
		path, err := filepath.EvalSymlinks(exe)
		if err != nil || !strings.HasPrefix(path, contents+"/") {
			continue
		}
		matches = append(matches, bundleProcess{pid, path == filepath.Join(contents, "MacOS/h8o-client"), args})
	}
	return matches, nil
}

func waitBundleProcess(pid int, deadline time.Time) error {
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d did not stop for bundle update", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s bundleSwap) run() error {
	stageDir := filepath.Dir(s.Staged)
	if s.RunnerPID <= 1 || !filepath.IsAbs(s.Target) || !strings.HasSuffix(s.Target, ".app") ||
		filepath.Base(s.Staged) != "hebi8-Orbit.app" || filepath.Dir(stageDir) != filepath.Dir(s.Target) ||
		!strings.HasPrefix(filepath.Base(stageDir), ".h8o-desktop-") {
		return errors.New("invalid app bundle staging path or Runner PID")
	}
	defer os.RemoveAll(stageDir)
	deadline := time.Now().Add(30 * time.Second)
	if err := waitBundleProcess(s.RunnerPID, deadline); err != nil {
		return err
	}
	procs, err := s.processes()
	if err != nil {
		return err
	}
	var client *bundleProcess
	for _, p := range procs {
		if p.client {
			client = &p
		}
		if err := syscall.Kill(p.pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	for _, p := range procs {
		if err := waitBundleProcess(p.pid, deadline); err != nil {
			return err
		}
	}
	if err := updater.SwapStaged(s.Target, s.Staged); err != nil {
		return err
	}
	_ = exec.Command("xattr", "-dr", "com.apple.quarantine", s.Target).Run()
	if client != nil {
		args := []string{"-n", s.Target}
		if len(client.args) != 0 {
			args = append(args, "--args")
			args = append(args, client.args...)
		}
		return exec.Command("open", args...).Run()
	}
	if s.LaunchAgent != "" {
		service := "gui/" + strconv.Itoa(os.Getuid()) + "/" + s.LaunchAgent
		return exec.Command("launchctl", "kickstart", "-k", service).Run()
	}
	bin := filepath.Join(s.Target, "Contents/Resources/bin/h8o-runner")
	cmd := exec.Command(bin, updater.BuildRestartArgs(s.RunnerArgs, time.Second)...)
	cmd.Stderr = os.Stderr
	return cmd.Start()
}
