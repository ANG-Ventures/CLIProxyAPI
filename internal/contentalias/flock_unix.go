//go:build !solaris

package contentalias

import "syscall"

func flockExclusive(fd int) error { return syscall.Flock(fd, syscall.LOCK_EX) }
func flockRelease(fd int) error   { return syscall.Flock(fd, syscall.LOCK_UN) }
