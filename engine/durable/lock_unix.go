//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package durable

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lock takes exclusive ownership of an instance. The returned function releases
// it, as does the death of the process.
func (s *Store) lock(instance string) (func() error, error) {
	f, err := os.OpenFile(s.lockPath(instance), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("durable: lock instance %q: %w", instance, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %q", ErrLocked, instance)
		}
		return nil, fmt.Errorf("durable: lock instance %q: %w", instance, err)
	}
	return f.Close, nil
}
