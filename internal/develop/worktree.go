package develop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/rustyeddy/agency/internal/proc"
)

// Worktree is a linked git worktree and the new branch checked out in it.
type Worktree struct {
	Path   string
	Branch string
	Base   string // Full commit SHA the branch started from.
}

// CreateWorktree adds a worktree at dir on a new branch starting at base.
//
// checkout is the root of an existing checkout. base must resolve to a commit
// there, branch must not exist, and dir must be an absolute, clean path that
// does not exist and is outside the checkout. The checkout's HEAD, index,
// working tree (uncommitted edits included) and other branches are left alone;
// only the new branch and git's worktree metadata are added to it.
//
// Git runs without a shell and with a fixed environment that ignores user and
// system configuration. Disabled for the git processes started here: hooks in
// the hooks directory (core.hooksPath), core.fsmonitor, replacement objects,
// and the smudge, clean and process commands of every content filter the
// configuration seen from the new worktree names, conditional includes too
// (their "required" flag is cleared, so checkout does not fail). Files that
// such a filter would have converted, Git LFS pointers for one, are therefore
// checked out as committed.
//
// Not disabled: git's built-in conversions (line endings, ident, encoding),
// configuration-defined hooks (hook.<name>.command, in newer git), and lazy
// fetching in a partial clone by a git that ignores GIT_NO_LAZY_FETCH, which
// can run commands the repository configures. The filter settings are not
// changed: later git commands in the worktree, the caller's or a Coder's, run
// the filters again.
//
// Paths and configuration are checked and then used. A concurrent change to
// the checkout path, its configuration, or an ancestor of dir after validation
// is not detected, so the caller must not use a checkout or destination in a
// directory an attacker can modify.
//
// If git itself fails part way, what it left behind is not removed.
func CreateWorktree(ctx context.Context, checkout, base, branch, dir string) (Worktree, error) {
	root, sha, err := prepare(ctx, checkout, base, branch, dir)
	if err != nil {
		return Worktree{}, err
	}
	// Check out in a second step: only inside the new worktree do conditional
	// includes resolve as they will during checkout.
	if _, err := git(ctx, root, "worktree", "add", "--no-checkout", "-b", branch, dir, sha); err != nil {
		return Worktree{}, fmt.Errorf("add worktree %s on branch %s: %w", dir, branch, err)
	}
	if err := checkoutUnfiltered(ctx, dir); err != nil {
		return Worktree{}, fmt.Errorf("check out worktree %s on branch %s: %w", dir, branch, err)
	}
	return Worktree{Path: dir, Branch: branch, Base: sha}, nil
}

// checkoutUnfiltered fills the empty worktree at dir from its HEAD with every
// configured content filter turned off.
func checkoutUnfiltered(ctx context.Context, dir string) error {
	res, err := runGit(ctx, dir, nil, "config", "--null", "--name-only", "--get-regexp", `^filter\.`)
	if err != nil && (res.ExitCode != 1 || ctx.Err() != nil) { // 1: no filters.
		return fmt.Errorf("list content filters: %w", err)
	}
	var off [][2]string
	seen := map[string]bool{}
	for _, key := range strings.Split(string(res.Stdout), "\x00") {
		end := strings.LastIndexByte(key, '.')
		if end <= len("filter.") || seen[key[:end]] {
			continue
		}
		name := key[:end] // filter.NAME
		seen[name] = true
		off = append(off,
			[2]string{name + ".smudge", ""}, [2]string{name + ".clean", ""},
			[2]string{name + ".process", ""}, [2]string{name + ".required", "false"})
	}
	_, err = runGit(ctx, dir, off, "read-tree", "--reset", "-u", "--no-recurse-submodules", "HEAD")
	return err
}

// prepare checks every input of CreateWorktree without writing anything, and
// returns the checkout's real root and the commit base names.
func prepare(ctx context.Context, checkout, base, branch, dir string) (root, sha string, err error) {
	if checkout == "" {
		return "", "", errors.New("a checkout path is required")
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", "", fmt.Errorf("worktree directory %q must be an absolute, clean path", dir)
	}
	if base == "" || strings.HasPrefix(base, "-") {
		return "", "", fmt.Errorf("invalid base %q", base)
	}
	if branch == "" || branch == "HEAD" || strings.HasPrefix(branch, "-") {
		return "", "", fmt.Errorf("invalid branch name %q", branch)
	}

	if root, err = filepath.EvalSymlinks(checkout); err != nil {
		return "", "", fmt.Errorf("checkout %s: %w", checkout, err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", "", fmt.Errorf("checkout %s: %w", checkout, err)
	}
	top, err := git(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", fmt.Errorf("checkout %s: not a git checkout: %w", checkout, err)
	}
	if real, err := filepath.EvalSymlinks(top); err != nil || real != root {
		return "", "", fmt.Errorf("checkout %s: not the root of its checkout (%s)", checkout, top)
	}

	if _, err := os.Lstat(dir); err == nil {
		return "", "", fmt.Errorf("worktree directory %s already exists", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("worktree directory %s: %w", dir, err)
	}
	if inside, err := within(root, dir); err != nil {
		return "", "", fmt.Errorf("worktree directory %s: %w", dir, err)
	} else if inside {
		return "", "", fmt.Errorf("worktree directory %s is inside the checkout %s", dir, root)
	}

	sha, err = git(ctx, root, "rev-parse", "--verify", "--quiet", "--end-of-options", base+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("base %q is not a commit in %s: %w", base, root, err)
	}
	ref := "refs/heads/" + branch
	if _, err := git(ctx, root, "check-ref-format", ref); err != nil {
		return "", "", fmt.Errorf("invalid branch name %q: %w", branch, err)
	}
	// A branch cannot sit below another one in the ref tree.
	for i := len("refs/heads/"); i < len(ref); i++ {
		if ref[i] != '/' {
			continue
		}
		res, err := runGit(ctx, root, nil, "show-ref", "--verify", "--quiet", ref[:i])
		if err == nil {
			return "", "", fmt.Errorf("branch %q cannot be created: branch %q already exists", branch, strings.TrimPrefix(ref[:i], "refs/heads/"))
		}
		if res.ExitCode != 1 || ctx.Err() != nil { // 1: no such ref.
			return "", "", fmt.Errorf("look for branch %q: %w", branch, err)
		}
	}
	refs, err := git(ctx, root, "for-each-ref", "--format=%(refname)", ref)
	if err != nil {
		return "", "", fmt.Errorf("look for branch %q: %w", branch, err)
	}
	if refs != "" { // The branch itself, or branches below it in the ref tree.
		return "", "", fmt.Errorf("branch %q already exists or is a prefix of existing branches", branch)
	}
	return root, sha, nil
}

// within reports whether dir, which does not exist, is under root once the
// symlinks in its existing ancestors are resolved.
func within(root, dir string) (bool, error) {
	rest := ""
	for p := dir; ; p = filepath.Dir(p) {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			rel, err := filepath.Rel(root, filepath.Join(real, rest))
			if err != nil {
				return false, err
			}
			return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(p) == p {
			return false, err
		}
		// A dangling symlink could lead anywhere, the checkout included.
		if fi, lerr := os.Lstat(p); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("%s is a dangling symlink", p)
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// gitEnv is the whole environment of every git process started here: no user
// or system configuration, no prompts, no hooks or fsmonitor, no replacement
// objects (an approved SHA means that commit) and no lazy fetch. config adds
// settings that override the repository's; passing them here, not with -c,
// keeps a "=" in a name from being read as the start of the value.
func gitEnv(config [][2]string) []string {
	env := []string{
		"LC_ALL=C", "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1",
	}
	config = append([][2]string{{"core.fsmonitor", "false"}, {"core.hooksPath", "/dev/null"}}, config...)
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
}

// git runs one git command in dir and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := runGit(ctx, dir, nil, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

// runGit is git with extra configuration and the whole result, for callers that
// need the exit status.
func runGit(ctx context.Context, dir string, config [][2]string, args ...string) (proc.Result, error) {
	exe, err := proc.LookPath("git", os.Getenv("PATH"))
	if err != nil {
		return proc.Result{ExitCode: -1}, err
	}
	res, err := proc.Run(ctx, proc.Spec{Path: exe, Args: args, Dir: dir, Env: gitEnv(config), Limit: 64 << 10})
	if err != nil {
		if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
			return res, fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return res, fmt.Errorf("git %s: %w", args[0], err)
	}
	return res, nil
}
