//go:build darwin

package browser

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func processArgs(pid int) []string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 4 {
		return nil
	}
	// argc, executable path, padding, then argc NUL-terminated arguments.
	// Stop there: the remaining bytes may contain environment values.
	n := binary.NativeEndian.Uint32(b)
	_, b, ok := bytes.Cut(b[4:], []byte{0})
	if !ok || n == 0 || uint64(n) > uint64(len(b)) {
		return nil
	}
	b = bytes.TrimLeft(b, "\x00")
	args := make([]string, 0, n)
	for range n {
		arg, rest, ok := bytes.Cut(b, []byte{0})
		if !ok {
			return nil
		}
		args = append(args, string(arg))
		b = rest
	}
	return args
}

// Older macOS releases used LaunchServices without recording the launcher.
// Even after the default timeout a CLI sign-in may still be in progress
// (--timeout). Require its debugging listener to have NO controller attached.
func legacyAbandoned(pid int, profile string, args []string, now time.Time) bool {
	for _, flag := range []string{"--remote-debugging-port=0", "--disable-blink-features=AutomationControlled", "--window-size=" + windowSize, "about:blank"} {
		if !slices.Contains(args, flag) {
			return false
		}
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || now.Sub(time.Unix(info.Proc.P_starttime.Sec, 0)) < SignInWait {
		return false
	}
	b, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort")) //nolint:gosec // fixed name in our profile
	if _, ok := parseDevToolsActivePort(b); err != nil || !ok {
		return false
	}
	port, _, _ := strings.Cut(string(b), "\n")
	port = strings.TrimSpace(port)
	out, err := exec.Command("/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP:"+port, "-FnT").Output() //nolint:gosec // numeric PID and validated debugging port
	if err != nil {
		return false
	}
	listener := false
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasPrefix(line, "n") && line != "n127.0.0.1:"+port && line != "n[::1]:"+port {
			return false
		}
		if strings.HasPrefix(line, "TST=") {
			if line != "TST=LISTEN" {
				return false
			}
			listener = true
		}
	}
	return listener
}
