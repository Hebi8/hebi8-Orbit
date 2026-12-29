//go:build windows

package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func setProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
}

func lowerChildProcessGroupPriority(_ *exec.Cmd, _ int) {}

// processGroupID is strictly allocation-free and handle-free so existing callers
// (such as quota probes) never leak OS handles on normal exit.
func processGroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	return cmd.Process.Pid
}

func killProcessGroupByID(cmd *exec.Cmd, pid int) {
	if pid <= 0 && cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	if pid > 0 {
		tctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := exec.CommandContext(tctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
		cancel()
		if err == nil {
			return
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	killProcessGroupByID(cmd, processGroupID(cmd))
}

// managedProcessTree owns a Windows Job Object assigned while the process is still
// CREATE_SUSPENDED, eliminating any child-process escape window before job assignment.
// Terminate is strictly single-shot idempotent and becomes a no-op after Release so
// recycled PIDs are never killed and CloseHandle runs at most once.
type managedProcessTree struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	pid        int
	job        windows.Handle
	terminated bool
	released   bool
	killFn     func() // optional test seam
}

func prepareManagedProcessTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED,
	}
}

func startManagedProcessTree(cmd *exec.Cmd) (*managedProcessTree, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	job, err := assignWindowsJobObject(pid)
	if err != nil {
		// Never resume a suspended process if Job Object binding failed; terminate & reap immediately.
		terminateSuspendedWindowsProcess(cmd, pid)
		_ = cmd.Wait()
		return nil, fmt.Errorf("bind process %d to windows job object: %w", pid, err)
	}
	if err := resumeWindowsProcessThreads(uint32(pid)); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		_ = cmd.Wait()
		return nil, fmt.Errorf("resume suspended process %d: %w", pid, err)
	}
	return &managedProcessTree{
		cmd: cmd,
		pid: pid,
		job: job,
	}, nil
}

func (t *managedProcessTree) Terminate() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.terminated || t.released {
		t.mu.Unlock()
		return
	}
	t.terminated = true
	job := t.job
	t.job = 0
	cmd := t.cmd
	pid := t.pid
	killFn := t.killFn
	t.mu.Unlock()

	if killFn != nil {
		killFn()
		return
	}
	if job != 0 {
		termErr := windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		if termErr == nil {
			return
		}
		killProcessGroupByID(cmd, pid)
	}
}

func (t *managedProcessTree) Release() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.released {
		t.mu.Unlock()
		return
	}
	t.released = true
	job := t.job
	t.job = 0
	t.mu.Unlock()

	if job != 0 {
		// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE ensures any stray descendants exit when the handle closes.
		_ = windows.CloseHandle(job)
	}
}

func terminateSuspendedWindowsProcess(cmd *exec.Cmd, pid int) {
	if pid > 0 {
		if h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
			_ = windows.TerminateProcess(h, 1)
			_ = windows.CloseHandle(h)
			return
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func assignWindowsJobObject(pid int) (windows.Handle, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("CreateJobObject: %w", err)
	}
	if job == 0 {
		return 0, errors.New("CreateJobObject returned null handle")
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	procHandle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("OpenProcess: %w", err)
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	_ = windows.CloseHandle(procHandle)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("AssignProcessToJobObject: %w", assignErr)
	}
	return job, nil
}

func resumeWindowsProcessThreads(pid uint32) error {
	if pid == 0 {
		return errors.New("invalid pid")
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)

	var te windows.ThreadEntry32
	te.Size = uint32(unsafe.Sizeof(te))
	if err := windows.Thread32First(snap, &te); err != nil {
		return err
	}
	resumed := 0
	for {
		if te.OwnerProcessID == pid {
			th, oerr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
			if oerr == nil {
				_, rerr := windows.ResumeThread(th)
				_ = windows.CloseHandle(th)
				if rerr == nil {
					resumed++
				}
			}
		}
		te.Size = uint32(unsafe.Sizeof(te))
		if err := windows.Thread32Next(snap, &te); err != nil {
			break
		}
	}
	if resumed == 0 {
		return errors.New("no suspended thread found to resume")
	}
	return nil
}
