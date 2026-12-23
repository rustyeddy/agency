package develop

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	// maxDiff is the largest diff, in bytes, that is given to a reviewer.
	maxDiff = 200 << 10
	// listLimit bounds a file listing; a longer one is an error, not cut short.
	listLimit = 8 << 20

	gitlinkMode    = "160000"
	symlinkMode    = "120000"
	executableMode = "100755"
)

// Identity is the author and committer of the commits Deliver makes.
type Identity struct {
	Name  string // Empty means "agency".
	Email string // Empty means "agency@localhost".
}

// tree is the worktree of one delivery, as agency alone writes to its history.
type tree struct {
	wt     Worktree
	dotGit string // The content of the worktree's .git file, before any coder.
	author Identity
}

func openTree(wt Worktree, author Identity) (*tree, error) {
	if author.Name == "" {
		author.Name = "agency"
	}
	if author.Email == "" {
		author.Email = "agency@localhost"
	}
	t := &tree{wt: wt, author: author}
	var err error
	t.dotGit, err = readDotGit(wt.Path)
	return t, err
}

func readDotGit(dir string) (string, error) {
	path := filepath.Join(dir, ".git")
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("the worktree's .git is not a regular file: %v", err)
	}
	b, err := os.ReadFile(path)
	return string(b), err
}

// git runs git in the worktree with filters and hooks off, as configured at
// this moment, and returns all of its output.
func (t *tree) git(ctx context.Context, extra [][2]string, limit int, args ...string) (string, error) {
	off, err := overrides(ctx, t.wt.Path)
	if err != nil {
		return "", err
	}
	res, err := runGitLimit(ctx, t.wt.Path, append(off, extra...), limit, args...)
	if err != nil {
		return "", err
	}
	if res.StdoutTruncated {
		return "", fmt.Errorf("git %s: output is incomplete", args[0])
	}
	return string(res.Stdout), nil
}

// onBranch fails unless the worktree is still the same linked worktree, on its
// branch, with HEAD at head.
func (t *tree) onBranch(ctx context.Context, head string) error {
	dotGit, err := readDotGit(t.wt.Path)
	if err != nil {
		return err
	}
	if dotGit != t.dotGit {
		return errors.New("the worktree's .git file was changed")
	}
	if err := requireWorktree(ctx, t.wt.Path); err != nil {
		return err
	}
	ref, err := git(ctx, t.wt.Path, "symbolic-ref", "HEAD")
	if err != nil || ref != "refs/heads/"+t.wt.Branch {
		return errors.Join(fmt.Errorf("the worktree is no longer on branch %s", t.wt.Branch), err)
	}
	now, err := git(ctx, t.wt.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if now != head {
		return fmt.Errorf("HEAD moved from %s to %s", head, now)
	}
	return nil
}

// intact is onBranch with no tracked or unignored file differing from head,
// nothing in the directory of any gitlink, which git does not look into, and
// every file that head changed from the base holding the committed bytes (see
// sameBytes). It rebuilds the index from head, so that a flag such as
// assume-unchanged or skip-worktree cannot hide a change.
// Nested repositories are not looked into, so that nothing they configure runs.
func (t *tree) intact(ctx context.Context, head string) error {
	if err := t.onBranch(ctx, head); err != nil {
		return err
	}
	if err := t.reset(ctx, head); err != nil {
		return err
	}
	if err := t.emptyGitlinks(ctx, head); err != nil {
		return err
	}
	out, err := t.git(ctx, nil, listLimit, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return err
	}
	if out != "" {
		return fmt.Errorf("files differ from commit %s: %s", head, names(strings.Split(strings.TrimSuffix(out, "\n"), "\n")))
	}
	return t.sameBytes(ctx, head)
}

// sameBytes fails unless every file that differs between the base and commit is
// in the worktree exactly as committed: the same raw bytes (a symlink's target
// text), type and executable bit, and no file where one was deleted. git status
// does not show this, as it converts a file (line endings, for one) before
// comparing. Files unchanged from the base are not compared: checkout may
// legitimately have converted them.
func (t *tree) sameBytes(ctx context.Context, commit string) error {
	list, err := t.changes(ctx, t.wt.Base, commit)
	if err != nil {
		return err
	}
	var differ []string
	for _, c := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		same, err := t.asCommitted(c)
		if err != nil {
			return fmt.Errorf("compare %q with commit %s: %w", c.path, commit, err)
		}
		if !same {
			differ = append(differ, c.path)
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("the worktree does not hold the bytes or mode of commit %s (a line-ending or other conversion?): %s", commit, names(differ))
	}
	return nil
}

// asCommitted reports whether the worktree holds c's new side.
func (t *tree) asCommitted(c change) (bool, error) {
	path := filepath.Join(t.wt.Path, filepath.FromSlash(c.path))
	fi, err := os.Lstat(path)
	if c.status == "D" {
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return true, nil
		case err != nil:
			return false, err
		}
		// A directory, or a path now reached through a symlink, is not the file.
		for dir := filepath.Dir(path); dir != filepath.Clean(t.wt.Path); dir = filepath.Dir(dir) {
			if p, err := os.Lstat(dir); err != nil || p.Mode()&fs.ModeSymlink != 0 {
				return err == nil, err
			}
		}
		return fi.IsDir(), nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var content []byte
	switch {
	case c.mode == symlinkMode:
		if fi.Mode()&fs.ModeSymlink == 0 {
			return false, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return false, err
		}
		content = []byte(target)
	case !fi.Mode().IsRegular():
		return false, nil
	// Windows has no executable bit.
	case runtime.GOOS != "windows" && (fi.Mode()&0o100 != 0) != (c.mode == executableMode):
		return false, nil
	default:
		if content, err = os.ReadFile(path); err != nil {
			return false, err
		}
	}
	return blobID(content, len(c.sha)) == c.sha, nil
}

// blobID is the name git gives content as a blob, in the object format whose
// names have length digits.
func blobID(content []byte, length int) string {
	h := sha1.New()
	if length == 2*sha256.Size {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

func (t *tree) emptyGitlinks(ctx context.Context, rev string) error {
	out, err := t.git(ctx, nil, listLimit, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return err
	}
	// Each entry is "mode type sha" TAB path NUL.
	for _, entry := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(meta, gitlinkMode+" ") {
			continue
		}
		files, err := os.ReadDir(filepath.Join(t.wt.Path, path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if len(files) > 0 {
			return fmt.Errorf("the directory of gitlink %q is not empty, and no commit would hold what is in it", path)
		}
	}
	return nil
}

// reset rebuilds the index from rev, leaving the files alone, so that nothing
// staged or flagged in it counts.
func (t *tree) reset(ctx context.Context, rev string) error {
	_, err := t.git(ctx, nil, listLimit, "read-tree", "--no-recurse-submodules", rev)
	return err
}

// ignored lists the ignored files of the worktree.
func (t *tree) ignored(ctx context.Context) (map[string]bool, error) {
	out, err := t.git(ctx, nil, listLimit, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("list ignored files: %w", err)
	}
	set := map[string]bool{}
	for _, name := range strings.Split(out, "\x00") {
		if name != "" {
			set[name] = true
		}
	}
	return set, nil
}

// nested lists the directories below the worktree's root, slash separated, that
// hold a .git of their own. It runs no git.
func (t *tree) nested(ctx context.Context) (map[string]bool, error) {
	set := map[string]bool{}
	err := filepath.WalkDir(t.wt.Path, func(path string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil || d.Name() != ".git" {
			return err
		}
		if parent := filepath.Dir(path); parent != t.wt.Path {
			rel, err := filepath.Rel(t.wt.Path, parent)
			if err != nil {
				return err
			}
			set[filepath.ToSlash(rel)] = true
		}
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("look for nested repositories: %w", err)
	}
	return set, nil
}

// added returns the sorted names in after that are not in before.
func added(before, after map[string]bool) []string {
	var out []string
	for name := range after {
		if !before[name] {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// names quotes at most the first ten of list.
func names(list []string) string {
	const most = 10
	if len(list) > most {
		return fmt.Sprintf("%q and %d more", list[:most], len(list)-most)
	}
	return fmt.Sprintf("%q", list)
}

// change is one path that differs between two trees; mode and sha are those of
// the newer side.
type change struct{ mode, sha, status, path string }

// changes lists what differs between two trees.
func (t *tree) changes(ctx context.Context, from, to string) ([]change, error) {
	out, err := t.git(ctx, nil, listLimit, "diff-tree", "-r", "-z", "--no-renames", "--no-commit-id", from, to)
	if err != nil {
		return nil, err
	}
	// Each entry is ":oldmode newmode oldsha newsha status" NUL path NUL.
	fields := strings.Split(out, "\x00")
	var list []change
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(fields[i])
		if len(meta) != 5 {
			return nil, errors.New("git diff-tree: cannot read its output")
		}
		list = append(list, change{mode: meta[1], sha: meta[3], status: meta[4], path: fields[i+1]})
	}
	return list, nil
}

var errNoChange = errors.New("the coder made no change")

// commit commits every change in the worktree on top of prev, which HEAD must
// still be and the index must have been reset to. No hook, filter, fsmonitor,
// signing or editor of the repository runs: the commit is made by plumbing
// commands. ignored is the list of ignored files before the coder ran; none of
// them may enter the commit.
func (t *tree) commit(ctx context.Context, prev, message string, ignored map[string]bool) (string, error) {
	if _, err := t.git(ctx, nil, listLimit, "add", "--all"); err != nil {
		return "", err
	}
	out, err := t.git(ctx, nil, listLimit, "write-tree")
	if err != nil {
		return "", err
	}
	next := strings.TrimSpace(out)
	diff, err := t.changes(ctx, prev, next)
	if err != nil {
		return "", err
	}
	if len(diff) == 0 {
		return "", errNoChange
	}
	for _, c := range diff {
		if c.status == "A" && ignored[c.path] {
			return "", fmt.Errorf("a file that was ignored before the coder ran would be committed: %q", c.path)
		}
	}
	fromBase, err := t.changes(ctx, t.wt.Base, next)
	if err != nil {
		return "", err
	}
	if len(fromBase) == 0 {
		return "", fmt.Errorf("%w: nothing differs from the base", errNoChange)
	}
	for _, c := range fromBase {
		if c.mode == gitlinkMode {
			return "", fmt.Errorf("refusing to commit a nested repository (gitlink) the base did not have: %q", c.path)
		}
	}
	var who [][2]string
	for _, role := range []string{"user", "author", "committer"} {
		who = append(who, [2]string{role + ".name", t.author.Name}, [2]string{role + ".email", t.author.Email})
	}
	who = append(who, [2]string{"commit.gpgSign", "false"}, [2]string{"i18n.commitEncoding", "UTF-8"})
	out, err = t.git(ctx, who, listLimit, "commit-tree", next, "-p", prev, "-m", message)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	// The old value makes this fail if the branch moved in the meantime.
	if _, err := t.git(ctx, who, listLimit, "update-ref", "refs/heads/"+t.wt.Branch, sha, prev); err != nil {
		return "", err
	}
	if err := t.verifyParent(ctx, sha, prev); err != nil {
		return sha, err
	}
	return sha, t.intact(ctx, sha)
}

// verifyParent fails unless prev is the only parent of commit sha.
func (t *tree) verifyParent(ctx context.Context, sha, prev string) error {
	out, err := t.git(ctx, nil, listLimit, "cat-file", "commit", sha)
	if err != nil {
		return err
	}
	header, _, _ := strings.Cut(out, "\n\n")
	var parents []string
	for _, line := range strings.Split(header, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, p)
		}
	}
	if len(parents) != 1 || parents[0] != prev {
		return fmt.Errorf("commit %s does not have %s as its only parent", sha, prev)
	}
	return nil
}

// diff is the whole textual difference from the base to commit, or an error if
// a reviewer could not be shown all of it.
func (t *tree) diff(ctx context.Context, commit string) (string, error) {
	args := []string{"diff-tree", "-r", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--no-commit-id"}
	stat, err := t.git(ctx, nil, listLimit, append(slices.Clone(args), "-z", "--numstat", t.wt.Base, commit)...)
	if err != nil {
		return "", err
	}
	for _, entry := range strings.Split(stat, "\x00") {
		if name, ok := strings.CutPrefix(entry, "-\t-\t"); ok {
			return "", fmt.Errorf("the diff has a binary change, which cannot be reviewed: %q", name)
		}
	}
	off, err := overrides(ctx, t.wt.Path)
	if err != nil {
		return "", err
	}
	res, err := runGitLimit(ctx, t.wt.Path, off, maxDiff, append(args, "-p", "--full-index", t.wt.Base, commit)...)
	if res.StdoutTruncated {
		return "", fmt.Errorf("the diff is larger than %d bytes, so it cannot be reviewed whole", maxDiff)
	}
	if err != nil {
		return "", err
	}
	// An attribute can force a binary file to be shown as text.
	if !utf8.Valid(res.Stdout) || bytes.IndexByte(res.Stdout, 0) >= 0 {
		return "", errors.New("the diff holds bytes that are not text, which cannot be reviewed")
	}
	return string(res.Stdout), nil
}
