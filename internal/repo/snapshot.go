package repo

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// maxSnapshotBytes bounds what a snapshot may write to disk.
const maxSnapshotBytes = 512 << 20

// Snapshot extracts the pinned commit (the pull request head, else the base)
// into a fresh temporary directory outside the checkout and returns it with a
// function that removes it. A program run there sees only that commit's files:
// not the checkout's branch, uncommitted or untracked files, or its .git.
// It reads blobs from the local object store with git's network-free
// environment (a partial clone is refused when the repository is opened), keeps
// regular files and their executable bit, and leaves out symbolic links and
// submodules, so nothing in it points outside the directory. File content is
// exactly the committed bytes: no .gitattributes, filter or eol conversion.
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

// extract writes the commit's regular files into dir straight from its blobs.
// It does not use git archive or checkout: both apply repository-controlled
// attributes (export-ignore, export-subst, eol and filter conversions), which a
// pull request could use to hide or alter files in its own review. ls-tree
// lists the tree and cat-file --batch prints each blob's raw bytes.
func (r *Repo) extract(ctx context.Context, commit, dir string) error {
	listing, err := r.gitRaw(ctx, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return err
	}
	type file struct {
		path, sha string
		exec      bool
	}
	var files []file
	for _, ent := range strings.Split(listing, "\x00") {
		if ent == "" {
			continue
		}
		meta, path, ok := strings.Cut(ent, "\t")
		f := strings.Fields(meta) // mode type sha
		if !ok || len(f) != 3 {
			return fmt.Errorf("unreadable tree entry %q", ent)
		}
		if f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
			continue // Symbolic links (120000) and submodules (160000) are left out.
		}
		if !filepath.IsLocal(path) || slices.ContainsFunc(strings.Split(path, "/"), func(c string) bool { return strings.EqualFold(c, ".git") }) {
			return fmt.Errorf("unsafe path %q in tree", path)
		}
		files = append(files, file{path, f[2], f[0] == "100755"})
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir, cmd.Env = r.Root, gitEnv()
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		w := bufio.NewWriter(in)
		for _, f := range files {
			fmt.Fprintln(w, f.sha)
		}
		_ = w.Flush()
		_ = in.Close()
	}()
	rd := bufio.NewReader(out)
	var total int64
	xerr := func() error {
		for _, f := range files {
			head, err := rd.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			h := strings.Fields(head) // sha type size
			if len(h) != 3 || h[1] != "blob" {
				return fmt.Errorf("git cat-file: unexpected answer %q for %s", strings.TrimSpace(head), f.path)
			}
			size, err := strconv.ParseInt(h[2], 10, 64)
			if err != nil || size < 0 {
				return fmt.Errorf("git cat-file: bad size in %q", strings.TrimSpace(head))
			}
			if total += size; total > maxSnapshotBytes {
				return errors.New("commit is too large to snapshot")
			}
			if err := writeBlob(filepath.Join(dir, f.path), f.exec, io.LimitReader(rd, size)); err != nil {
				return err
			}
			if _, err := rd.Discard(1); err != nil { // The newline after the content.
				return err
			}
		}
		return nil
	}()
	_, _ = io.Copy(io.Discard, out)
	if werr := cmd.Wait(); werr != nil && xerr == nil {
		xerr = fmt.Errorf("git cat-file: %w", werr)
	}
	return xerr
}

func writeBlob(path string, exe bool, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if exe {
		mode = 0o755
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(f, r)
	return errors.Join(cerr, f.Close())
}
