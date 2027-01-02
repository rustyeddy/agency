package develop

// The host of the durable round workflow. The workflow decides what is next;
// this does it, with the coder, Git, the checks and the reviewer, and records it
// in the delivery journal before it says that it was done. That record, with the
// commit that was intended, is what an unfinished step is reconciled with.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/rounds"
)

// RoundRunner drives the rounds of a run with the durable round workflow.
type RoundRunner interface {
	// Recover finishes what an earlier session left unfinished, if what is saved
	// is pinned to p. The host has no session, so nothing new is started. It
	// creates nothing for a run that has no saved rounds.
	Recover(ctx context.Context, p rounds.Pins, host rounds.Host) (rounds.Position, error)
	// Run has the rounds go on in the session s until they are approved, blocked
	// or halted. calls and checks are how many model calls and runs of the checks
	// are recorded so far.
	Run(ctx context.Context, p rounds.Pins, s rounds.Session, calls, checks int, host rounds.Host) (rounds.Position, error)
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
	d.moving = ""
	tree, message, err := d.implement(ctx, i, s.Parent, feedbackOf(s.Feedback), r)
	res := rounds.Coded{Round: s.Round}
	switch {
	case d.log.broken != nil:
		return res, h.keep(errors.Join(err, d.log.broken))
	case errors.Is(err, errNoChange):
		h.unchanged = err
		res.Status = rounds.Unchanged
		// Format commands run only on what a coder changed, so results of theirs
		// mean that it did, though they undid it. The index can also hide a change,
		// such as of line endings.
		res.Rerunnable = i > 0 && r.Format == nil && d.tree.intact(ctx, s.Parent) == nil
		// Recorded before the step counts as done, as after a change.
		if len(r.Deletions) > 0 {
			if serr := d.save(stepNone); serr != nil {
				return res, h.keep(serr)
			}
		}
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

// owned is the worktree of s, if it is that of a session the run recorded, still
// has the session's ownership marker and is a worktree, on its branch, of the
// repository that was verified. It only reads.
func (h *roundHost) owned(ctx context.Context, s rounds.Session, in *rounds.Intent) (*tree, error) {
	d, path := h.d, string(s.Path)
	if !slices.ContainsFunc(d.sessions, func(x storedSession) bool {
		return x.Token == s.Token && x.Path == path && x.Branch == s.Branch
	}) {
		return nil, fmt.Errorf("worktree %s on branch %s is not of a session that the run recorded", path, s.Branch)
	}
	if marked, err := (Admission{Path: path, Token: s.Token}).marked(); err != nil || !marked {
		return nil, errors.Join(fmt.Errorf("worktree %s is not there or is not the run's", path), err)
	}
	real, err := realParent(path)
	if err != nil {
		return nil, err
	}
	list, err := listWorktrees(ctx, d.root)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(list, func(w linked) bool { return w.path == real && w.branch == "refs/heads/"+s.Branch }) {
		return nil, fmt.Errorf("%s is not a worktree of %s on branch %s", path, d.root, s.Branch)
	}
	ours, err := commonDir(ctx, d.root)
	if err != nil {
		return nil, err
	}
	theirs, err := commonDir(ctx, path)
	if err != nil {
		return nil, err
	}
	if ours != theirs {
		return nil, fmt.Errorf("worktree %s is of another repository, %s", path, theirs)
	}
	dotGit, err := readDotGit(path)
	if err != nil {
		return nil, err
	}
	return &tree{wt: Worktree{Path: path, Branch: s.Branch, Base: in.Parent}, dotGit: dotGit,
		author: Identity{Name: in.AuthorName, Email: in.AuthorEmail}, base: d.plan.Base,
		start: map[string]startFile{}, touched: map[string]bool{}}, nil
}

// commonDir is the repository that git in dir works on.
func commonDir(ctx context.Context, dir string) (string, error) {
	out, err := git(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	return filepath.EvalSymlinks(out)
}

// holds reports whether the index is the tree staged, and nothing in the
// worktree differs from the index or is hidden from that comparison. It writes
// nothing: not the index either, as gitEnv turns optional locks off.
func (t *tree) holds(ctx context.Context, staged string) (bool, error) {
	out, err := t.git(ctx, nil, listLimit, "diff-index", "--cached", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", staged, "--")
	if err != nil || out != "" {
		return false, err
	}
	out, err = t.git(ctx, nil, listLimit, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		// The second column is what differs from the index.
		if len(line) > 1 && line[1] != ' ' {
			return false, nil
		}
	}
	// A flag such as assume-unchanged or skip-worktree would hide a change.
	out, err = t.git(ctx, nil, listLimit, "ls-files", "-v", "-z")
	if err != nil {
		return false, err
	}
	for _, entry := range strings.Split(out, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			return false, nil
		}
	}
	return true, nil
}

// first is the commit that the first round is made on: the plan's base, except
// in a revision, which starts at what was published.
func (d *delivery) first() string {
	if d.revision != nil {
		return d.sessions[0].Start
	}
	return d.plan.Base
}

// parentOf is the commit that round i is made on.
func (h *roundHost) parentOf(i int) string {
	if i == 0 {
		return h.d.first()
	}
	return h.d.report.Rounds[i-1].Commit
}

// Commit makes the intended commit, if the worktree still holds exactly what it
// is made of. The commit is recorded before the branch is moved to it, so that a
// branch found at its parent afterwards does not pass for one never moved. An
// error leaves the step unfinished, to be reconciled.
func (h *roundHost) Commit(ctx context.Context, s rounds.Step) (rounds.Committed, error) {
	d, in, i := h.d, s.Intent, s.Round-1
	res := rounds.Committed{Round: s.Round}
	if in == nil || i < 0 || len(d.report.Rounds) != i+1 || d.stages[i] != stageOpen || in.Parent != h.parentOf(i) || d.moving != "" {
		return res, h.keep(fmt.Errorf("round %d of the run's record is not the workflow's", s.Round))
	}
	live := h.current(s.Session)
	t := d.tree
	var err error
	if !live {
		if t, err = h.owned(ctx, s.Session, in); err != nil {
			return res, h.keep(err)
		}
	}
	err = t.onBranch(ctx, in.Parent)
	if err == nil {
		var same bool
		if same, err = t.holds(ctx, in.Tree); err == nil && !same {
			err = final(errors.New("the worktree changed after it was staged"))
		}
	}
	var sha string
	if err == nil {
		sha, err = t.commitMoving(ctx, in.Parent, in.Tree, in.Message, func(sha string) error {
			d.moving = sha
			return d.save(stepNone)
		})
	}
	if sha == "" {
		err = h.keep(fmt.Errorf("commit: %w", err))
		// An earlier session's work is not settled by a failure here.
		if live && ctx.Err() == nil && isFinal(err) && d.log.broken == nil {
			return res, d.saveResult(err)
		}
		return res, err
	}
	d.report.Rounds[i].Commit, d.stages[i], d.moving, res.Commit = sha, stageCommitted, "", sha
	if serr := d.save(stepNone); serr != nil {
		return res, h.keep(errors.Join(serr, err))
	}
	d.emit(Committed{Round: s.Round, Commit: sha})
	if err == nil && live {
		err = t.intact(ctx, sha)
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

// ReconcileCommit accepts only the intended commit: the one in the run's record,
// or the one recorded before the branch was moved, where the branch is still at it
// and its only parent, tree, message and identity are the intended. A branch that
// only advanced proves nothing. No commit was made if the branch was never to be
// moved, is at the parent, and the worktree holds exactly the intended tree. It
// writes nothing.
func (h *roundHost) ReconcileCommit(ctx context.Context, s rounds.Step) (*rounds.Committed, bool, error) {
	d, in, i := h.d, s.Intent, s.Round-1
	if in == nil || i < 0 || i >= len(d.report.Rounds) || in.Parent != h.parentOf(i) {
		return nil, false, nil
	}
	t, err := h.owned(ctx, s.Session, in)
	if err != nil {
		return nil, false, err
	}
	at, err := git(ctx, t.wt.Path, "rev-parse", "--verify", "refs/heads/"+s.Session.Branch)
	if err != nil {
		return nil, false, err
	}
	// The commit that the run's record says was made, or was about to be.
	made := d.moving
	if d.stages[i] != stageOpen {
		made = d.report.Rounds[i].Commit
	}
	if made != "" || d.stages[i] != stageOpen {
		if at != made {
			return nil, false, nil
		}
		ok, err := t.isIntended(ctx, at, in)
		if err != nil || !ok {
			return nil, false, err
		}
		if err := t.onBranch(ctx, at); err != nil {
			return nil, false, err
		}
		return &rounds.Committed{Round: s.Round, Commit: at}, false, nil
	}
	if at != in.Parent {
		return nil, false, nil
	}
	if err := t.onBranch(ctx, in.Parent); err != nil {
		return nil, false, err
	}
	same, err := t.holds(ctx, in.Tree)
	return nil, same && err == nil, err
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

// Validate checks and reviews the candidate.
func (h *roundHost) Validate(ctx context.Context, s rounds.Step) (rounds.Validated, error) {
	d, i := h.d, s.Round-1
	res := rounds.Validated{Round: s.Round, Status: rounds.NotRun, Commit: s.Commit,
		Calls: len(d.report.Calls), CheckRuns: d.checkStarts}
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
		res.Status, res.Calls, res.CheckRuns = rounds.Failed, len(d.report.Calls), d.checkStarts
		return res, nil
	}
	return h.result(s, r), nil
}

// result is the validation of the candidate of s as r has it.
func (h *roundHost) result(s rounds.Step, r *Round) rounds.Validated {
	res := rounds.Validated{Round: s.Round, Status: rounds.Done, Commit: r.Commit, Verdict: r.Verdict,
		Calls: len(h.d.report.Calls), CheckRuns: h.d.checkStarts}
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

// approval is the passing checks and approving verdict that the run's record has
// of the candidate of s, or nil. A verdict is kept only if nothing failed after
// it.
func (h *roundHost) approval(s rounds.Step) *rounds.Validated {
	d, i := h.d, s.Round-1
	if i < 0 || i >= len(d.report.Rounds) || d.stages[i] != stageCommitted {
		return nil
	}
	r := &d.report.Rounds[i]
	if r.Commit != s.Commit || s.Rerun && r.Rerun == nil || !d.passed(s.Commit, r) || r.Verdict == nil ||
		r.Verdict.Verdict != VerdictApprove || r.Verdict.Commit != s.Commit || len(blocking(r.Verdict.Findings)) > 0 {
		return nil
	}
	res := h.result(s, r)
	return &res
}

// ReconcileValidate takes a recorded result of the candidate. Without one, the
// step is done again only if the record shows that neither the checks nor a
// model call were started: both are recorded before they are. Otherwise what
// came of them cannot be known, and they are not repeated.
func (h *roundHost) ReconcileValidate(_ context.Context, s rounds.Step) (*rounds.Validated, error) {
	if recorded := h.recorded(s); recorded != nil {
		return recorded, nil
	}
	if approved := h.approval(s); approved != nil {
		return approved, nil
	}
	if len(h.d.report.Calls) != s.Calls || h.d.checkStarts != s.CheckRuns {
		return nil, nil
	}
	return &rounds.Validated{Round: s.Round, Status: rounds.NotRun, Commit: s.Commit, Calls: s.Calls, CheckRuns: s.CheckRuns}, nil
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
	if pos.Uncertain == nil || errors.Is(err, durable.ErrLocked) {
		return err
	}
	s := pos.Uncertain
	what := "the commit of round %d is uncertain: the branch and worktree do not prove what became of it"
	switch pos.Kind {
	case rounds.StepCode:
		what = "the coding of round %d is uncertain: a model call was started and no result of it was saved, so it is not made again"
	case rounds.StepValidate:
		what = "the validation of round %d is uncertain: its checks or review were started and no result of them was saved, so they are not run again"
	}
	return fmt.Errorf(what+"; worktree %s on branch %s is left as it is; look at it, and abandon the run to give it up: %w",
		s.Round, s.Session.Path, s.Session.Branch, err)
}

// pins is what the rounds of the run are bound to.
func (d *delivery) pins() rounds.Pins {
	p := rounds.Pins{RunID: d.log.id, Repo: d.plan.Repo, PlanDigest: d.report.PlanDigest,
		Approver: d.approval.Approver, Base: d.first(), MaxFixes: d.opts.MaxRounds - 1}
	for _, c := range d.opts.Checks {
		p.Checks = append(p.Checks, c.Argv)
	}
	return p
}

// recoverRounds settles what an earlier session of the run left unfinished and
// takes up a commit that it is proven to have made. It runs once the run and the
// checkout are verified, before the new session's worktree is made.
func (d *delivery) recoverRounds(ctx context.Context) error {
	h := &roundHost{d: d}
	pos, err := d.opts.Rounds.Recover(ctx, d.pins(), h)
	if h.err != nil {
		return uncertain(pos, h.err)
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
		d.report.Rounds[i].Commit, d.stages[i], d.moving = pos.Commit, stageCommitted, ""
	}
	return nil
}

// durableRounds has the round workflow go on in this session until a commit is
// approved or the run ends.
func (d *delivery) durableRounds(ctx context.Context) error {
	h := &roundHost{d: d}
	s := d.sessions[len(d.sessions)-1]
	pos, err := d.opts.Rounds.Run(ctx, d.pins(), rounds.Session{Path: []byte(d.tree.wt.Path), Branch: d.tree.wt.Branch, Token: s.Token},
		len(d.report.Calls), d.checkStarts, h)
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
		// The approval may be of an earlier session: this one's worktree must hold
		// the commit too.
		if err := d.tree.intact(ctx, pos.Commit); err != nil {
			return err
		}
		beforeApproval()
		if err := ctx.Err(); err != nil {
			return err
		}
		d.report.Commit = pos.Commit
		return nil
	case rounds.Blocked:
		if n > 0 && (d.stages[n-1] == stageCheckFailed || d.stages[n-1] == stageBlocked) {
			return fmt.Errorf("%w after %d fix rounds: %s", errBlocked, d.opts.MaxRounds-1, d.remains(n-1))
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
