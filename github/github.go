// Package github reads the state of one GitHub pull request and the evidence
// about its head commit. It does not decide whether a pull request may be
// merged: checks that are pending or failing are reported as they are. Its one
// update, [FastForward], moves a pull request's branch with a push of the host's.
//
// It has no transport of its own. The host injects a function that reads a path
// of GitHub's REST API as JSON.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// GetFunc reads path of GitHub's API, such as "repos/owner/repo/pulls/1", and
// decodes the JSON reply into v.
type GetFunc func(ctx context.Context, path string, v any) error

// The states of a pull request.
const (
	StateOpen   = "open"
	StateClosed = "closed" // Merged or not.
)

// perPage is the most entries requested of any list. Nothing beyond the first
// page is read.
const perPage = 100

var (
	// ErrUnexpectedReply reports a reply that is malformed, incomplete or not
	// about what was asked for.
	ErrUnexpectedReply = errors.New("github: unexpected reply from GitHub")

	// ErrIncomplete reports a list that may hold more than was read.
	ErrIncomplete = errors.New("github: the list from GitHub may be incomplete")

	// ErrChanged reports that the head or the state of the pull request changed
	// while its evidence was being read.
	ErrChanged = errors.New("github: the pull request changed while it was being read")
)

// PullRequestID identifies a pull request.
type PullRequestID struct {
	Repo   string `json:"repo"` // "owner/repo".
	Number int    `json:"number"`
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9._-]+$`)

// Validate reports whether the ID can name a pull request.
func (id PullRequestID) Validate() error {
	_, name, _ := strings.Cut(id.Repo, "/")
	if !repoName.MatchString(id.Repo) || name == "." || name == ".." {
		return fmt.Errorf("github: repository %q is not owner/repo", id.Repo)
	}
	if id.Number <= 0 {
		return fmt.Errorf("github: pull request number %d is not positive", id.Number)
	}
	return nil
}

func (id PullRequestID) String() string { return fmt.Sprintf("%s#%d", id.Repo, id.Number) }

// Head is a pull request as it was when read.
type Head struct {
	PR    PullRequestID `json:"pr"` // As asked for.
	URL   string        `json:"url"`
	State string        `json:"state"` // StateOpen or StateClosed.
	SHA   string        `json:"sha"`   // The full SHA of the head commit.
}

// The values GitHub documents. A reply with any other is refused.
var (
	submittedStates = []string{"APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED"}
	// The statuses of a check run that is not completed.
	unfinishedStatuses = []string{"queued", "in_progress", "waiting", "requested", "pending"}
	conclusions        = []string{"action_required", "cancelled", "failure", "neutral", "skipped", "stale", "startup_failure", "success", "timed_out"}
	commitStates       = []string{"error", "failure", "pending", "success"}
)

// Review is a submitted review. It is about CommitID, which need not be the
// pull request's head: it says nothing about any other commit.
type Review struct {
	ID       int64  `json:"id"`
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
}

// CheckRun is a check run of a commit.
type CheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"` // Empty until it is completed.
}

// CommitStatus is a commit status of a commit.
type CommitStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

// Evidence is what GitHub had of a pull request and its head commit.
type Evidence struct {
	Head      Head           `json:"head"`
	Reviews   []Review       `json:"reviews"`
	CheckRuns []CheckRun     `json:"check_runs"` // Of Head.SHA.
	Statuses  []CommitStatus `json:"statuses"`   // Of Head.SHA.
}

// Reader reads pull requests.
type Reader struct {
	get GetFunc
}

// NewReader returns a reader that reads with get.
func NewReader(get GetFunc) (*Reader, error) {
	if get == nil {
		return nil, errors.New("github: nil get function")
	}
	return &Reader{get: get}, nil
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// pullIdentity is what every read of a pull request takes from the reply and
// checks.
type pullIdentity struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	State  string `json:"state"`
}

// head returns the pull request id at sha, its reply's head commit, and whether
// the reply is about id and well formed.
func (p pullIdentity) head(id PullRequestID, sha string) (Head, bool) {
	ok := p.Number == id.Number && isPullURL(p.URL, id) &&
		(p.State == StateOpen || p.State == StateClosed) && fullSHA.MatchString(sha)
	return Head{PR: id, URL: p.URL, State: p.State, SHA: sha}, ok
}

// readPull decodes the reply about the pull request into reply. Each caller
// declares only the fields it needs.
func (r *Reader) readPull(ctx context.Context, id PullRequestID, reply any) error {
	if err := id.Validate(); err != nil {
		return err
	}
	return r.get(ctx, fmt.Sprintf("repos/%s/pulls/%d", id.Repo, id.Number), reply)
}

func unexpectedPull(id PullRequestID) error {
	return fmt.Errorf("%w about pull request %s", ErrUnexpectedReply, id)
}

// Head reads the pull request's state and head commit.
func (r *Reader) Head(ctx context.Context, id PullRequestID) (Head, error) {
	var reply *struct {
		pullIdentity
		Head *struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := r.readPull(ctx, id, &reply); err != nil {
		return Head{}, err
	}
	if reply == nil || reply.Head == nil {
		return Head{}, unexpectedPull(id)
	}
	head, ok := reply.head(id, reply.Head.SHA)
	if !ok {
		return Head{}, unexpectedPull(id)
	}
	return head, nil
}

// isPullURL reports whether url is that of the pull request. GitHub has its own
// capitalization of the owner and the repository.
func isPullURL(url string, id PullRequestID) bool {
	rest, hasHost := strings.CutPrefix(url, "https://github.com/")
	name, hasNumber := strings.CutSuffix(rest, fmt.Sprintf("/pull/%d", id.Number))
	return hasHost && hasNumber && strings.EqualFold(name, id.Repo)
}

// Evidence reads the pull request, its submitted reviews and the checks of its
// head commit. It then reads the pull request again, and returns an error
// matching [ErrChanged] if its head or state is no longer the same.
func (r *Reader) Evidence(ctx context.Context, id PullRequestID) (Evidence, error) {
	head, err := r.Head(ctx, id)
	if err != nil {
		return Evidence{}, err
	}
	found := Evidence{Head: head}
	if found.Reviews, err = r.reviews(ctx, id); err != nil {
		return Evidence{}, err
	}
	// By the SHA, never a branch name, which may move.
	commit := "repos/" + id.Repo + "/commits/" + head.SHA
	if found.CheckRuns, err = r.checkRuns(ctx, commit); err != nil {
		return Evidence{}, err
	}
	if found.Statuses, err = r.statuses(ctx, commit); err != nil {
		return Evidence{}, err
	}
	after, err := r.Head(ctx, id)
	if err != nil {
		return Evidence{}, err
	}
	if after.SHA != head.SHA || after.State != head.State {
		return Evidence{}, fmt.Errorf("%w: %s was %s at %s, and is %s at %s", ErrChanged, id, head.State, head.SHA, after.State, after.SHA)
	}
	return found, nil
}

func (r *Reader) reviews(ctx context.Context, id PullRequestID) ([]Review, error) {
	var reply []*Review
	path := fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=%d", id.Repo, id.Number, perPage)
	if err := r.get(ctx, path, &reply); err != nil {
		return nil, err
	}
	if reply == nil { // "null".
		return nil, fmt.Errorf("%w about the reviews of %s", ErrUnexpectedReply, id)
	}
	// The list has no total, so a full page may not be all of it.
	if len(reply) >= perPage {
		return nil, fmt.Errorf("%w: %d or more reviews of %s", ErrIncomplete, perPage, id)
	}
	reviews := []Review{}
	for _, v := range reply {
		if v == nil || v.ID <= 0 || (v.State != "PENDING" && !slices.Contains(submittedStates, v.State)) {
			return nil, fmt.Errorf("%w about the reviews of %s", ErrUnexpectedReply, id)
		}
		if v.State == "PENDING" { // A draft of the reader's own, not submitted.
			continue
		}
		if !fullSHA.MatchString(v.CommitID) {
			return nil, fmt.Errorf("%w: review %d of %s names no commit", ErrUnexpectedReply, v.ID, id)
		}
		reviews = append(reviews, *v)
	}
	return reviews, nil
}

func (r *Reader) checkRuns(ctx context.Context, commit string) ([]CheckRun, error) {
	var reply *struct {
		Total *int `json:"total_count"`
		Runs  []*struct {
			Name       string          `json:"name"`
			Status     string          `json:"status"`
			Conclusion json.RawMessage `json:"conclusion"` // Tells null from omitted.
		} `json:"check_runs"`
	}
	// GitHub's default, filter=latest, leaves out earlier runs.
	if err := r.get(ctx, fmt.Sprintf("%s/check-runs?filter=all&per_page=%d", commit, perPage), &reply); err != nil {
		return nil, err
	}
	bad := fmt.Errorf("%w about the check runs", ErrUnexpectedReply)
	if reply == nil || reply.Total == nil || reply.Runs == nil {
		return nil, bad
	}
	if err := complete(*reply.Total, len(reply.Runs), "check runs"); err != nil {
		return nil, err
	}
	runs := []CheckRun{}
	for _, c := range reply.Runs {
		if c == nil || c.Name == "" {
			return nil, bad
		}
		var conclusion *string // Stays nil for an explicit null.
		if err := json.Unmarshal(c.Conclusion, &conclusion); err != nil {
			return nil, bad // Omitted, or not a string.
		}
		run := CheckRun{Name: c.Name, Status: c.Status}
		switch {
		case c.Status == "completed" && conclusion != nil && slices.Contains(conclusions, *conclusion):
			run.Conclusion = *conclusion
		case slices.Contains(unfinishedStatuses, c.Status) && conclusion == nil:
		default:
			return nil, bad
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func (r *Reader) statuses(ctx context.Context, commit string) ([]CommitStatus, error) {
	var reply *struct {
		Total    *int            `json:"total_count"`
		Statuses []*CommitStatus `json:"statuses"`
	}
	if err := r.get(ctx, fmt.Sprintf("%s/status?per_page=%d", commit, perPage), &reply); err != nil {
		return nil, err
	}
	bad := fmt.Errorf("%w about the commit statuses", ErrUnexpectedReply)
	if reply == nil || reply.Total == nil || reply.Statuses == nil {
		return nil, bad
	}
	if err := complete(*reply.Total, len(reply.Statuses), "commit statuses"); err != nil {
		return nil, err
	}
	statuses := []CommitStatus{}
	for _, s := range reply.Statuses {
		if s == nil || s.Context == "" || !slices.Contains(commitStates, s.State) {
			return nil, bad
		}
		statuses = append(statuses, *s)
	}
	return statuses, nil
}

// complete checks that the got entries of a list are all of its total, and
// within the bound.
func complete(total, got int, what string) error {
	switch {
	case max(total, got) > perPage:
		return fmt.Errorf("%w: more than %d %s", ErrIncomplete, perPage, what)
	case total > got:
		return fmt.Errorf("%w: GitHub has %d %s, but returned %d", ErrIncomplete, total, what, got)
	case total < got:
		return fmt.Errorf("%w: GitHub counted %d %s, but returned %d", ErrUnexpectedReply, total, what, got)
	}
	return nil
}
