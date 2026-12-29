package github

// Reads of the feedback on a pull request that a person selected by ID, and of
// what says whether the pull request can take more work. Nothing is written.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// maxCommentBytes bounds the body of a comment that is read.
const maxCommentBytes = 16 << 10

// ErrUnusableComment reports a comment that cannot be taken as feedback on the
// pull request: it is missing, a draft, of another pull request, outdated or
// cannot be verified.
var ErrUnusableComment = errors.New("github: the comment cannot be used")

// Pull is a pull request with the branches it joins.
type Pull struct {
	Head       Head
	Branch     string // The head's branch.
	HeadRepo   string // "owner/repo" of the head; empty if it was deleted.
	BaseBranch string
	BaseRepo   string
	Merged     bool
}

// ReviewCommentID identifies an inline review comment. It is another namespace
// than that of [IssueCommentID].
type ReviewCommentID int64

// IssueCommentID identifies a top-level comment of a pull request.
type IssueCommentID int64

// CommentKind says which namespace the ID of a [Comment] is of.
type CommentKind string

// The kinds of comment.
const (
	ReviewComment CommentKind = "review" // Inline, of a submitted review.
	PRComment     CommentKind = "pr"     // Top-level.
)

// Comment is one comment on a pull request. The fields after Body are those of
// an inline comment only: a top-level comment names no commit.
type Comment struct {
	Kind   CommentKind   `json:"kind"`
	ID     int64         `json:"id"`
	PR     PullRequestID `json:"pr"`
	Author string        `json:"author"`
	Body   string        `json:"body"`

	CommitID         string `json:"commit_id,omitempty"`
	OriginalCommitID string `json:"original_commit_id,omitempty"`
	ReviewID         int64  `json:"review_id,omitempty"`
	ReviewState      string `json:"review_state,omitempty"`
	ReviewCommitID   string `json:"review_commit_id,omitempty"` // What the review was submitted on.
	Path             string `json:"path,omitempty"`
	Line             int    `json:"line,omitempty"` // Zero for a comment on a whole file.
	InReplyTo        int64  `json:"in_reply_to,omitempty"`
}

type user struct {
	Login string `json:"login"`
}

// PullRequest reads the pull request and the branches it joins.
func (r *Reader) PullRequest(ctx context.Context, id PullRequestID) (Pull, error) {
	if err := id.Validate(); err != nil {
		return Pull{}, err
	}
	type side struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	}
	var reply *struct {
		Number int    `json:"number"`
		URL    string `json:"html_url"`
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
		Head   *side  `json:"head"`
		Base   *side  `json:"base"`
	}
	if err := r.get(ctx, fmt.Sprintf("repos/%s/pulls/%d", id.Repo, id.Number), &reply); err != nil {
		return Pull{}, err
	}
	if reply == nil || reply.Number != id.Number || !isPullURL(reply.URL, id) ||
		(reply.State != StateOpen && reply.State != StateClosed) || reply.Merged == nil ||
		reply.Head == nil || !fullSHA.MatchString(reply.Head.SHA) || reply.Head.Ref == "" ||
		reply.Base == nil || reply.Base.Ref == "" {
		return Pull{}, fmt.Errorf("%w about pull request %s", ErrUnexpectedReply, id)
	}
	p := Pull{Head: Head{PR: id, URL: reply.URL, State: reply.State, SHA: reply.Head.SHA},
		Branch: reply.Head.Ref, BaseBranch: reply.Base.Ref, Merged: *reply.Merged}
	if reply.Head.Repo != nil {
		p.HeadRepo = reply.Head.Repo.FullName
	}
	if reply.Base.Repo != nil {
		p.BaseRepo = reply.Base.Repo.FullName
	}
	return p, nil
}

type reviewCommentReply struct {
	ID               int64  `json:"id"`
	PullURL          string `json:"pull_request_url"`
	ReviewID         int64  `json:"pull_request_review_id"`
	User             *user  `json:"user"`
	Body             string `json:"body"`
	CommitID         string `json:"commit_id"`
	OriginalCommitID string `json:"original_commit_id"`
	Path             string `json:"path"`
	Line             *int   `json:"line"`
	SubjectType      string `json:"subject_type"`
	InReplyTo        int64  `json:"in_reply_to_id"`
}

// InlineComment reads the inline review comment of the pull request whose head
// is the commit head. It refuses one that is not of a submitted review of this
// pull request, or whose comment or review is not about head. A reply is refused
// unless the comment it replies to passes the same checks and is on the same
// file and line.
func (r *Reader) InlineComment(ctx context.Context, id PullRequestID, comment ReviewCommentID, head string) (Comment, error) {
	c, err := r.inline(ctx, id, int64(comment), head)
	if err != nil {
		return Comment{}, err
	}
	if c.InReplyTo != 0 {
		parent, err := r.inline(ctx, id, c.InReplyTo, head)
		if err != nil {
			return Comment{}, fmt.Errorf("review comment %d is a reply that cannot be verified: %w", comment, err)
		}
		if parent.InReplyTo != 0 {
			return Comment{}, fmt.Errorf("%w: review comment %d replies to a reply", ErrUnusableComment, comment)
		}
		if parent.Path != c.Path || parent.Line != c.Line {
			return Comment{}, fmt.Errorf("%w: review comment %d replies to one on another file or line", ErrUnusableComment, comment)
		}
	}
	return c, nil
}

func (r *Reader) inline(ctx context.Context, id PullRequestID, comment int64, head string) (Comment, error) {
	if err := id.Validate(); err != nil {
		return Comment{}, err
	}
	if comment <= 0 || !fullSHA.MatchString(head) {
		return Comment{}, fmt.Errorf("%w: review comment %d", ErrUnusableComment, comment)
	}
	refuse := func(why string) (Comment, error) {
		return Comment{}, fmt.Errorf("%w: review comment %d of %s %s", ErrUnusableComment, comment, id, why)
	}
	var reply *reviewCommentReply
	if err := r.get(ctx, fmt.Sprintf("repos/%s/pulls/comments/%d", id.Repo, comment), &reply); err != nil {
		return Comment{}, fmt.Errorf("%w: read review comment %d: %w", ErrUnusableComment, comment, err)
	}
	switch {
	case reply == nil || reply.ID != comment:
		return refuse("is missing")
	case !isAPIURL(reply.PullURL, id, "pulls"):
		return refuse("is not of this pull request")
	case reply.User == nil || reply.User.Login == "":
		return refuse("has no author")
	case reply.ReviewID <= 0:
		return refuse("is of no review")
	case !usableBody(reply.Body):
		return refuse(fmt.Sprintf("is blank or over %d bytes", maxCommentBytes))
	case !fullSHA.MatchString(reply.CommitID) || !fullSHA.MatchString(reply.OriginalCommitID) || reply.Path == "":
		return refuse("does not say what it is about")
	case reply.CommitID != head:
		return refuse("is outdated: it is about another commit than the head")
	case reply.Line == nil && reply.SubjectType != "file":
		return refuse("is outdated: its line is no longer in the change")
	}
	var review *struct {
		ID       int64  `json:"id"`
		State    string `json:"state"`
		CommitID string `json:"commit_id"`
	}
	// The path names the pull request, so it also shows the review is of it.
	if err := r.get(ctx, fmt.Sprintf("repos/%s/pulls/%d/reviews/%d", id.Repo, id.Number, reply.ReviewID), &review); err != nil {
		return Comment{}, fmt.Errorf("%w: read the review of comment %d: %w", ErrUnusableComment, comment, err)
	}
	if review == nil || review.ID != reply.ReviewID || !slices.Contains(submittedStates, review.State) {
		return refuse("is not of a submitted review")
	}
	if review.CommitID != head {
		return refuse("is outdated or unverifiable: its review was not submitted on the head")
	}
	c := Comment{Kind: ReviewComment, ID: comment, PR: id, Author: reply.User.Login, Body: reply.Body,
		CommitID: reply.CommitID, OriginalCommitID: reply.OriginalCommitID, ReviewID: reply.ReviewID,
		ReviewState: review.State, ReviewCommitID: review.CommitID, Path: reply.Path, InReplyTo: reply.InReplyTo}
	if reply.Line != nil {
		c.Line = *reply.Line
	}
	return c, nil
}

// TopComment reads the top-level comment of the pull request. It names no
// commit: the caller binds it to the head it observed.
func (r *Reader) TopComment(ctx context.Context, id PullRequestID, comment IssueCommentID) (Comment, error) {
	if err := id.Validate(); err != nil {
		return Comment{}, err
	}
	if comment <= 0 {
		return Comment{}, fmt.Errorf("%w: comment %d", ErrUnusableComment, comment)
	}
	var reply *struct {
		ID       int64  `json:"id"`
		IssueURL string `json:"issue_url"`
		URL      string `json:"html_url"`
		User     *user  `json:"user"`
		Body     string `json:"body"`
	}
	if err := r.get(ctx, fmt.Sprintf("repos/%s/issues/comments/%d", id.Repo, comment), &reply); err != nil {
		return Comment{}, fmt.Errorf("%w: read comment %d: %w", ErrUnusableComment, comment, err)
	}
	refuse := func(why string) (Comment, error) {
		return Comment{}, fmt.Errorf("%w: comment %d of %s %s", ErrUnusableComment, comment, id, why)
	}
	if reply == nil || reply.ID != int64(comment) {
		return refuse("is missing")
	}
	page, ofPull := strings.CutSuffix(reply.URL, fmt.Sprintf("#issuecomment-%d", comment))
	switch {
	case !isAPIURL(reply.IssueURL, id, "issues") || !ofPull || !isPullURL(page, id):
		return refuse("is not of this pull request")
	case reply.User == nil || reply.User.Login == "":
		return refuse("has no author")
	case !usableBody(reply.Body):
		return refuse(fmt.Sprintf("is blank or over %d bytes", maxCommentBytes))
	}
	return Comment{Kind: PRComment, ID: int64(comment), PR: id, Author: reply.User.Login, Body: reply.Body}, nil
}

func usableBody(body string) bool {
	return len(body) <= maxCommentBytes && utf8.ValidString(body) && strings.TrimSpace(body) != ""
}

// isAPIURL reports whether url is that of the API for the number of the pull
// request, among kind.
func isAPIURL(url string, id PullRequestID, kind string) bool {
	rest, hasHost := strings.CutPrefix(url, "https://api.github.com/repos/")
	name, hasNumber := strings.CutSuffix(rest, fmt.Sprintf("/%s/%d", kind, id.Number))
	return hasHost && hasNumber && strings.EqualFold(name, id.Repo)
}
