//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package durable

import (
	"errors"
	"fmt"
	"runtime"
)

func (s *Store) lock(string) (func() error, error) {
	return nil, fmt.Errorf("durable: the durable runner is unsupported on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
