package develop

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	fileMode       = "100644"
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
	// base is the plan's: the diff, what counts as a change and which gitlinks
	// are new are relative to it. wt.Base is the commit that was checked out,
	// which is another in a resumed run.
	base string
	// start is what wt.Base has, and what checkout put in the worktree for it.
	// It is held here only: nothing on disk could be trusted to say it.
	start map[string]startFile
	// touched are the paths a commit of this session changed from wt.Base.
	touched map[string]bool
}

// entry is a type, with the executable bit, and a content, as git names them.
type entry struct{ mode, sha string }

// startFile is a file of the commit checked out: as committed, and as checked
// out.
type startFile struct{ committed, checkedOut entry }

// openTree must be called on a new worktree, before anything can write in it:
// it records what checkout put there. If wt.Base is not base, as in a resumed
// run, it first puts the committed bytes in place of those checkout made of the
// files that differ from base (see restoreBytes), and fails unless every file
// and symlink that differs is then as committed.
func openTree(ctx context.Context, wt Worktree, base string, author Identity) (*tree, error) {
	if author.Name == "" {
		author.Name = "agency"
	}
	if author.Email == "" {
		author.Email = "agency@localhost"
	}
	t := &tree{wt: wt, author: author, base: base, start: map[string]startFile{}, touched: map[string]bool{}}
	var err error
	if t.dotGit, err = readDotGit(wt.Path); err != nil {
		return nil, err
	}
	files, err := t.files(ctx, wt.Base)
	if err != nil {
		return nil, err
	}
	var differs map[string]bool
	if wt.Base != base {
		if differs, err = t.restoreBytes(ctx, files); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		b := startFile{committed: f.entry}
		if f.mode != gitlinkMode {
			if b.checkedOut, err = t.onDisk(ctx, f.path, len(f.sha)); err != nil {
				return nil, fmt.Errorf("record the checkout of %q: %w", f.path, err)
			}
			// What differs from base is recorded as committed or not at all.
			if differs[f.path] && b.checkedOut != asCommitted(f.entry) {
				if f.mode == symlinkMode {
					return nil, fmt.Errorf("checkout did not make the symlink %q as committed (core.symlinks?)", f.path)
				}
				return nil, fmt.Errorf("%q does not hold the committed bytes or mode", f.path)
			}
		}
		t.start[f.path] = b
	}
	return t, nil
}

// maxRestore is the largest file that restoreBytes writes. A variable for
// tests.
var maxRestore = 64 << 20

// restoreBytes makes every regular file of files that differs from the plan's
// base hold the raw bytes of its blob, as it did for the checks of the session
// that committed it, whatever checkout converted it to. It returns the paths
// that differ, gitlinks apart: symlinks among them too, which it does not make
// or change, so the caller must see that checkout made them. Gitlinks, and
// files and symlinks unchanged from the base, are left as checked out. No
// symlink is followed.
func (t *tree) restoreBytes(ctx context.Context, files []file) (map[string]bool, error) {
	list, err := t.files(ctx, t.base)
	if err != nil {
		return nil, err
	}
	base := map[string]entry{}
	for _, f := range list {
		base[f.path] = f.entry
	}
	differs := map[string]bool{}
	for _, f := range files {
		if f.mode == gitlinkMode || base[f.path] == f.entry {
			continue
		}
		differs[f.path] = true
		if f.mode == symlinkMode {
			continue
		}
		if err := t.restoreFile(ctx, f); err != nil {
			return nil, fmt.Errorf("put the committed bytes of %q in place: %w", f.path, err)
		}
	}
	return differs, nil
}

func (t *tree) restoreFile(ctx context.Context, f file) error {
	now, err := t.onDisk(ctx, f.path, len(f.sha))
	if err != nil || now == asCommitted(f.entry) {
		return err
	}
	path := filepath.Join(t.wt.Path, filepath.FromSlash(f.path))
	for dir := filepath.Dir(path); dir != filepath.Clean(t.wt.Path); dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s is not a directory: %v", dir, err)
		}
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("checkout did not make a regular file")
	}
	// cat-file converts nothing, and output cut at the limit is an error.
	blob, err := t.git(ctx, nil, maxRestore, "cat-file", "blob", f.sha)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agency-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // It is gone once renamed.
	_, werr := tmp.WriteString(blob)
	merr := tmp.Chmod(fi.Mode().Perm())
	if err := errors.Join(werr, merr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	if now, err = t.onDisk(ctx, f.path, len(f.sha)); err == nil && now != asCommitted(f.entry) {
		err = errors.New("the file does not hold the committed bytes or mode")
	}
	return err
}

// file is one entry of a commit's tree.
type file struct {
	entry
	path string
}

// files lists every file, symlink and gitlink of rev.
func (t *tree) files(ctx context.Context, rev string) ([]file, error) {
	out, err := t.git(ctx, nil, listLimit, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	// Each entry is "mode type sha" TAB path NUL.
	var list []file
	for _, line := range strings.Split(out, "\x00") {
		if line == "" {
			continue
		}
		meta, path, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, errors.New("git ls-tree: cannot read its output")
		}
		list = append(list, file{entry{mode: f[0], sha: f[2]}, path})
	}
	return list, nil
}

var errDotGitType = errors.New("the worktree's .git is not a regular file")

func readDotGit(dir string) (string, error) {
	path := filepath.Join(dir, ".git")
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		if err != nil {
			return "", fmt.Errorf("look at the worktree's .git: %w", err)
		}
		return "", errDotGitType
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
	switch {
	case errors.Is(err, errDotGitType) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return final(err) // It was there when the worktree was made.
	case err != nil:
		return err
	case dotGit != t.dotGit:
		return final(errors.New("the worktree's .git file was changed"))
	}
	if err := requireWorktree(ctx, t.wt.Path); err != nil {
		return err
	}
	// With -q, status 1 says that HEAD is not a symbolic ref.
	res, err := runGit(ctx, t.wt.Path, nil, "symbolic-ref", "-q", "HEAD")
	left := final(fmt.Errorf("the worktree is no longer on branch %s", t.wt.Branch))
	switch {
	case ctx.Err() == nil && res.ExitCode == 1:
		return left
	case err != nil:
		return err
	case strings.TrimSpace(string(res.Stdout)) != "refs/heads/"+t.wt.Branch:
		return left
	}
	now, err := git(ctx, t.wt.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		if t.branchGone(ctx) {
			return final(fmt.Errorf("branch %s was deleted: %w", t.wt.Branch, err))
		}
		return err
	}
	if now != head {
		return final(fmt.Errorf("HEAD moved from %s to %s", head, now))
	}
	return nil
}

// branchGone reports that git listed the branch of the worktree without finding
// it, and without complaint: a ref it cannot read makes it complain.
func (t *tree) branchGone(ctx context.Context) bool {
	res, err := runGit(ctx, t.wt.Path, nil, "for-each-ref", "refs/heads/"+t.wt.Branch)
	return err == nil && len(res.Stdout) == 0 && len(res.Stderr) == 0
}

// intact is onBranch with no tracked or unignored file differing from head,
// nothing in the directory of any gitlink, which git does not look into, and
// every file holding the expected bytes: those head changed from the checkout as
// committed, and the others as checkout left them (see sameBytes). It rebuilds
// the index from head, so that a flag such as assume-unchanged or skip-worktree
// cannot hide a change.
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
		return final(fmt.Errorf("files differ from commit %s: %s", head, names(strings.Split(strings.TrimSuffix(out, "\n"), "\n"))))
	}
	return t.sameBytes(ctx, head)
}

// sameBytes fails unless the worktree holds the expected raw bytes (a symlink's
// target text), type and executable bit of every tracked file of commit. git
// status does not show this, as it converts a file (line endings, for one)
// before comparing.
//
// A file whose mode and blob are those of the commit checked out must be as
// checkout left it; if an earlier commit changed it, it may also be exactly as
// committed. What checkout left may legitimately be a conversion of the blob
// only for a file unchanged from the plan's base: openTree saw that the others
// were as committed. Every other file must be exactly as committed,
// and there must be none where the checkout had one that commit does not.
// Gitlinks are left to emptyGitlinks.
func (t *tree) sameBytes(ctx context.Context, commit string) error {
	files, err := t.files(ctx, commit)
	if err != nil {
		return err
	}
	var differ []string
	kept := map[string]bool{}
	for _, f := range files {
		kept[f.path] = true
		if f.mode == gitlinkMode {
			continue
		}
		now, err := t.onDisk(ctx, f.path, len(f.sha))
		if err != nil {
			return fmt.Errorf("compare %q with commit %s: %w", f.path, commit, err)
		}
		b, inStart := t.start[f.path]
		unchanged := inStart && b.committed == f.entry
		if unchanged && now == b.checkedOut {
			continue
		}
		if (unchanged && !t.touched[f.path]) || now != asCommitted(f.entry) {
			differ = append(differ, f.path)
		}
	}
	for path := range t.start {
		if kept[path] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		gone, err := t.deleted(path)
		if err != nil {
			return fmt.Errorf("compare %q with commit %s: %w", path, commit, err)
		}
		if !gone {
			differ = append(differ, path)
		}
	}
	if len(differ) > 0 {
		slices.Sort(differ)
		return final(fmt.Errorf("the worktree does not hold the bytes or mode of commit %s, or of the checkout for a file unchanged since it (a line-ending or other conversion?): %s", commit, names(differ)))
	}
	return nil
}

// deleted reports whether there is no file at name.
func (t *tree) deleted(name string) (bool, error) {
	path := filepath.Join(t.wt.Path, filepath.FromSlash(name))
	fi, err := os.Lstat(path)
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

// asCommitted is what onDisk returns for a worktree that holds e exactly.
func asCommitted(e entry) entry {
	// Windows has no executable bit.
	if e.mode != symlinkMode && (e.mode != executableMode || runtime.GOOS == "windows") {
		e.mode = fileMode
	}
	return e
}

// onDisk is what the worktree holds at name, hashed from its raw bytes in the
// object format whose names have length digits. It is empty if there is neither
// a regular file nor a symlink.
func (t *tree) onDisk(ctx context.Context, name string, length int) (entry, error) {
	if err := ctx.Err(); err != nil {
		return entry{}, err
	}
	path := filepath.Join(t.wt.Path, filepath.FromSlash(name))
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return entry{}, nil
	case err != nil:
		return entry{}, err
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return entry{}, err
		}
		sha, err := blobID(ctx, strings.NewReader(target), int64(len(target)), length)
		return entry{symlinkMode, sha}, err
	case !fi.Mode().IsRegular():
		return entry{}, nil
	}
	mode := fileMode
	if runtime.GOOS != "windows" && fi.Mode()&0o100 != 0 {
		mode = executableMode
	}
	f, err := os.Open(path)
	if err != nil {
		return entry{}, err
	}
	defer f.Close()
	sha, err := blobID(ctx, f, fi.Size(), length)
	return entry{mode, sha}, err
}

// blobID is the name git gives the size bytes of content as a blob, in the
// object format whose names have length digits.
func blobID(ctx context.Context, content io.Reader, size int64, length int) (string, error) {
	h := sha1.New()
	if length == 2*sha256.Size {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", size)
	n, err := io.Copy(h, contextReader{ctx, content})
	if err != nil {
		return "", err
	}
	if n != size {
		return "", final(errors.New("the file changed while it was read"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// contextReader stops reading once its context ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (t *tree) emptyGitlinks(ctx context.Context, rev string) error {
	list, err := t.files(ctx, rev)
	if err != nil {
		return err
	}
	for _, f := range list {
		if f.mode != gitlinkMode {
			continue
		}
		path := f.path
		files, err := os.ReadDir(filepath.Join(t.wt.Path, path))
		switch {
		case errors.Is(err, syscall.ENOTDIR):
			return final(fmt.Errorf("the directory of gitlink %q was replaced: %w", path, err))
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		case len(files) > 0:
			return final(fmt.Errorf("the directory of gitlink %q is not empty, and no commit would hold what is in it", path))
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

// writeTree stages every change in the worktree and returns the tree that holds
// it. Ignored files that are not in the index are left out.
func (t *tree) writeTree(ctx context.Context) (string, error) {
	if _, err := t.git(ctx, nil, listLimit, "add", "--all"); err != nil {
		return "", err
	}
	out, err := t.git(ctx, nil, listLimit, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// prepare stages every change in the worktree, to be committed on top of prev,
// which HEAD must still be and the index must have been reset to, and returns
// the tree. ignored is the list of ignored files before the coder ran; none of
// them may enter the commit.
func (t *tree) prepare(ctx context.Context, prev string, ignored map[string]bool) (string, error) {
	next, err := t.writeTree(ctx)
	if err != nil {
		return "", err
	}
	diff, err := t.changes(ctx, prev, next)
	if err != nil {
		return "", err
	}
	if len(diff) == 0 {
		return "", errNoChange
	}
	for _, c := range diff {
		if c.status == "A" && ignored[c.path] {
			return "", final(fmt.Errorf("a file that was ignored before the coder ran would be committed: %q", c.path))
		}
	}
	fromStart, err := t.changes(ctx, t.wt.Base, next)
	if err != nil {
		return "", err
	}
	for _, c := range fromStart {
		t.touched[c.path] = true
	}
	fromBase, err := t.changes(ctx, t.base, next)
	if err != nil {
		return "", err
	}
	if len(fromBase) == 0 {
		// Not wrapped: the coder did change the worktree, so nothing is run again.
		return "", fmt.Errorf("%v: nothing differs from the base", errNoChange)
	}
	for _, c := range fromBase {
		if c.mode == gitlinkMode {
			return "", final(fmt.Errorf("refusing to commit a nested repository (gitlink) the base did not have: %q", c.path))
		}
	}
	return next, nil
}

// commitTree commits the tree next on top of prev, the branch's commit. No hook,
// filter, fsmonitor, signing or editor of the repository runs: the commit is
// made by plumbing commands. The SHA is empty unless the branch was moved to it.
func (t *tree) commitTree(ctx context.Context, prev, next, message string) (string, error) {
	return t.commitMoving(ctx, prev, next, message, nil)
}

// commitMoving is commitTree. moving, if not nil, is told the commit before the
// branch is moved to it, and keeps it where it is if it fails.
func (t *tree) commitMoving(ctx context.Context, prev, next, message string, moving func(string) error) (string, error) {
	var who [][2]string
	for _, role := range []string{"user", "author", "committer"} {
		who = append(who, [2]string{role + ".name", t.author.Name}, [2]string{role + ".email", t.author.Email})
	}
	who = append(who, [2]string{"commit.gpgSign", "false"}, [2]string{"i18n.commitEncoding", "UTF-8"})
	out, err := t.git(ctx, who, listLimit, "commit-tree", next, "-p", prev, "-m", message)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	if moving != nil {
		if err := moving(sha); err != nil {
			return "", err
		}
	}
	// The old value makes this fail if the branch moved in the meantime.
	if _, err := t.git(ctx, who, listLimit, "update-ref", "refs/heads/"+t.wt.Branch, sha, prev); err != nil {
		return "", errors.Join(err, t.onBranch(ctx, prev)) // Say so if it moved.
	}
	return sha, t.verifyParent(ctx, sha, prev)
}

// verifyParent fails unless prev is the only parent of commit sha.
func (t *tree) verifyParent(ctx context.Context, sha, prev string) error {
	out, err := t.git(ctx, nil, listLimit, "cat-file", "commit", sha)
	if err != nil {
		return err
	}
	return parentIs(out, sha, prev)
}

// parentIs fails unless the commit object of sha names prev as its only parent.
func parentIs(object, sha, prev string) error {
	header, _, _ := strings.Cut(object, "\n\n")
	var parents []string
	for _, line := range strings.Split(header, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, p)
		}
	}
	if len(parents) != 1 || parents[0] != prev {
		return final(fmt.Errorf("commit %s does not have %s as its only parent", sha, prev))
	}
	return nil
}

// diff is the whole textual difference from the base to commit, or an error if
// a reviewer could not be shown all of it.
func (t *tree) diff(ctx context.Context, commit string) (string, error) {
	args := []string{"diff-tree", "-r", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--no-commit-id"}
	stat, err := t.git(ctx, nil, listLimit, append(slices.Clone(args), "-z", "--numstat", t.base, commit)...)
	if err != nil {
		return "", err
	}
	for _, entry := range strings.Split(stat, "\x00") {
		if name, ok := strings.CutPrefix(entry, "-\t-\t"); ok {
			return "", final(fmt.Errorf("the diff has a binary change, which cannot be reviewed: %q", name))
		}
	}
	off, err := overrides(ctx, t.wt.Path)
	if err != nil {
		return "", err
	}
	res, err := runGitLimit(ctx, t.wt.Path, off, maxDiff, append(args, "-p", "--full-index", t.base, commit)...)
	if res.StdoutTruncated {
		return "", final(fmt.Errorf("the diff is larger than %d bytes, so it cannot be reviewed whole", maxDiff))
	}
	if err != nil {
		return "", err
	}
	// An attribute can force a binary file to be shown as text.
	if !utf8.Valid(res.Stdout) || bytes.IndexByte(res.Stdout, 0) >= 0 {
		return "", final(errors.New("the diff holds bytes that are not text, which cannot be reviewed"))
	}
	return string(res.Stdout), nil
}
