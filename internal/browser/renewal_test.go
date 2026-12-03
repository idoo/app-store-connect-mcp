package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// With ASC_TEST_CHROMIUM set to an installed browser executable, exercise the
// real CDP launch, redirects, cookie scopes and profile persistence. No Apple
// account, existing profile, credentials or interactive window is involved.
func TestHeadlessRenewFromDedicatedProfile(t *testing.T) {
	exe := os.Getenv("ASC_TEST_CHROMIUM")
	if exe == "" {
		t.Skip("set ASC_TEST_CHROMIUM to a Chromium executable")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first-login":
			http.SetCookie(w, &http.Cookie{Name: "test_trust", Value: "test", Path: "/auth", MaxAge: 300, HttpOnly: true})
		case "/login":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<script>setTimeout(() => location.replace('/auth/exchange'), 1500)</script>`)
		case "/auth/exchange":
			c, err := r.Cookie("test_trust")
			if err != nil || c.Value != "test" {
				http.Error(w, "untrusted", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "test_session", Value: "live", Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/apps", http.StatusFound)
		}
	}))
	defer srv.Close()
	o := Options{ProfileDir: t.TempDir(), BrowserPath: exe, Headless: true, Timeout: 15 * time.Second}
	for _, tc := range []struct{ path, landing, cookie string }{{"/first-login", "/first-login", "test_trust"}, {"/login", "/apps", "test_session"}} {
		r := Request{StartURL: srv.URL + tc.path, CookieDomain: func(d string) bool { return d == "127.0.0.1" }, Check: func(_ context.Context, page string, cookies []Cookie) (bool, error) {
			for _, c := range cookies {
				if c.Name == tc.cookie && page == srv.URL+tc.landing {
					return true, nil
				}
			}
			return false, nil
		}}
		if _, err := Login(t.Context(), o, r); err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}
}
