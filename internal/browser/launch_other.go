//go:build !darwin

package browser

import (
	"context"
	"errors"
	"time"
)

// canLaunchApp is false: elsewhere the exec allocator's window is fine.
const canLaunchApp = false

func launchApp(context.Context, string, string, string) (string, error) {
	return "", errors.New("browser: app launch is macOS-only")
}

func excludeFromBackup(string) {}

// Old exec-allocator launches use a debugging pipe, not LaunchServices.
func legacyAbandoned(int, string, []string, time.Time) bool { return false }
