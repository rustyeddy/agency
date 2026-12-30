package repo

// Push, PushFastForward, CreateDraft, MarkReady, MergePull and PostComment are
// the only code of this module that writes to GitHub, and PullFastForward the only code of this
// package that writes to the checkout. They are for the operator's own commands: no model and
// no tool a model can call may reach them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// maxPushMessage is how many bytes of git's message a failed push quotes.
const maxPushMessage = 1000

// Push makes refs/heads/<branch> at url, which must not exist there, point to the
// commit sha of the checkout. The branch must start with "agency/". It never
// changes an existing ref.
//
// It pushes from a new, empty, bare repository that borrows the checkout's
// objects, so that no hook, remote, URL rewrite, credential helper or other
// setting of the checkout applies, and nothing is written to the checkout. The
// login is gh's.
func (r *Repo) Push(ctx context.Context, remote, sha, branch string) error {
	// A lease with nothing after its colon means that the branch must not exist
	// yet: despite the flag's name, git then refuses to change any existing one,
	// even to a descendant.
	out, errText, err := r.push(ctx, remote, sha, branch, "")
	if err != nil {
		return err
	}
	// git succeeds, whatever the lease says, if the branch is already at sha. Only
	// the flag "*" of --porcelain says that this push made it.
	if pushed(out, "*", branch) {
		return nil
	}
	msg := strings.TrimSpace(out + errText)
	return fmt.Errorf("the push failed: it did not make the branch, which may already exist: %q", msg[:min(len(msg), maxPushMessage)])
}

// PushFastForward moves refs/heads/<branch> at url from the commit old to the
// commit sha, which must descend from old in one line of the checkout's commits.
// The remote refuses it unless the branch is at old when it is updated. It never
// creates a branch and never makes another update than that fast-forward. It
// pushes as Push does.
func (r *Repo) PushFastForward(ctx context.Context, remote, old, sha, branch string) error {
	// git's lease alone would allow a non-fast-forward, so descent is seen first.
	if _, err := r.Commits(ctx, old, sha); err != nil {
		return fmt.Errorf("refusing to push: %w", err)
	}
	out, errText, err := r.push(ctx, remote, sha, branch, old)
	if err != nil {
		return err
	}
	// The flag " " of --porcelain says that this push fast-forwarded the branch.
	if pushed(out, " ", branch) {
		return nil
	}
	msg := strings.TrimSpace(out + errText)
	return fmt.Errorf("the push failed: it did not move the branch: %q", msg[:min(len(msg), maxPushMessage)])
}

// pushed reports whether the porcelain output out says, with flag, that the
// branch was updated.
func pushed(out, flag, branch string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, flag+"\t") && strings.Contains(line, ":refs/heads/"+branch+"\t") {
			return true
		}
	}
	return false
}

// push runs the one git push of Push and PushFastForward, with a lease that says
// the branch is at expected, or does not exist if that is empty.
func (r *Repo) push(ctx context.Context, remote, sha, branch, expected string) (string, string, error) {
	fail := func(err error) (string, string, error) { return "", "", err }
	if err := checkSHAs(sha); err != nil {
		return fail(err)
	}
	if !ValidBranch(branch) || !strings.HasPrefix(branch, "agency/") {
		return fail(fmt.Errorf("refusing to push branch %q: it is not a valid name under agency/", branch))
	}
	// The URL may hold a credential, so it is never part of a message here.
	if u, err := url.Parse(remote); err != nil || u.User != nil || strings.HasPrefix(remote, "-") {
		return fail(errors.New("refusing to push: the URL cannot be read, or holds a user or password"))
	}
	gh, err := exec.LookPath("gh")
	if err != nil {
		return fail(errNoGH)
	}
	if gh, err = filepath.Abs(gh); err != nil {
		return fail(err)
	}
	// git runs a helper that starts with "!" in a shell.
	if strings.Contains(gh, "'") {
		return fail(fmt.Errorf("refusing to push: the path of gh, %q, holds a single quote", gh))
	}
	objects, err := r.gitRaw(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return fail(fmt.Errorf("find the checkout's objects: %w", err))
	}
	objects = strings.TrimSuffix(objects, "\n")
	// Each line of an alternates file is a path, and a quoted one is unquoted.
	if strings.Contains(objects, "\n") || strings.HasPrefix(objects, `"`) {
		return fail(fmt.Errorf("refusing to push: the path of the checkout's objects, %q, has a newline or a leading quote", objects))
	}

	dir, err := os.MkdirTemp("", "agency-push-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(dir)
	if _, err := run(ctx, dir, "git", gitEnv(), "init", "--bare", "--template=", dir); err != nil {
		return fail(err)
	}
	info := filepath.Join(dir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return fail(err)
	}

	// The empty first helper drops any other. There is no "+" and no --force.
	cmd := exec.CommandContext(ctx, "git",
		"-c", "credential.helper=", "-c", "credential.helper=!'"+gh+"' auth git-credential",
		"-c", "http.followRedirects=false",
		"push", "--porcelain", "--no-verify", "--no-follow-tags", "--no-signed",
		"--force-with-lease=refs/heads/"+branch+":"+expected, remote, sha+":refs/heads/"+branch)
	var out, errb bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, r.ghEnv(), &out, &errb
	// A child of a killed git can hold its output open.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		// --porcelain says on stdout why a ref was rejected.
		msg := strings.TrimSpace(errb.String() + out.String())
		if msg == "" || ctx.Err() != nil {
			msg = strings.TrimSpace(err.Error() + "\n" + msg)
		}
		return fail(fmt.Errorf("the push failed: %q", msg[:min(len(msg), maxPushMessage)]))
	}
	return out.String(), errb.String(), nil
}

// CreateDraft opens a draft pull request of branch into base in the repository
// name, and returns what gh printed. It makes one attempt.
func (r *Repo) CreateDraft(ctx context.Context, name, base, branch, title, body string) (string, error) {
	// -f takes the text as it is; -F would read "@file" and convert values.
	return r.GitHub(ctx, "api", "--hostname", "github.com", "repos/"+name+"/pulls", "--method", "POST",
		"-f", "title="+title, "-f", "head="+branch, "-f", "base="+base, "-f", "body="+body, "-F", "draft=true")
}

// MarkReady marks the draft pull request number of the repository name as ready
// for review.
func (r *Repo) MarkReady(ctx context.Context, name string, number int) error {
	_, err := r.GitHub(ctx, "pr", "ready", strconv.Itoa(number), "--repo", "github.com/"+name)
	return err
}

// MergePull merges pull request number of the repository name by method, only if
// its head is the commit sha. It makes one attempt.
func (r *Repo) MergePull(ctx context.Context, name string, number int, method, sha string) error {
	if err := checkSHAs(sha); err != nil {
		return err
	}
	_, err := r.GitHub(ctx, "api", "--hostname", "github.com", fmt.Sprintf("repos/%s/pulls/%d/merge", name, number),
		"--method", "PUT", "-f", "merge_method="+method, "-f", "sha="+sha)
	return err
}

// PostComment adds a comment holding body to issue number of the repository
// name, and returns its ID. It makes one attempt.
func (r *Repo) PostComment(ctx context.Context, name string, number int, body string) (int64, error) {
	// -f takes the text as it is, as in CreateDraft.
	out, err := r.GitHub(ctx, "api", "--hostname", "github.com", fmt.Sprintf("repos/%s/issues/%d/comments", name, number),
		"--method", "POST", "-f", "body="+body)
	if err != nil {
		return 0, err
	}
	var made struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &made); err != nil || made.ID <= 0 {
		return 0, errors.New("GitHub returned an unexpected reply to the new comment")
	}
	return made.ID, nil
}

// Clean reports whether the checkout has no uncommitted change and no untracked
// file. It asks the operator's git, with their environment, so that what they
// ignore is ignored, as it is for the pull. It writes nothing.
func (r *Repo) Clean(ctx context.Context) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "--untracked-files=normal",
		"--ignore-submodules=none") // Whatever the settings say of a submodule.
	var out, errb bytes.Buffer
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.Root, &out, &errb
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		return false, fmt.Errorf("git status failed: %w: %q", err, msg[:min(len(msg), maxPushMessage)])
	}
	return out.Len() == 0, nil
}

// LocalBranch is the commit of the checkout's branch, or empty if it has none.
func (r *Repo) LocalBranch(ctx context.Context, branch string) (string, error) {
	if !ValidBranch(branch) {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	ref := "refs/heads/" + branch
	out, err := r.git(ctx, "for-each-ref", "--format=%(refname) %(objectname)", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}

// IsAncestor reports whether the commit old is sha or one of its ancestors. It
// fails if the checkout lacks either.
func (r *Repo) IsAncestor(ctx context.Context, old, sha string) (bool, error) {
	if err := checkSHAs(old, sha); err != nil {
		return false, err
	}
	_, err := r.gitRaw(ctx, "merge-base", "--is-ancestor", old, sha)
	var exit *exec.ExitError
	if err != nil && ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// PullFastForward runs "git pull --ff-only origin <branch>" in the checkout. It
// is the command the operator would type, so unlike every other git process here
// it has their own environment, and with it their login, settings and hooks.
func (r *Repo) PullFastForward(ctx context.Context, branch string) error {
	if !ValidBranch(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	cmd := exec.CommandContext(ctx, "git", "pull", "--ff-only", "origin", branch)
	var errb bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stderr = r.Root, append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), &errb
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" || ctx.Err() != nil {
			msg = strings.TrimSpace(err.Error() + "\n" + msg)
		}
		// The end says why; before it git reports what it fetched.
		return fmt.Errorf("git pull --ff-only failed: %q", msg[max(0, len(msg)-maxPushMessage):])
	}
	return nil
}
