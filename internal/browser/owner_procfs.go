//go:build unix && !darwin

package browser

import (
	"os"
	"strconv"
	"strings"
)

func processArgs(pid int) []string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline") //nolint:gosec // numeric PID, fixed procfs file
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}
