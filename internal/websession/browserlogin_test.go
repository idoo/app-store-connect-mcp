package websession

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idoo/app-store-connect-mcp/internal/browser"
)

// fakeOlympus accepts GET /olympus/v1/session only with myacinfo=GOOD.
type fakeOlympus struct {
	mu     sync.Mutex
	hits   int
	status int // forced status when non-zero
}

func (f *fakeOlympus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits++
	status := f.status
	f.mu.Unlock()
	if r.Method != http.MethodGet || r.URL.Path != "/olympus/v1/session" {
		http.Error(w, "bad", http.StatusNotFound)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if !strings.Contains(r.Header.Get("Cookie"), "myacinfo=GOOD") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_, _ = fmt.Fprint(w, `{"user":{"emailAddress":"dev@example.com"},"provider":{"providerId":123,"name":"Acme AB"}}`)
}

func (f *fakeOlympus) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits }

func newOlympus(t *testing.T) (*fakeOlympus, *http.Client) {
	t.Helper()
	f := &fakeOlympus{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, serverClient(srv)
}

// stubBrowser replaces browserLogin with fn for the test.
func stubBrowser(t *testing.T, fn func(ctx context.Context, o browser.Options, r browser.Request) (browser.Result, error)) {
	t.Helper()
	old := browserLogin
	browserLogin = fn
	t.Cleanup(func() { browserLogin = old })
}

type pollStep struct {
	advance time.Duration
	page    string
	cookies []browser.Cookie
}

func TestBrowserLogin(t *testing.T) {
	ol, hc := newOlympus(t)
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	future := clk.now().Add(time.Hour)
	other := browser.Cookie{Name: "tracker", Value: "X", Domain: ".example.com", Path: "/"}
	expired := browser.Cookie{Name: "old", Value: "O", Domain: ".apple.com", Path: "/", Expires: clk.now().Add(-time.Hour)}
	bad := browser.Cookie{Name: "myacinfo", Value: "BAD", Domain: ".apple.com", Path: "/", Expires: future}
	good := browser.Cookie{Name: "myacinfo", Value: "GOOD", Domain: ".apple.com", Path: "/", Expires: future, HTTPOnly: true, Secure: true}
	dq := browser.Cookie{Name: "dqsid", Value: "D", Domain: "appstoreconnect.apple.com", Path: "/"}
	trust := browser.Cookie{Name: "DESexample", Value: "trust-fixture", Domain: "idmsa.apple.com", Path: "/appleauth/auth", Expires: future, Secure: true, HTTPOnly: true}
	const apps = "https://appstoreconnect.apple.com/apps"
	steps := []pollStep{
		{page: "https://appstoreconnect.apple.com/login", cookies: []browser.Cookie{good}}, // trust prompt may still be open
		{advance: time.Second, page: apps, cookies: []browser.Cookie{bad, dq}},             // verify #1 → 401
		{advance: time.Second, page: apps, cookies: []browser.Cookie{bad, dq}},             // same print, <10 s: skip
		{advance: 5 * time.Second, page: apps, cookies: []browser.Cookie{bad, dq}},         // still <10 s: skip
		{advance: 4 * time.Second, page: apps, cookies: []browser.Cookie{bad, dq}},         // 10 s: verify #2 → 401
		{advance: time.Second, page: apps, cookies: []browser.Cookie{good, dq, trust, other, expired}},
	}
	var gotOpts browser.Options
	var gotReq browser.Request
	var hitsAt []int
	stubBrowser(t, func(ctx context.Context, o browser.Options, r browser.Request) (browser.Result, error) {
		gotOpts, gotReq = o, r
		for _, s := range steps {
			clk.add(s.advance)
			done, err := r.Check(ctx, s.page, s.cookies)
			hitsAt = append(hitsAt, ol.count())
			if err != nil {
				return browser.Result{}, err
			}
			if done {
				return browser.Result{Cookies: s.cookies, Browser: "Fake"}, nil
			}
		}
		return browser.Result{}, browser.ErrClosed
	})
	var log bytes.Buffer
	sess, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir(), HTTP: hc, Now: clk.now, Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{0, 1, 1, 1, 2, 3}; fmt.Sprint(hitsAt) != fmt.Sprint(want) {
		t.Fatalf("verify cadence %v, want %v", hitsAt, want)
	}
	if sess.Source != "browser" || sess.AppleID != "dev@example.com" || sess.ProviderID != 123 ||
		sess.ProviderName != "Acme AB" || !sess.CreatedAt.Equal(clk.now()) {
		t.Fatalf("session %+v", sess)
	}
	names := map[string]bool{}
	for _, c := range sess.Cookies {
		names[c.Name] = true
	}
	if len(sess.Cookies) != 3 || !names["myacinfo"] || !names["dqsid"] || !names["DESexample"] {
		t.Fatalf("cookies %v", names)
	}
	if c := cookieByName(sess, "myacinfo"); !c.HTTPOnly || !c.Secure || !c.Expires.Equal(future) {
		t.Fatalf("myacinfo attrs %+v", *c)
	}
	if c := cookieByName(sess, trust.Name); c.Path != trust.Path || c.Domain != trust.Domain || !c.Expires.Equal(future) {
		t.Fatal("lost path, domain or expiry of trust cookie")
	}
	if gotReq.StartURL != apps || gotReq.FrameScript == "" || gotReq.CookieDomain == nil || !gotReq.CookieDomain(trust.Domain) || gotReq.CookieDomain(other.Domain) {
		t.Fatal("incorrect browser sign-in request")
	}
	if gotOpts.Headless || gotOpts.ProfileDir == "" {
		t.Fatalf("options %+v", gotOpts)
	}
	out := log.String()
	for _, private := range []string{"GOOD", "BAD", "trust-fixture", sess.AppleID, sess.ProviderName} {
		if strings.Contains(out, private) {
			t.Fatalf("private session data in progress: %q", out)
		}
	}
	for _, message := range []string{"Leave the window open even after your apps appear", "closes automatically", "Verifying", "not been accepted yet", "session verified"} {
		if strings.Count(out, message) != 1 {
			t.Fatalf("expected %q once in progress: %q", message, out)
		}
	}
}

// Apple rolls dqsid when it answers and the old value dies; the session
// BrowserLogin returns must carry the rolled one, or the first use after
// sign-in finds it expired.
func TestBrowserLoginKeepsCookiesRolledWhileVerifying(t *testing.T) {
	var mu sync.Mutex
	live := "D1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(r.Header.Get("Cookie"), "dqsid="+live) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		live += "x"
		w.Header().Add("Set-Cookie", "dqsid="+live+"; Domain=appstoreconnect.apple.com; Path=/; Secure; HttpOnly")
		_, _ = fmt.Fprint(w, `{"user":{"emailAddress":"dev@example.com"},"provider":{"providerId":123}}`)
	}))
	t.Cleanup(srv.Close)
	hc := serverClient(srv)
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	ck := []browser.Cookie{
		{Name: "myacinfo", Value: "GOOD", Domain: ".apple.com", Path: "/"},
		{Name: "dqsid", Value: "D1", Domain: "appstoreconnect.apple.com", Path: "/"},
	}
	stubBrowser(t, func(ctx context.Context, _ browser.Options, r browser.Request) (browser.Result, error) {
		if done, err := r.Check(ctx, "https://appstoreconnect.apple.com/apps", ck); err != nil || !done {
			return browser.Result{}, fmt.Errorf("check: done=%v err=%v", done, err)
		}
		return browser.Result{Cookies: ck, Browser: "Fake"}, nil
	})
	sess, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir(), HTTP: hc, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := Validate(context.Background(), hc, sess, clk.now()); err != nil {
			t.Fatalf("use %d after sign-in: %v", i+1, err)
		}
	}
}

func TestBrowserLoginLogsVerifyErrorOnce(t *testing.T) {
	ol, hc := newOlympus(t)
	ol.status = http.StatusInternalServerError
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	ck := []browser.Cookie{{Name: "myacinfo", Value: "SECRET", Domain: ".apple.com", Path: "/"}}
	stubBrowser(t, func(ctx context.Context, _ browser.Options, r browser.Request) (browser.Result, error) {
		if r.FrameScript != "" || r.NeedsHuman("https://appstoreconnect.apple.com/login") {
			t.Fatal("silent SSO must not attach to sign-in iframes or stop at a login redirect")
		}
		for range 3 {
			clk.add(verifyEvery)
			if done, err := r.Check(ctx, "", ck); done || err != nil {
				t.Fatalf("done=%v err=%v", done, err)
			}
		}
		return browser.Result{}, browser.ErrInteractionRequired
	})
	var log bytes.Buffer
	_, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir(), HTTP: hc, Now: clk.now, Log: &log, Headless: true})
	if !errors.Is(err, browser.ErrInteractionRequired) {
		t.Fatalf("err %v", err)
	}
	if out := log.String(); strings.Count(out, "verification is unavailable") != 1 || strings.Count(out, "Verifying") != 1 ||
		strings.Contains(out, "SECRET") || strings.Contains(out, "Leave the window open") || !strings.Contains(err.Error(), "verification is unavailable") {
		t.Fatalf("log %q, err %v", out, err)
	}
	if ol.count() != 3 {
		t.Fatalf("verifies %d", ol.count())
	}
}

func TestBrowserLoginPending(t *testing.T) {
	const login = ASCOrigin + "/login?targetUrl=%2Fapps&authResult=FAILED&state=PRIVATE"
	const apps = ASCOrigin + "/apps/PRIVATE"
	ck := []browser.Cookie{{Name: "myacinfo", Value: "PRIVATE", Domain: ".apple.com", Path: "/"}}
	for _, tc := range []struct {
		name  string
		steps []pollStep
		want  string
		hits  int
	}{
		{"initial redirect", []pollStep{{page: login, cookies: ck}}, "waiting for sign-in to finish", 0},
		{"landing without session", []pollStep{{page: login}, {page: apps}}, "waiting for a session", 0},
		{"returned to login", []pollStep{{page: login}, {page: apps}, {page: login, cookies: ck}}, "Back on the Apple sign-in page", 0},
		{"not accepted", []pollStep{{page: apps, cookies: ck}}, "not been accepted yet", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ol, hc := newOlympus(t)
			clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
			stubBrowser(t, func(ctx context.Context, _ browser.Options, r browser.Request) (browser.Result, error) {
				for _, step := range tc.steps {
					for range 3 {
						if done, err := r.Check(ctx, step.page, step.cookies); done || err != nil {
							t.Fatalf("done=%v err=%v", done, err)
						}
					}
				}
				return browser.Result{}, browser.ErrClosed
			})
			var log bytes.Buffer
			_, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir(), HTTP: hc, Now: clk.now, Log: &log})
			if !errors.Is(err, browser.ErrClosed) || !strings.Contains(err.Error(), tc.want) || ol.count() != tc.hits {
				t.Fatalf("err %v, verifies %d", err, ol.count())
			}
			if strings.Count(log.String(), tc.want) != 1 {
				t.Fatalf("expected %q once in progress: %q", tc.want, log.String())
			}
			out := log.String() + err.Error()
			for _, private := range []string{"PRIVATE", "https:", "targetUrl", "FAILED", "rejected"} {
				if strings.Contains(out, private) {
					t.Fatalf("unsafe or misleading diagnostic %q", out)
				}
			}
		})
	}
}

func TestBrowserLoginClosedDuringVerification(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			cancel() // window closes during the retry
		}
		return nil, errors.New("transport detail https://example.com/?token=PRIVATE")
	})}
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	ck := []browser.Cookie{{Name: "myacinfo", Value: "PRIVATE", Domain: ".apple.com", Path: "/"}}
	stubBrowser(t, func(_ context.Context, _ browser.Options, r browser.Request) (browser.Result, error) {
		for range 2 {
			clk.add(verifyEvery)
			if done, err := r.Check(ctx, ASCOrigin+"/apps", ck); done || err != nil {
				t.Fatalf("done=%v err=%v", done, err)
			}
		}
		return browser.Result{}, browser.ErrClosed
	})
	var log bytes.Buffer
	_, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir(), HTTP: hc, Now: clk.now, Log: &log})
	if !errors.Is(err, browser.ErrClosed) || !strings.Contains(err.Error(), "Verifying") || !strings.Contains(log.String(), "verification is unavailable") {
		t.Fatalf("err %v, log %q", err, log.String())
	}
	out := log.String() + err.Error()
	if strings.Contains(out, "PRIVATE") || strings.Contains(out, "transport detail") || strings.Contains(out, "https:") {
		t.Fatalf("leaked validation detail: %q", out)
	}
}

func TestBrowserLoginErrorsPassThrough(t *testing.T) {
	for _, want := range []error{browser.ErrClosed, browser.ErrNoBrowser, browser.ErrInteractionRequired} {
		stubBrowser(t, func(context.Context, browser.Options, browser.Request) (browser.Result, error) {
			return browser.Result{}, fmt.Errorf("browser: %w", want)
		})
		if _, err := BrowserLogin(context.Background(), BrowserLoginOptions{ProfileDir: t.TempDir()}); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	if _, err := BrowserLogin(context.Background(), BrowserLoginOptions{}); err == nil {
		t.Fatal("empty ProfileDir accepted")
	}
}

func TestNeedsHuman(t *testing.T) {
	cases := map[string]bool{
		"https://idmsa.apple.com/appleauth/auth/verify/trusteddevice": true,
		"https://idmsa.apple.com/appleauth/auth/signin":               false,
		"https://appstoreconnect.apple.com/login":                     false,
		"https://appstoreconnect.apple.com/login?targetUrl=%2Fa":      false,
		"https://appstoreconnect.apple.com/apps":                      false,
		"https://appstoreconnect.apple.com/loginx":                    false,
		"https://example.com/login":                                   false,
		"about:blank":                                                 false,
	}
	for u, want := range cases {
		if got := needsHuman(u); got != want {
			t.Errorf("needsHuman(%q) = %v", u, got)
		}
	}
}

func TestBrowserProfileDir(t *testing.T) {
	if got := BrowserProfileDir("/s", "work"); got != filepath.Join("/s", "web", "browser", "work") {
		t.Fatalf("got %q", got)
	}
	got := BrowserProfileDir("/s", "../evil")
	if filepath.Dir(got) != filepath.Join("/s", "web", "browser") || strings.Contains(got, "..") {
		t.Fatalf("unsafe name not hashed: %q", got)
	}
}

func TestRememberMeScriptMarksOnce(t *testing.T) {
	for _, s := range []string{"remember-me", rememberAttr, "el.click()", "hasAttribute"} {
		if !strings.Contains(rememberMeScript, s) {
			t.Errorf("script lacks %q", s)
		}
	}
}
