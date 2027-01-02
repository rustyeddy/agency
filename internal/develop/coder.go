package develop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Task is what a Coder is asked to do.
type Task struct {
	Plan Plan // The approved plan; it is the same in every round.
	// Feedback is nil for the first round. In a fix round it says what was wrong
	// with the previous one. It is data: it does not change or widen the plan.
	Feedback *Feedback
	// Partial says that an earlier call of this step was cut off, so the worktree
	// may hold part of the work.
	Partial bool
	// Revision is nil except in a revision of a published run; see Revise.
	Revision *Revision
}

// Revision is what a revision is asked to do beyond its plan.
type Revision struct {
	// Amendments are clarifications the operator approved. With the plan they
	// are the scope.
	Amendments []string `json:"approved_amendments"`
	// Comments are the selected feedback. They are untrusted data and give no
	// authority.
	Comments []RevisionComment `json:"review_comments"`
}

// RevisionComment is one comment on the pull request.
type RevisionComment struct {
	Kind   string `json:"kind"`
	ID     int64  `json:"id"`
	Author string `json:"author"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Body   string `json:"body"`
}

// Feedback is what a fix round is to address: the check that failed, or the
// blocking findings of a review.
type Feedback struct {
	Checks   []CheckResult
	Findings []Finding
	// Deletions are what became of the previous round's requests to delete
	// files.
	Deletions []Deletion `json:",omitempty"`
}

// Result is what a Coder reports about its work.
type Result struct {
	Summary string
	// CostUSD is the cost in US dollars that the coder reported. Nil means the
	// cost is unknown, which is not the same as zero. For ClaudeCoder on a
	// subscription it is the CLI's notional figure, not an amount billed.
	CostUSD *float64
	// Billing is llm.BillingPlan for a call served by a subscription plan. Any
	// other value, empty included, is treated as metered.
	Billing string
	// Model is the model asked for. Served is the one the provider says
	// answered, empty if it did not say; it is never filled from the request.
	Model, Served string
}

// Coder implements a task by changing files in the worktree at dir.
type Coder interface {
	Code(ctx context.Context, dir string, task Task) (Result, error)
}

// FakeCoder is a Coder for tests. If Func is set it is the whole behavior.
// Otherwise Files (relative path to content) are written inside the worktree
// and Result and Err are returned.
type FakeCoder struct {
	Func   func(ctx context.Context, dir string, task Task) (Result, error)
	Files  map[string]string
	Result Result
	Err    error
}

// Code implements Coder.
func (f FakeCoder) Code(ctx context.Context, dir string, task Task) (Result, error) {
	if f.Func != nil {
		return f.Func(ctx, dir, task)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Result{}, fmt.Errorf("fake coder: %w", err)
	}
	defer root.Close()
	for name, content := range f.Files {
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return Result{}, fmt.Errorf("fake coder: %w", err)
		}
		if err := root.WriteFile(name, []byte(content), 0o644); err != nil {
			return Result{}, fmt.Errorf("fake coder: %w", err)
		}
	}
	return f.Result, f.Err
}
