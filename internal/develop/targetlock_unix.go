//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package develop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// LockTarget takes the lock of an issue of a repository until release is called
// or the process ends. Runs take it shared, a revision and its publishing
// exclusive, so that neither overlaps the other. The lock is kept in the git
// directory of checkout, so that it holds for all its worktrees, whatever
// journal or state directory each process uses. It fails with ErrTargetBusy if
// it cannot be had.
func LockTarget(ctx context.Context, checkout, repoName string, issue int, exclusive bool) (release func(), err error) {
	path, err := targetLockPath(ctx, checkout, repoName, issue)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("lock issue %d of %s: %w", issue, repoName, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock issue %d of %s: %w", issue, repoName, err)
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := flock(f, how, repoName, issue); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return func() { _ = f.Close() }, nil
}

// TargetBusy reports whether any process holds the lock of the issue. It writes
// nothing.
func TargetBusy(ctx context.Context, checkout, repoName string, issue int) (bool, error) {
	path, err := targetLockPath(ctx, checkout, repoName, issue)
	if err != nil {
		return false, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close() // It releases the lock.
	err = flock(f, syscall.LOCK_EX, repoName, issue)
	if errors.Is(err, ErrTargetBusy) {
		return true, nil
	}
	return false, err
}

// targetLockPath is the lock's file in the common git directory of checkout.
func targetLockPath(ctx context.Context, checkout, repoName string, issue int) (string, error) {
	common, err := git(ctx, checkout, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("lock issue %d of %s: %w", issue, repoName, err)
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(checkout, common)
	}
	return filepath.Join(common, "agency-locks", targetLockName(repoName, issue)), nil
}

func flock(f *os.File, how int, repoName string, issue int) error {
	err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return fmt.Errorf("%w: issue %d of %s", ErrTargetBusy, issue, repoName)
	case err != nil:
		return fmt.Errorf("lock issue %d of %s: %w", issue, repoName, err)
	}
	return nil
}
