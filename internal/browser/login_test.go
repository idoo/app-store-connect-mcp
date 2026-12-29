package browser

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
)

func TestDecide(t *testing.T) {
	const signIn = "https://idmsa.apple.com/appleauth/auth/signin?token=SECRET"
	const home = "https://appstoreconnect.apple.com/apps"
	errBoom := errors.New("boom")
	needsHuman := func(u string) bool { return strings.Contains(u, "idmsa.apple.com") }
	check := func(done bool, err error) func(context.Context, string, []Cookie) (bool, error) {
		return func(context.Context, string, []Cookie) (bool, error) { return done, err }
	}
	cases := []struct {
		name     string
		headless bool
		url      string
		r        Request
		done     bool
		wantErr  error
	}{
		{"done", true, home, Request{Check: check(true, nil), NeedsHuman: needsHuman}, true, nil},
		{"done wins over sign-in page", true, signIn, Request{Check: check(true, nil), NeedsHuman: needsHuman}, true, nil},
		{"headless sign-in page", true, signIn, Request{Check: check(false, nil), NeedsHuman: needsHuman}, false, ErrInteractionRequired},
		{"interactive sign-in page waits", false, signIn, Request{Check: check(false, nil), NeedsHuman: needsHuman}, false, nil},
		{"headless other page waits", true, home, Request{Check: check(false, nil), NeedsHuman: needsHuman}, false, nil},
		{"no NeedsHuman", true, signIn, Request{Check: check(false, nil)}, false, nil},
		{"check error", false, home, Request{Check: check(false, errBoom)}, false, errBoom},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			done, err := decide(context.Background(), c.headless, c.url, nil, c.r)
			if done != c.done {
				t.Errorf("done = %v, want %v", done, c.done)
			}
			if c.wantErr == nil && err != nil || c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Errorf("err = %v, want %v", err, c.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("error leaks the page query: %v", err)
			}
		})
	}
}

func TestDecidePassesCookiesAndURL(t *testing.T) {
	in := []Cookie{{Name: "myacinfo", Value: "v", Domain: ".apple.com"}}
	var gotURL string
	var gotN int
	r := Request{Check: func(_ context.Context, u string, cs []Cookie) (bool, error) {
		gotURL, gotN = u, len(cs)
		return false, nil
	}}
	if _, err := decide(context.Background(), false, "https://x.example/", in, r); err != nil {
		t.Fatal(err)
	}
	if gotURL != "https://x.example/" || gotN != 1 {
		t.Errorf("Check got %q, %d cookies", gotURL, gotN)
	}
}

func TestWrapTimeoutAndDisconnect(t *testing.T) {
	parent := context.Background()
	expired, cancel := context.WithTimeout(parent, 0)
	defer cancel()
	<-expired.Done()

	s := &session{ctx: expired, parent: parent, timeout: 0}
	err := s.wrap(errors.New("x"))
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrInteractionRequired) {
		t.Errorf("interactive timeout: %v", err)
	}
	s.headless = true
	err = s.wrap(errors.New("x"))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrInteractionRequired) {
		t.Errorf("headless timeout: %v", err)
	}

	gone, cancelGone := context.WithCancel(parent)
	cancelGone()
	s = &session{ctx: gone, parent: parent}
	if err := s.wrap(errors.New("x")); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrClosed) {
		t.Errorf("browser gone: %v", err)
	}

	caller, cancelCaller := context.WithCancel(parent)
	cancelCaller()
	s = &session{ctx: gone, parent: caller}
	if err := s.wrap(ErrClosed); !errors.Is(err, context.Canceled) || errors.Is(err, ErrClosed) || errors.Is(err, ErrDisconnected) {
		t.Errorf("caller cancelled: %v", err)
	}
	s = &session{ctx: gone, parent: expired, headless: true}
	if err := s.wrap(ErrDisconnected); err != context.DeadlineExceeded {
		t.Errorf("caller deadline: %v", err)
	}
}

func TestLoginAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Login(ctx, Options{}, Request{}); err != context.Canceled {
		t.Fatalf("Login: %v", err)
	}
}

func TestInitialTabWaitsForExistingPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt := 0
		id, err := initialTab(t.Context(), func(context.Context) ([]*target.Info, error) {
			attempt++
			switch attempt {
			case 1:
				return nil, errors.New("temporary failure")
			case 2:
				return []*target.Info{{Type: "iframe", TargetID: "child"}}, nil
			default:
				return []*target.Info{{Type: "page", TargetID: "original"}}, nil
			}
		})
		if id != "original" || err != nil {
			t.Fatalf("attach: id=%q err=%v", id, err)
		}
		id, err = initialTab(t.Context(), func(context.Context) ([]*target.Info, error) { return nil, nil })
		if id != "" || !errors.Is(err, ErrDisconnected) {
			t.Fatalf("never a page: id=%q err=%v", id, err)
		}
	})
}

func TestPollTracksOnlyOriginalTab(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		missing, failOnce, failAlways, stall, cookieFailure bool
		want                                                error
	}{
		{name: "transient list failure", failOnce: true},
		{name: "another page remains", missing: true, want: ErrClosed},
		{name: "transient cookie failure", cookieFailure: true},
		{name: "tab disappears during cookie retry", cookieFailure: true, missing: true, want: ErrClosed},
		{name: "confirmed gone after a failed list", failOnce: true, missing: true, want: ErrClosed},
		{name: "loss without context cancellation", failAlways: true, want: ErrDisconnected},
		{name: "unresponsive browser", stall: true, want: ErrDisconnected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s := session{parent: ctx, ctx: ctx, targetID: "original"}
				calls := 0
				list := func(ctx context.Context) ([]*target.Info, error) {
					calls++
					if tc.stall {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if tc.failAlways || tc.failOnce && calls == 1 {
						return nil, errors.New("CDP payload SECRET")
					}
					infos := []*target.Info{{TargetID: "other", URL: "https://other.example/"}}
					if !tc.missing || tc.cookieFailure && calls == 1 {
						infos = append(infos, &target.Info{TargetID: "original", URL: "https://login.example/"})
					}
					return infos, nil
				}
				cookies := func(context.Context) ([]*network.Cookie, error) {
					if tc.cookieFailure && calls == 1 {
						return nil, errors.New("transient cookie failure")
					}
					if tc.want != nil {
						t.Fatal("read cookies without the sign-in tab")
					}
					return []*network.Cookie{{Domain: "login.example", Name: "session"}}, nil
				}
				r := Request{
					CookieDomain: func(d string) bool { return d == "login.example" },
					Check: func(_ context.Context, u string, cs []Cookie) (bool, error) {
						if u != "https://login.example/" || len(cs) != 1 || cs[0].Name != "session" {
							t.Fatalf("unexpected page or cookies: %q %+v", u, cs)
						}
						return true, nil
					},
				}
				start := time.Now()
				cs, err := s.poll(r, list, cookies)
				if !errors.Is(err, tc.want) || (err != nil && strings.Contains(err.Error(), "SECRET")) || (err == nil && len(cs) != 1) {
					t.Fatalf("poll: got %v, want %v", err, tc.want)
				}
				if time.Since(start) > 15*time.Second {
					t.Fatalf("stalled for %s", time.Since(start))
				}
			})
		})
	}
}

func TestPollParentDeadlineDuringRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), pollEvery+pollEvery/2)
		defer cancel()
		s := session{parent: parent, ctx: parent, targetID: "original", headless: true}
		list := func(context.Context) ([]*target.Info, error) {
			return nil, errors.New("temporary failure")
		}
		if _, err := s.poll(Request{}, list, nil); err != context.DeadlineExceeded {
			t.Fatalf("caller timed out during retry: %v", err)
		}
	})
}

func TestPollCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, disconnect := context.WithCancel(parent)
		defer disconnect()
		s := session{parent: parent, ctx: ctx, targetID: "original"}
		list := func(context.Context) ([]*target.Info, error) {
			return []*target.Info{{TargetID: "original"}}, nil
		}
		cookies := func(context.Context) ([]*network.Cookie, error) { return nil, nil }
		r := Request{Check: func(context.Context, string, []Cookie) (bool, error) {
			disconnect()
			cancel()
			return true, nil
		}}
		if _, err := s.poll(r, list, cookies); err != context.Canceled {
			t.Fatalf("cancel during successful check: %v", err)
		}
	})
}

func TestLoginValidates(t *testing.T) {
	ok := func(context.Context, string, []Cookie) (bool, error) { return true, nil }
	domain := func(string) bool { return false }
	for name, c := range map[string]struct {
		o Options
		r Request
	}{
		"no StartURL":     {Options{ProfileDir: t.TempDir()}, Request{Check: ok, CookieDomain: domain}},
		"no Check":        {Options{ProfileDir: t.TempDir()}, Request{StartURL: "https://x/", CookieDomain: domain}},
		"no CookieDomain": {Options{ProfileDir: t.TempDir()}, Request{StartURL: "https://x/", Check: ok}},
		"no ProfileDir":   {Options{}, Request{StartURL: "https://x/", Check: ok, CookieDomain: domain}},
	} {
		if _, err := Login(context.Background(), c.o, c.r); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A renewal (or a second window) must never take over a profile another
// browser runs with, such as the human's open sign-in window.
func TestLoginLeavesBusyProfileAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", "sleep 30; :", "sh", "--user-data-dir="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ok := func(context.Context, string, []Cookie) (bool, error) { return true, nil }
	modes := []bool{true}
	if HasDisplay() {
		modes = append(modes, false)
	}
	for _, headless := range modes {
		start := time.Now()
		_, err := Login(context.Background(), Options{ProfileDir: dir, Headless: headless, BinDir: t.TempDir(), BrowserPath: "/nonexistent"}, Request{StartURL: "https://x/", Check: ok, CookieDomain: func(string) bool { return false }})
		if !errors.Is(err, ErrProfileInUse) || time.Since(start) > 10*time.Second {
			t.Fatalf("headless=%v: err %v", headless, err)
		}
	}
	if len(profilePIDs(dir)) == 0 {
		t.Fatal("the other browser was stopped")
	}
}

func TestLaunchLockReleasedForNextServer(t *testing.T) {
	dir := t.TempDir()
	first, err := lockLaunch(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockLaunch(dir); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("overlapping launch: lock=%v err=%v", second, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockLaunch(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = next.Close()
}
