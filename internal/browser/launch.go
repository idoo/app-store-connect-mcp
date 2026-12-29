package browser

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// windowSize is the interactive window size: a normal window, so it is not
// mistaken for one of the user's own browser windows.
const windowSize = "1100,900"

// start launches the browser and returns a chromedp context bound to one tab.
// cleanup is always non-nil and closes the browser gracefully (cookies are
// flushed to the profile), killing it if it does not exit.
func start(ctx context.Context, o Options, exe, owner string) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	// The first CDP call determines the lifetime of the browser. Disarm
	// the startup timeout once attached instead of expiring a live window.
	live, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(30*time.Second, cancel)
	launch := startExec
	if !o.Headless && canLaunchApp {
		if bundle := appBundle(exe); bundle != "" {
			launch, exe = startApp, bundle
		}
	}
	bctx, cleanup, err := launch(live, o, exe, owner)
	if !timer.Stop() || errors.Is(err, context.Canceled) || errors.Is(err, chromedp.ErrStartTimeout) || (bctx != nil && bctx.Err() != nil) {
		err = ErrDisconnected
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return bctx, func() { cleanup(); cancel() }, err
}

// cookieKey says how the profile's cookies are encrypted: mockKeychain and a
// non-empty passwordStore select Chromium's constant key. On macOS a
// vendor-signed Chrome, Brave or Edge uses neither, so cookies are sealed with
// the browser's own "Safe Storage" keychain item. Chrome for Testing keeps the
// mock keychain (it is unsigned, and a keychain item for it would prompt on
// every launch). Linux and Windows keep the basic store: a server has no
// unlocked keyring, and Windows ignores it (cookies use DPAPI).
func cookieKey(goos, exe string) (mockKeychain bool, passwordStore string) {
	if goos == "darwin" && !isCfT(exe) {
		return false, ""
	}
	return true, "basic"
}

// cookieKeyArgs is cookieKey as command-line flags.
func cookieKeyArgs(goos, exe string) []string {
	var args []string
	mock, store := cookieKey(goos, exe)
	if mock {
		args = append(args, "--use-mock-keychain")
	}
	if store != "" {
		args = append(args, "--password-store="+store)
	}
	return args
}

// isCfT reports whether exe (or an .app bundle path) is Chrome for Testing.
// Only the macOS name is distinctive; elsewhere the answer does not matter.
func isCfT(exe string) bool {
	return strings.HasPrefix(filepath.Base(exe), "Google Chrome for Testing")
}

// startExec runs the browser as our child process (headless, non-macOS, or a
// bare executable outside an .app bundle).
func startExec(ctx context.Context, o Options, exe, owner string) (context.Context, func(), error) {
	mock, store := cookieKey(runtime.GOOS, exe)
	var passwordStore any = false // false drops chromedp's default flag
	if store != "" {
		passwordStore = store
	}
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts,
		chromedp.ExecPath(exe),
		chromedp.UserDataDir(o.ProfileDir),
		chromedp.Flag(ownerSwitch, owner),
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("use-mock-keychain", mock),
		chromedp.Flag("password-store", passwordStore),
	)
	if !o.Headless {
		opts = append(opts, chromedp.VisibleWindow,
			chromedp.Flag("start-maximized", false),
			chromedp.Flag("window-size", windowSize))
	}
	// The allocator kills the process when ctx is cancelled.
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	bctx, cancelB := chromedp.NewContext(allocCtx)
	cleanup := func() {
		cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
		_ = chromedp.Cancel(cctx)
		cancel()
		cancelB()
		cancelAlloc()
		// The allocator has waited for this child. Never kill by profile
		// here: a replacement window may already be signing in.
	}
	// First call starts the browser; it must not carry the overall timeout.
	if err := chromedp.Do(bctx); err != nil {
		if bctx.Err() != nil {
			return nil, cleanup, ErrDisconnected
		}
		return nil, cleanup, fmt.Errorf("browser: start %s: %w", exe, err)
	}
	return bctx, cleanup, nil
}

// startApp launches the .app through LaunchServices so its window comes to
// the front, then attaches over the DevTools websocket.
func startApp(ctx context.Context, o Options, bundle, owner string) (context.Context, func(), error) {
	ws, err := launchApp(ctx, bundle, o.ProfileDir, owner)
	if err != nil {
		return nil, func() {}, err
	}
	allocCtx, cancelAlloc := remote.NewAllocator(ctx, ws)
	rootCtx, cancelRoot := chromedp.NewContext(allocCtx)
	cancelTab := func() {}
	cleanup := func() {
		cancelTab()
		cancelRoot()
		cancelAlloc()
		closeApp(ws, o.ProfileDir, owner)
	}
	id, err := initialTab(rootCtx, chromedp.Targets)
	if err != nil {
		return nil, cleanup, err
	}
	bctx, cancelB := chromedp.NewContext(rootCtx, chromedp.WithTargetID(id))
	cancelTab = cancelB
	if err := chromedp.Do(bctx); err != nil {
		// The page may have disappeared between discovery and attach.
		s := session{parent: ctx, ctx: rootCtx, targetID: id}
		if _, _, err := s.page(chromedp.Targets); err != nil {
			return nil, cleanup, err
		}
		return nil, cleanup, ErrDisconnected
	}
	_, _ = chromedp.Call(bctx, page.BringToFront, cdp.Empty{})
	return bctx, cleanup, nil
}

// LaunchServices may publish the DevTools port before the page exists.
// Wait for the existing page: a context without a target opens a new window.
// start bounds this first call without shortening the browser's lifetime.
func initialTab(ctx context.Context, list listTargets) (target.ID, error) {
	for range 20 {
		infos, err := list(ctx)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return "", ErrDisconnected
		}
		if err == nil {
			for _, t := range infos {
				if t != nil && t.Type == "page" && t.TargetID != "" {
					return t.TargetID, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ErrDisconnected
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", ErrDisconnected
}

// closeApp closes a browser we did not start as a child: Browser.close over a
// fresh connection (the caller's may be cancelled), then wait for exit, then
// terminate only the instance this login launched.
func closeApp(ws, profile, owner string) {
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	allocCtx, cancelAlloc := remote.NewAllocator(cctx, ws)
	bctx, cancelB := chromedp.NewContext(allocCtx)
	_, _ = chromedp.CallBrowser(bctx, cdpbrowser.Close, cdp.Empty{})
	cancelB()
	cancelAlloc()
	if !waitProfileExit(profile, 5*time.Second) {
		stopOwned(profile, owner)
	}
}
