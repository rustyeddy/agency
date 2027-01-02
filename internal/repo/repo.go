// Package repo points a run at a local checkout: it identifies the repository,
// reads its settings and instruction files from the base commit (never from the
// working tree), resolves the pull request being reviewed, and checks the
// result when the run ends. Only PullFastForward writes to the checkout, and
// only Push, PushFastForward, CreateDraft, MarkReady, MergePull and PostComment write to GitHub:
// they publish, merge and post for the operator, and are not tools.
//
// All reads go through git objects at pinned commits, so they cannot leave the
// repository (a symlink is a blob holding its target, never followed) and do
// not touch the working tree or index. Git and gh run without a shell, with a
// fixed environment that disables the repository's configured programs.
package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Repo is a local git checkout, identified by its root and its origin remote.
type Repo struct {
	Root   string // Absolute, symlinks resolved.
	Remote string // origin as host/owner/repo, without credentials.
}

// Open resolves path to the root of an existing git checkout with an origin
// remote. It fails when path is a subdirectory, not a checkout, or has no
// usable origin; it never creates or changes anything.
func Open(ctx context.Context, path string) (*Repo, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("--repo: a path is required")
	}
	// Not cleaned first: EvalSymlinks follows a symlink before "..", as the
	// system does, while cleaning would drop both and open another directory.
	abs, err := absolute(path)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("--repo %s: %w", path, err)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("--repo %s: not a directory", path)
	}
	r := &Repo{Root: root}
	top, err := r.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("--repo %s: not a git checkout: %w", path, err)
	}
	if real, err := filepath.EvalSymlinks(top); err != nil || real != root {
		return nil, fmt.Errorf("--repo %s: not the top of its checkout (%s); name that directory", path, top)
	}
	raw, err := r.git(ctx, "remote", "get-url", "origin")
	if err != nil {
		return nil, fmt.Errorf("--repo %s: the checkout needs an origin remote: %w", path, err)
	}
	if r.Remote, err = NormalizeRemote(raw); err != nil {
		return nil, fmt.Errorf("--repo %s: %w", path, err)
	}
	if err := r.refusePartialClone(ctx); err != nil {
		return nil, fmt.Errorf("--repo %s: %w", path, err)
	}
	return r, nil
}

// originURL matches the transports GitHub serves, HTTPS and SSH, and captures
// the path as it is written. A user, password and port are allowed.
var originURL = regexp.MustCompile(`^(?:(?:https|ssh)://(?:[^/?#\\\s]*@)?[^/?#@:\\\s]+(?::[0-9]+)?/|(?:[^@/:\s]+@)?[^@/:\s]+:)([^?#]+)$`)

// OnlyOrigin fails unless the checkout's only origin URL is an HTTPS or SSH URL
// of want (host/owner/repo), with nothing added to its path but .git. Git's own
// transport and path are checked, which NormalizeRemote drops.
func (r *Repo) OnlyOrigin(ctx context.Context, want string) error {
	out, err := r.git(ctx, "remote", "get-url", "--all", "origin")
	if err != nil {
		return err
	}
	// The URL itself may hold a credential, so it is never part of the message.
	_, path, _ := strings.Cut(want, "/")
	m := originURL.FindStringSubmatch(out)
	if r.Remote != want || m == nil || strings.TrimSuffix(m[1], ".git") != path {
		return fmt.Errorf("the local origin must be exactly %s, as one HTTPS or SSH URL", want)
	}
	return nil
}

// GitHub runs gh, with the operator's login and the fixed environment every
// other process gets, and returns its output. It is for reads: the only writes
// made through it are those of CreateDraft, MarkReady, MergePull and
// PostComment.
func (r *Repo) GitHub(ctx context.Context, args ...string) (string, error) {
	out, _, err := r.gh(ctx, 0, args...)
	return out, err
}

// gh is GitHub with the WaitDelay of its process, zero being none. It also
// reports what runWaiting does of how gh ended.
func (r *Repo) gh(ctx context.Context, waitDelay time.Duration, args ...string) (string, bool, error) {
	gh, err := exec.LookPath("gh")
	if err != nil {
		return "", false, errNoGH
	}
	return runWaiting(ctx, waitDelay, r.Root, gh, r.ghEnv(), args...)
}

var errNoGH = errors.New("gh is required to read GitHub: install it and run `gh auth login`")

// CurrentBranch is the branch the checkout is on, or empty if its HEAD is
// detached.
func (r *Repo) CurrentBranch(ctx context.Context) (string, error) {
	ref, err := r.git(ctx, "symbolic-ref", "--quiet", "HEAD")
	var exit *exec.ExitError
	if err != nil && ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find the checkout's branch: %w", err)
	}
	return strings.TrimPrefix(ref, "refs/heads/"), nil
}

// RefusePartialClone fails if the checkout at dir is a partial clone. It only
// reads the git configuration seen from dir.
func RefusePartialClone(ctx context.Context, dir string) error {
	return (&Repo{Root: dir}).refusePartialClone(ctx)
}

// refusePartialClone fails for a partial clone. There a missing object makes
// git fetch it from the promisor remote, writing to the checkout and running
// transport programs; GIT_NO_LAZY_FETCH stops that only from git 2.44 on.
func (r *Repo) refusePartialClone(ctx context.Context) error {
	v, err := r.configQuery(ctx, "--get", "extensions.partialClone")
	if err != nil {
		return err
	}
	if strings.TrimSpace(v) != "" {
		return errors.New("partial clones are not supported (extensions.partialClone is set): a missing object would be fetched; use a full clone")
	}
	// git says what is true: "yes", "on", "1" and a name with no value are too.
	out, err := r.configQuery(ctx, "-z", "--type=bool", "--get-regexp", `^remote\..*\.promisor$`)
	if err != nil {
		return err
	}
	// Each entry is key LF value NUL.
	for _, entry := range strings.Split(out, "\x00") {
		if key, value, _ := strings.Cut(entry, "\n"); value == "true" {
			return fmt.Errorf("partial clones are not supported (%s is true): a missing object would be fetched; use a full clone", key)
		}
	}
	return nil
}

// configQuery runs a "git config" query, whose output is empty if the setting is
// absent. Its error does not carry git's message, which can quote a value.
func (r *Repo) configQuery(ctx context.Context, args ...string) (string, error) {
	out, err := r.gitRaw(ctx, append([]string{"config"}, args...)...)
	// Exit status 1 with nothing on stderr, which run keeps as the cause.
	var exit *exec.ExitError
	if err == nil || ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return out, nil
	}
	const msg = "cannot tell whether this is a partial clone: the git configuration cannot be read, or a remote's promisor setting is not a boolean"
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s: %w", msg, ctx.Err())
	}
	return "", errors.New(msg)
}

var scpLike = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):(.+)$`)

// NormalizeRemote turns a remote URL into host/owner/repo: no scheme, user,
// password, port or .git suffix, so a token embedded in the URL is never kept.
func NormalizeRemote(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	var host, p string
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		host, p = u.Hostname(), u.Path
	} else if m := scpLike.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		host, p = m[1], m[2]
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	parts := strings.Split(p, "/")
	if host == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", errors.New("origin must be a hosted remote of the form host/owner/repo")
	}
	return strings.ToLower(host) + "/" + p, nil
}

// gitEnv is the whole environment of every git and gh process this program
// starts for a repository, apart from the variables a tool declaration lists.
// It reads no user or system git configuration, never prompts, takes no
// optional locks, turns off the repository's own fsmonitor and pager, and
// ignores replacement objects, so that a SHA means that object.
func gitEnv() []string {
	return []string{
		"LC_ALL=C", "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.pager", "GIT_CONFIG_VALUE_1=cat",
		"GIT_NO_LAZY_FETCH=1", // Never fetch a missing object (git 2.44+; Open also refuses partial clones).
		"GIT_NO_REPLACE_OBJECTS=1",
	}
}

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	out, err := r.gitRaw(ctx, args...)
	return strings.TrimSpace(out), err
}

func (r *Repo) gitRaw(ctx context.Context, args ...string) (string, error) {
	return run(ctx, r.Root, "git", gitEnv(), args...)
}

func run(ctx context.Context, dir, exe string, env []string, args ...string) (string, error) {
	out, _, err := runWaiting(ctx, 0, dir, exe, env, args...)
	return out, err
}

// runWaiting is run with a limit, if waitDelay is not zero, on the wait for the
// output of a process that has ended or been killed. killed reports that the
// process did not exit by itself: a signal ended it, or the deadline of ctx
// passed before it started. It is false for one that exited and whose output was
// then waited for past that deadline.
func runWaiting(ctx context.Context, waitDelay time.Duration, dir, exe string, env []string, args ...string) (output string, killed bool, err error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, &out, &errb
	cmd.WaitDelay = waitDelay
	if err := cmd.Run(); err != nil {
		if state := cmd.ProcessState; state != nil {
			killed = !state.Exited()
		} else {
			killed = errors.Is(err, context.DeadlineExceeded)
		}
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", killed, fmt.Errorf("%s %s: %s", exe, args[0], firstLine(msg))
		}
		return "", killed, fmt.Errorf("%s %s: %w", exe, args[0], err)
	}
	return out.String(), false, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// ValidBranch reports whether name is a branch name this package accepts, which
// is also one that can go into a GitHub request path.
func ValidBranch(name string) bool {
	return branchName.MatchString(name) && !strings.Contains(name, "..")
}

// commit resolves the remote-tracking branch origin/<branch> to a commit.
func (r *Repo) branchCommit(ctx context.Context, branch string) (string, error) {
	if !ValidBranch(branch) {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	sha, err := r.git(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch+"^{commit}")
	if err != nil || sha == "" {
		return "", fmt.Errorf("the checkout has no origin/%s; fetch it (this program never fetches) or pass --base", branch)
	}
	return sha, nil
}

// defaultBranch is the branch origin/HEAD names, or main.
func (r *Repo) defaultBranch(ctx context.Context) string {
	if ref, err := r.git(ctx, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if b := strings.TrimPrefix(ref, "origin/"); b != "" && b != ref {
			return b
		}
	}
	return "main"
}

var hexSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// hasCommit reports whether sha is a commit in the object database.
func (r *Repo) hasCommit(ctx context.Context, sha string) bool {
	if !hexSHA.MatchString(sha) {
		return false
	}
	_, err := r.git(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// pathAbsent reports whether the trees of commit sha show that path is not in
// it. It walks from the commit's root tree one component at a time, so the
// answer is always a tree that was read and lacks the next name, or an entry on
// the way that is not a directory. A missing or damaged tree, a bad commit, a
// path that is there, or one with "", "." or ".." components gives false. git's
// own refusals cannot be used for this: it says a path does not exist when it
// merely cannot read a tree above it.
func (r *Repo) pathAbsent(ctx context.Context, sha, path string) bool {
	if !r.hasCommit(ctx, sha) {
		return false
	}
	parts := strings.Split(path, "/")
	// Check every component first: the walk stops at the first missing name.
	for _, name := range parts {
		if name == "" || name == "." || name == ".." {
			return false
		}
	}
	tree := sha + "^{tree}"
	for i, name := range parts {
		out, err := r.gitRaw(ctx, "ls-tree", "-z", tree)
		if err != nil {
			return false
		}
		tree = ""
		found := false
		for _, entry := range strings.Split(out, "\x00") {
			// <mode> <type> <object>\t<name>
			meta, n, ok := strings.Cut(entry, "\t")
			if f := strings.Fields(meta); ok && n == name && len(f) == 3 {
				found = true
				if f[1] == "tree" {
					tree = f[2]
				}
				break
			}
		}
		switch {
		case !found:
			return true
		case i == len(parts)-1:
			return false // It is there.
		case tree == "":
			return true // A file or submodule has nothing under it.
		}
	}
	return false
}

// cleanPath checks a repository-relative path taken from a settings file.
func cleanPath(p string) error {
	switch {
	case p == "" || len(p) > 256 || strings.ContainsFunc(p, func(c rune) bool { return c < ' ' || c == 0x7f }):
		return fmt.Errorf("path %q is empty, too long or has control characters", p)
	case filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-"):
		return fmt.Errorf("path %q must be relative to the repository root", p)
	case filepath.ToSlash(filepath.Clean(p)) != p || p == "." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("path %q must be clean and inside the repository (no .., ./ or //)", p)
	}
	return nil
}

// absolute makes path absolute without cleaning it. A relative path starts at
// the real working directory, as it does for the system; filepath.Abs would use
// the symlink that $PWD may name.
func absolute(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if wd, err = filepath.EvalSymlinks(wd); err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + path, nil
}

// insideRepo reports whether dir, which may not exist yet, is inside the
// checkout once symlinks are resolved. The journal must not be.
func (r *Repo) insideRepo(dir string) (bool, error) {
	// Cleaned first, unlike in Open, because the journal cleans its paths too.
	abs, err := absolute(filepath.Clean(dir))
	if err != nil {
		return false, err
	}
	abs = filepath.Clean(abs)
	rest := ""
	for {
		real, err := filepath.EvalSymlinks(abs)
		if err == nil {
			rel, err := filepath.Rel(r.Root, filepath.Join(real, rest))
			return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), err
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(abs) == abs {
			return false, err
		}
		rest, abs = filepath.Join(filepath.Base(abs), rest), filepath.Dir(abs)
	}
}
