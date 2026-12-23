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
// Git runs without a shell, with a fixed environment and hooks turned off.
// Content filters set in the repository's own configuration still apply. If
// git itself fails part way, what it left behind is not removed.
func CreateWorktree(ctx context.Context, checkout, base, branch, dir string) (Worktree, error) {
	root, sha, err := prepare(ctx, checkout, base, branch, dir)
	if err != nil {
		return Worktree{}, err
	}
	if _, err := git(ctx, root, "worktree", "add", "-b", branch, dir, sha); err != nil {
		return Worktree{}, fmt.Errorf("add worktree %s on branch %s: %w", dir, branch, err)
	}
	return Worktree{Path: dir, Branch: branch, Base: sha}, nil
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
// objects (an approved SHA means that commit) and no lazy fetch.
func gitEnv() []string {
	return []string{
		"LC_ALL=C", "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1=/dev/null",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1",
	}
}

// git runs one git command in dir and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	exe, err := proc.LookPath("git", os.Getenv("PATH"))
	if err != nil {
		return "", err
	}
	res, err := proc.Run(ctx, proc.Spec{Path: exe, Args: args, Dir: dir, Env: gitEnv(), Limit: 64 << 10})
	if err != nil {
		if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}
