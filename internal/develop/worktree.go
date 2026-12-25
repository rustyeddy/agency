package develop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

// Worktree is a linked git worktree and the new branch checked out in it.
type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Base   string `json:"base"` // Full commit SHA the branch started from.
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
// configuration-defined hooks (see below), and the smudge, clean and process
// commands of every content filter the configuration seen from the new worktree
// names, conditional includes too (their "required" flag is cleared, so
// checkout does not fail). Files that such a filter would have converted, Git
// LFS pointers for one, are therefore checked out as committed. If the
// configuration cannot be listed in full, the call fails before checkout.
//
// Configuration-defined hooks (hook.<name>.command, in newer git) are not
// affected by core.hooksPath. Every hook name found in the repository's
// configuration, including every conditionally included file whether or not its
// condition holds, has its command replaced by "true" and enabled set to
// false. A git without this feature, 2.43 for one, ignores these keys and runs
// no configured hook, so the override has only been tested for being passed to
// git, not for its effect on a git that has the feature.
//
// Not disabled: git's built-in conversions (line endings, ident, encoding) and
// lazy fetching in a partial clone by a git that ignores GIT_NO_LAZY_FETCH,
// which can run commands the repository configures. The configuration is not
// changed: later git commands in the worktree, the caller's or a Coder's, run
// the filters and hooks again.
//
// Paths and configuration are checked and then used. A concurrent change to
// the checkout path, its configuration, or an ancestor of dir after validation
// is not detected, so the caller must not use a checkout or destination in a
// directory an attacker can modify.
//
// Nothing is ever deleted: after a failure there is no way to prove that the
// directory or branch is still this call's own, so a failure reports what may
// have been left, for the operator to check and decide about.
//
//   - A failure before "git worktree add" creates nothing and returns an empty
//     Worktree.
//   - If "git worktree add" fails or takes longer than a minute, the state is
//     unknown: the branch and dir may or may not have been created. The
//     returned Worktree is empty and the error names both, to be checked.
//   - If anything fails after the add succeeded, a cancelled ctx included, the
//     worktree at dir and the new branch are left in place. A non-empty
//     Worktree is returned with the error, and means these resources exist. Its
//     checkout is incomplete or missing.
//
// Cancelling ctx does not interrupt "git worktree add" once it has started, so
// that it is not cut off mid-write; it has its own one-minute limit.
func CreateWorktree(ctx context.Context, checkout, base, branch, dir string) (Worktree, error) {
	root, sha, err := prepare(ctx, checkout, base, branch, dir)
	if err != nil {
		return Worktree{}, err
	}
	hooks, err := hookOverrides(ctx, root)
	if err != nil {
		return Worktree{}, fmt.Errorf("add worktree %s on branch %s: %w", dir, branch, err)
	}
	hooksListed()
	if err := ctx.Err(); err != nil {
		return Worktree{}, fmt.Errorf("add worktree %s on branch %s: %w", dir, branch, err)
	}
	// Cancellation waits for git to finish adding, so that it is not cut off
	// mid-write.
	addCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), addTimeout)
	defer cancel()
	// Check out in a second step: only inside the new worktree do conditional
	// includes resolve as they will during checkout.
	if _, err := runGit(addCtx, root, hooks, "worktree", "add", "--no-checkout", "-b", branch, dir, sha); err != nil {
		return Worktree{}, fmt.Errorf("add worktree %s on branch %s: the state is unknown: the branch and directory may or may not have been created, and this package ran no cleanup; check both: %w", dir, branch, err)
	}
	wt := Worktree{Path: dir, Branch: branch, Base: sha}
	err = ctx.Err()
	if err == nil {
		err = checkoutUnfiltered(ctx, dir, hooks)
	}
	if err != nil {
		return wt, fmt.Errorf("check out worktree %s on branch %s at base %s: %w; the worktree and branch were left in place. CreateWorktree performed no cleanup, and ownership of them has not been established; check before deciding what to do with them",
			dir, branch, sha, err)
	}
	return wt, nil
}

// hooksListed runs between hook discovery and the last cancellation check
// before the add. It is a seam for tests.
var hooksListed = func() {}

// addTimeout bounds "git worktree add", which ignores the caller's
// cancellation.
const addTimeout = time.Minute

// checkoutUnfiltered fills the empty worktree at dir from its HEAD with every
// configured content filter and hook turned off.
func checkoutUnfiltered(ctx context.Context, dir string, hooks [][2]string) error {
	more, err := overrides(ctx, dir)
	if err != nil {
		return err
	}
	off := append(append([][2]string{}, hooks...), more...)
	_, err = runGit(ctx, dir, off, "read-tree", "--reset", "-u", "--no-recurse-submodules", "HEAD")
	return err
}

// overrides returns the settings that turn off every content filter and
// configured hook seen from dir. core.hooksPath and core.fsmonitor are always
// off (see gitEnv).
func overrides(ctx context.Context, dir string) ([][2]string, error) {
	out, err := configOutput(ctx, dir, "--null", "--name-only", "--get-regexp", `^filter\.`)
	if err != nil {
		return nil, fmt.Errorf("list content filters: %w", err)
	}
	off, err := hookOverrides(ctx, dir)
	if err != nil {
		return nil, err
	}
	for _, name := range subsections(strings.Split(out, "\x00"), "filter.") {
		off = append(off,
			[2]string{name + ".smudge", ""}, [2]string{name + ".clean", ""},
			[2]string{name + ".process", ""}, [2]string{name + ".required", "false"})
	}
	return off, nil
}

// hookOverrides returns the settings that neutralize every configured hook
// visible from dir, or defined in a file that a conditional include anywhere in
// that configuration names.
func hookOverrides(ctx context.Context, dir string) ([][2]string, error) {
	var keys []string
	files := []string{""} // "" is the configuration as git sees it in dir.
	seen := map[string]bool{"": true}
	for i := 0; i < len(files); i++ {
		var from []string
		if files[i] != "" {
			from = []string{"--file", files[i], "--includes"}
		}
		out, err := configOutput(ctx, dir, append(from, "--null", "--name-only", "--get-regexp", `^hook\.`)...)
		if err != nil {
			return nil, fmt.Errorf("list configured hooks: %w", err)
		}
		keys = append(keys, strings.Split(out, "\x00")...)
		out, err = configOutput(ctx, dir, append(from, "--null", "--show-origin", "--type=path", "--get-regexp", `^includeif\..*\.path$`)...)
		if err != nil {
			return nil, fmt.Errorf("list conditional includes: %w", err)
		}
		// Each entry is origin NUL key LF value NUL.
		fields := strings.Split(out, "\x00")
		for j := 0; j+1 < len(fields); j += 2 {
			origin, isFile := strings.CutPrefix(fields[j], "file:")
			_, path, ok := strings.Cut(fields[j+1], "\n")
			if !isFile || !ok || path == "" {
				return nil, fmt.Errorf("list conditional includes: cannot read entry from %q", fields[j])
			}
			// A relative path starts at the including file's directory.
			if !filepath.IsAbs(path) {
				path = filepath.Join(filepath.Dir(origin), path)
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				continue // git skips a missing include.
			} else if err != nil {
				return nil, fmt.Errorf("conditional include: %w", err)
			}
			files = append(files, path)
		}
	}
	var off [][2]string
	for _, name := range subsections(keys, "hook.") {
		off = append(off, [2]string{name + ".command", "true"}, [2]string{name + ".enabled", "false"})
	}
	return off, nil
}

// subsections returns each distinct PREFIX.NAME among keys of the form
// PREFIX.NAME.VARIABLE. NAME may itself contain dots.
func subsections(keys []string, prefix string) []string {
	var names []string
	seen := map[string]bool{}
	for _, key := range keys {
		end := strings.LastIndexByte(key, '.')
		if end < len(prefix) || seen[key[:end]] {
			continue
		}
		seen[key[:end]] = true
		names = append(names, key[:end])
	}
	return names
}

// configOutput runs a "git config" query and returns all of its output, which
// is empty when nothing matches. Output that may be incomplete is an error.
func configOutput(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := runGit(ctx, dir, nil, append([]string{"config"}, args...)...)
	none := res.ExitCode == 1 && len(res.Stdout) == 0 && ctx.Err() == nil
	if err != nil && !none {
		return "", err
	}
	if res.StdoutTruncated {
		return "", errors.New("git config output is incomplete")
	}
	return string(res.Stdout), nil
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
// objects or grafts (an approved SHA means that commit) and no lazy fetch. config adds
// settings that override the repository's; passing them here, not with -c,
// keeps a "=" in a name from being read as the start of the value.
func gitEnv(config [][2]string) []string {
	env := []string{
		"LC_ALL=C", "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE=/dev/null", "GIT_NO_LAZY_FETCH=1",
	}
	config = append([][2]string{{"core.fsmonitor", "false"}, {"core.hooksPath", "/dev/null"}, {"advice.graftFileDeprecated", "false"}}, config...)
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
	if res.StdoutTruncated {
		return "", fmt.Errorf("git %s: output is incomplete", args[0])
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

// runGit is git with extra configuration and the whole result, for callers that
// need the exit status.
func runGit(ctx context.Context, dir string, config [][2]string, args ...string) (proc.Result, error) {
	return runGitLimit(ctx, dir, config, 64<<10, args...)
}

// runGitLimit is runGit keeping up to limit bytes of output.
func runGitLimit(ctx context.Context, dir string, config [][2]string, limit int, args ...string) (proc.Result, error) {
	exe, err := proc.LookPath("git", os.Getenv("PATH"))
	if err != nil {
		return proc.Result{ExitCode: -1}, err
	}
	res, err := proc.Run(ctx, proc.Spec{Path: exe, Args: args, Dir: dir, Env: gitEnv(config), Limit: limit})
	if err != nil {
		if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
			return res, fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return res, fmt.Errorf("git %s: %w", args[0], err)
	}
	return res, nil
}
