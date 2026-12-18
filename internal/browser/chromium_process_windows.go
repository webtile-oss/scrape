//go:build windows

package browser

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// processGroupWait bounds the wait for a killed browser tree to exit so profile files unlock cleanly.
	processGroupWait = 3 * time.Second
	// processGroupPoll is how often that wait checks for remaining processes.
	processGroupPoll = 20 * time.Millisecond
	// profileOwnerLockName marks a browser profile directory owned by a live webtile-scrape process on Windows.
	profileOwnerLockName = "webtile-owner.lock"
)

var (
	browserJobsMu sync.Mutex
	browserJobs   = make(map[int]windows.Handle)
)

// isolateBrowserProcess hides the Chromium console window on Windows. Job-object assignment runs as soon as the
// process ID is known in trackBrowserProcess. The attributes that chromedp already set stay: in pipe mode they carry
// AdditionalInheritedHandles for --remote-debugging-io-pipes, and replacing them starts Chromium without its DevTools
// pipe handles, so the browser never answers.
func isolateBrowserProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

// trackBrowserProcess attaches pgid and any already-spawned descendants to a Win32 Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so both Stop() and an unexpected parent hard-kill terminate the full Chromium tree.
func trackBrowserProcess(pgid int) {
	if pgid <= 0 {
		return
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // G103: Win32 SetInformationJobObject expects a pointer to JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	assigned := assignTreeToJob(job, uint32(pgid)) //nolint:gosec // G115: Windows PIDs fit in uint32.
	// Run a second pass to catch helper subprocesses spawned concurrently during Chromium startup.
	if assignTreeToJob(job, uint32(pgid)) { //nolint:gosec // G115: Windows PIDs fit in uint32.
		assigned = true
	}
	if !assigned {
		_ = windows.CloseHandle(job)
		return
	}
	browserJobsMu.Lock()
	if prev, ok := browserJobs[pgid]; ok {
		_ = windows.CloseHandle(prev)
	}
	browserJobs[pgid] = job
	browserJobsMu.Unlock()
}

// stopProcessGroup terminates the Win32 Job Object for pgid (or pgid and its descendants directly if untracked),
// closes the job handle, and waits until the processes exit so profile files are released before removal.
func stopProcessGroup(pgid int) error {
	if pgid <= 0 {
		return nil
	}
	browserJobsMu.Lock()
	job, hasJob := browserJobs[pgid]
	delete(browserJobs, pgid)
	browserJobsMu.Unlock()

	var termErr error
	if hasJob {
		if err := windows.TerminateJobObject(job, 1); err != nil {
			termErr = fmt.Errorf("terminate browser job for pid %d: %w", pgid, err)
		}
		_ = windows.CloseHandle(job)
	} else {
		terminateTree(uint32(pgid)) //nolint:gosec // G115: Windows PIDs fit in uint32.
	}

	deadline := time.Now().Add(processGroupWait)
	for {
		if !processAlive(uint32(pgid)) { //nolint:gosec // G115: Windows PIDs fit in uint32.
			return termErr
		}
		if time.Now().After(deadline) {
			return errors.Join(termErr, fmt.Errorf("browser process %d still running after %s", pgid, processGroupWait))
		}
		time.Sleep(processGroupPoll)
	}
}

// lockProfileDir places an exclusively locked sentinel file inside profileDir so future launches can distinguish
// abandoned directories left after a hard-kill from profiles owned by another running webtile-scrape process.
func lockProfileDir(profileDir string) func() {
	lockPath := filepath.Join(profileDir, profileOwnerLockName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: profileDir was created by os.MkdirTemp.
	if err != nil {
		return func() {}
	}
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	if err := windows.LockFileEx(handle, flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			var unlockOL windows.Overlapped
			_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlockOL)
			_ = f.Close()
		})
	}
}

// sweepStaleProfileDirs removes abandoned webtile-scrape-browser-* directories directly under root whose
// webtile-owner.lock file is no longer locked by a live process. Foreign directories without the owner lock
// sentinel are left untouched.
func sweepStaleProfileDirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, profilePrefix) {
			continue
		}
		dir := filepath.Join(root, name)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		lockPath := filepath.Join(dir, profileOwnerLockName)
		lockInfo, err := os.Lstat(lockPath)
		if err != nil || !lockInfo.Mode().IsRegular() {
			continue
		}
		f, err := os.OpenFile(lockPath, os.O_RDWR, 0o600) //nolint:gosec // G304: lockPath is directly inside a matched profile dir under root.
		if err != nil {
			continue
		}
		handle := windows.Handle(f.Fd())
		var ol windows.Overlapped
		const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
		if err := windows.LockFileEx(handle, flags, 0, 1, 0, &ol); err != nil {
			_ = f.Close()
			continue
		}
		var unlockOL windows.Overlapped
		_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlockOL)
		_ = f.Close()
		_ = os.RemoveAll(dir)
	}
}

func assignTreeToJob(job windows.Handle, rootPID uint32) bool {
	pids := collectProcessTree(rootPID)
	assigned := false
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		if err := windows.AssignProcessToJobObject(job, h); err == nil {
			assigned = true
		}
		_ = windows.CloseHandle(h)
	}
	return assigned
}

func terminateTree(rootPID uint32) {
	for _, pid := range collectProcessTree(rootPID) {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		_ = windows.TerminateProcess(h, 1)
		_ = windows.CloseHandle(h)
	}
}

func collectProcessTree(rootPID uint32) []uint32 {
	out := []uint32{rootPID}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	children := make(map[uint32][]uint32)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return out
	}
	for {
		if pe.ProcessID != 0 && pe.ParentProcessID != pe.ProcessID {
			children[pe.ParentProcessID] = append(children[pe.ParentProcessID], pe.ProcessID)
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}

	seen := map[uint32]bool{rootPID: true}
	for i := 0; i < len(out); i++ {
		for _, child := range children[out[i]] {
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
			}
		}
	}
	return out
}

func processAlive(pid uint32) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259 // Win32 STILL_ACTIVE
	return code == stillActive
}
