package develop

// The journal record of one delivery: what is stored, how it is written and how
// it is read back. See docs/journal.md.

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/rounds"
	"github.com/rustyeddy/agency/internal/strictjson"
)

const (
	recordKind   = "delivery"
	stateVersion = 1
)

// The steps a record can be written before.
const (
	stepNone     = ""
	stepWorktree = "worktree"
	stepCoder    = "coder"
	stepChecks   = "checks"
	stepReview   = "review"
)

// How far a round got.
const (
	stageOpen        = ""             // Not committed: the round is done again.
	stageCommitted   = "committed"    // No result yet: checks and review are done again.
	stageCheckFailed = "check_failed" // Its last check failed.
	stageBlocked     = "blocked"      // Its review has blocking findings.
)

// runState is the payload of a record: the whole state of a run.
type runState struct {
	Version      int                `json:"version"`
	Writer       string             `json:"writer"` // Token of whoever wrote this revision.
	Plan         storedPlan         `json:"plan"`
	Approval     storedApproval     `json:"approval"`
	Checks       []storedCheck      `json:"checks"`
	Format       []storedCheck      `json:"format,omitempty"`
	CheckOptions storedCheckOptions `json:"check_options"`
	Author       storedIdentity     `json:"author"`
	Limits       storedLimits       `json:"limits"`
	Sessions     []storedSession    `json:"sessions"`
	Rounds       []storedRound      `json:"rounds"`
	Calls        []storedCall       `json:"calls"`
	Step         string             `json:"step"`
	ActiveNS     time.Duration      `json:"active_ns"`
	Outcome      Outcome            `json:"outcome"`
	Reason       string             `json:"reason"`

	// RoundWorkflow is the version of the round workflow that drives the run.
	// Runs recorded before it have none; they are read, and are not resumed.
	RoundWorkflow string `json:"round_workflow,omitempty"`
	// Moving is, for a run with it, the commit that the branch was about to be
	// moved to, until the round records it.
	Moving string `json:"moving,omitempty"`
	// CheckStarts counts, for a run with it, how often the checks were started.
	CheckStarts int `json:"check_starts,omitempty"`
	// Override is set if the outcome approved is an operator's, not the review's.
	Override *Override `json:"override,omitempty"`
}

// The stored types below have the fields of the types they are named for, so
// that one converts to the other and a new field does not go unstored.

type storedPlan struct {
	Repo  string `json:"repo"`
	Issue int    `json:"issue"`
	Base  string `json:"base"`
	Body  string `json:"body"`
}

type storedApproval struct {
	PlanDigest string    `json:"plan_digest"`
	Approver   string    `json:"approver"`
	ApprovedAt time.Time `json:"approved_at"`
}

type storedCheck struct {
	Argv    []string      `json:"argv"`
	Timeout time.Duration `json:"timeout_ns"`
}

// storedCheckOptions is CheckOptions without its unexported hook.
type storedCheckOptions struct {
	Image      string        `json:"image"`
	Timeout    time.Duration `json:"timeout_ns"`
	Host       bool          `json:"host"`
	PodmanPath string        `json:"podman_path"`
	GoCache    string        `json:"go_cache"`
}

type storedIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type storedLimits struct {
	MaxCalls int           `json:"max_calls"`
	MaxUSD   float64       `json:"max_usd"`
	Timeout  time.Duration `json:"timeout_ns"`

	// MaxRounds is left out if it is DefaultMaxRounds.
	MaxRounds int `json:"max_rounds,omitempty"`
}

// rounds is the limit of rounds that l has.
func (l storedLimits) rounds() int {
	if l.MaxRounds == 0 {
		return DefaultMaxRounds
	}
	return l.MaxRounds
}

type storedSession struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Start  string `json:"start"`
	Token  string `json:"token"`
}

type storedRound struct {
	Stage     string         `json:"stage"`
	Summary   string         `json:"summary"`
	Deletions []Deletion     `json:"deletions,omitempty"`
	Format    []storedResult `json:"format,omitempty"`
	Commit    string         `json:"commit"`
	Checks    []storedResult `json:"checks"`
	Verdict   *Verdict       `json:"verdict"`
	Rerun     *storedRerun   `json:"rerun,omitempty"`
}

type storedRerun struct {
	Checks []storedResult `json:"checks"`
	Reason string         `json:"reason"`
}

type storedResult struct {
	Argv       []string `json:"argv"`
	ExitCode   int      `json:"exit_code"`
	Commit     string   `json:"commit"`
	StdoutTail string   `json:"stdout_tail"`
	StderrTail string   `json:"stderr_tail"`
	Err        string   `json:"error"`
}

type storedCall struct {
	Role    string   `json:"role"`
	Billing string   `json:"billing"`
	CostUSD *float64 `json:"cost_usd"`
	Model   string   `json:"model,omitempty"`
	Served  string   `json:"served,omitempty"`
}

// runLog appends the revisions of one run. After an append failed it writes
// nothing more: another process may have taken the run over.
type runLog struct {
	journal  journal.Journal
	kind     string // Of the records; empty means recordKind.
	id       string
	writer   string
	created  time.Time
	revision int    // The last one stored, as far as this process knows.
	last     string // Its revision ID.
	broken   error
}

func (l *runLog) append(s runState) error {
	if l.broken != nil {
		return l.broken
	}
	s.Version, s.Writer = stateVersion, l.writer
	payload, err := json.Marshal(s)
	if err == nil {
		// The writer is part of the revision ID, so that a writer that died
		// while claiming an ID does not block the revision for the next one.
		// What keeps two writers apart is that (kind, id, revision) is stored
		// once.
		id := l.id + "@" + strconv.Itoa(l.revision+1) + "." + l.writer
		kind := l.kind
		if kind == "" {
			kind = recordKind
		}
		err = l.journal.Append(journal.Record{ID: l.id, Kind: kind, Revision: l.revision + 1,
			RevisionID: id, SchemaVersion: journal.SchemaVersion, CreatedAt: l.created,
			SupersedesRevisionID: l.last, Payload: payload})
		if err == nil {
			l.revision, l.last = l.revision+1, id
			return nil
		}
	}
	l.broken = fmt.Errorf("record run %s: %w", l.id, err)
	return l.broken
}

// random returns n random bytes in hex.
func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // It never fails.
	return hex.EncodeToString(b)
}

// loadState reads and validates the latest revision of a run.
func loadState(j journal.Journal, runID string) (runState, journal.Record, error) {
	var s runState
	if j == nil {
		return s, journal.Record{}, errors.New("a journal is required")
	}
	rec, err := j.Latest(recordKind, runID)
	if err != nil {
		return s, rec, fmt.Errorf("read run %s: %w", runID, err)
	}
	if rec.ID != runID || rec.Kind != recordKind || rec.SchemaVersion != journal.SchemaVersion {
		return s, rec, fmt.Errorf("read run %s: the journal returned another or an unsupported record", runID)
	}
	if err := decodeState(rec.Payload, &s); err != nil {
		return s, rec, fmt.Errorf("read run %s: revision %d is unusable: %w", runID, rec.Revision, err)
	}
	return s, rec, nil
}

func decodeState(payload []byte, s *runState) error {
	if err := decodeStored(payload, s); err != nil {
		return err
	}
	return s.validate()
}

// decodeStored reads a payload without looking at whether it makes sense.
func decodeStored(payload []byte, s *runState) error {
	if err := strictjson.CheckObject(payload); err != nil {
		return err
	}
	var v struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(payload, &v); err != nil || v.Version != stateVersion {
		return fmt.Errorf("payload version %d is not supported (this build supports %d)", v.Version, stateVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(s); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// validate fails unless s is a state that this package could have written. It
// does not look at the repository.
func (s *runState) validate() error {
	plan := Plan(s.Plan)
	if err := plan.validate(); err != nil {
		return err
	}
	if err := Verify(plan, Approval(s.Approval)); err != nil {
		return err
	}
	switch l := s.Limits; {
	case len(s.Checks) == 0:
		return errors.New("no checks")
	case !s.CheckOptions.Host && s.CheckOptions.Image == "":
		return errors.New("neither a check image nor host execution")
	case l.MaxCalls <= 0 || l.Timeout <= 0 || l.MaxUSD < 0 || s.ActiveNS < 0 || l.MaxRounds < 0 || l.MaxRounds > MaxRoundsLimit:
		return errors.New("a limit or the running time is out of range")
	case len(s.Sessions) == 0:
		return errors.New("no session")
	case len(s.Rounds) > s.Limits.rounds():
		return errors.New("too many rounds")
	case len(s.Calls) > l.MaxCalls:
		return errors.New("more calls than the limit")
	}
	switch s.Step {
	case stepNone, stepWorktree, stepCoder, stepChecks, stepReview:
	default:
		return fmt.Errorf("unknown step %q", s.Step)
	}
	if s.RoundWorkflow != "" && s.RoundWorkflow != rounds.Version {
		return fmt.Errorf("round workflow %q is not supported (this build supports %s)", s.RoundWorkflow, rounds.Version)
	}
	if s.Moving != "" && !fullSHA.MatchString(s.Moving) || s.CheckStarts < 0 {
		return errors.New("the commit being made or the count of check runs is unusable")
	}
	switch s.Outcome {
	case "", OutcomeApproved, OutcomeBlocked, OutcomeLimit, OutcomeInterrupted, OutcomeStopped, OutcomeFailed, OutcomeAbandoned:
	default:
		return fmt.Errorf("unknown outcome %q", s.Outcome)
	}
	commits := []string{plan.Base}
	for i, r := range s.Rounds {
		switch r.Stage {
		case stageOpen, stageCommitted:
			if i != len(s.Rounds)-1 {
				return fmt.Errorf("round %d has no result but is not the last", i+1)
			}
		case stageCheckFailed:
			if len(r.Checks) == 0 || r.Checks[len(r.Checks)-1].Err == "" {
				return fmt.Errorf("round %d has no failed check", i+1)
			}
		case stageBlocked:
			if r.Verdict == nil || !slices.ContainsFunc(r.Verdict.Findings, func(f Finding) bool { return f.Blocking }) {
				return fmt.Errorf("round %d has no blocking finding", i+1)
			}
		default:
			return fmt.Errorf("round %d has unknown stage %q", i+1, r.Stage)
		}
		if r.Stage != stageOpen {
			if !fullSHA.MatchString(r.Commit) {
				return fmt.Errorf("round %d has no full commit SHA", i+1)
			}
			commits = append(commits, r.Commit)
		}
	}
	for i, ses := range s.Sessions {
		if !filepath.IsAbs(ses.Path) || ses.Branch != sessionBranch(plan, i+1) || !slices.Contains(commits, ses.Start) || ses.Token == "" {
			return fmt.Errorf("session %d is not one of this run", i+1)
		}
	}
	calls := map[string]int{}
	for i, c := range s.Calls {
		if (c.Role != "coder" && c.Role != "reviewer") || c.CostUSD != nil && (*c.CostUSD < 0 || math.IsNaN(*c.CostUSD)) {
			return fmt.Errorf("call %d is unusable", i+1)
		}
		if c.Model != recordedName(c.Model) || c.Served != recordedName(c.Served) {
			return fmt.Errorf("call %d has an unusable model name", i+1)
		}
		calls[c.Role]++
	}
	committed, verdicts, reruns := 0, 0, 0
	for i, r := range s.Rounds {
		if r.Rerun != nil {
			reruns++
			if err := s.validateRerun(r); err != nil {
				return fmt.Errorf("round %d: %w", i+1, err)
			}
		}
		if r.Commit != "" {
			committed++
		}
		if r.Verdict != nil {
			verdicts++
		}
		// Every round before this one is committed, so commits[i] is what it
		// started from.
		if err := s.validateFormat(r, commits[i]); err != nil {
			return fmt.Errorf("round %d: %w", i+1, err)
		}
		if err := s.validateResults(r); err != nil {
			return fmt.Errorf("round %d: %w", i+1, err)
		}
	}
	if reruns > 1 {
		return errors.New("checks run again in more than one round")
	}
	// Before a rerun, the coder was called and changed nothing.
	if calls["coder"] < committed+reruns || calls["reviewer"] < verdicts {
		return errors.New("fewer calls than the rounds took")
	}
	if role := map[string]string{stepCoder: "coder", stepReview: "reviewer"}[s.Step]; role != "" {
		if n := len(s.Calls); n == 0 || s.Calls[n-1] != (storedCall{Role: role}) {
			return fmt.Errorf("step %q without its call", s.Step)
		}
	}
	if s.Outcome != "" && s.Step != stepNone {
		return errors.New("an outcome with a pending step")
	}
	if s.Override != nil {
		return s.validateOverride()
	}
	if s.Outcome == OutcomeApproved {
		n := len(s.Rounds)
		if n == 0 || s.Rounds[n-1].Stage != stageCommitted || s.Rounds[n-1].Verdict == nil ||
			s.Rounds[n-1].Verdict.Verdict != VerdictApprove || blocking(s.Rounds[n-1].Verdict.Findings) != nil {
			return errors.New("approved without an approving review")
		}
		if !s.passed(s.Rounds[n-1]) {
			return errors.New("approved without every check passing")
		}
	}
	return nil
}

// validateFormat fails unless the format results of r could be those of a round
// that started from the commit start.
func (s *runState) validateFormat(r storedRound, start string) error {
	if len(r.Format) > len(s.Format) {
		return errors.New("more format results than commands")
	}
	for i, f := range r.Format {
		switch {
		case f.Commit != start:
			return errors.New("a format result is of another commit")
		case !slices.Equal(f.Argv, s.Format[i].Argv):
			return errors.New("a format result is not of the recorded command")
		case (f.ExitCode != 0 || f.Err != "") && i != len(r.Format)-1:
			return errors.New("format commands went on after a failed one")
		}
	}
	return nil
}

// validateRerun fails unless the Rerun of r, which it must have, could be that
// of a round.
func (s *runState) validateRerun(r storedRound) error {
	if r.Stage == stageOpen {
		return errors.New("a rerun of a round that is not committed")
	}
	first := r.Rerun.Checks
	if len(first) == 0 || first[len(first)-1].Err == "" {
		return errors.New("a rerun without a failed check")
	}
	if err := s.validateResults(storedRound{Stage: stageCommitted, Commit: r.Commit, Checks: first}); err != nil {
		return fmt.Errorf("rerun: %w", err)
	}
	return nil
}

// validateResults fails unless the check results and verdict of r could be
// those of its commit.
func (s *runState) validateResults(r storedRound) error {
	if len(r.Checks) > len(s.Checks) {
		return errors.New("more results than checks")
	}
	for i, c := range r.Checks {
		switch {
		case c.Commit != r.Commit:
			return errors.New("a check result is of another commit")
		case !slices.Equal(c.Argv, s.Checks[i].Argv):
			return errors.New("a result is not of the recorded check")
		case c.Err != "" && i != len(r.Checks)-1:
			return errors.New("checks went on after a failed one")
		}
	}
	switch {
	case r.Verdict != nil && r.Verdict.Commit != r.Commit:
		return errors.New("the verdict is of another commit")
	case r.Stage == stageCheckFailed && r.Verdict != nil:
		return errors.New("a verdict after a failed check")
	case r.Stage == stageBlocked && !s.passed(r):
		return errors.New("reviewed without every check passing")
	}
	return nil
}

// passed reports whether every check ran and passed, in a round whose results
// are valid.
func (s *runState) passed(r storedRound) bool {
	return len(r.Checks) == len(s.Checks) && !slices.ContainsFunc(r.Checks, func(c storedResult) bool { return c.Err != "" })
}

// sessionBranch is the branch of the n-th session of a run of plan.
func sessionBranch(p Plan, n int) string {
	if n == 1 {
		return p.Branch()
	}
	return p.Branch() + "-r" + strconv.Itoa(n)
}

// state is what d would record now, apart from the step.
func (d *delivery) state(step string) runState {
	o := d.opts
	s := runState{
		Plan: storedPlan(d.plan), Approval: storedApproval(d.approval),
		CheckOptions: storedCheckOptions{Image: o.CheckOptions.Image, Timeout: o.CheckOptions.Timeout,
			Host: o.CheckOptions.Host, PodmanPath: o.CheckOptions.PodmanPath, GoCache: o.CheckOptions.GoCache},
		Author:   storedIdentity(o.Author),
		Limits:   storedLimits{MaxCalls: o.MaxCalls, MaxUSD: o.MaxUSD, Timeout: o.Timeout},
		Sessions: d.sessions,
		Step:     step,
		ActiveNS: d.prior + time.Since(d.began),
		Outcome:  d.report.Outcome, Reason: d.report.Reason,

		RoundWorkflow: d.roundWorkflow,
		Moving:        d.moving,
		CheckStarts:   d.checkStarts,
	}
	if o.MaxRounds != DefaultMaxRounds {
		s.Limits.MaxRounds = o.MaxRounds
	}
	for _, c := range o.Checks {
		s.Checks = append(s.Checks, storedCheck(c))
	}
	for _, c := range o.Format {
		s.Format = append(s.Format, storedCheck(c))
	}
	for i, r := range d.report.Rounds {
		sr := storedRound{Stage: d.stages[i], Summary: r.Summary, Deletions: r.Deletions, Commit: r.Commit, Verdict: r.Verdict}
		for _, f := range r.Format {
			sr.Format = append(sr.Format, storedResult(f))
		}
		for _, c := range r.Checks {
			sr.Checks = append(sr.Checks, storedResult(c))
		}
		if r.Rerun != nil {
			sr.Rerun = &storedRerun{Reason: r.Rerun.Reason}
			for _, c := range r.Rerun.Checks {
				sr.Rerun.Checks = append(sr.Rerun.Checks, storedResult(c))
			}
		}
		s.Rounds = append(s.Rounds, sr)
	}
	for _, c := range d.report.Calls {
		s.Calls = append(s.Calls, storedCall(c))
	}
	return s
}

// save appends the present state, before or after the step named.
func (d *delivery) save(step string) error { return d.log.append(d.state(step)) }

// restore is the delivery that s recorded, without coder, reviewer or journal.
func (s runState) restore() *delivery {
	o := s.CheckOptions
	d := &delivery{
		plan: Plan(s.Plan), approval: Approval(s.Approval), sessions: s.Sessions, prior: s.ActiveNS,
		opts: DeliverOptions{
			CheckOptions: CheckOptions{Image: o.Image, Timeout: o.Timeout, Host: o.Host, PodmanPath: o.PodmanPath, GoCache: o.GoCache},
			Author:       Identity(s.Author),
			Timeout:      s.Limits.Timeout, MaxCalls: s.Limits.MaxCalls, MaxUSD: s.Limits.MaxUSD,
			MaxRounds: s.Limits.rounds(),
		},
	}
	d.report.PlanDigest = d.plan.Digest()
	d.roundWorkflow, d.moving, d.checkStarts = s.RoundWorkflow, s.Moving, s.CheckStarts
	for _, c := range s.Checks {
		d.opts.Checks = append(d.opts.Checks, Check(c))
	}
	for _, c := range s.Format {
		d.opts.Format = append(d.opts.Format, Check(c))
	}
	for _, r := range s.Rounds {
		round := Round{Summary: r.Summary, Deletions: r.Deletions, Commit: r.Commit, Verdict: r.Verdict}
		for _, f := range r.Format {
			round.Format = append(round.Format, CheckResult(f))
		}
		for _, c := range r.Checks {
			round.Checks = append(round.Checks, CheckResult(c))
		}
		if r.Rerun != nil {
			round.Rerun = &Rerun{Reason: r.Rerun.Reason}
			for _, c := range r.Rerun.Checks {
				round.Rerun.Checks = append(round.Rerun.Checks, CheckResult(c))
			}
		}
		d.report.Rounds = append(d.report.Rounds, round)
		d.stages = append(d.stages, r.Stage)
	}
	for _, c := range s.Calls {
		d.tally.Start(accounted(Call(c)))
		d.report.Calls = append(d.report.Calls, Call(c))
	}
	return d
}
