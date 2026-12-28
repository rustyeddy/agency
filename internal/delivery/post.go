package delivery

// Posting a written plan as a comment on its issue.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// PostRequest is the posting of a plan as the operator asks for it.
type PostRequest struct {
	Target string // As target.Map.Parse takes it.
	File   string // Holds the plan.
	// Body is a generated plan held in memory, used instead of File. No one has
	// read it yet, so one that appears to hold a secret is refused.
	Body string
}

// Posting is what would be posted.
type Posting struct {
	Target target.Target
	Body   string // The plan exactly as a start will read it back.
	Public bool   // Whether anyone can read the repository.
}

// Comment is the whole text of the comment.
func (p Posting) Comment() string { return develop.PlanHeading + "\n\n" + p.Body }

// Digest is the lowercase hex SHA-256 of the repository, the issue number and
// the plan, after a version tag, each written as in develop.Plan.Digest.
func (p Posting) Digest() string {
	h := sha256.New()
	for _, f := range []string{"agency/develop/comment/v1", p.Target.GitHub, strconv.Itoa(p.Target.Number), p.Body} {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Posted is what ApplyPost did.
type Posted struct {
	URL     string // Of the comment.
	Trusted bool   // Whether a start counts the comment's author.
	Target  target.Target
}

// UnfinishedPostError is that of a post that failed once the comment could have
// been made.
type UnfinishedPostError struct {
	Issue string // The issue's URL.
	Err   error
}

func (e *UnfinishedPostError) Error() string {
	return fmt.Sprintf("%v\nThe comment may now be on the issue: look at %s before running the command again, as that would post another one", e.Err, e.Issue)
}

func (e *UnfinishedPostError) Unwrap() error { return e.Err }

// PlanPost returns what a post of the plan would do. It only reads.
func (s Service) PlanPost(ctx context.Context, req PostRequest) (Posting, error) {
	posting, _, err := s.planPost(ctx, req)
	return posting, err
}

// ApplyPost plans the post again and, if digest is that of the posting, adds the
// comment, with one attempt, and reads it back. An error from the write on is an
// *UnfinishedPostError.
func (s Service) ApplyPost(ctx context.Context, req PostRequest, digest string) (Posted, error) {
	posting, local, err := s.planPost(ctx, req)
	if err != nil {
		return Posted{}, err
	}
	if digest != posting.Digest() {
		return Posted{}, ErrNotApproved
	}
	t := posting.Target
	unfinished := func(err error) (Posted, error) {
		return Posted{}, &UnfinishedPostError{Issue: t.URL, Err: err}
	}

	wctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	id, err := local.PostComment(wctx, t.GitHub, t.Number, posting.Comment())
	if err != nil {
		return unfinished(fmt.Errorf("post the comment: %w", err))
	}
	// Made here, not taken from the reply.
	url := fmt.Sprintf("%s#issuecomment-%d", t.URL, id)
	c, err := local.ReadComment(wctx, t.GitHub, id)
	if err != nil {
		return unfinished(fmt.Errorf("comment %s was posted, but cannot be read back: %w", url, err))
	}
	plan, ok, err := develop.CommentPlan(url, c.Body)
	switch {
	case err != nil:
		return unfinished(fmt.Errorf("comment %s was posted, but its plan cannot be used: %w", url, err))
	case !ok || plan != posting.Body:
		return unfinished(fmt.Errorf("comment %s was posted, but GitHub does not give back the plan that was sent", url))
	}
	return Posted{URL: url, Trusted: c.Trusted(), Target: t}, nil
}

// planPost is PlanPost, which also returns the opened checkout.
func (s Service) planPost(ctx context.Context, req PostRequest) (Posting, *repo.Repo, error) {
	var none Posting
	m, err := target.LoadMap()
	if err != nil {
		return none, nil, err
	}
	ref, err := m.Parse(req.Target)
	if err != nil {
		return none, nil, err
	}
	name, raw := "of the planner", req.Body
	if raw == "" {
		name = req.File
		if raw, err = develop.ReadPlan(req.File); err != nil {
			return none, nil, err
		}
	}
	// As a start will read it from the comment.
	body, _, err := develop.CommentPlan(name, develop.PlanHeading+"\n"+raw)
	if err != nil {
		return none, nil, err
	}
	if req.Body != "" {
		comment := Posting{Body: body}.Comment()
		if p := publish.Scan([]publish.Scanned{{Message: comment}}); len(p) > 0 {
			return none, nil, fmt.Errorf("the plan is not posted: it appears to hold %s", strings.TrimSuffix(p[0].What, " in the commit message"))
		}
	}

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, ref)
	if err != nil {
		return none, nil, err
	}
	if t.Kind != target.Issue {
		return none, nil, fmt.Errorf("%s is a pull request: develop takes an open issue", t.URL)
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return none, nil, err
	}
	public, err := local.Public(rctx, t.GitHub)
	if err != nil {
		return none, nil, err
	}
	return Posting{Target: t, Body: body, Public: public}, local, nil
}
