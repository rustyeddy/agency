package repo

// Reads of GitHub's API about branches, pull requests, checks and issue
// comments.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

// IssueComment is one as GitHub has it.
type IssueComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"` // Null if the account was deleted.
	Association string    `json:"author_association"`
	Updated     time.Time `json:"updated_at"`
}

// Trusted reports whether GitHub says that the author is the repository's owner,
// a member of its organization or a collaborator.
func (c IssueComment) Trusted() bool {
	if c.User == nil || c.User.Login == "" {
		return false
	}
	switch c.Association {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// IssueComments returns the comments of issue number, oldest first.
func (r *Repo) IssueComments(ctx context.Context, name string, number int) ([]IssueComment, error) {
	const perPage = 100
	var all []IssueComment
	for page := 1; ; page++ {
		var got []*IssueComment
		path := fmt.Sprintf("repos/%s/issues/%d/comments?per_page=%d&page=%d", name, number, perPage, page)
		if err := r.ReadGitHub(ctx, path, &got); err != nil {
			return nil, err
		}
		if got == nil { // "null".
			return nil, errUnexpectedComments
		}
		for _, c := range got {
			if c == nil || c.ID <= 0 {
				return nil, errUnexpectedComments
			}
			all = append(all, *c)
		}
		if len(got) < perPage {
			break
		}
	}
	slices.SortFunc(all, func(a, b IssueComment) int { return cmp.Compare(a.ID, b.ID) })
	return all, nil
}

var errUnexpectedComments = errors.New("GitHub returned an unexpected reply about the issue's comments")

// ReadComment returns the issue comment id of the repository name.
func (r *Repo) ReadComment(ctx context.Context, name string, id int64) (IssueComment, error) {
	var c *IssueComment
	if err := r.ReadGitHub(ctx, fmt.Sprintf("repos/%s/issues/comments/%d", name, id), &c); err != nil {
		return IssueComment{}, err
	}
	if c == nil || c.ID != id {
		return IssueComment{}, errUnexpectedComments
	}
	return *c, nil
}

// Public reports whether the repository name is public. A reply that does not
// say is an error, never taken as private.
func (r *Repo) Public(ctx context.Context, name string) (bool, error) {
	var meta struct {
		Private *bool `json:"private"`
	}
	if err := r.ReadGitHub(ctx, "repos/"+name, &meta); err != nil {
		return false, err
	}
	if meta.Private == nil {
		return false, fmt.Errorf("GitHub did not say whether %s is private", name)
	}
	return !*meta.Private, nil
}

// PullRequest is one as GitHub has it.
type PullRequest struct {
	Number int      `json:"number"`
	State  string   `json:"state"`
	URL    string   `json:"html_url"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Draft  bool     `json:"draft"`
	Head   PullSide `json:"head"`
	Base   PullSide `json:"base"`
}

// PullSide is the head or the base of a pull request.
type PullSide struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"` // Null if it was deleted.
}

// In reports whether the side is in the repository name.
func (s PullSide) In(name string) bool {
	return s.Repo != nil && strings.EqualFold(s.Repo.FullName, name)
}

// OnRemote is what GitHub already has of a run's branch.
type OnRemote struct {
	Branch bool         // It is there, at the run's commit.
	Pull   *PullRequest // Nil if there is none.
}

// ReadRemote asks GitHub what it has of branch of the repository name, which
// should be at sha if anywhere. It only reads. An answer that cannot be used is
// an error, never "nothing there".
func (r *Repo) ReadRemote(ctx context.Context, name, branch, sha string) (OnRemote, error) {
	var found OnRemote
	var err error
	if found.Branch, err = r.ReadBranch(ctx, name, branch, sha); err != nil {
		return found, err
	}
	found.Pull, err = r.ReadPull(ctx, name, branch)
	return found, err
}

// githubReadTimeout is the limit of each try of ReadGitHub. Tests shorten it.
var githubReadTimeout = 10 * time.Second

// ReadGitHub reads path of GitHub's API into v. Each try has its own limit,
// within that of ctx, and a read that reached it is tried once more. Any other
// failure is final. A retry is safe only because this reads: a write that got no
// answer may have taken effect, and is never retried.
func (r *Repo) ReadGitHub(ctx context.Context, path string, v any) error {
	const tries = 2
	var out string
	var err error
	for try := 1; ; try++ {
		tctx, cancel := context.WithTimeout(ctx, githubReadTimeout)
		// A child of a killed gh can hold its output open.
		var killed bool
		out, killed, err = r.gh(tctx, proc.WaitDelay, "api", "--hostname", "github.com", path)
		// The limit may also pass while the output of a gh that failed by itself
		// is still waited for; that failure is its own. Read before cancel.
		timedOut := killed && errors.Is(tctx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			break
		}
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return fmt.Errorf("read %s from GitHub: the time limit of the whole operation was reached: %w", path, ctx.Err())
		case ctx.Err() != nil:
			return fmt.Errorf("read %s from GitHub: %w", path, ctx.Err())
		case !timedOut:
			return fmt.Errorf("read %s from GitHub: %w", path, err)
		case try == tries:
			return fmt.Errorf("read %s from GitHub: no answer within %s, tried twice", path, githubReadTimeout)
		}
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("read %s from GitHub: %w", path, err)
	}
	return nil
}

var errUnexpectedReply = errors.New("GitHub returned an unexpected reply about the branches and pull requests")

// ReadBranch reports whether GitHub has branch; one at another commit than sha
// is an error.
func (r *Repo) ReadBranch(ctx context.Context, name, branch, sha string) (bool, error) {
	var refs []*struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	path := "repos/" + name + "/git/matching-refs/heads/" + branch
	if err := r.ReadGitHub(ctx, path, &refs); err != nil {
		return false, err
	}
	if refs == nil { // "null".
		return false, errUnexpectedReply
	}
	there := false
	for _, ref := range refs {
		if ref == nil || ref.Ref == "" || ref.Object.SHA == "" {
			return false, errUnexpectedReply
		}
		if !strings.HasPrefix(ref.Ref, "refs/heads/"+branch) {
			return false, errUnexpectedReply // Not what was asked for.
		}
		if ref.Ref != "refs/heads/"+branch {
			continue // It only starts with the name.
		}
		if ref.Object.SHA != sha {
			return false, fmt.Errorf("GitHub already has branch %s at %q, not at %s", branch, ref.Object.SHA, sha)
		}
		there = true
	}
	return there, nil
}

// BranchSHA returns the commit GitHub has branch at, or empty if it has no such
// branch.
func (r *Repo) BranchSHA(ctx context.Context, name, branch string) (string, error) {
	if !ValidBranch(branch) {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	var refs []*struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := r.ReadGitHub(ctx, "repos/"+name+"/git/matching-refs/heads/"+branch, &refs); err != nil {
		return "", err
	}
	if refs == nil { // "null".
		return "", errUnexpectedReply
	}
	found := ""
	for _, ref := range refs {
		if ref == nil || !strings.HasPrefix(ref.Ref, "refs/heads/"+branch) || !sha1Hex.MatchString(ref.Object.SHA) {
			return "", errUnexpectedReply
		}
		if ref.Ref == "refs/heads/"+branch {
			found = ref.Object.SHA
		}
	}
	return found, nil
}

// ReadPull returns the pull request of branch, in any state, or nil if there is
// none.
func (r *Repo) ReadPull(ctx context.Context, name, branch string) (*PullRequest, error) {
	var pulls []*PullRequest
	owner, _, _ := strings.Cut(name, "/")
	if err := r.ReadGitHub(ctx, "repos/"+name+"/pulls?state=all&head="+owner+":"+branch, &pulls); err != nil {
		return nil, err
	}
	switch {
	case pulls == nil:
		return nil, errUnexpectedReply
	case len(pulls) > 1:
		return nil, fmt.Errorf("GitHub has more than one pull request for branch %s", branch)
	case len(pulls) == 0:
		return nil, nil
	}
	p := pulls[0]
	if p == nil || p.Number <= 0 || p.State == "" {
		return nil, errUnexpectedReply
	}
	if !IsPullURL(p.URL, name, p.Number) {
		return nil, fmt.Errorf("GitHub's pull request for branch %s has the URL %q, not that of #%d in %s", branch, p.URL, p.Number, name)
	}
	return p, nil
}

// IsPullURL reports whether url is that of pull request number of the repository
// name. GitHub has its own capitalization of the owner and the repository, so
// their case is ignored; that of the rest is not.
func IsPullURL(url, name string, number int) bool {
	rest, hasHost := strings.CutPrefix(url, "https://github.com/")
	got, hasNumber := strings.CutSuffix(rest, fmt.Sprintf("/pull/%d", number))
	return hasHost && hasNumber && strings.EqualFold(got, name)
}

// ReadPullRecord reads the whole record of pull request number of the
// repository name; url is what an error names.
func (r *Repo) ReadPullRecord(ctx context.Context, name string, number int, url string) (*PullRecord, error) {
	var pr *PullRecord
	if err := r.ReadGitHub(ctx, fmt.Sprintf("repos/%s/pulls/%d", name, number), &pr); err != nil {
		return nil, err
	}
	if pr == nil || pr.Number != number || !IsPullURL(pr.URL, name, number) {
		return nil, fmt.Errorf("check pull request %s: GitHub returned an unexpected reply", url)
	}
	return pr, nil
}

// PullRecord is a pull request as GitHub has it when asked for that one.
type PullRecord struct {
	PullRequest
	Merged    *bool `json:"merged"`
	Mergeable *bool `json:"mergeable"` // Null while GitHub is working it out.
}

// UnfinishedError is that of a read that found something GitHub is still working
// on, such as a check that is not finished. A later read may find it done.
type UnfinishedError struct {
	Err error
}

func (e *UnfinishedError) Error() string { return e.Err.Error() }

func (e *UnfinishedError) Unwrap() error { return e.Err }

// PassedChecks returns how many checks GitHub reports of the commit sha, and
// fails unless all of them passed. The error is an *UnfinishedError only if none
// of them failed.
func (r *Repo) PassedChecks(ctx context.Context, name, sha string) (int, error) {
	var runs struct {
		Total *int `json:"total_count"`
		Runs  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	commit := "repos/" + name + "/commits/" + sha
	if err := r.ReadGitHub(ctx, commit+"/check-runs?per_page=100", &runs); err != nil {
		return 0, err
	}
	if runs.Total == nil || runs.Runs == nil {
		return 0, errors.New("GitHub returned an unexpected reply about the check runs")
	}
	var unfinished error // The first one.
	for _, c := range runs.Runs {
		switch {
		case c.Status != "completed":
			if unfinished == nil {
				unfinished = &UnfinishedError{fmt.Errorf("check %q is not finished (its status is %q)", c.Name, c.Status)}
			}
		case c.Conclusion != "success" && c.Conclusion != "neutral" && c.Conclusion != "skipped":
			return 0, fmt.Errorf("check %q did not pass (its conclusion is %q)", c.Name, c.Conclusion)
		}
	}
	if *runs.Total > len(runs.Runs) {
		return 0, fmt.Errorf("GitHub has %d check runs of the commit, but returned only %d: merge by hand", *runs.Total, len(runs.Runs))
	}

	statuses, err := r.passedStatuses(ctx, commit)
	var pending *UnfinishedError
	if unfinished != nil && (err == nil || errors.As(err, &pending)) {
		return 0, unfinished
	}
	if err != nil {
		return 0, err
	}
	return len(runs.Runs) + statuses, nil
}

// passedStatuses is PassedChecks for the statuses of the commit at the path
// commit. The combined state covers all of them, but they come in pages: the one
// to name may be on a later page.
func (r *Repo) passedStatuses(ctx context.Context, commit string) (int, error) {
	seen := 0
	var pending error // The first one.
	failed := false   // A page gave the combined state as failure.
	for page := 1; ; page++ {
		var status struct {
			State    string `json:"state"`
			Total    *int   `json:"total_count"`
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"`
			} `json:"statuses"`
		}
		if err := r.ReadGitHub(ctx, fmt.Sprintf("%s/status?per_page=100&page=%d", commit, page), &status); err != nil {
			return 0, err
		}
		if status.Total == nil || status.Statuses == nil {
			return 0, errors.New("GitHub returned an unexpected reply about the commit status")
		}
		// Without statuses the state is "pending". After a page that gave a
		// failure, a later success does not count: all pages are searched for it.
		if !failed && (status.State == "success" || (*status.Total == 0 && len(status.Statuses) == 0 && seen == 0)) {
			return *status.Total, nil
		}
		failed = failed || status.State == "failure"
		for _, s := range status.Statuses {
			if s.State == "success" {
				continue
			}
			err := fmt.Errorf("check %q did not pass (its state is %q)", s.Context, s.State)
			if s.State != "pending" {
				return 0, err
			}
			if pending == nil {
				pending = &UnfinishedError{err}
			}
		}
		seen += len(status.Statuses)
		if len(status.Statuses) == 0 || seen >= *status.Total {
			// A failure that no page named, as the pages can change between reads,
			// is not to be waited for.
			state := status.State
			if failed {
				state = "failure"
			} else if pending != nil {
				return 0, pending
			}
			return 0, fmt.Errorf("the commit's combined status is %q, not success", state)
		}
	}
}

// DefaultTip is the default branch of the repository and its commit, as GitHub
// has them now. The checkout's origin/<branch> must be that commit; if it is not
// and GitHub's tip is known, the error is an *OriginError.
func (r *Repo) DefaultTip(ctx context.Context, name string) (branch, commit string, err error) {
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := r.ReadGitHub(ctx, "repos/"+name, &meta); err != nil {
		return "", "", err
	}
	branch = meta.DefaultBranch
	tip, tipErr := r.BranchTip(ctx, branch)
	var noOrigin error
	if tipErr != nil {
		noOrigin = fmt.Errorf("the checkout has no usable origin/ branch for GitHub's default branch %q; run `git fetch origin` (this program never fetches)", branch)
		// The name goes into the next request.
		if !ValidBranch(branch) {
			return "", "", noOrigin
		}
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err = r.ReadGitHub(ctx, "repos/"+name+"/git/ref/heads/"+branch, &ref)
	if err == nil && (ref.Ref != "refs/heads/"+branch || !sha1Hex.MatchString(ref.Object.SHA)) {
		err = fmt.Errorf("GitHub did not confirm the tip of %s", branch)
	}
	switch {
	case err != nil && noOrigin != nil:
		return "", "", noOrigin
	case err != nil:
		return "", "", err
	case noOrigin != nil:
		return "", "", &OriginError{branch, ref.Object.SHA, noOrigin}
	case ref.Object.SHA != tip:
		return "", "", &OriginError{branch, ref.Object.SHA,
			fmt.Errorf("origin/%s in the checkout is %.12s, but GitHub has %.12q: run `git fetch origin` (this program never fetches)", branch, tip, ref.Object.SHA)}
	}
	return branch, tip, nil
}

// OriginError says that the checkout's origin/<branch> is not GitHub's default
// branch as it is now.
type OriginError struct {
	Branch, GitHubTip string
	error
}
