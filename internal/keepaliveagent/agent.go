// Package keepaliveagent manages only the macOS keepalive the user installed.
package keepaliveagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Label preserves the label used by older installations.
func Label(profile string) string {
	return "io.github.idoo.app-store-connect-mcp.keepalive." + ProfileTag(profile)
}

// ProfileTag is the on-disk label and log file suffix.
func ProfileTag(profile string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, profile)
}

// Agent addresses one job in the current user's GUI domain.
type Agent struct {
	plist, domain, service string
	run                    func(...string) error
}

// New returns the keepalive LaunchAgent of profile under home; run executes launchctl.
func New(home, profile string, run func(...string) error) Agent {
	label := Label(profile)
	domain := "gui/" + strconv.Itoa(os.Getuid())
	return Agent{filepath.Join(home, "Library", "LaunchAgents", label+".plist"), domain, domain + "/" + label, run}
}

// Launchctl runs /bin/launchctl with a 5 s limit, never exposing its output.
func Launchctl(ctx context.Context) func(...string) error {
	return func(args ...string) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// print can contain the job's environment. Never include stdout in errors.
		cmd := exec.CommandContext(ctx, "/bin/launchctl", args...) //nolint:gosec // fixed program and verb
		return cmd.Run()
	}
}

// Check returns no finding when keepalive was not installed, and never creates
// a plist. Checking an installed job repairs a lost registration in place.
func Check(ctx context.Context, profile string) (detail, fix string, err error) {
	if runtime.GOOS != "darwin" {
		return "", "", nil
	}
	if profile == "" {
		profile = "default"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "check the login user's home directory", err
	}
	a := New(home, profile, Launchctl(ctx))
	detail, err = a.ensure()
	if err != nil {
		fix = "from a terminal in your macOS login session, run `app-store-connect-mcp web keepalive --install --profile '" + strings.ReplaceAll(profile, "'", `'\''`) + "'`"
	}
	return detail, fix, err
}

func (a Agent) ensure() (string, error) {
	info, err := os.Lstat(a.plist)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("keepalive plist is not a regular file: %s", a.plist)
	}
	if a.run("print", a.service) == nil {
		return "background keepalive loaded", nil
	}
	if err := a.bootstrap(); err != nil {
		return "", err
	}
	return "background keepalive registration restored", nil
}

func (a Agent) bootstrap() error {
	err := a.run("bootstrap", a.domain, a.plist)
	if err != nil && a.run("print", a.service) != nil { // another server may have won the race
		return fmt.Errorf("launchctl bootstrap %s: %w", a.service, err)
	}
	return nil
}

// Install does not interrupt an unchanged job. For a changed job, put the new
// plist in place before bootout, and restore the old one if the reload fails.
func (a Agent) Install(plist []byte) error {
	old, err := os.ReadFile(a.plist) //nolint:gosec // our own LaunchAgents path
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if bytes.Equal(plist, old) {
		_, err := a.ensure()
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.plist), 0o700); err != nil {
		return err
	}
	if err := a.write(plist); err != nil {
		return err
	}
	if old != nil && a.run("print", a.service) == nil {
		if err := a.run("bootout", a.service); err != nil {
			return errors.Join(fmt.Errorf("launchctl bootout %s: %w", a.service, err), a.write(old))
		}
	}
	if err := a.bootstrap(); err != nil {
		if old != nil {
			if restore := a.write(old); restore != nil {
				return errors.Join(err, restore)
			}
			return errors.Join(err, a.bootstrap())
		}
		return err
	}
	return nil
}

func (a Agent) write(data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(a.plist), ".keepalive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // rename removes it on success
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), a.plist)
}

// Remove unloads the job and deletes its plist.
func (a Agent) Remove() error {
	// Stop advertising an installed job before unloading it, so a server
	// starting now doesn't try to repair an intentional uninstall.
	if err := os.Remove(a.plist); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if a.run("print", a.service) == nil {
		return a.run("bootout", a.service)
	}
	return nil
}
