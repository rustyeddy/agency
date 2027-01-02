package repo

// Reads of a local branch and of what it adds to a base commit.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// maxCommits is how many commits Commits takes.
const maxCommits = 10

// Commit is one commit of a line of commits.
type Commit struct {
	SHA     string
	Subject string
}

// ChangedFile is one file that differs between two commits.
type ChangedFile struct {
	Status string // As `git diff --name-status` has it.
	Path   string
}

var sha1Hex = regexp.MustCompile(`^[0-9a-f]{40}$`)

func checkSHAs(shas ...string) error {
	for _, sha := range shas {
		if !sha1Hex.MatchString(sha) {
			return fmt.Errorf("%q is not a full 40-hex commit SHA", sha)
		}
	}
	return nil
}

// BranchIs fails unless the local branch refs/heads/<branch> is exactly sha.
func (r *Repo) BranchIs(ctx context.Context, branch, sha string) error {
	if !ValidBranch(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if err := checkSHAs(sha); err != nil {
		return err
	}
	// show-ref --verify takes the full name only, never another ref like it.
	got, err := r.git(ctx, "show-ref", "--verify", "--hash", "refs/heads/"+branch)
	if err != nil {
		return fmt.Errorf("read local branch %s: %w", branch, err)
	}
	if got != sha {
		return fmt.Errorf("local branch %s is at %s, not %s", branch, got, sha)
	}
	return nil
}

// HasBranch reports whether the checkout has the local branch. It is false
// also if git could not tell.
func (r *Repo) HasBranch(ctx context.Context, branch string) bool {
	if !ValidBranch(branch) {
		return false
	}
	_, err := r.git(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// Commits returns the commits from base, not included, to head, oldest first.
// It fails unless they form one line from base to head, each with exactly one
// parent, and there are between 1 and 10 of them.
func (r *Repo) Commits(ctx context.Context, base, head string) ([]Commit, error) {
	if err := checkSHAs(base, head); err != nil {
		return nil, err
	}
	// The parents are read from each commit object: what log reports is what it
	// traverses, which .git/info/grafts can change.
	var commits []Commit
	for sha := head; sha != base; {
		if len(commits) == maxCommits {
			return nil, fmt.Errorf("there are more than %d commits from %s to %s", maxCommits, base, head)
		}
		parents, err := r.parents(ctx, sha)
		if err != nil {
			return nil, fmt.Errorf("list the commits: %w", err)
		}
		if len(parents) != 1 {
			return nil, fmt.Errorf("the commits from %s to %s are not one line: %s has %d parents", base, head, sha, len(parents))
		}
		subject, err := r.gitRaw(ctx, "log", "--no-walk", "-z", "--no-show-signature", "--format=%s", sha, "--")
		if err != nil {
			return nil, fmt.Errorf("list the commits: %w", err)
		}
		commits = append(commits, Commit{SHA: sha, Subject: strings.TrimSuffix(subject, "\x00")})
		sha = parents[0]
	}
	if len(commits) == 0 {
		return nil, fmt.Errorf("there are no commits from %s to %s", base, head)
	}
	slices.Reverse(commits)
	return commits, nil
}

// Since returns the commits of the first parents from tip back to base, base not
// included, newest first. It fails unless tip descends from base.
func (r *Repo) Since(ctx context.Context, base, tip string) ([]Commit, error) {
	if err := checkSHAs(base, tip); err != nil {
		return nil, err
	}
	// Without grafts, which can change what git traverses.
	env := append(gitEnv(), "GIT_GRAFT_FILE=/dev/null")
	if _, err := run(ctx, r.Root, "git", env, "merge-base", "--is-ancestor", base, tip); err != nil {
		return nil, fmt.Errorf("%s does not descend from %s: %w", tip, base, err)
	}
	out, err := run(ctx, r.Root, "git", env, "log", "--first-parent", "-z", "--no-show-signature", "--format=%H%x00%s", base+".."+tip, "--")
	if err != nil {
		return nil, fmt.Errorf("list the commits: %w", err)
	}
	if out == "" {
		return nil, nil
	}
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(f)%2 != 0 {
		return nil, errors.New("list the commits: unexpected output from git")
	}
	var commits []Commit
	for i := 0; i < len(f); i += 2 {
		commits = append(commits, Commit{SHA: f[i], Subject: f[i+1]})
	}
	return commits, nil
}

// parents returns the parents named in the header of the commit object sha.
func (r *Repo) parents(ctx context.Context, sha string) ([]string, error) {
	out, err := r.gitRaw(ctx, "cat-file", "commit", sha)
	if err != nil {
		return nil, err
	}
	header, _, _ := strings.Cut(out, "\n\n")
	var parents []string
	for _, line := range strings.Split(header, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			if err := checkSHAs(p); err != nil {
				return nil, err
			}
			parents = append(parents, p)
		}
	}
	return parents, nil
}

// ChangedFiles returns the files that differ between base and head; a renamed
// one is a deletion and an addition. No difference is an error.
func (r *Repo) ChangedFiles(ctx context.Context, base, head string) ([]ChangedFile, error) {
	if err := checkSHAs(base, head); err != nil {
		return nil, err
	}
	// --ignore-submodules=none: the repository's configuration cannot hide one.
	out, err := r.gitRaw(ctx, "diff", "--name-status", "--no-renames", "-z", "--no-ext-diff",
		"--no-textconv", "--ignore-submodules=none", base, head, "--")
	if err != nil {
		return nil, fmt.Errorf("list the changed files: %w", err)
	}
	if out == "" {
		return nil, fmt.Errorf("no file differs between %s and %s", base, head)
	}
	// Each file is status NUL path NUL.
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(f)%2 != 0 {
		return nil, errors.New("list the changed files: unexpected output from git")
	}
	var files []ChangedFile
	for i := 0; i < len(f); i += 2 {
		files = append(files, ChangedFile{Status: f[i], Path: f[i+1]})
	}
	return files, nil
}
