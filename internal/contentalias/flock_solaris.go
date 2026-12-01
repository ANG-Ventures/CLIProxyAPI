//go:build solaris

package contentalias

import "golang.org/x/sys/unix"

// Solaris has no flock(2); a whole-file fcntl write lock gives the same
// exclusive store lock. Upstream's pr-test-build cross-compiles for Solaris.
func flockExclusive(fd int) error {
	return unix.FcntlFlock(uintptr(fd), unix.F_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
}

func flockRelease(fd int) error {
	return unix.FcntlFlock(uintptr(fd), unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}
