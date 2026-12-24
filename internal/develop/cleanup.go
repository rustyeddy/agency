package develop

// Cleanup of a run's worktrees and branches: the only deletions this package
// makes.

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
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

	// Held is set for a worktree whose branch is gone: the commit of the pull
	// request whose tree its index holds.
	Held string
}

// Empty reports whether nothing is left to remove.
func (c Cleanup) Empty() bool {
	return !slices.ContainsFunc(c.Items, func(i CleanupItem) bool { return i.Worktree != "" || i.Commit != "" })
}

// Digest is the lowercase hex SHA-256 of what would be removed, made as that of
// a publish proposal is.
func (c Cleanup) Digest() string {
	fields := []string{"agency/develop/cleanup/v1", c.Repo, c.RunID, strconv.Itoa(c.Pull), c.Head, strconv.Itoa(len(c.Items))}
	for _, i := range c.Items {
		fields = append(fields, i.Worktree, i.Held, strconv.Itoa(len(i.Ignored)))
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
func PlanCleanup(ctx context.Context, checkout string, r Report, defaultBranch, mergedHead string) (Cleanup, error) {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return Cleanup{}, fmt.Errorf("checkout %s: %w", checkout, err)
	}
	if !fullSHA.MatchString(mergedHead) {
		return Cleanup{}, fmt.Errorf("the merged head %q is not a full commit SHA", mergedHead)
	}
	c := Cleanup{Repo: r.Plan.Repo, RunID: r.RunID, Head: mergedHead, checkout: root, defaultBranch: defaultBranch}
	for _, s := range r.Sessions {
		item, err := c.look(ctx, s.Path, s.Branch)
		if err != nil {
			return Cleanup{}, err
		}
		c.Items = append(c.Items, item)
	}
	return c, nil
}

// removeTimeout bounds each step of Remove.
const removeTimeout = time.Minute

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
			return fmt.Errorf("%w; %s. The same command can be previewed and run again: what is gone already is not an error", err, done)
		}
	}
	return nil
}

func (c Cleanup) remove(ctx context.Context, item CleanupItem, removed *[]string) error {
	step := func(do func(context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancel()
		return do(sctx)
	}
	at := item.Held
	err := step(func(ctx context.Context) error {
		now, err := c.look(ctx, item.Path, item.Branch)
		if err == nil && (now.Worktree != item.Worktree || now.Commit != item.Commit || now.Held != item.Held || !slices.Equal(now.Ignored, item.Ignored)) {
			err = fmt.Errorf("worktree %q or branch %s changed since the plan", item.Path, item.Branch)
		}
		return err
	})
	if err != nil {
		return err
	}
	ref, commit := "refs/heads/"+item.Branch, item.Commit
	if item.Worktree != "" {
		err := step(func(ctx context.Context) error {
			// git checks the worktree again itself, with these settings.
			off, err := overrides(ctx, item.Worktree)
			if err != nil {
				return err
			}
			off = append(off, [2]string{"status.showUntrackedFiles", "all"})
			if at != "" {
				// On a branch that is gone, every file counts as new, and git
				// would refuse: point this worktree's HEAD, which goes with it,
				// at the commit. No branch is made.
				if _, err := runGit(ctx, item.Worktree, off, "update-ref", "--no-deref", "HEAD", at); err != nil {
					return fmt.Errorf("detach worktree %q to remove it: %w", item.Worktree, err)
				}
			}
			if _, err := runGit(ctx, c.checkout, off, "worktree", "remove", item.Worktree); err != nil {
				err = fmt.Errorf("remove worktree %q: %w", item.Worktree, err)
				if at == "" {
					return err
				}
				// Put HEAD back, so that the cleanup can be run again.
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
				defer cancel()
				if _, rerr := runGit(rctx, item.Worktree, off, "symbolic-ref", "HEAD", ref); rerr != nil {
					err = fmt.Errorf("%w; its HEAD may be left detached at %s: run `git -C %q symbolic-ref HEAD %s`: %w", err, at, item.Worktree, ref, rerr)
				}
				return err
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
		})
		if err != nil {
			return err
		}
	}
	if commit == "" {
		return nil
	}
	return step(func(ctx context.Context) error {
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
		if _, err := runGit(ctx, c.checkout, off, "update-ref", "--no-deref", "-d", ref, commit); err != nil {
			return fmt.Errorf("delete branch %s: %w", item.Branch, err)
		}
		*removed = append(*removed, "branch "+item.Branch)
		now, err := branchAt(ctx, c.checkout, item.Branch)
		if err == nil && now != "" {
			err = fmt.Errorf("branch %s is still there after its deletion", item.Branch)
		}
		return err
	})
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
	}
	for _, w := range list {
		if w.path != real && under(real, w.path) {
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
	if under(real, wd) {
		return item, fmt.Errorf("worktree %q holds the current directory: leave it first", path)
	}
	item.Worktree = real
	item.Ignored, item.Held, err = c.unchanged(ctx, real, item.Commit == "")
	return item, err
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
// holds anything else that its removal would lose. gone says that its branch is
// gone: then its index must hold what a commit of the pull request holds, and
// that commit is returned too.
func (c Cleanup) unchanged(ctx context.Context, dir string, gone bool) ([]string, string, error) {
	off, err := overrides(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	// git shows no edit of a marked file, and does not look into a gitlink:
	// removal would delete both. These come first, so that status does not run
	// git in a submodule.
	out, err := wholeOutput(ctx, dir, off, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, "", err
	}
	var index []file
	for _, line := range strings.Split(out, "\x00") {
		if line == "" {
			continue
		}
		// Each entry is "tag mode sha stage" TAB path.
		meta, name, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			return nil, "", errors.New("git ls-files: cannot read its output")
		}
		if f[0] == "S" || f[0] != strings.ToUpper(f[0]) {
			return nil, "", fmt.Errorf("worktree %q: %q is marked assume-unchanged or skip-worktree", dir, name)
		}
		index = append(index, file{entry{mode: f[1], sha: f[2]}, name})
		if f[1] == gitlinkMode {
			files, err := os.ReadDir(filepath.Join(dir, name))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, "", err
			}
			if len(files) > 0 {
				return nil, "", fmt.Errorf("worktree %q: the directory of gitlink %q is not empty", dir, name)
			}
		}
	}
	out, err = wholeOutput(ctx, dir, off, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=traditional", "--ignore-submodules=none")
	if err != nil {
		return nil, "", err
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
					return nil, "", fmt.Errorf("worktree %q: list ignored directory %q: %w", dir, name, err)
				}
				ignored = append(ignored, below...)
			}
		} else if entry != "" && !(gone && strings.HasPrefix(entry, "A  ")) {
			return nil, "", fmt.Errorf("worktree %q has changes or untracked files: %q", dir, entry)
		}
	}
	if !gone {
		return ignored, "", nil
	}
	at, err := c.holding(ctx, dir, off, index)
	if err != nil {
		return nil, "", fmt.Errorf("worktree %q: its branch is gone, and its index cannot be shown to hold a commit of the pull request, whose head is %s (`git fetch origin` if the checkout lacks it): %w", dir, c.Head, err)
	}
	return ignored, at, nil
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

// treeName is the name git gives the tree that holds index, whose paths are in
// the index's order, which is also a tree's. It is worked out here because
// `git write-tree` writes objects and the index. newHash is the repository's.
func treeName(index []file, newHash func() hash.Hash) (string, error) {
	var body []byte
	for i := 0; i < len(index); i++ {
		name, _, isDir := strings.Cut(index[i].path, "/")
		mode, sha := index[i].mode, index[i].sha
		if isDir {
			var below []file
			for ; i < len(index); i++ {
				rest, ok := strings.CutPrefix(index[i].path, name+"/")
				if !ok {
					break
				}
				below = append(below, file{index[i].entry, rest})
			}
			i--
			sub, err := treeName(below, newHash)
			if err != nil {
				return "", err
			}
			mode, sha = "40000", sub
		}
		raw, err := hex.DecodeString(sha)
		if err != nil {
			return "", fmt.Errorf("object name %q: %w", sha, err)
		}
		body = append(body, mode+" "+name+"\x00"...)
		body = append(body, raw...)
	}
	h := newHash()
	fmt.Fprintf(h, "tree %d\x00", len(body))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// historyLimit bounds the list of the commits of a pull request's history.
const historyLimit = 64 << 20

// holding is the newest commit, of the merged head and its ancestors, whose tree
// holds what index, that of the worktree at dir, holds.
func (c Cleanup) holding(ctx context.Context, dir string, off [][2]string, index []file) (string, error) {
	newHash := sha1.New
	if len(c.Head) == 2*sha256.Size {
		newHash = sha256.New
	}
	tree, err := treeName(index, newHash)
	if err != nil {
		return "", err
	}
	// A signature is not shown, as that runs a program of the configuration.
	res, err := runGitLimit(ctx, dir, off, historyLimit, "log", "--no-show-signature", "--no-decorate", "--format=%T %H", c.Head, "--")
	if err := complete(res, err); err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if t, commit, ok := strings.Cut(line, " "); ok && t == tree {
			return commit, nil
		}
	}
	return "", errors.New("no commit has what the index holds")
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

// under reports whether path is dir or below it; both are resolved.
func under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
