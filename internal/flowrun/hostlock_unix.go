//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package flowrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/rustyeddy/agency/engine/durable"
)

// lockHost takes exclusive ownership of a journal for one Host, making the
// directory if it is not there. The returned function releases it, as does the
// death of the process.
func lockHost(dir string) (release func() error, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("lock the journal: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, hostLockFile), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("lock the journal: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: another host has the journal %s", durable.ErrLocked, dir)
		}
		return nil, fmt.Errorf("lock the journal: %w", err)
	}
	return f.Close, nil
}
