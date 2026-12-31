package develop

// What a run says of its progress, to a caller that asked (see
// DeliverOptions.Progress). Events are not recorded, and carry no error text,
// command output or model text.

import (
	"slices"
	"time"
)

// Event is one step of the progress of a run: StageStarted, StageEnded,
// Committed or Reviewed.
type Event interface{ progressEvent() }

// Stage is a long step of a round.
type Stage string

// The stages of a round.
const (
	StageCoder    Stage = "coder"
	StageFormat   Stage = "format"
	StageCheck    Stage = "check"
	StageReviewer Stage = "reviewer"
)

// StageStarted says that a model call or a command is about to be made.
type StageStarted struct {
	Round int // The first is 1.
	Stage Stage
	Model string   // Of a model call; empty if not known.
	Paid  bool     // Whether it is a call of the paid fallback.
	Argv  []string // Of a check or format command only.
}

// StageEnded says that what a StageStarted announced returned.
type StageEnded struct {
	Round   int
	Stage   Stage
	Argv    []string // As in StageStarted.
	Elapsed time.Duration
	Failed  bool // Whether the call or command failed.
}

// Committed says that the commit of a round was made and recorded.
type Committed struct {
	Round  int
	Commit string
}

// Reviewed says that a verdict was recorded.
type Reviewed struct {
	Round    int
	Verdict  string
	Findings int // All of them, blocking or not.
}

func (StageStarted) progressEvent() {}
func (StageEnded) progressEvent()   {}
func (Committed) progressEvent()    {}
func (Reviewed) progressEvent()     {}

// emit gives e to the caller's Progress, if there is one.
func (d *delivery) emit(e Event) {
	if d.opts.Progress != nil {
		d.opts.Progress(e)
	}
}

// modelOf is the model of a coder or reviewer, or empty if it does not say.
func modelOf(agent any) string {
	if m, ok := agent.(interface{ modelName() string }); ok {
		return m.modelName()
	}
	return ""
}

func (c *ClaudeCoder) modelName() string {
	if c.Model != "" {
		return c.Model
	}
	return defaultCoderModel
}

func (c CodexReviewer) modelName() string {
	if c.Model != "" {
		return c.Model
	}
	return defaultReviewerModel
}

// observed is opts, emitting the start and end of each command it runs as one of
// stage in round, which is 1-based.
func (d *delivery) observed(opts CheckOptions, round int, stage Stage) CheckOptions {
	var began time.Time
	opts.beforeEach = func(c Check) {
		d.emit(StageStarted{Round: round, Stage: stage, Argv: slices.Clone(c.Argv)})
		began = time.Now()
	}
	opts.ran = func(c Check, res CheckResult) {
		d.emit(StageEnded{Round: round, Stage: stage, Argv: slices.Clone(c.Argv), Elapsed: time.Since(began), Failed: res.Err != ""})
	}
	return opts
}
