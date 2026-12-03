//go:build darwin || linux

package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise Login end to end up to exec: the launcher records the window it
// was asked to open and exits instead of navigating to Apple in CI.
func TestLoginRecoversAbandonedWindow(t *testing.T) {
	t.Setenv("DISPLAY", ":1")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		owner      int
		expires    time.Duration
		headless   bool
		wantLaunch bool
		reason     string
	}{
		{"launcher exited", dead.Process.Pid, time.Hour, false, true, "launcher has exited"},
		{"timeout expired", os.Getpid(), -time.Minute, false, true, "timeout expired"},
		{"recent live launcher", os.Getpid(), time.Hour, false, false, ""},
		{"headless leaves window alone", dead.Process.Pid, -time.Minute, true, false, ""},
		{"free profile", 0, 0, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			profile := filepath.Join(dir, "profile with spaces")
			marker := fmt.Sprintf("--%s=%d:%d", ownerSwitch, tc.owner, time.Now().Add(tc.expires).UnixNano())
			startWindow := func(path string) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestHoldingSignInProfile$", "--", "--user-data-dir="+path, marker)
				cmd.Env = append(os.Environ(), "ASC_TEST_HOLD_PROFILE=1")
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			}
			if tc.owner != 0 {
				startWindow(profile)
			}
			// pgrep flattens argv; a path with this prefix must not be killed.
			sibling := profile + " sibling"
			if tc.name == "launcher exited" {
				startWindow(sibling)
			}
			exe := filepath.Join(dir, "browser")
			launched := filepath.Join(dir, "launched")
			t.Setenv("ASC_TEST_LAUNCHED", launched)
			if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ASC_TEST_LAUNCHED\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := Login(ctx, Options{ProfileDir: profile, BrowserPath: exe, Headless: tc.headless, Log: &log}, Request{
				StartURL: "about:blank", Check: func(context.Context, string, []Cookie) (bool, error) { return false, nil },
				CookieDomain: func(string) bool { return false },
			})
			if !tc.wantLaunch && !errors.Is(err, ErrProfileInUse) {
				t.Fatalf("busy profile: %v", err)
			}
			args, readErr := os.ReadFile(launched)
			if opened := strings.Contains(string(args), "--user-data-dir="+profile+"\n") && strings.Contains(string(args), "--"+ownerSwitch+"="); opened != tc.wantLaunch {
				t.Fatalf("opened=%t, want %t (launch: %v, record: %v, log: %s)", opened, tc.wantLaunch, err, readErr, &log)
			}
			if !strings.Contains(log.String(), tc.reason) || (tc.reason == "" && strings.Contains(log.String(), "abandoned")) {
				t.Fatalf("wrong recovery reason: %q", &log)
			}
			if tc.name == "launcher exited" && len(profilePIDs(sibling)) == 0 {
				t.Fatal("the unrelated profile was terminated")
			}
		})
	}
}

func TestHoldingSignInProfile(_ *testing.T) {
	if os.Getenv("ASC_TEST_HOLD_PROFILE") == "1" {
		time.Sleep(time.Minute)
	}
}
