//go:build darwin

package browser

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLegacyWindowNeedsOldUnattendedListener(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte(port+"\n/devtools/browser/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--user-data-dir=" + dir, "--remote-debugging-port=0", "--disable-blink-features=AutomationControlled", "--window-size=" + windowSize, "about:blank"}
	classify := func(now time.Time) bool { return legacyAbandoned(os.Getpid(), dir, args, now) }
	if classify(time.Now()) {
		t.Fatal("an idle listener during startup is not an abandoned window")
	}
	old := time.Now().Add(2 * SignInWait)
	if !classify(old) {
		t.Fatal("old dedicated window without a controller was not reclaimed")
	}
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	controller, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	if classify(old) {
		t.Fatal("age must not interrupt a legacy CLI sign-in with an attached controller")
	}
}
