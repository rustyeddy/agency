package repo

// Reads of a local branch and of what it adds to a base commit. Replacement
// objects are off, so that a SHA means that commit.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	if !branchName.MatchString(branch) || strings.Contains(branch, "..") {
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

// Commits returns the commits from base, not included, to head, oldest first.
// It fails unless they form one line from base to head, each with exactly one
// parent, and there are between 1 and 10 of them.
func (r *Repo) Commits(ctx context.Context, base, head string) ([]Commit, error) {
	if err := checkSHAs(base, head); err != nil {
		return nil, err
	}
	out, err := r.gitRaw(ctx, "--no-replace-objects", "log", "-z", "--reverse", "--topo-order", "--no-show-signature",
		fmt.Sprintf("--max-count=%d", maxCommits+1), "--format=%H%x00%P%x00%s", base+".."+head, "--")
	if err != nil {
		return nil, fmt.Errorf("list the commits: %w", err)
	}
	if out == "" {
		return nil, fmt.Errorf("there are no commits from %s to %s", base, head)
	}
	// Each commit is SHA NUL parents NUL subject NUL.
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(f)%3 != 0 {
		return nil, errors.New("list the commits: unexpected output from git")
	}
	if len(f)/3 > maxCommits {
		return nil, fmt.Errorf("there are more than %d commits from %s to %s", maxCommits, base, head)
	}
	var commits []Commit
	prev := base
	for i := 0; i < len(f); i += 3 {
		if f[i+1] != prev { // Two parents are two names with a space between.
			return nil, fmt.Errorf("the commits from %s to %s are not one line: %s does not have %s as its only parent", base, head, f[i], prev)
		}
		prev = f[i]
		commits = append(commits, Commit{SHA: f[i], Subject: f[i+2]})
	}
	if prev != head {
		return nil, fmt.Errorf("the commits from %s do not end at %s", base, head)
	}
	return commits, nil
}

// ChangedFiles returns the files that differ between base and head; a renamed
// one is a deletion and an addition. No difference is an error.
func (r *Repo) ChangedFiles(ctx context.Context, base, head string) ([]ChangedFile, error) {
	if err := checkSHAs(base, head); err != nil {
		return nil, err
	}
	// --ignore-submodules=none: the repository's configuration cannot hide one.
	out, err := r.gitRaw(ctx, "--no-replace-objects", "diff", "--name-status", "--no-renames", "-z", "--no-ext-diff",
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
