// Package develop implements an approved plan in a separate git worktree.
//
// A Plan is pinned to a base commit and identified by its Digest; an Approval
// names that digest, so any change to the plan needs a new approval. Start
// verifies the approval, adds a worktree on a new branch and hands it to a
// Coder, such as ClaudeCoder. RunChecks runs commands against a worktree and
// records what they did; Start does not call it, and commits and reviews
// nothing.
//
// Deliver is the whole loop from an approved plan to a reviewed commit: coder,
// commit, checks and a Reviewer, such as CodexReviewer, with at most two fix
// rounds and limits on time, model calls and metered cost. A role whose plan is
// out can be served by a PaidCoder or PaidReviewer, only if one is given. The
// commits it makes
// on the new branch are the only ones this package makes. Nothing here pushes or
// merges, and a failed delivery removes no worktree or branch: it reports what
// was left in place, or may have been, for the operator to check and decide
// about. A delivery deletes only files of its own run that its coder asks to have
// deleted; see Deletion.
//
// Only Cleanup removes worktrees and branches: PlanCleanup lists those a run has
// left after its pull request was merged, and Cleanup.Remove removes them. It
// can fail after it removed some of them; its error says which.
//
// Deliver records its progress in a journal. Resume goes on with a run that was
// interrupted, hit a limit, stopped on an error that may be temporary or lost
// its process, in a new worktree; Abandon
// marks such a run as given up; Load reads one. A run's limits cover all its
// sessions together: calls, cost and running time carry over, and time while
// it is stopped does not count, nor, after a crash, the time since the last
// record.
//
// Start checks that the origin of the checkout, and then of the new worktree,
// names Plan.Repo. Start itself does not confine a Coder to the worktree: that
// is up to the Coder. ClaudeCoder and RunChecks use rootless Podman containers
// unless host execution is asked for; see them for what that does and does not
// isolate.
package develop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Plan is the work to be approved and then implemented.
type Plan struct {
	Repo  string `json:"repo"` // OWNER/NAME.
	Issue int    `json:"issue"`
	Base  string `json:"base"` // Full 40-hex commit SHA, lowercase.
	Body  string `json:"body"` // The plan text.
}

// Digest is the lowercase hex SHA-256 of the plan's four fields, each written
// as its byte length, a colon and its bytes, after a version tag. The lengths
// keep one field's end from being read as the next one's start.
func (p Plan) Digest() string {
	h := sha256.New()
	for _, f := range []string{"agency/develop/plan/v1", p.Repo, strconv.Itoa(p.Issue), p.Base, p.Body} {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

var (
	repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	fullSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (p Plan) validate() error {
	switch {
	case !repoName.MatchString(p.Repo):
		return fmt.Errorf("plan repository %q is not OWNER/NAME", p.Repo)
	case p.Issue <= 0:
		return fmt.Errorf("plan issue %d is not a positive number", p.Issue)
	case !fullSHA.MatchString(p.Base):
		return fmt.Errorf("plan base %q is not a full 40-hex commit SHA", p.Base)
	case strings.TrimSpace(p.Body) == "":
		return errors.New("plan body is empty")
	}
	return nil
}

// Approval records who approved which plan.
type Approval struct {
	PlanDigest string
	Approver   string
	ApprovedAt time.Time // Recorded only; approvals do not expire here.
}

// Verify fails unless a names an approver and approves exactly plan.
func Verify(plan Plan, a Approval) error {
	if strings.TrimSpace(a.Approver) == "" {
		return errors.New("approval has no approver")
	}
	if d := plan.Digest(); a.PlanDigest != d {
		return fmt.Errorf("approval is for plan digest %q, but the plan's digest is %s: a changed plan needs a new approval", a.PlanDigest, d)
	}
	return nil
}
