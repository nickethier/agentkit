//go:build unix

package journal

import (
	"errors"
	"os"
	"syscall"
)

func platformSupported() error { return nil }

// lockExclusive blocks until this descriptor holds an exclusive flock.
func lockExclusive(f *os.File) error {
	return flock(f, syscall.LOCK_EX)
}

// unlock releases the descriptor's flock.
func unlock(f *os.File) error {
	return flock(f, syscall.LOCK_UN)
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
