package keepaliveagent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestEnsureOnlyRestoresInstalledJobs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		answers   []bool
		calls     []string
		wantErr   bool
	}{
		{"not installed", false, nil, nil, false},
		{"loaded", true, []bool{true}, []string{"print"}, false},
		{"unloaded", true, []bool{false, true}, []string{"print", "bootstrap"}, false},
		{"concurrent bootstrap", true, []bool{false, false, true}, []string{"print", "bootstrap", "print"}, false},
		{"bootstrap failed", true, []bool{false, false, false}, []string{"print", "bootstrap", "print"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			a := New(t.TempDir(), "default", func(args ...string) error {
				calls = append(calls, args[0])
				if len(calls) > len(tc.answers) {
					t.Fatalf("unexpected launchctl %s", args)
				}
				if !tc.answers[len(calls)-1] {
					return errors.New("launchctl failed")
				}
				return nil
			})
			if tc.installed {
				if err := os.MkdirAll(filepath.Dir(a.plist), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(a.plist, []byte("previous schedule"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			detail, err := a.ensure()
			if (err != nil) != tc.wantErr || !slices.Equal(calls, tc.calls) || (detail != "") != (tc.installed && !tc.wantErr) {
				t.Fatalf("detail %q, err %v, calls %v", detail, err, calls)
			}
		})
	}
}

func TestFailedReinstallRestoresPreviousSchedule(t *testing.T) {
	loaded := false
	var a Agent
	a = New(t.TempDir(), "test", func(args ...string) error {
		switch args[0] {
		case "print":
			if loaded {
				return nil
			}
		case "bootout":
			loaded = false
			return nil
		case "bootstrap":
			got, err := os.ReadFile(a.plist)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) == "old" {
				loaded = true
				return nil
			}
		}
		return errors.New("refused")
	})
	if err := a.Install([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := a.Install([]byte("invalid")); err == nil || !loaded {
		t.Fatalf("failed reinstall lost the old job: err %v, loaded %v", err, loaded)
	}
}
