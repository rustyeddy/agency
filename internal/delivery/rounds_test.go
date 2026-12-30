//go:build unix

package delivery

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/rounds"
)

// dying is a journal that "kills the process" instead of storing the first
// record that holds mark, or right after storing it if stored is set.
type dying struct {
	journal.Journal
	mark   string
	stored bool
	done   bool
}

type killed struct{}

func (d *dying) Append(rec journal.Record) error {
	if !d.done && strings.Contains(string(rec.Payload), d.mark) {
		d.done = true
		if d.stored {
			if err := d.Journal.Append(rec); err != nil {
				return err
			}
		}
		panic(killed{})
	}
	return d.Journal.Append(rec)
}

type roundRig struct{ *validateRig }

func newRoundRig(t *testing.T) roundRig { return roundRig{newValidateRig(t)} }

func (r roundRig) options() develop.DeliverOptions {
	o := r.validateRig.options()
	o.Rounds = roundRunner{r.journalDir}
	return o
}

// dies runs Deliver and fails unless the process was "killed". It returns the
// run's ID.
func (r roundRig) dies(opts develop.DeliverOptions) string {
	r.t.Helper()
	func() {
		defer func() {
			p := recover()
			if _, ok := p.(killed); !ok {
				r.t.Fatalf("not killed: %v", p)
			}
		}()
		got, err := r.deliver(context.Background(), opts)
		r.t.Fatalf("ended: %s: %v", got.Outcome, err)
	}()
	ids, err := develop.Runs(r.j)
	if err != nil || len(ids) != 1 {
		r.t.Fatal(ids, err)
	}
	return ids[0]
}

func (r roundRig) resumeRun(runID string, maxCalls int) (develop.Report, error) {
	return develop.Resume(context.Background(), r.checkout, runID, r.coder, r.reviewer, develop.ResumeOptions{
		Dir: filepath.Join(filepath.Dir(r.path), "resumed"), Journal: r.j, Validate: r.validate, MaxCalls: maxCalls,
		Rounds: roundRunner{r.journalDir},
	})
}

func (r roundRig) approves(runID string) develop.Report {
	r.t.Helper()
	got, err := r.resumeRun(runID, 0)
	if err != nil || got.Outcome != develop.OutcomeApproved || got.Commit == "" {
		r.t.Fatalf("%s: %v", got.Outcome, err)
	}
	return got
}

// refused fails unless the run cannot be resumed because a step is uncertain,
// and nothing is done about it.
func (r roundRig) refused(runID, what string) {
	r.t.Helper()
	before := r.git("for-each-ref", "refs/heads") + r.git("worktree", "list", "--porcelain")
	calls := r.calls
	for range 2 {
		got, err := r.resumeRun(runID, 0)
		if !errors.Is(err, durable.ErrAmbiguousOutcome) || !strings.Contains(err.Error(), what) ||
			!strings.Contains(err.Error(), r.path) || got.RunID != "" {
			r.t.Fatalf("%+v: %v", got, err)
		}
	}
	if after := r.git("for-each-ref", "refs/heads") + r.git("worktree", "list", "--porcelain"); after != before || r.calls != calls {
		r.t.Errorf("%d calls; now:\n%s\nwas:\n%s", r.calls, after, before)
	}
}

func TestRoundsApproved(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	report, err := r.deliver(context.Background(), opts)
	if err != nil || report.Outcome != develop.OutcomeApproved || r.calls != 1 || r.reviews != 1 || r.checkRuns() != 1 {
		t.Fatalf("%s: %v", report.Outcome, err)
	}
	if err := publish.Evidence(report, [][]string{opts.Checks[0].Argv}); err != nil {
		t.Error(err)
	}
	loaded, err := develop.Load(r.j, report.RunID)
	if err != nil || loaded.Commit != report.Commit {
		t.Error(loaded.Commit, err)
	}
	if _, err := os.Stat(filepath.Join(r.journalDir, roundStore)); err != nil {
		t.Error(err)
	}
}

func TestRoundsFixes(t *testing.T) {
	r := newRoundRig(t)
	var feedback []*develop.Feedback
	r.coder = develop.FakeCoder{Func: func(_ context.Context, dir string, task develop.Task) (develop.Result, error) {
		text := "one\n"
		switch f := task.Feedback; {
		case f == nil:
		case len(f.Checks) > 0:
			text = "two\n"
		default:
			text = "three\n"
		}
		feedback = append(feedback, task.Feedback)
		return develop.Result{Summary: "done", Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(text), 0o644)
	}}
	var previous []int
	r.reviewer = develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		previous = append(previous, len(in.Previous))
		answer := `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`
		if strings.Contains(in.Diff, "+two\n") {
			answer = `{"verdict":"BLOCKED","commit":"` + in.Commit + `","findings":[{"blocking":true,"path":"summary.txt","line":1,"problem":"say three"}]}`
		}
		return develop.ReviewResult{Billing: llm.BillingPlan, Answer: answer}, nil
	}}
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"grep", "-q", "-e", "two", "-e", "three", "summary.txt"}}}
	report, err := r.deliver(context.Background(), opts)
	if err != nil || report.Outcome != develop.OutcomeApproved || len(report.Rounds) != 3 || len(report.Calls) != 5 {
		t.Fatalf("%s, %d rounds: %v", report.Outcome, len(report.Rounds), err)
	}
	if len(feedback) != 3 || len(feedback[1].Checks) != 1 || len(feedback[2].Findings) != 1 || feedback[2].Findings[0].Problem != "say three" {
		t.Fatalf("feedback %+v", feedback)
	}
	if len(previous) != 2 || previous[0] != 0 || previous[1] != 1 {
		t.Errorf("previous %v", previous)
	}
}

func TestRoundsBlockedAfterTheFixRounds(t *testing.T) {
	r := newRoundRig(t)
	n := 0
	r.coder = develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
		n++
		return develop.Result{Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(strings.Repeat("x", n)), 0o644)
	}}
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"false"}}}
	report, err := r.deliver(context.Background(), opts)
	if err == nil || report.Outcome != develop.OutcomeBlocked || len(report.Rounds) != 3 || n != 3 || r.reviews != 0 {
		t.Fatalf("%s, %d calls: %v", report.Outcome, n, err)
	}
}

func TestRoundsRerunAfterNoChange(t *testing.T) {
	r := newRoundRig(t)
	work := r.coder
	n := 0
	r.coder = develop.FakeCoder{Func: func(ctx context.Context, dir string, task develop.Task) (develop.Result, error) {
		if n++; n > 1 {
			return develop.Result{Summary: "nothing to change", Billing: llm.BillingPlan}, nil
		}
		return work.Code(ctx, dir, task)
	}}
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"sh", "-c", `[ -e "$0" ] && exit 0; : >"$0"; exit 1`, filepath.Join(t.TempDir(), "flag")}}}
	report, err := r.deliver(context.Background(), opts)
	if err != nil || report.Outcome != develop.OutcomeApproved || len(report.Rounds) != 1 || report.Rounds[0].Rerun == nil || n != 2 {
		t.Fatalf("%s, %d calls: %v", report.Outcome, n, err)
	}
}

// A failure that was recorded is not uncertain: the round is done again.
func TestRoundsResumeAfterRecordedFailure(t *testing.T) {
	r := newRoundRig(t)
	work := r.coder
	r.coder = develop.FakeCoder{Result: develop.Result{Billing: llm.BillingPlan}, Err: errors.New("boom")}
	first, err := r.deliver(context.Background(), r.options())
	if err == nil || first.Outcome != develop.OutcomeStopped {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	r.coder = work
	got := r.approves(first.RunID)
	if r.calls != 1 || len(got.Calls) != 3 {
		t.Errorf("%d coder calls, %d calls", r.calls, len(got.Calls))
	}
}

func TestRoundsKilledBeforeDispatch(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	opts.Journal = &dying{Journal: r.j, mark: `"step":"coder"`}
	id := r.dies(opts)
	if r.calls != 0 {
		t.Fatal("the coder was called")
	}
	got := r.approves(id)
	if r.calls != 1 || len(got.Calls) != 2 {
		t.Errorf("%d coder calls, %d calls", r.calls, len(got.Calls))
	}
}

func TestRoundsKilledAfterCoding(t *testing.T) {
	r := newRoundRig(t)
	work := r.coder
	r.coder = develop.FakeCoder{Func: func(ctx context.Context, dir string, task develop.Task) (develop.Result, error) {
		if _, err := work.Code(ctx, dir, task); err != nil {
			return develop.Result{}, err
		}
		panic(killed{})
	}}
	id := r.dies(r.options())
	r.coder = work
	r.refused(id, "coding of round 1 is uncertain")
	if _, err := os.Stat(filepath.Join(r.path, "summary.txt")); err != nil {
		t.Error(err)
	}
}

func TestRoundsKilledAfterCommit(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	opts.Journal = &dying{Journal: r.j, mark: `"stage":"committed"`}
	id := r.dies(opts)
	made := r.git("rev-parse", r.plan.Branch())
	if made == r.plan.Base {
		t.Fatal("nothing was committed")
	}
	got := r.approves(id)
	if r.calls != 1 || got.Commit != made || len(got.Rounds) != 1 || r.checkRuns() != 1 || r.reviews != 1 {
		t.Errorf("%d coder calls, commit %s, not %s", r.calls, got.Commit, made)
	}
}

func TestRoundsMovedBranchStops(t *testing.T) {
	for name, move := range map[string]func(roundRig){
		"advanced": func(r roundRig) {
			r.git("-C", r.path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "more")
		},
		"another commit": func(r roundRig) {
			r.git("-C", r.path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--amend", "-m", "other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoundRig(t)
			opts := r.options()
			opts.Journal = &dying{Journal: r.j, mark: `"stage":"committed"`}
			id := r.dies(opts)
			move(r)
			r.refused(id, "commit of round 1 is uncertain")
		})
	}
}

// interruptedCommit ends a run while git is about to make the commit.
func (r roundRig) interruptedCommit() develop.Report {
	r.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		r.t.Fatal(err)
	}
	bin := r.t.TempDir()
	flag, started := filepath.Join(bin, "hang"), filepath.Join(bin, "started")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \" $* \" in *' commit-tree '*)\n"+
		"[ -f '"+flag+"' ] && { : >'"+started+"'; exec /bin/sleep 60; };;\nesac\nexec '"+real+"' \"$@\"\n"), 0o700); err != nil {
		r.t.Fatal(err)
	}
	r.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	first, err := r.deliver(ctx, r.options())
	if !errors.Is(err, context.Canceled) || first.Outcome != develop.OutcomeInterrupted {
		r.t.Fatalf("%s: %v", first.Outcome, err)
	}
	if err := os.Remove(flag); err != nil {
		r.t.Fatal(err)
	}
	if got := r.git("rev-parse", r.plan.Branch()); got != r.plan.Base {
		r.t.Fatal("committed", got)
	}
	return first
}

// The commit did not take effect and the worktree holds what was staged, so it
// is made, without coding again.
func TestRoundsCommitThatDidNotHappen(t *testing.T) {
	r := newRoundRig(t)
	first := r.interruptedCommit()
	got := r.approves(first.RunID)
	if r.calls != 1 || got.Commit != r.git("rev-parse", r.plan.Branch()) {
		t.Errorf("%d coder calls, commit %s", r.calls, got.Commit)
	}
}

func TestRoundsAmbiguousEditsStop(t *testing.T) {
	r := newRoundRig(t)
	first := r.interruptedCommit()
	if err := os.WriteFile(filepath.Join(r.path, "summary.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A stale time in the index is what git status would refresh it for.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(r.path, "summary.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	index := r.git("-C", r.path, "rev-parse", "--path-format=absolute", "--git-path", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	r.refused(first.RunID, "commit of round 1 is uncertain")
	if after, err := os.ReadFile(index); err != nil || string(after) != string(before) {
		t.Error("the retained index was written:", err)
	}
}

// A review that was cut off may have been paid for: it is not made again.
func TestRoundsKilledDuringReview(t *testing.T) {
	r := newRoundRig(t)
	approving := r.reviewer
	reviews := 0
	r.reviewer = develop.FakeReviewer{Func: func(context.Context, develop.ReviewInput) (develop.ReviewResult, error) {
		reviews++
		panic(killed{})
	}}
	id := r.dies(r.options())
	r.reviewer = approving
	r.refused(id, "validation of round 1 is uncertain")
	if reviews != 1 || r.reviews != 0 || r.checkRuns() != 1 {
		t.Errorf("%d reviews, then %d, %d check runs", reviews, r.reviews, r.checkRuns())
	}
}

// Checks that were cut off may have had effects: they are not run again.
func TestRoundsKilledDuringChecks(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	opts.Journal = &dying{Journal: r.j, mark: `"exit_code":0`}
	id := r.dies(opts)
	r.refused(id, "validation of round 1 is uncertain")
	if r.checkRuns() != 1 || r.reviews != 0 {
		t.Errorf("%d check runs, %d reviews", r.checkRuns(), r.reviews)
	}
}

// The approval is in the run's record and only the workflow's result is lost, or
// only the final record: either way it stands, and nothing is repeated.
func TestRoundsKilledAfterTheApproval(t *testing.T) {
	for name, lose := range map[string]func(roundRig, *develop.DeliverOptions){
		"before the workflow has it": func(r roundRig, o *develop.DeliverOptions) {
			o.Validate = func(ctx context.Context, v develop.Validation) (develop.ValidationState, error) {
				if state, err := r.validate(ctx, v); err != nil {
					return state, err
				}
				panic(killed{})
			}
		},
		"before the outcome is recorded": func(r roundRig, o *develop.DeliverOptions) {
			o.Journal = &dying{Journal: r.j, mark: `"outcome":"approved"`}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoundRig(t)
			opts := r.options()
			lose(r, &opts)
			id := r.dies(opts)
			r.approves(id)
			if r.calls != 1 || r.checkRuns() != 1 || r.reviews != 1 {
				t.Errorf("%d coder calls, %d check runs, %d reviews", r.calls, r.checkRuns(), r.reviews)
			}
		})
	}
}

// The workflow has the rounds as blocked and the run's record has no outcome.
func TestRoundsKilledBeforeBlockedIsRecorded(t *testing.T) {
	r := newRoundRig(t)
	n := 0
	r.coder = develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
		n++
		return develop.Result{Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(strings.Repeat("x", n)), 0o644)
	}}
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"false"}}}
	opts.Journal = &dying{Journal: r.j, mark: `"outcome":"blocked"`}
	id := r.dies(opts)
	got, err := r.resumeRun(id, 0)
	if err == nil || got.Outcome != develop.OutcomeBlocked || n != 3 || len(got.Rounds) != 3 {
		t.Fatalf("%s, %d calls: %v", got.Outcome, n, err)
	}
}

// A branch put back at the parent after the commit does not pass for one that
// was never moved.
func TestRoundsBranchMovedBackStops(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	opts.Journal = &dying{Journal: r.j, mark: `"stage":"committed"`}
	id := r.dies(opts)
	r.git("update-ref", "refs/heads/"+r.plan.Branch(), r.plan.Base)
	r.refused(id, "commit of round 1 is uncertain")
}

// The run's record has the commit and the workflow does not have the result: the
// commit is taken up only while the branch is still at it.
func TestRoundsKilledAfterTheCommitIsRecorded(t *testing.T) {
	recorded := func(t *testing.T) (roundRig, string) {
		r := newRoundRig(t)
		opts := r.options()
		opts.Journal = &dying{Journal: r.j, mark: `"stage":"committed"`, stored: true}
		return r, r.dies(opts)
	}
	t.Run("unmoved", func(t *testing.T) {
		r, id := recorded(t)
		made := r.git("rev-parse", r.plan.Branch())
		got := r.approves(id)
		if r.calls != 1 || got.Commit != made || len(got.Rounds) != 1 || r.checkRuns() != 1 || r.reviews != 1 {
			t.Errorf("%d coder calls, commit %s, not %s", r.calls, got.Commit, made)
		}
	})
	for name, move := range map[string]func(roundRig){
		"moved back": func(r roundRig) {
			r.git("update-ref", "refs/heads/"+r.plan.Branch(), r.plan.Base)
		},
		"advanced": func(r roundRig) {
			r.git("-C", r.path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "more")
		},
		"another commit": func(r roundRig) {
			r.git("-C", r.path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--amend", "-m", "other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, id := recorded(t)
			move(r)
			r.refused(id, "commit of round 1 is uncertain")
			if r.checkRuns() != 0 || r.reviews != 0 {
				t.Errorf("%d check runs, %d reviews", r.checkRuns(), r.reviews)
			}
		})
	}
}

// Recovery changes nothing in Git for a run that does not verify.
func TestRoundsRecoveryVerifiesFirst(t *testing.T) {
	r := newRoundRig(t)
	first := r.interruptedCommit()
	blocker := filepath.Join(filepath.Dir(r.path), "resumed")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.resumeRun(first.RunID, 0); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	if got := r.git("rev-parse", r.plan.Branch()); got != r.plan.Base {
		t.Fatal("committed", got)
	}
}

// What was spent is carried over, and a paid call is made only if it is allowed
// again.
func TestRoundsSpendAcrossResume(t *testing.T) {
	r := newRoundRig(t)
	cost := func(c float64) *float64 { return &c }
	r.reviewer = develop.FakeReviewer{Result: develop.ReviewResult{Billing: llm.BillingPlan}, Err: llm.ErrQuota}
	paid := 0
	paidReviewer := func(fail error) develop.PaidReviewer {
		return develop.FakePaidReviewer{Price: develop.Quote{Expected: 0.01, Least: 0.01},
			Func: func(_ context.Context, in develop.ReviewInput, _ develop.Room) (develop.ReviewResult, error) {
				paid++
				return develop.ReviewResult{CostUSD: cost(0.25),
					Answer: `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`}, fail
			}}
	}
	opts := r.options()
	opts.MaxUSD = 1
	opts.PaidReviewer = paidReviewer(errors.New("lost"))
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeStopped || paid != 1 {
		t.Fatalf("%s, %d paid calls: %v", first.Outcome, paid, err)
	}
	resume := func(dir string, p develop.PaidReviewer) (develop.Report, error) {
		return develop.Resume(context.Background(), r.checkout, first.RunID, r.coder, r.reviewer, develop.ResumeOptions{
			Dir: filepath.Join(filepath.Dir(r.path), dir), Journal: r.j, Validate: r.validate,
			Rounds: roundRunner{r.journalDir}, PaidReviewer: p,
		})
	}
	// Without the paid route given again, the quota ends the session.
	got, err := resume("second", nil)
	if err == nil || got.Outcome != develop.OutcomeLimit || paid != 1 {
		t.Fatalf("%s, %d paid calls: %v", got.Outcome, paid, err)
	}
	got, err = resume("third", paidReviewer(nil))
	if err != nil || got.Outcome != develop.OutcomeApproved || paid != 2 || r.calls != 1 ||
		got.MeteredUSD == nil || *got.MeteredUSD != 0.5 || len(got.Calls) != 6 {
		t.Fatalf("%s, %d paid calls, %d calls: %v", got.Outcome, paid, len(got.Calls), err)
	}
}

// A call of unknown cost keeps a run with a dollar cap from being resumed.
func TestRoundsUnknownCostIsNotResumed(t *testing.T) {
	r := newRoundRig(t)
	r.coder = develop.FakeCoder{Result: develop.Result{Billing: "unconfirmed"}, Err: errors.New("lost")}
	opts := r.options()
	opts.MaxUSD = 1
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeStopped {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	if _, err := r.resumeRun(first.RunID, 0); err == nil || !strings.Contains(err.Error(), "unknown cost") {
		t.Fatal(err)
	}
}

func TestRoundsNeedTheWorkflow(t *testing.T) {
	r := newRoundRig(t)
	opts := r.options()
	opts.Journal = &dying{Journal: r.j, mark: `"step":"coder"`}
	id := r.dies(opts)
	if _, err := r.resume(id, 0); err == nil || !strings.Contains(err.Error(), rounds.Version) {
		t.Fatal(err)
	}
}

// A run recorded without the workflow is resumed by the loop of rounds.
func TestRoundsLegacyRunKeepsItsPath(t *testing.T) {
	r := newRoundRig(t)
	work := r.coder
	r.coder = develop.FakeCoder{Func: func(context.Context, string, develop.Task) (develop.Result, error) {
		panic(killed{})
	}}
	id := r.dies(r.validateRig.options())
	r.coder = work
	// The cut off call is made again, as before.
	got := r.approves(id)
	if r.calls != 1 || len(got.Calls) != 3 {
		t.Errorf("%d coder calls, %d calls", r.calls, len(got.Calls))
	}
	if _, err := os.Stat(filepath.Join(r.journalDir, roundStore)); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the run was given rounds:", err)
	}
}
