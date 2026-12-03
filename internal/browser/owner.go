package browser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const ownerSwitch = "asc-mcp-login-owner"

// Keep the inode in place: closing the handle releases the OS lock, even on
// process death. Removing the file could give two launchers different locks.
func lockLaunch(profile string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(profile, "asc-mcp-launch.lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // fixed name in our dedicated profile
	if err != nil {
		return nil, fmt.Errorf("browser: open launch lock: %w", err)
	}
	if err := tryLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func switchValue(args []string, name string) string {
	for _, arg := range args {
		if v, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			return v
		}
	}
	return ""
}

func staleReason(owner string, now time.Time) string {
	pidText, endText, _ := strings.Cut(owner, ":")
	pid, err := strconv.Atoi(pidText)
	end, errEnd := strconv.ParseInt(endText, 10, 64)
	if err != nil || errEnd != nil || pid <= 0 || end <= 0 {
		return ""
	}
	if ownerGone(pid) {
		return "its launcher has exited"
	}
	if !now.Before(time.Unix(0, end)) {
		return "its sign-in timeout expired"
	}
	return ""
}

// prepareProfile runs under the launch lock. A command-line substring or a
// profile file left on disk is not authority to terminate a process. Select
// one main process by its actual argv; helpers exit with their browser.
func prepareProfile(profile string, headless bool, log io.Writer) error {
	killOrphans(profile)
	pids := profilePIDs(profile)
	if len(pids) == 0 {
		return nil
	}
	if headless {
		return ErrProfileInUse
	}
	for _, pid := range pids {
		args := processArgs(pid)
		if !slices.Contains(args, "--user-data-dir="+profile) || switchValue(args, "type") != "" {
			continue
		}
		owner := switchValue(args, ownerSwitch)
		now := time.Now()
		reason := staleReason(owner, now)
		if owner == "" && legacyAbandoned(pid, profile, args, now) {
			reason = "its sign-in timeout passed with no launcher connected"
		}
		if reason == "" {
			if owner != "" {
				return fmt.Errorf("%w; its launcher has not exited and its sign-in timeout has not expired", ErrProfileInUse)
			}
			return ErrProfileInUse
		}
		if err := stopInstance(profile, pid, args); err != nil {
			return fmt.Errorf("browser: closing abandoned sign-in window: %w", err)
		}
		if !waitProfileExit(profile, 3*time.Second) {
			return fmt.Errorf("%w; the abandoned browser has not released the profile", ErrProfileInUse)
		}
		fmt.Fprintf(log, "Closed the abandoned sign-in window because %s. Opening a fresh window.\n", reason)
		return nil
	}
	return ErrProfileInUse
}

func stopOwned(profile, owner string) {
	for _, pid := range profilePIDs(profile) {
		args := processArgs(pid)
		if slices.Contains(args, "--user-data-dir="+profile) && switchValue(args, ownerSwitch) == owner {
			_ = stopInstance(profile, pid, args)
		}
	}
}

// Re-read argv before signalling: a stale snapshot must not target a new
// occupant of the PID or a replacement login in the very same profile.
func stopInstance(profile string, pid int, args []string) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }()
	if !slices.Equal(processArgs(pid), args) {
		return nil
	}
	if err := terminate(p); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	if !waitProfileExit(profile, 2*time.Second) && slices.Equal(processArgs(pid), args) {
		if err := p.Kill(); !errors.Is(err, os.ErrProcessDone) {
			return err
		}
	}
	return nil
}

// Process-list filters flatten quoting. Keep unreadable candidates busy;
// they must never authorize a signal or a fresh launch on top of them.
func possibleProfile(pid int, profile string) bool {
	args := processArgs(pid)
	return args == nil || slices.Contains(args, "--user-data-dir="+profile)
}

func hasProfile(pid int, profile string) bool {
	return slices.Contains(processArgs(pid), "--user-data-dir="+profile)
}

func headlessProfile(pid int, profile string) bool {
	args := processArgs(pid)
	return slices.Contains(args, "--user-data-dir="+profile) && (slices.Contains(args, "--headless") || switchValue(args, "headless") != "")
}
