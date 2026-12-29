package websession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/idoo/app-store-connect-mcp/internal/browser"
)

const (
	// Start at a protected resource so the site can reuse its own SSO.
	browserStartURL = ASCOrigin + "/apps"
	// verifyEvery bounds /olympus/v1/session checks while the cookies that
	// identify the sign-in (myacinfo, dqsid) stay the same.
	verifyEvery = 10 * time.Second
	// rememberAttr marks a checkbox the script already ticked once.
	rememberAttr = "data-ascmcp-remember"
)

// Keep the same sign-in hosts as before, but include every cookie path.
func browserCookieDomain(domain string) bool {
	switch strings.ToLower(strings.TrimPrefix(domain, ".")) {
	case "apple.com", "appstoreconnect.apple.com", "idmsa.apple.com", "www.apple.com":
		return true
	}
	return false
}

// rememberMeScript ticks Apple's "Keep me signed in" checkbox once per
// element; a human who unticks it afterwards is respected.
const rememberMeScript = `(function(){
if (location.origin !== "https://idmsa.apple.com" && location.origin !== "https://appstoreconnect.apple.com") return;
var seen = new Set();
var boxes = [];
var add = function(el){ if (el && el.type === "checkbox" && !seen.has(el)) { seen.add(el); boxes.push(el); } };
add(document.querySelector('input#remember-me[type=checkbox]'));
document.querySelectorAll('input[type=checkbox]').forEach(function(el){
  if (/remember/i.test(el.id || "") || /remember/i.test(el.name || "")) { add(el); return; }
  var lab = el.closest("label") || (el.id ? document.querySelector('label[for="' + CSS.escape(el.id) + '"]') : null);
  if (lab && /remember|keep me signed in/i.test(lab.textContent || "")) { add(el); }
});
boxes.forEach(function(el){
  if (el.disabled || el.hasAttribute("` + rememberAttr + `")) { return; }
  el.setAttribute("` + rememberAttr + `", "1");
  if (!el.checked) { el.click(); }
});
})();`

// browserLogin is browser.Login; tests replace it.
var browserLogin = browser.Login

// BrowserProfileDir is where the dedicated browser profile for a credentials
// profile lives: <stateDir>/web/browser/<safe profile name>.
func BrowserProfileDir(stateDir, profile string) string {
	return filepath.Join(stateDir, "web", "browser", safeProfileName(profile))
}

// BrowserLoginOptions configures [BrowserLogin].
type BrowserLoginOptions struct {
	ProfileDir  string        // dedicated browser user-data-dir, see BrowserProfileDir
	BrowserPath string        // "" = auto-detect (browser.EnvBrowser, default browser, …)
	Headless    bool          // silent renewal: fail with browser.ErrInteractionRequired instead of asking
	Timeout     time.Duration // overall; 0 = the browser package default
	Log         io.Writer     // progress lines for the human; never secrets; nil = discard
	HTTP        *http.Client  // for the /olympus/v1/session verification; nil = 30 s client
	Now         func() time.Time
}

// BrowserLogin opens App Store Connect in the dedicated browser profile, waits until the
// cookies yield a valid /olympus/v1/session, and returns the session (Source "browser"),
// AppleID and team filled from the olympus answer. Only unexpired *.apple.com cookies
// are kept. browser.ErrNoBrowser, browser.ErrClosed and
// browser.ErrInteractionRequired stay matchable with errors.Is.
func BrowserLogin(ctx context.Context, o BrowserLoginOptions) (*Session, error) {
	if o.ProfileDir == "" {
		return nil, errors.New("websession: browser login: profile directory is required")
	}
	logw := o.Log
	if logw == nil {
		logw = io.Discard
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	c := &browserCheck{hc: o.HTTP, now: o.Now, log: logw, interactive: !o.Headless, stage: "Opening App Store Connect."}
	script := ""
	if !o.Headless {
		script = rememberMeScript
		_, _ = fmt.Fprintln(logw, "Sign in to App Store Connect. If Apple asks, choose Trust to keep this dedicated profile signed in. Leave the window open even after your apps appear. It closes automatically once the session is verified.")
	}
	_, err := browserLogin(ctx, browser.Options{
		ProfileDir:  o.ProfileDir,
		BrowserPath: o.BrowserPath,
		Headless:    o.Headless,
		Timeout:     o.Timeout,
		Log:         logw,
	}, browser.Request{
		StartURL:     browserStartURL,
		CookieDomain: browserCookieDomain,
		Check:        c.check,
		NeedsHuman:   needsHuman,
		FrameScript:  script,
	})
	if err == nil && c.sess == nil {
		err = errors.New("the browser finished without a verified session")
	}
	if err != nil {
		return nil, fmt.Errorf("websession: browser login: %w. Last stage: %s", err, c.stage)
	}
	// The verified session, with any cookies Apple rolled while verifying:
	// the browser's copy of the cookies may already be superseded.
	sess := c.sess
	sess.AppleID = c.info.AppleID
	sess.ProviderID = c.info.Provider.ID
	sess.ProviderName = c.info.Provider.Name
	sess.CreatedAt = o.Now()
	sess.Source = "browser"
	_, _ = fmt.Fprintln(logw, "App Store Connect session verified.")
	return sess, nil
}

// Only fixed messages may enter progress or the final error. Even a normal
// initial SSO redirect can have authResult=FAILED in its query string.
const (
	stageSignIn      = "On the Apple sign-in page; waiting for sign-in to finish."
	stageReturned    = "Back on the Apple sign-in page after reaching App Store Connect; still waiting."
	stageSession     = "Reached App Store Connect; waiting for a session."
	stageVerifying   = "Verifying the App Store Connect session with Apple."
	stageNotAccepted = "The session has not been accepted yet; still waiting."
	stageUnavailable = "Session verification is unavailable; still waiting."
)

// browserCheck is the browser.Request Check: it verifies the captured
// cookies against olympus, at most every verifyEvery unless myacinfo or
// dqsid changed. browser.Login calls it from one goroutine.
type browserCheck struct {
	hc          *http.Client
	now         func() time.Time
	log         io.Writer
	interactive bool

	landed     bool
	stage      string
	lastPrint  string
	lastVerify time.Time
	info       *Info
	sess       *Session // the session that verified, with rolled cookies applied
}

func (c *browserCheck) progress(stage string) {
	if c.stage != stage {
		c.stage = stage
		_, _ = fmt.Fprintln(c.log, stage)
	}
}

func (c *browserCheck) check(ctx context.Context, pageURL string, cookies []browser.Cookie) (bool, error) {
	landing, signIn := browserPage(pageURL)
	if landing {
		if !c.landed || c.stage == stageReturned {
			c.progress(stageSession)
		}
		c.landed = true
	}
	// Do not close the visible window on a valid session cookie while the
	// sign-in UI (including Apple's optional trust decision) is still open.
	if landing || !c.interactive {
		now := c.now()
		sess := &Session{Cookies: appleCookies(cookies, now)}
		if fp := identityPrint(sess); fp != "" {
			return c.verify(ctx, sess, fp, now), nil
		}
	}
	switch {
	case landing:
		c.progress(stageSession)
	case signIn && c.landed:
		c.progress(stageReturned)
	case signIn:
		c.progress(stageSignIn)
	}
	return false, nil
}

func (c *browserCheck) verify(ctx context.Context, sess *Session, fp string, now time.Time) bool {
	if fp == c.lastPrint && now.Sub(c.lastVerify) < verifyEvery {
		return false
	}
	c.lastPrint, c.lastVerify = fp, now
	// Retrying the same pending result must not alternate two log lines
	// every verifyEvery. A close during any attempt still reports verification.
	if c.stage != stageNotAccepted && c.stage != stageUnavailable {
		c.progress(stageVerifying)
	}
	info, err := Validate(ctx, c.hc, sess, now)
	switch {
	case err == nil:
		c.info, c.sess = info, sess
		return true
	case ctx.Err() != nil:
		c.stage = stageVerifying
	case errors.Is(err, ErrExpired):
		c.progress(stageNotAccepted)
	default:
		c.progress(stageUnavailable)
	}
	return false
}

// identityPrint hashes the myacinfo and dqsid values; "" without myacinfo.
func identityPrint(s *Session) string {
	var myac, dq []string
	for _, ck := range s.Cookies {
		switch ck.Name {
		case "myacinfo":
			if ck.Value != "" {
				myac = append(myac, ck.Value)
			}
		case "dqsid":
			dq = append(dq, ck.Value)
		}
	}
	if len(myac) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(myac, "\x00") + "\x01" + strings.Join(dq, "\x00")))
	return hex.EncodeToString(sum[:])
}

// appleCookies converts browser cookies, keeping unexpired *.apple.com ones.
func appleCookies(in []browser.Cookie, now time.Time) []Cookie {
	out := make([]Cookie, 0, len(in))
	for _, c := range in {
		if c.Name == "" || !isAppleDomain(c.Domain) {
			continue
		}
		if !c.Expires.IsZero() && !c.Expires.After(now) {
			continue
		}
		out = dedupe(out, Cookie{
			Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Expires: c.Expires, Secure: c.Secure, HTTPOnly: c.HTTPOnly,
		})
	}
	return out
}

func browserPage(pageURL string) (landing, signIn bool) {
	u, err := url.Parse(pageURL)
	if err != nil || u.Scheme != "https" {
		return false, false
	}
	switch u.Host {
	case "appstoreconnect.apple.com":
		login := u.Path == "/login" || strings.HasPrefix(u.Path, "/login/")
		return !login, login
	case "idmsa.apple.com":
		return false, true
	}
	return false, false
}

// An SSO redirect through /login or idmsa is not a request for input.
// Wait for it to finish, or for the overall headless deadline. Only a
// specific verification challenge can be recognized by its URL alone.
func needsHuman(pageURL string) bool {
	u, err := url.Parse(pageURL)
	return err == nil && u.Scheme == "https" && u.Host == "idmsa.apple.com" &&
		strings.HasPrefix(u.Path, "/appleauth/auth/verify/")
}
