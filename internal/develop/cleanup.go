package develop

// Cleanup of a run's worktrees and branches: the only deletions this package
// makes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
	"github.com/rustyeddy/agency/internal/repo"
)

// Cleanup is what would be removed of a run whose pull request was merged.
type Cleanup struct {
	Repo  string
	RunID string
	Pull  int    // The pull request's number, which the caller sets.
	Head  string // The pull request's head commit.
	Items []CleanupItem

	checkout, defaultBranch string
}

// CleanupItem is what one session of a run has left.
type CleanupItem struct {
	Path     string   // The session's, as recorded.
	Branch   string   // The session's.
	Worktree string   // The worktree to remove, as git lists it; empty if gone.
	Ignored  []string // Its ignored paths, which are deleted with it.
	Commit   string   // The branch's commit; empty if the branch is gone.
	// ID tells the worktree from another made later at the same path, as far as
	// the filesystem can; empty without a worktree. It is part of the digest.
	ID string
	// Mark is the ownership marker in git's directory of the worktree, left there
	// when the session's worktree was made, which a worktree made later does not
	// have; empty without a worktree. It is part of the digest.
	Mark string
}

// UnownedError is that of a plan whose only fault is that worktrees have no
// ownership marker: an older agency made them, or they were made anew. Nothing
// shows that they are the run's, so they are not removed.
type UnownedError struct {
	Checkout  string
	Worktrees []string
}

func (e *UnownedError) Error() string {
	var how []string
	for _, w := range e.Worktrees {
		how = append(how, fmt.Sprintf("`git -C %q worktree remove %q`", e.Checkout, w))
	}
	return fmt.Sprintf("no ownership marker on worktree %s: an older agency made it, or it was made anew, so agency will not remove it. "+
		"Look at it, and if it is yours to delete run %s; then preview the cleanup again to delete the branch",
		quoted(e.Worktrees), strings.Join(how, " and "))
}

func quoted(paths []string) string {
	q := make([]string, len(paths))
	for i, p := range paths {
		q[i] = strconv.Quote(p)
	}
	return strings.Join(q, ", ")
}

// UnknownOutcomeError is that of a removal whose write was started and may or may
// not have taken effect, wholly or in part.
type UnknownOutcomeError struct{ Err error }

func (e *UnknownOutcomeError) Error() string { return e.Err.Error() }

func (e *UnknownOutcomeError) Unwrap() error { return e.Err }

// Empty reports whether nothing is left to remove.
func (c Cleanup) Empty() bool {
	return !slices.ContainsFunc(c.Items, func(i CleanupItem) bool { return i.Worktree != "" || i.Commit != "" })
}

// Digest is the lowercase hex SHA-256 of what would be removed, made as that of
// a publish proposal is.
func (c Cleanup) Digest() string {
	fields := []string{"agency/develop/cleanup/v3", c.Repo, c.RunID, strconv.Itoa(c.Pull), c.Head, c.checkout, strconv.Itoa(len(c.Items))}
	for _, i := range c.Items {
		fields = append(fields, i.Worktree, i.ID, i.Mark, strconv.Itoa(len(i.Ignored)))
		fields = append(fields, i.Ignored...)
		fields = append(fields, i.Branch, i.Commit)
	}
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PlanCleanup returns what is to be removed of the run r in checkout, whose pull
// request was merged with the head commit mergedHead. It only reads, and fails
// if any session has something that cannot be removed without loss. It does not
// ask whether the pull request was merged: that is the caller's to confirm.
//
// A worktree is removed only if its ownership marker is that of its session. One
// with another marker fails the plan. If the only fault is that markers are
// missing, the error is an *UnownedError.
func PlanCleanup(ctx context.Context, checkout string, r Report, defaultBranch, mergedHead string) (Cleanup, error) {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return Cleanup{}, fmt.Errorf("checkout %s: %w", checkout, err)
	}
	if !fullSHA.MatchString(mergedHead) {
		return Cleanup{}, fmt.Errorf("the merged head %q is not a full commit SHA", mergedHead)
	}
	c := Cleanup{Repo: r.Plan.Repo, RunID: r.RunID, Head: mergedHead, checkout: root, defaultBranch: defaultBranch}
	var unowned []string
	for _, s := range r.Sessions {
		item, err := c.look(ctx, s.Path, s.Branch)
		if err != nil {
			return Cleanup{}, err
		}
		switch {
		case item.Worktree == "":
		case item.Mark == "":
			unowned = append(unowned, item.Worktree)
		case item.Mark != s.token:
			return Cleanup{}, fmt.Errorf("worktree %q has the ownership marker of another session, so it is not the run's: look at it and remove it by hand", item.Worktree)
		}
		c.Items = append(c.Items, item)
	}
	if unowned != nil {
		return Cleanup{}, &UnownedError{Checkout: root, Worktrees: unowned}
	}
	return c, nil
}

// removeTimeout bounds each step of Remove.
const removeTimeout = time.Minute

// errPartly is that of a failed "git worktree remove", which may have deleted
// files and stopped listing the worktree.
var errPartly = errors.New("the worktree may be partly removed and its branch was not deleted: look at what is left at its path, and remove it by hand if git no longer lists it")

// Remove removes what c holds, one session at a time: it looks at the session
// again, removes its worktree without --force and then deletes its branch if it
// is still at the same commit. A cancelled ctx stops it between steps.
func (c Cleanup) Remove(ctx context.Context) error {
	var removed []string
	for _, item := range c.Items {
		if err := c.remove(ctx, item, &removed); err != nil {
			done := "nothing was removed"
			if len(removed) > 0 {
				done = "already removed: " + strings.Join(removed, ", ")
			}
			if errors.Is(err, errPartly) {
				if len(removed) > 0 {
					err = fmt.Errorf("%w; %s", err, done)
				}
				return err
			}
			return fmt.Errorf("%w; %s. The same command can be previewed and run again: what is gone already is not an error", err, done)
		}
	}
	return nil
}

func (c Cleanup) remove(ctx context.Context, item CleanupItem, removed *[]string) error {
	err := bounded(ctx, func(ctx context.Context) error { return c.Untouched(ctx, item) })
	if err != nil {
		return err
	}
	if item.Worktree != "" {
		err := bounded(ctx, func(ctx context.Context) error { return c.removeWorktree(ctx, item, removed) })
		if err != nil {
			return err
		}
	}
	if item.Commit == "" {
		return nil
	}
	return bounded(ctx, func(ctx context.Context) error { return c.deleteBranch(ctx, item, removed) })
}

// bounded runs one step, which a ctx cancelled before it prevents and one
// cancelled during it does not cut short.
func bounded(ctx context.Context, do func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	return do(sctx)
}

// RestoreCleanup is c, whose exported fields were saved, with the checkout and
// default branch that it was planned in.
func RestoreCleanup(c Cleanup, checkout, defaultBranch string) Cleanup {
	c.checkout, c.defaultBranch = checkout, defaultBranch
	return c
}

// Checkout is the canonical root of the checkout that c was planned in.
func (c Cleanup) Checkout() string { return c.checkout }

// WithoutWorktree is the item as it is to be once its worktree is removed.
func (i CleanupItem) WithoutWorktree() CleanupItem {
	i.Worktree, i.Ignored, i.ID, i.Mark = "", nil, "", ""
	return i
}

// Untouched fails unless the session of item is still exactly as item says. It
// only reads.
func (c Cleanup) Untouched(ctx context.Context, item CleanupItem) error {
	now, err := c.look(ctx, item.Path, item.Branch)
	if err == nil && (now.Worktree != item.Worktree || now.Commit != item.Commit || now.ID != item.ID ||
		now.Mark != item.Mark || item.Worktree != "" && item.Mark == "" || !slices.Equal(now.Ignored, item.Ignored)) {
		err = fmt.Errorf("worktree %q or branch %s changed since the plan", item.Path, item.Branch)
	}
	return err
}

// WorktreeGone reports whether git no longer lists the worktree of item and
// nothing is at its path.
func (c Cleanup) WorktreeGone(ctx context.Context, item CleanupItem) (bool, error) {
	list, err := listWorktrees(ctx, c.checkout)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(list, func(w linked) bool { return w.path == item.Worktree }) {
		return false, nil
	}
	_, err = os.Lstat(item.Worktree)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return true, nil
	}
	return false, err
}

// BranchGone reports whether the branch of item is gone.
func (c Cleanup) BranchGone(ctx context.Context, item CleanupItem) (bool, error) {
	now, err := branchAt(ctx, c.checkout, item.Branch)
	return err == nil && now == "", err
}

// RemoveWorktree removes the worktree of item, without --force, if the session is
// still exactly as item says.
func (c Cleanup) RemoveWorktree(ctx context.Context, item CleanupItem) error {
	return bounded(ctx, func(ctx context.Context) error {
		if err := c.Untouched(ctx, item); err != nil {
			return err
		}
		var removed []string
		err := c.removeWorktree(ctx, item, &removed)
		if err != nil && (len(removed) > 0 || errors.Is(err, errPartly)) {
			return &UnknownOutcomeError{Err: err}
		}
		return err
	})
}

// DeleteBranch deletes the branch of item, whose worktree is gone, if it is still
// at the same commit and checked out nowhere.
func (c Cleanup) DeleteBranch(ctx context.Context, item CleanupItem) error {
	return bounded(ctx, func(ctx context.Context) error {
		if err := c.Untouched(ctx, item.WithoutWorktree()); err != nil {
			return err
		}
		var removed []string
		err := c.deleteBranch(ctx, item, &removed)
		if err == nil {
			return nil
		}
		// A failure that left the ref where it was is known.
		if len(removed) == 0 {
			if now, rerr := branchAt(ctx, c.checkout, item.Branch); rerr == nil && now == item.Commit {
				return err
			}
		}
		return &UnknownOutcomeError{Err: err}
	})
}

func (c Cleanup) removeWorktree(ctx context.Context, item CleanupItem, removed *[]string) error {
	// git checks the worktree again itself, with these settings.
	off, err := overrides(ctx, item.Worktree)
	if err != nil {
		return err
	}
	off = append(off, [2]string{"status.showUntrackedFiles", "all"}, [2]string{"core.ignoreCase", "false"})
	if _, err := runGit(ctx, c.checkout, off, "worktree", "remove", item.Worktree); err != nil {
		return fmt.Errorf("remove worktree %q: %w; %w", item.Worktree, err, errPartly)
	}
	*removed = append(*removed, fmt.Sprintf("worktree %q", item.Worktree))
	list, err := listWorktrees(ctx, c.checkout)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(item.Worktree); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("worktree %q is still there after its removal", item.Worktree)
	}
	if slices.ContainsFunc(list, func(w linked) bool { return w.path == item.Worktree }) {
		return fmt.Errorf("git still lists worktree %q after its removal", item.Worktree)
	}
	return nil
}

func (c Cleanup) deleteBranch(ctx context.Context, item CleanupItem, removed *[]string) error {
	ref := "refs/heads/" + item.Branch
	off, err := hookOverrides(ctx, c.checkout)
	if err != nil {
		return err
	}
	// update-ref deletes a checked-out branch too, and the removal of the
	// worktree has freed it for another to take: look again.
	list, err := listWorktrees(ctx, c.checkout)
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.branch == ref {
			return fmt.Errorf("branch %s is checked out in another worktree, %q", item.Branch, w.path)
		}
	}
	if _, err := runGit(ctx, c.checkout, off, "update-ref", "--no-deref", "-d", ref, item.Commit); err != nil {
		return fmt.Errorf("delete branch %s: %w", item.Branch, err)
	}
	*removed = append(*removed, "branch "+item.Branch)
	now, err := branchAt(ctx, c.checkout, item.Branch)
	if err == nil && now != "" {
		err = fmt.Errorf("branch %s is still there after its deletion", item.Branch)
	}
	return err
}

// look is what the session with path and branch has left, or why it cannot be
// removed.
func (c Cleanup) look(ctx context.Context, path, branch string) (CleanupItem, error) {
	item := CleanupItem{Path: path, Branch: branch}
	if !repo.ValidBranch(branch) || !strings.HasPrefix(branch, "agency/") || branch == c.defaultBranch {
		return item, fmt.Errorf("branch %q is not one of a run", branch)
	}
	if !filepath.IsAbs(path) {
		return item, fmt.Errorf("worktree %q is not an absolute path", path)
	}
	real, err := realParent(path)
	if err != nil {
		return item, fmt.Errorf("worktree %q: %w", path, err)
	}
	list, err := listWorktrees(ctx, c.checkout)
	if err != nil {
		return item, err
	}
	var listed *linked
	for i := range list {
		switch {
		case list[i].path == real:
			listed = &list[i]
		case list[i].branch == "refs/heads/"+branch:
			return item, fmt.Errorf("branch %s is checked out in another worktree, %q", branch, list[i].path)
		}
	}

	if item.Commit, err = branchAt(ctx, c.checkout, branch); err != nil {
		return item, err
	}
	if item.Commit != "" && item.Commit != c.Head {
		if err := c.merged(ctx, item.Commit, branch); err != nil {
			return item, err
		}
	}

	fi, err := os.Lstat(path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return item, fmt.Errorf("worktree %q: %w", path, err)
	}
	switch {
	case !exists && listed == nil:
		return item, nil // Gone already.
	case !exists:
		return item, fmt.Errorf("worktree %q: git lists it, but nothing is there", path)
	case fi.Mode()&fs.ModeSymlink != 0:
		return item, fmt.Errorf("worktree %q is a symbolic link", path)
	case listed == nil:
		return item, fmt.Errorf("something is at %q, but git does not list it as a worktree", path)
	case listed.locked:
		return item, fmt.Errorf("worktree %q is locked", path)
	case listed.prunable:
		return item, fmt.Errorf("worktree %q is prunable", path)
	case listed.detached:
		return item, fmt.Errorf("worktree %q has a detached HEAD", path)
	case listed.branch != "refs/heads/"+branch:
		return item, fmt.Errorf("worktree %q is not on branch %s", path, branch)
	case real == c.checkout:
		return item, fmt.Errorf("worktree %q is the checkout itself", path)
	case item.Commit == "":
		return item, fmt.Errorf("worktree %q: its branch %s is gone, and git would not remove the worktree without force; look at it and remove it by hand", path, branch)
	}
	for _, w := range list {
		if w.path != real && Under(real, w.path) {
			return item, fmt.Errorf("worktree %q holds another worktree, %q", path, w.path)
		}
	}
	wd, err := os.Getwd()
	if err == nil {
		wd, err = filepath.EvalSymlinks(wd)
	}
	if err != nil {
		return item, fmt.Errorf("find the current directory: %w", err)
	}
	if Under(real, wd) {
		return item, fmt.Errorf("worktree %q holds the current directory: leave it first", path)
	}
	item.Worktree = real
	var admin string
	if item.ID, admin, err = identity(real); err != nil {
		return item, fmt.Errorf("worktree %q: %w", path, err)
	}
	if item.Mark, err = readMark(admin); err != nil {
		return item, fmt.Errorf("worktree %q: %w", path, err)
	}
	item.Ignored, err = unchanged(ctx, real)
	return item, err
}

// identity is made of the ".git" file of the linked worktree at dir, which git
// writes when it adds the worktree: its content, when it was written and its
// inode, with that of dir. It also returns git's directory of the worktree,
// which that file names. It only reads.
func identity(dir string) (id, admin string, err error) {
	name := filepath.Join(dir, ".git")
	fi, err := os.Lstat(name)
	if err != nil {
		return "", "", err
	}
	if !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%q is not a regular file", name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return "", "", err
	}
	admin, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok {
		return "", "", fmt.Errorf("%q does not name a git directory", name)
	}
	if !filepath.IsAbs(admin) {
		admin = filepath.Join(dir, admin)
	}
	di, err := os.Lstat(dir)
	if err != nil {
		return "", "", err
	}
	dev, ino := fileID(fi)
	_, dirIno := fileID(di)
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d:%d:%s", fi.ModTime().UnixNano(), dev, ino, dirIno, data))
	return hex.EncodeToString(sum[:]), admin, nil
}

// markFile is the ownership marker, in git's directory of a worktree. git
// deletes it with the worktree.
const markFile = "agency-owner"

func readMark(admin string) (string, error) {
	data, err := os.ReadFile(filepath.Join(admin, markFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// own marks the linked worktree at dir, which was just added, as that of the
// session with token. It is only for a worktree this process made: one that has
// a marker already is refused, and none is marked later.
func own(dir, token string) error {
	_, admin, err := identity(dir)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(admin, markFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(token)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	have, err := readMark(admin)
	if err == nil && have != token {
		err = errors.New("the ownership marker does not read back")
	}
	return err
}

// merged fails unless commit is an ancestor of the merged head.
func (c Cleanup) merged(ctx context.Context, commit, branch string) error {
	if _, err := runGit(ctx, c.checkout, nil, "cat-file", "-e", c.Head+"^{commit}"); err != nil {
		return fmt.Errorf("the checkout does not have the pull request's head commit %s: run `git fetch origin`: %w", c.Head, err)
	}
	res, err := runGit(ctx, c.checkout, nil, "merge-base", "--is-ancestor", commit, c.Head)
	if res.ExitCode == 1 && ctx.Err() == nil {
		return fmt.Errorf("branch %s is at %s, which is not in the pull request (its head is %s)", branch, commit, c.Head)
	}
	return err
}

// unchanged returns the ignored paths of the worktree at dir, and fails if it
// holds anything else that its removal would lose.
func unchanged(ctx context.Context, dir string) ([]string, error) {
	off, err := overrides(ctx, dir)
	if err != nil {
		return nil, err
	}
	// Wrongly true, it hides an untracked "Readme" beside a tracked "README".
	off = append(off, [2]string{"core.ignoreCase", "false"})
	// git shows no edit of a marked file, and does not look into a gitlink:
	// removal would delete both. These come first, so that status does not run
	// git in a submodule.
	out, err := wholeOutput(ctx, dir, off, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(out, "\x00") {
		if line == "" {
			continue
		}
		// Each entry is "tag mode sha stage" TAB path.
		meta, name, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			return nil, errors.New("git ls-files: cannot read its output")
		}
		if f[0] == "S" || f[0] != strings.ToUpper(f[0]) {
			return nil, fmt.Errorf("worktree %q: %q is marked assume-unchanged or skip-worktree", dir, name)
		}
		if f[1] == gitlinkMode {
			files, err := os.ReadDir(filepath.Join(dir, name))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if len(files) > 0 {
				return nil, fmt.Errorf("worktree %q: the directory of gitlink %q is not empty", dir, name)
			}
		}
	}
	out, err = wholeOutput(ctx, dir, off, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=traditional", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var ignored []string
	for _, entry := range strings.Split(out, "\x00") {
		if name, ok := strings.CutPrefix(entry, "!! "); ok {
			ignored = append(ignored, name)
			// git may name a whole directory, such as a nested repository: name
			// what is in it too, so that the digest covers that.
			if strings.HasSuffix(name, "/") {
				below, err := filesBelow(dir, name)
				if err != nil {
					return nil, fmt.Errorf("worktree %q: list ignored directory %q: %w", dir, name, err)
				}
				ignored = append(ignored, below...)
			}
		} else if entry != "" {
			return nil, fmt.Errorf("worktree %q has changes or untracked files: %q", dir, entry)
		}
	}
	return ignored, nil
}

// filesBelow lists what is not a directory below name, a directory of root,
// without following symbolic links. The paths are relative to root.
func filesBelow(root, name string) ([]string, error) {
	var list []string
	err := filepath.WalkDir(filepath.Join(root, name), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		list = append(list, filepath.ToSlash(rel))
		return err
	})
	return list, err
}

// branchAt is the commit of the local branch, or empty if there is none.
func branchAt(ctx context.Context, checkout, branch string) (string, error) {
	ref := "refs/heads/" + branch
	res, err := runGitLimit(ctx, checkout, nil, listLimit, "for-each-ref", "--format=%(refname)%09%(objectname)%09%(symref)", ref)
	if err := complete(res, err); err != nil {
		return "", err
	}
	// git complains of a ref it cannot read, and leaves it out.
	if len(res.Stderr) > 0 {
		return "", fmt.Errorf("look for branch %s: %s", branch, strings.TrimSpace(string(res.Stderr)))
	}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[0] != ref {
			continue // Nothing, or a branch below this name.
		}
		if f[2] != "" {
			return "", fmt.Errorf("branch %s is a symbolic ref", branch)
		}
		return f[1], nil
	}
	return "", nil
}

// linked is one entry of `git worktree list`.
type linked struct {
	path, branch               string
	detached, locked, prunable bool
}

func listWorktrees(ctx context.Context, checkout string) ([]linked, error) {
	out, err := wholeOutput(ctx, checkout, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var list []linked
	for _, line := range strings.Split(out, "\x00") {
		key, value, _ := strings.Cut(line, " ")
		if key == "worktree" {
			list = append(list, linked{path: value})
			continue
		}
		if key == "" {
			continue
		}
		if len(list) == 0 {
			return nil, errors.New("git worktree list: cannot read its output")
		}
		w := &list[len(list)-1]
		switch key {
		case "branch":
			w.branch = value
		case "detached":
			w.detached = true
		case "locked":
			w.locked = true
		case "prunable":
			w.prunable = true
		}
	}
	return list, nil
}

// wholeOutput is all of the output of a git command; cut off, it is an error.
func wholeOutput(ctx context.Context, dir string, config [][2]string, args ...string) (string, error) {
	res, err := runGitLimit(ctx, dir, config, listLimit, args...)
	if err := complete(res, err); err != nil {
		return "", err
	}
	return string(res.Stdout), nil
}

func complete(res proc.Result, err error) error {
	if err == nil && res.StdoutTruncated {
		err = errors.New("git output is incomplete")
	}
	return err
}

// realParent is path with the symlinks of its existing ancestors resolved, but
// not one at path itself.
func realParent(path string) (string, error) {
	rest := filepath.Base(path)
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) || filepath.Dir(dir) == dir {
			return "", err
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// Under reports whether path is dir or below it; both are resolved.
func Under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
