package repo

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// maxSnapshotBytes bounds what a snapshot may write to disk.
const maxSnapshotBytes = 512 << 20

// Snapshot extracts the pinned commit (the pull request head, else the base)
// into a fresh temporary directory outside the checkout and returns it with a
// function that removes it. A program run there sees only that commit's files:
// not the checkout's branch, uncommitted or untracked files, or its .git.
// It uses git archive on the local object store with git's network-free
// environment (a partial clone is refused when the repository is opened), and
// extracts regular files and directories only: symbolic links and submodules
// are left out, so nothing in it points outside the directory.
func (s *Session) Snapshot(ctx context.Context) (dir string, cleanup func(), err error) {
	commit := s.Head
	if commit == "" {
		commit = s.Base
	}
	if commit == "" {
		return "", nil, errors.New("no pinned commit to snapshot")
	}
	dir, err = os.MkdirTemp("", "agency-snapshot-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := s.Repo.extract(ctx, commit, dir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("snapshot of %.12s: %w", commit, err)
	}
	return dir, cleanup, nil
}

func (r *Repo) extract(ctx context.Context, commit, dir string) error {
	cmd := exec.CommandContext(ctx, "git", "archive", "--format=tar", commit)
	cmd.Dir, cmd.Env = r.Root, gitEnv()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	xerr := untar(out, dir)
	_, _ = io.Copy(io.Discard, out)
	if werr := cmd.Wait(); werr != nil && xerr == nil {
		xerr = fmt.Errorf("git archive: %w", werr)
	}
	return xerr
}

func untar(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeXGlobalHeader || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir) {
			continue
		}
		if !filepath.IsLocal(h.Name) {
			return fmt.Errorf("unsafe path %q in archive", h.Name)
		}
		p := filepath.Join(dir, h.Name)
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if total += h.Size; total > maxSnapshotBytes {
			return errors.New("commit is too large to snapshot")
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, cerr := io.Copy(f, tr)
		if err := errors.Join(cerr, f.Close()); err != nil {
			return err
		}
	}
}
