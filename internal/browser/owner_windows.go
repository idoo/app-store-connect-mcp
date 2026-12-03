//go:build windows

package browser

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

func tryLock(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrProfileInUse
	}
	return err
}

func ownerGone(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // numeric PID
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // discard handle
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == windows.WAIT_OBJECT_0
}

func processArgs(pid int) []string {
	script := `[Console]::OutputEncoding = [System.Text.Encoding]::UTF8; (Get-CimInstance Win32_Process -Filter 'ProcessId=` + strconv.Itoa(pid) + `').CommandLine`
	b, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output() //nolint:gosec // fixed command, numeric PID
	if err != nil {
		return nil
	}
	args, _ := windows.DecomposeCommandLine(strings.TrimSpace(string(b)))
	return args
}

func terminate(p *os.Process) error { return p.Kill() }
