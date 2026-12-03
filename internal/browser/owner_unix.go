//go:build unix

package browser

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryLock(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrProfileInUse
	}
	return err
}

func ownerGone(pid int) bool        { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) }
func terminate(p *os.Process) error { return p.Signal(unix.SIGTERM) }
