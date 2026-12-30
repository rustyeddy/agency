//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package develop

import (
	"context"
	"errors"
	"fmt"
	"runtime"
)

// LockTarget is as on Unix. Revisions are not supported here, so a shared lock
// has nothing to keep out and an exclusive one cannot be had.
func LockTarget(_ context.Context, _, _ string, _ int, exclusive bool) (release func(), err error) {
	if exclusive {
		return nil, fmt.Errorf("revisions are unsupported on %s: %w", runtime.GOOS, errors.ErrUnsupported)
	}
	return func() {}, nil
}

// TargetBusy reports whether any process holds the lock of the issue.
func TargetBusy(context.Context, string, string, int) (bool, error) { return false, nil }
