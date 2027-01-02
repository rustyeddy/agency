//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package flowrun

import (
	"errors"
	"fmt"
	"runtime"
)

// lockHost fails as the durable runner does where there is no flock.
func lockHost(string) (func() error, error) {
	return nil, fmt.Errorf("durable: the durable runner is unsupported on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
