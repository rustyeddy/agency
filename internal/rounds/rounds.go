// Package rounds is what the durable round workflow and the host that does its
// work tell each other. It does nothing itself.
package rounds

import (
	"context"

	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// Version names the round workflow. A run records it, and is resumed by the
// workflow of that version alone. Change it if the states, the saved data or the
// meaning of the events change.
const Version = "sdlc-round/1"

// The states of a run's rounds.
const (
	Idle       = "idle"       // Nothing is saved.
	Coding     = "coding"     // The coder is next, or at work.
	Committing = "committing" // What the coder left is to be committed.
	Validating = "validating" // The candidate is to be checked and reviewed.
	Approved   = "approved"   // The candidate passed and was approved.
	Blocked    = "blocked"    // The fix rounds are used up.
	Halted     = "halted"     // A step failed or did not run; a new session goes on.
)

// The kinds of step.
const (
	StepCode     = "code"
	StepCommit   = "commit"
	StepValidate = "validate"
)

// The statuses of a result.
const (
	Changed   = "changed"   // The coder changed something.
	Unchanged = "unchanged" // The coder changed nothing.
	Done      = "done"      // The validation came to a result.
	Failed    = "failed"    // The step ended with an error, which is recorded.
	NotRun    = "not_run"   // The step did not take effect.
)

// Pins is what the rounds of a run are bound to.
type Pins struct {
	RunID      string     `json:"run_id"`
	Repo       string     `json:"repo"`
	PlanDigest string     `json:"plan_digest"`
	Approver   string     `json:"approver"`
	Base       string     `json:"base"` // The exact commit.
	Checks     [][]string `json:"checks"`
	MaxFixes   int        `json:"max_fixes"`
}

// Session is the worktree and branch that the effects of a step are bound to.
type Session struct {
	Path   []byte `json:"path"` // Need not be UTF-8.
	Branch string `json:"branch"`
	Token  string `json:"token"` // What the ownership marker holds.
}

// CheckRun is what one check did.
type CheckRun struct {
	Argv       []string `json:"argv"`
	ExitCode   int      `json:"exit_code"`
	Commit     string   `json:"commit"`
	StdoutTail string   `json:"stdout_tail"`
	StderrTail string   `json:"stderr_tail"`
	Error      string   `json:"error"` // Empty means the check passed.
}

// Feedback is what a fix round is told: a failed check or blocking findings.
type Feedback struct {
	Check    *CheckRun               `json:"check,omitempty"`
	Findings []reviewverdict.Finding `json:"findings,omitempty"`
}

// Intent identifies a commit before it is made.
type Intent struct {
	Parent      string `json:"parent"`
	Tree        string `json:"tree"` // The staged one.
	Message     string `json:"message"`
	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
}

// Step is one action of the workflow, saved before it is dispatched.
type Step struct {
	Pins    Pins    `json:"pins"`
	Session Session `json:"session"`
	Round   int     `json:"round"`
	Parent  string  `json:"parent"` // Of the round's commit.
	// Calls is how many model calls were recorded when the step was scheduled,
	// and CheckRuns how many runs of the checks.
	Calls     int                     `json:"calls"`
	CheckRuns int                     `json:"check_runs,omitempty"`
	Feedback  *Feedback               `json:"feedback,omitempty"`
	Previous  []reviewverdict.Finding `json:"previous,omitempty"`
	Intent    *Intent                 `json:"intent,omitempty"`    // Of a commit.
	Commit    string                  `json:"candidate,omitempty"` // To be validated.
	// Rerun is set if the checks of Commit are run again, for a coder of the
	// next round that changed nothing.
	Rerun bool `json:"rerun,omitempty"`
}

// Coded is what came of a code step.
type Coded struct {
	Round  int     `json:"round"`
	Status string  `json:"status"` // Changed, Unchanged, Failed or NotRun.
	Intent *Intent `json:"intent,omitempty"`
	// Rerunnable says of Unchanged that nothing keeps the checks of the parent
	// from being run again.
	Rerunnable bool `json:"rerunnable,omitempty"`
	Calls      int  `json:"calls"`
}

// Committed is what came of a commit step.
type Committed struct {
	Round  int    `json:"round"`
	Commit string `json:"commit"`
	// Failed is set if Commit was made and something after it failed.
	Failed bool `json:"failed,omitempty"`
}

// Validated is what came of a validate step.
type Validated struct {
	Round   int                    `json:"round"`
	Status  string                 `json:"status"` // Done, Failed or NotRun.
	Commit  string                 `json:"candidate"`
	Checks  []CheckRun             `json:"checks,omitempty"`
	Verdict *reviewverdict.Verdict `json:"verdict,omitempty"`
	Calls   int                    `json:"calls"`
	// CheckRuns is how many runs of the checks are recorded.
	CheckRuns int `json:"check_runs,omitempty"`
}

// Position is where the rounds of a run stand.
type Position struct {
	Found  bool // Whether anything was saved.
	State  string
	Round  int
	Commit string // The candidate of Round, if it has one.
	// Uncertain is the step that was started and has no saved result, if there
	// is one, and Kind its kind.
	Uncertain *Step
	Kind      string
}

// Host does the work of the steps. An error of Code, Commit or Validate means
// that the outcome is unknown, and a Committed without a commit is taken as one.
// A Reconcile method writes nothing, the Git state of the worktree included, and
// a nil result of it means that what became of the step cannot be established.
type Host interface {
	Code(context.Context, Step) (Coded, error)
	ReconcileCode(context.Context, Step) (*Coded, error)

	Commit(context.Context, Step) (Committed, error)
	// ReconcileCommit returns the commit that the step made, or again if it made
	// none and may safely be done.
	ReconcileCommit(context.Context, Step) (made *Committed, again bool, err error)

	Validate(context.Context, Step) (Validated, error)
	ReconcileValidate(context.Context, Step) (*Validated, error)
}
