//go:build !windows

package browser

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// lockProfile takes the lock on dir's browser profile without waiting, so that
// two itemize runs never share it. It returns ErrBusy if another run has it.
func lockProfile(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- itemize's own file
	if err != nil {
		return nil, errProfile
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, errProfile
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
