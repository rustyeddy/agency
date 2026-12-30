package develop

// The host of the durable round workflow. The workflow decides what is next;
// this does it, with the coder, Git, the checks and the reviewer, and records it
// in the delivery journal before it says that it was done. That record, with the
// commit that was intended, is what an unfinished step is reconciled with.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/rounds"
)

// RoundRunner drives the rounds of a run with the durable round workflow.
type RoundRunner interface {
	// Recover finishes what an earlier session left unfinished. The host has no
	// session, so nothing new is started. It creates nothing for a run that has
	// no saved rounds.
	Recover(ctx context.Context, repo, runID string, host rounds.Host) (rounds.Position, error)
	// Run has the rounds go on in the session s until they are approved, blocked
	// or halted.
	Run(ctx context.Context, p rounds.Pins, s rounds.Session, calls int, host rounds.Host) (rounds.Position, error)
}

// roundHost does the steps for d. d.tree is nil while recovering.
type roundHost struct {
	d *delivery
	// err is the first error of a step.
	err error
	// unchanged is that of a coder that changed nothing, which ends the session
	// unless the workflow runs the checks again.
	unchanged error
}

var _ rounds.Host = (*roundHost)(nil)

func (h *roundHost) keep(err error) error {
	if h.err == nil {
		h.err = err
	}
	return err
}

// current reports whether s is the session of this process.
func (h *roundHost) current(s rounds.Session) bool {
	d := h.d
	return d.tree != nil && d.sessions[len(d.sessions)-1].Token == s.Token
}

// Code has the coder work, formats what it did and stages it. It commits
// nothing.
func (h *roundHost) Code(ctx context.Context, s rounds.Step) (rounds.Coded, error) {
	d := h.d
	none := rounds.Coded{Round: s.Round, Status: rounds.NotRun, Calls: len(d.report.Calls)}
	// A step of another session was never dispatched by it.
	if !h.current(s.Session) {
		return none, nil
	}
	i := s.Round - 1
	switch n := len(d.report.Rounds); {
	case n == i:
		d.report.Rounds, d.stages = append(d.report.Rounds, Round{}), append(d.stages, stageOpen)
	case n != i+1 || d.stages[i] != stageOpen:
		return none, h.keep(fmt.Errorf("round %d of the run's record is not the workflow's", s.Round))
	}
	r := &d.report.Rounds[i]
	*r = Round{}
	tree, message, err := d.implement(ctx, i, s.Parent, feedbackOf(s.Feedback), r)
	res := rounds.Coded{Round: s.Round}
	switch {
	case d.log.broken != nil:
		return res, h.keep(errors.Join(err, d.log.broken))
	case errors.Is(err, errNoChange):
		h.unchanged = err
		// As in mayRerun.
		res.Status = rounds.Unchanged
		res.Rerunnable = i > 0 && r.Format == nil && d.tree.intact(ctx, s.Parent) == nil
	case err != nil:
		h.keep(err)
		res.Status = rounds.Failed
		if isFinal(err) {
			if serr := d.saveResult(err); d.log.broken != nil {
				return res, serr
			}
		}
	default:
		// The summary and format results are kept for a resumed run.
		if serr := d.save(stepNone); serr != nil {
			return res, h.keep(serr)
		}
		res.Status = rounds.Changed
		res.Intent = &rounds.Intent{Parent: s.Parent, Tree: tree, Message: message,
			AuthorName: d.tree.author.Name, AuthorEmail: d.tree.author.Email}
	}
	res.Calls = len(d.report.Calls)
	return res, nil
}

// ReconcileCode can tell only that no model call was made: the record of one is
// written before it is. What a call did, if it was made, cannot be known.
func (h *roundHost) ReconcileCode(_ context.Context, s rounds.Step) (*rounds.Coded, error) {
	if len(h.d.report.Calls) != s.Calls {
		return nil, nil
	}
	return &rounds.Coded{Round: s.Round, Status: rounds.NotRun, Calls: s.Calls}, nil
}

// owned is the worktree of s, if it still has the session's ownership marker.
func (h *roundHost) owned(s rounds.Session, in *rounds.Intent) (*tree, error) {
	path := string(s.Path)
	if marked, err := (Admission{Path: path, Token: s.Token}).marked(); err != nil || !marked {
		return nil, errors.Join(fmt.Errorf("worktree %s is not there or is not the run's", path), err)
	}
	dotGit, err := readDotGit(path)
	if err != nil {
		return nil, err
	}
	return &tree{wt: Worktree{Path: path, Branch: s.Branch, Base: in.Parent}, dotGit: dotGit,
		author: Identity{Name: in.AuthorName, Email: in.AuthorEmail}, base: h.d.plan.Base,
		start: map[string]startFile{}, touched: map[string]bool{}}, nil
}

// Commit makes the intended commit, if the worktree still holds exactly what it
// is made of.
func (h *roundHost) Commit(ctx context.Context, s rounds.Step) (rounds.Committed, error) {
	d, in, i := h.d, s.Intent, s.Round-1
	res := rounds.Committed{Round: s.Round}
	if in == nil || len(d.report.Rounds) != i+1 || d.stages[i] != stageOpen {
		return res, h.keep(fmt.Errorf("round %d of the run's record is not the workflow's", s.Round))
	}
	live := h.current(s.Session)
	t := d.tree
	var err error
	if !live {
		if t, err = h.owned(s.Session, in); err != nil {
			return res, h.keep(err)
		}
	}
	if err := t.onBranch(ctx, in.Parent); err != nil {
		return h.uncommitted(ctx, live, res, fmt.Errorf("commit: %w", err))
	}
	staged, err := t.writeTree(ctx)
	if err == nil && staged != in.Tree {
		err = final(errors.New("the worktree changed after it was staged"))
	}
	if err != nil {
		return h.uncommitted(ctx, live, res, fmt.Errorf("commit: %w", err))
	}
	sha, err := t.commitTree(ctx, in.Parent, in.Tree, in.Message)
	if sha == "" {
		return h.uncommitted(ctx, live, res, fmt.Errorf("commit: %w", err))
	}
	d.report.Rounds[i].Commit, d.stages[i], res.Commit = sha, stageCommitted, sha
	// While recovering there is no session to record it: the workflow holds the
	// commit, and the next session records it.
	if live {
		if serr := d.save(stepNone); serr != nil {
			return res, h.keep(errors.Join(serr, err))
		}
		if err == nil {
			err = t.intact(ctx, sha)
		}
	}
	if err != nil {
		err = h.keep(fmt.Errorf("commit: %w", err))
		res.Failed = true
		if live && isFinal(err) {
			if serr := d.saveResult(err); d.log.broken != nil {
				return res, serr
			}
		}
	}
	return res, nil
}

// uncommitted is Commit's answer where it made no commit because of err.
func (h *roundHost) uncommitted(ctx context.Context, live bool, res rounds.Committed, err error) (rounds.Committed, error) {
	h.keep(err)
	// A cancelled git may have moved the branch, and an earlier session's work
	// is not settled by a failure here.
	if !live || ctx.Err() != nil {
		return res, err
	}
	if isFinal(err) {
		if serr := h.d.saveResult(err); h.d.log.broken != nil {
			return res, serr
		}
	}
	return res, nil
}

// ReconcileCommit accepts only the intended commit: the one in the run's record,
// or the one at the branch whose only parent, tree, message and identity are the
// intended. A branch that only advanced proves nothing. No commit was made if
// the branch is at the parent and the worktree holds exactly the intended tree.
func (h *roundHost) ReconcileCommit(ctx context.Context, s rounds.Step) (*rounds.Committed, bool, error) {
	d, in, i := h.d, s.Intent, s.Round-1
	if in == nil || i < 0 || i >= len(d.report.Rounds) {
		return nil, false, nil
	}
	t, err := h.owned(s.Session, in)
	if err != nil {
		return nil, false, err
	}
	if r := d.report.Rounds[i]; d.stages[i] != stageOpen {
		ok, err := t.isIntended(ctx, r.Commit, in)
		if err != nil || !ok {
			return nil, false, err
		}
		return &rounds.Committed{Round: s.Round, Commit: r.Commit}, false, nil
	}
	at, err := git(ctx, t.wt.Path, "rev-parse", "--verify", "refs/heads/"+s.Session.Branch)
	if err != nil {
		return nil, false, err
	}
	if at != in.Parent {
		ok, err := t.isIntended(ctx, at, in)
		if err != nil || !ok {
			return nil, false, err
		}
		if err := t.onBranch(ctx, at); err != nil {
			return nil, false, err
		}
		return &rounds.Committed{Round: s.Round, Commit: at}, false, nil
	}
	if err := t.onBranch(ctx, in.Parent); err != nil {
		return nil, false, err
	}
	staged, err := t.git(ctx, nil, listLimit, "write-tree")
	if err != nil || strings.TrimSpace(staged) != in.Tree {
		return nil, false, err
	}
	out, err := t.git(ctx, nil, listLimit, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return nil, false, err
	}
	for _, line := range strings.Split(out, "\n") {
		// The second column is what differs from the index.
		if len(line) > 1 && line[1] != ' ' {
			return nil, false, nil
		}
	}
	return nil, true, nil
}

// isIntended reports whether the commit sha is the one that in describes.
func (t *tree) isIntended(ctx context.Context, sha string, in *rounds.Intent) (bool, error) {
	out, err := t.git(ctx, nil, listLimit, "cat-file", "commit", sha)
	if err != nil {
		return false, err
	}
	header, message, _ := strings.Cut(out, "\n\n")
	// git drops these from the ends of a name or address.
	const crud = " \t\n.,:;<>\"\\'"
	want := strings.Trim(in.AuthorName, crud) + " <" + strings.Trim(in.AuthorEmail, crud) + "> "
	var trees, parents, people []string
	for _, line := range strings.Split(header, "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			trees = append(trees, value)
		case "parent":
			parents = append(parents, value)
		case "author", "committer":
			people = append(people, value)
		}
	}
	return slices.Equal(trees, []string{in.Tree}) && slices.Equal(parents, []string{in.Parent}) &&
		strings.TrimRight(message, "\n") == strings.TrimRight(in.Message, "\n") &&
		len(people) == 2 && strings.HasPrefix(people[0], want) && strings.HasPrefix(people[1], want), nil
}

// Validate checks and reviews the candidate, as a round of the legacy loop is.
func (h *roundHost) Validate(ctx context.Context, s rounds.Step) (rounds.Validated, error) {
	d, i := h.d, s.Round-1
	res := rounds.Validated{Round: s.Round, Status: rounds.NotRun, Commit: s.Commit, Calls: len(d.report.Calls)}
	if !h.current(s.Session) {
		return res, nil
	}
	// The round whose coder changed nothing is dropped, once.
	if s.Rerun && len(d.report.Rounds) == i+2 && d.stages[i+1] == stageOpen {
		d.rerun(i + 1)
	}
	if len(d.report.Rounds) != i+1 || d.report.Rounds[i].Commit != s.Commit {
		return res, h.keep(fmt.Errorf("round %d of the run's record is not the workflow's", s.Round))
	}
	r := &d.report.Rounds[i]
	// A recorded failure or blocking review stands.
	if recorded := h.recorded(s); recorded != nil {
		return *recorded, nil
	}
	// Results of an earlier session do not count.
	r.Checks, r.Verdict = nil, nil
	_, err := d.validateRound(ctx, i, s.Commit, s.Previous, r)
	switch {
	case d.log.broken != nil:
		return res, h.keep(errors.Join(err, d.log.broken))
	case err != nil:
		h.keep(err)
		res.Status, res.Calls = rounds.Failed, len(d.report.Calls)
		return res, nil
	}
	return h.result(s, r), nil
}

// result is the validation of the candidate of s as r has it.
func (h *roundHost) result(s rounds.Step, r *Round) rounds.Validated {
	res := rounds.Validated{Round: s.Round, Status: rounds.Done, Commit: r.Commit, Verdict: r.Verdict, Calls: len(h.d.report.Calls)}
	for _, c := range r.Checks {
		res.Checks = append(res.Checks, rounds.CheckRun{Argv: c.Argv, ExitCode: c.ExitCode, Commit: c.Commit,
			StdoutTail: c.StdoutTail, StderrTail: c.StderrTail, Error: c.Err})
	}
	return res
}

// recorded is the failed check or blocking review that the run's record has of
// the candidate of s, or nil.
func (h *roundHost) recorded(s rounds.Step) *rounds.Validated {
	d, i := h.d, s.Round-1
	if i < 0 || i >= len(d.report.Rounds) || d.stages[i] != stageCheckFailed && d.stages[i] != stageBlocked {
		return nil
	}
	r := &d.report.Rounds[i]
	// Before the rerun is recorded, what is there is of the first run.
	if r.Commit != s.Commit || s.Rerun && r.Rerun == nil {
		return nil
	}
	res := h.result(s, r)
	return &res
}

// ReconcileValidate takes a recorded failure. Otherwise nothing came of the
// step that counts: checks and a review change nothing of the candidate, and an
// approval must be of this session. So it is done again, as a new validation,
// and the calls of the lost one stay counted.
func (h *roundHost) ReconcileValidate(_ context.Context, s rounds.Step) (*rounds.Validated, error) {
	if recorded := h.recorded(s); recorded != nil {
		return recorded, nil
	}
	return &rounds.Validated{Round: s.Round, Status: rounds.NotRun, Commit: s.Commit, Calls: len(h.d.report.Calls)}, nil
}

func feedbackOf(f *rounds.Feedback) *Feedback {
	switch {
	case f == nil:
		return nil
	case f.Check != nil:
		c := f.Check
		return &Feedback{Checks: []CheckResult{{Argv: c.Argv, ExitCode: c.ExitCode, Commit: c.Commit,
			StdoutTail: c.StdoutTail, StderrTail: c.StderrTail, Err: c.Error}}}
	}
	return &Feedback{Findings: f.Findings}
}

// uncertain says which step err could not settle.
func uncertain(pos rounds.Position, err error) error {
	if !errors.Is(err, durable.ErrAmbiguousOutcome) || pos.Uncertain == nil {
		return err
	}
	s := pos.Uncertain
	what := "the commit of round %d is uncertain: the branch and worktree do not prove what became of it"
	if pos.Kind == rounds.StepCode {
		what = "the coding of round %d is uncertain: a model call was started and no result of it was saved, so it is not made again"
	}
	return fmt.Errorf(what+"; worktree %s on branch %s is left as it is; look at it, and abandon the run to give it up: %w",
		s.Round, s.Session.Path, s.Session.Branch, err)
}

// recoverRounds settles what an earlier session of the run left unfinished and
// takes up a commit that it is proven to have made. It runs before the new
// session's worktree is chosen.
func (d *delivery) recoverRounds(ctx context.Context, runID string) error {
	h := &roundHost{d: d}
	pos, err := d.opts.Rounds.Recover(ctx, d.plan.Repo, runID, h)
	if h.err != nil {
		return h.err
	}
	if err != nil {
		return uncertain(pos, err)
	}
	if !pos.Found {
		if len(d.report.Calls) > 0 {
			return errors.New("the run's saved rounds are missing")
		}
		return nil
	}
	if i := pos.Round - 1; pos.Commit != "" && i >= 0 && i < len(d.report.Rounds) && d.stages[i] == stageOpen {
		d.report.Rounds[i].Commit, d.stages[i] = pos.Commit, stageCommitted
	}
	return nil
}

// durableRounds is rounds, driven by the round workflow.
func (d *delivery) durableRounds(ctx context.Context) error {
	h := &roundHost{d: d}
	s := d.sessions[len(d.sessions)-1]
	p := rounds.Pins{RunID: d.log.id, Repo: d.plan.Repo, PlanDigest: d.report.PlanDigest,
		Approver: d.approval.Approver, Base: d.plan.Base, MaxFixes: maxFixRounds}
	for _, c := range d.opts.Checks {
		p.Checks = append(p.Checks, c.Argv)
	}
	pos, err := d.opts.Rounds.Run(ctx, p, rounds.Session{Path: []byte(d.tree.wt.Path), Branch: d.tree.wt.Branch, Token: s.Token},
		len(d.report.Calls), h)
	// Not the runner's, which would not say how the run is to end.
	if h.err != nil {
		return h.err
	}
	if err != nil {
		return uncertain(pos, err)
	}
	n := len(d.report.Rounds)
	switch pos.State {
	case rounds.Approved:
		if n == 0 || d.stages[n-1] != stageCommitted || d.report.Rounds[n-1].Commit != pos.Commit {
			break
		}
		r := &d.report.Rounds[n-1]
		if !d.passed(pos.Commit, r) || r.Verdict == nil || r.Verdict.Verdict != VerdictApprove ||
			r.Verdict.Commit != pos.Commit || len(blocking(r.Verdict.Findings)) > 0 {
			break
		}
		beforeApproval()
		if err := ctx.Err(); err != nil {
			return err
		}
		d.report.Commit = pos.Commit
		return nil
	case rounds.Blocked:
		if n > 0 && (d.stages[n-1] == stageCheckFailed || d.stages[n-1] == stageBlocked) {
			return fmt.Errorf("%w after %d fix rounds: %s", errBlocked, maxFixRounds, d.remains(n-1))
		}
	}
	if h.unchanged != nil {
		return h.unchanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("the rounds are left %s, which the run's record does not bear out", pos.State)
}
