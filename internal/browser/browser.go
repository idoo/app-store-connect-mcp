package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// ErrInteractionRequired means a headless run reached a page that needs the
// human (sign-in form, 2FA) or never finished signing in.
var ErrInteractionRequired = errors.New("the human needs to sign in")

// ErrClosed means the browser confirmed that the tracked sign-in tab is gone.
var ErrClosed = errors.New("sign-in tab closed before completion")

// ErrDisconnected means the browser connection was lost or stopped responding.
// It does not imply that the human closed the sign-in tab.
var ErrDisconnected = errors.New("lost connection to the browser before sign-in finished")

// ErrProfileInUse means the dedicated profile is busy and cannot safely be reclaimed.
var ErrProfileInUse = errors.New("sign-in window open, skipping: another browser is using the dedicated profile")

// signInHint is printed when the interactive window opens; %s is the browser.
const signInHint = "Sign in in the %s window that just opened (a separate app-store-connect-mcp profile; your own browser profile is not touched). The window closes by itself when sign-in is done."

const (
	pollEvery   = time.Second
	readTimeout = 5 * time.Second
)

// Options configures the browser launch.
type Options struct {
	ProfileDir  string        // dedicated user-data-dir; created 0700
	BrowserPath string        // "" = auto-detect (EnvBrowser, default browser, other Chromium, downloaded CfT)
	Headless    bool          // silent renewal
	Timeout     time.Duration // overall; default SignInWait interactive, 60 s headless
	Log         io.Writer     // human-readable progress lines; never secrets; nil = discard
	BinDir      string        // Chrome for Testing dir; "" = <state dir>/browser-bin
}

// Cookie is a browser cookie.
type Cookie struct {
	Name, Value, Domain, Path string
	Expires                   time.Time // zero = session cookie
	HTTPOnly, Secure          bool
}

// Request says where Login starts and when it is done.
type Request struct {
	StartURL string // first page opened
	// CookieDomain selects which domains may leave the dedicated profile;
	// unlike a URL filter it includes cookies scoped to deeper sign-in paths.
	CookieDomain func(domain string) bool
	// Check runs on every poll (~1 s) with those cookies and the
	// top-level page URL; done=true ends Login successfully with those cookies.
	// A non-nil error aborts Login (wrapped). Check must be cheap when nothing changed.
	Check func(ctx context.Context, pageURL string, cookies []Cookie) (done bool, err error)
	// NeedsHuman reports that pageURL is an interactive sign-in page; in a
	// headless run Login then returns ErrInteractionRequired at once. Optional.
	NeedsHuman func(pageURL string) bool
	// FrameScript is JavaScript evaluated best-effort in every frame,
	// including cross-origin (OOPIF) iframes, on every poll, e.g. to tick a
	// "Keep me signed in" checkbox. It runs in an isolated world per document
	// and must be idempotent. Errors are ignored. Optional.
	FrameScript string
}

// Result is what Login captured.
type Result struct {
	Cookies []Cookie // the cookies Check accepted
	Browser string   // display name, e.g. "Brave Browser"
}

// SignInWait is how long a visible sign-in window waits for the human (who
// may be away from the computer when it opens).
const SignInWait = 30 * time.Minute

// Login launches the browser with the dedicated profile, opens r.StartURL and
// polls until r.Check accepts the cookies. The browser is always closed
// before Login returns.
func Login(ctx context.Context, o Options, r Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if r.StartURL == "" {
		return Result{}, errors.New("browser: StartURL is required")
	}
	if r.Check == nil {
		return Result{}, errors.New("browser: Check is required")
	}
	if r.CookieDomain == nil {
		return Result{}, errors.New("browser: CookieDomain is required")
	}
	if o.ProfileDir == "" {
		return Result{}, errors.New("browser: ProfileDir is required")
	}
	if o.Timeout <= 0 {
		o.Timeout = SignInWait
		if o.Headless {
			o.Timeout = 60 * time.Second
		}
	}
	logw := o.Log
	if logw == nil {
		logw = io.Discard
	}
	if !o.Headless && !HasDisplay() {
		return Result{}, errors.New("browser: no display (DISPLAY and WAYLAND_DISPLAY are unset); sign in on a desktop session, or use `app-store-connect-mcp web import`")
	}
	if err := os.MkdirAll(o.ProfileDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("browser: create profile dir: %w", err)
	}
	// Serialize the check and launch across servers: two callers must not
	// both decide to replace the same abandoned window.
	claim, err := lockLaunch(o.ProfileDir)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if claim != nil {
			_ = claim.Close()
		}
	}()
	if err := prepareProfile(o.ProfileDir, o.Headless, logw); err != nil {
		return Result{}, err
	}
	if o.BinDir == "" {
		o.BinDir = defaultBinDir()
	}
	exe, name, note, err := resolveBrowser(ctx, o.BrowserPath, o.BinDir, logw)
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if err != nil {
		return Result{}, err
	}
	if note != "" {
		fmt.Fprintln(logw, note)
	}
	// LaunchServices otherwise makes every interactive window a child of launchd.
	deadline := time.Now().Add(o.Timeout)
	owner := fmt.Sprintf("%d:%d", os.Getpid(), deadline.UnixNano())
	_ = os.Chmod(o.ProfileDir, 0o700) //nolint:gosec // G302: a directory needs the x bit; 0700 is owner-only
	if err := writePreferences(o.ProfileDir); err != nil {
		return Result{}, err
	}
	excludeFromBackup(o.ProfileDir)
	bctx, cleanup, err := start(ctx, o, exe, owner)
	defer cleanup()
	if err != nil {
		return Result{}, err
	}
	_ = claim.Close()
	claim = nil
	wctx, cancelW := context.WithDeadline(bctx, deadline)
	defer cancelW()
	s := &session{ctx: wctx, parent: ctx, headless: o.Headless, timeout: o.Timeout}
	t := chromedp.FromContext(bctx).Target
	if t == nil || t.TargetID == "" {
		return Result{}, s.wrap(ErrDisconnected)
	}
	s.targetID = t.TargetID
	if err := s.open(r.StartURL); err != nil {
		return Result{}, err
	}
	if !o.Headless {
		fmt.Fprintf(logw, signInHint+"\n", name)
	}
	cs, err := s.poll(r, chromedp.Targets, readCookies)
	if err != nil {
		return Result{}, err
	}
	return Result{Cookies: cs, Browser: name}, nil
}

// decide is one poll's verdict: Check first (a signed-in profile may still
// show a sign-in URL for a moment), then, headless only, whether the page
// needs a person.
func decide(ctx context.Context, headless bool, pageURL string, cookies []Cookie, r Request) (bool, error) {
	done, err := r.Check(ctx, pageURL, cookies)
	if err != nil {
		return false, fmt.Errorf("browser: sign-in check: %w", err)
	}
	if done {
		return true, nil
	}
	if headless && r.NeedsHuman != nil && r.NeedsHuman(pageURL) {
		return false, fmt.Errorf("%w (%s asks for a sign-in)", ErrInteractionRequired, pageLabel(pageURL))
	}
	return false, nil
}

type session struct {
	ctx      context.Context // overall timeout, child of the browser context
	parent   context.Context // caller's context
	headless bool
	timeout  time.Duration
	targetID target.ID
}

// open navigates exactly once. A failed navigation is not permission to
// create a new tab or repeat a sign-in request.
func (s *session) open(url string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if s.headless {
		v, err := chromedp.CallBrowser(ctx, cdpbrowser.GetVersion, cdp.Empty{})
		if err != nil {
			return s.wrap(ErrDisconnected)
		}
		if _, err := chromedp.Call(ctx, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{UserAgent: headfulUA(v.UserAgent)}); err != nil {
			return s.wrap(ErrDisconnected)
		}
	}
	if _, err := chromedp.Call(ctx, page.Navigate, page.NavigateParams{URL: url}); err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return s.wrap(ErrDisconnected)
		}
		if _, _, err := s.page(chromedp.Targets); err != nil {
			return err
		}
		return s.wrap(errors.New("browser: could not open the sign-in page"))
	}
	return s.wrap(nil)
}

type listTargets func(context.Context) ([]*target.Info, error)

// poll runs the sign-in loop until Check accepts the cookies.
func (s *session) poll(r Request, list listTargets, cookies func(context.Context) ([]*network.Cookie, error)) ([]Cookie, error) {
	frames := newFrameRunner(s.ctx, r.FrameScript)
	defer frames.close()
	retryingCookies := false
	for {
		if err := s.sleep(); err != nil {
			return nil, err
		}
		tab, infos, err := s.page(list)
		if err != nil {
			return nil, err
		}
		frames.run(infos)
		ctx, cancel := context.WithTimeout(s.ctx, readTimeout)
		raw, err := cookies(ctx)
		cancel()
		if ended := s.wrap(nil); ended != nil {
			return nil, ended
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, ErrDisconnected
			}
			// Start the retry with a fresh target list, not a stale URL.
			if !retryingCookies {
				retryingCookies = true
				continue
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, ErrDisconnected
			}
			return nil, errors.New("browser: could not read sign-in cookies")
		}
		retryingCookies = false
		cs := captureCookies(raw, r.CookieDomain)
		done, err := decide(s.ctx, s.headless, tab.URL, cs, r)
		if err := s.wrap(err); err != nil {
			return nil, err
		}
		if done {
			return cs, nil
		}
	}
}

func (s *session) sleep() error {
	t := time.NewTimer(pollEvery)
	defer t.Stop()
	select {
	case <-t.C:
	case <-s.ctx.Done():
	}
	return s.wrap(nil)
}

// A successful GetTargets is authoritative for the original tab. Reuse its
// snapshot for the URL and iframe list; never follow another page.
func (s *session) page(list listTargets) (*target.Info, []*target.Info, error) {
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(s.ctx, readTimeout)
		infos, err := list(ctx)
		cancel()
		if ended := s.wrap(nil); ended != nil {
			return nil, nil, ended
		}
		if err == nil {
			for _, t := range infos {
				if t != nil && t.TargetID == s.targetID {
					return t, infos, nil
				}
			}
			return nil, nil, ErrClosed
		}
		// Retry a transient read once, on the same connection. chromedp
		// can report a lost connection before it cancels s.ctx.
		if attempt != 0 || errors.Is(err, context.Canceled) {
			return nil, nil, ErrDisconnected
		}
		if err := s.sleep(); err != nil {
			return nil, nil, err
		}
	}
}

// Read the dedicated profile's cookies independent of the current redirect,
// frame or path. Only allowed domains are exposed to the caller.
func readCookies(ctx context.Context) ([]*network.Cookie, error) {
	res, err := chromedp.CallBrowser(ctx, storage.GetCookies, storage.GetCookiesParams{})
	return res.Cookies, err
}

func captureCookies(cookies []*network.Cookie, allowed func(string) bool) []Cookie {
	out := make([]Cookie, 0, len(cookies))
	for _, c := range cookies {
		// Our HTTP jar has no partition key; never turn a partitioned cookie
		// into a credential that can be sent outside its original partition.
		if c == nil || !allowed(c.Domain) || c.PartitionKey != nil || c.PartitionKeyOpaque {
			continue
		}
		out = append(out, Cookie{
			Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Expires: cdpExpires(c.Expires), HTTPOnly: c.HTTPOnly, Secure: c.Secure,
		})
	}
	return out
}

// wrap gives caller cancellation and sign-in timeouts precedence over a
// simultaneous CDP failure (or a result returned after cancellation).
func (s *session) wrap(err error) error {
	if s.parent.Err() != nil {
		return s.parent.Err()
	}
	if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
		if s.headless {
			return fmt.Errorf("%w: sign-in not finished within %s: %w", ErrInteractionRequired, s.timeout, context.DeadlineExceeded)
		}
		return fmt.Errorf("browser: timed out waiting for sign-in after %s: %w", s.timeout, context.DeadlineExceeded)
	}
	if s.ctx.Err() != nil {
		return ErrDisconnected
	}
	return err
}
