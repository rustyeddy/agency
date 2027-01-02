//go:build unix

package develop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
)

// crash is a journal whose n-th append fails: the record is stored first if
// after is set, and the process "dies" if panics is set.
type crash struct {
	journal.Journal
	at            int
	after, panics bool
	n             int
}

type died struct{}

var errDisk = errors.New("the disk is gone")

func (c *crash) Append(rec journal.Record) error {
	c.n++
	if c.n != c.at {
		return c.Journal.Append(rec)
	}
	if c.after {
		if err := c.Journal.Append(rec); err != nil {
			return err
		}
	}
	if c.panics {
		panic(died{})
	}
	return errDisk
}

// flow is a run of three rounds: a failed check, a blocked review and an
// approval. What the coder writes depends on the feedback alone, so a round
// that is done again does the same.
type flow struct {
	checkout, base string
	journal        journal.Journal
	rounds         RoundRunner
	coded          []Task
	reviewed       []ReviewInput
	coder          FakeCoder
	reviewer       FakeReviewer
}

func newFlow(t *testing.T) *flow {
	t.Helper()
	checkout, base := newCheckout(t)
	return flowOf(t, checkout, base)
}

func flowOf(t *testing.T, checkout, base string) *flow {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &flow{checkout: checkout, base: base, journal: j, rounds: testRunner(t)}
	f.coder.Func = func(_ context.Context, dir string, task Task) (Result, error) {
		f.coded = append(f.coded, task)
		switch {
		case task.Feedback == nil:
			writes("kept.txt", "round one\n", "summary.txt", "one\n")(t, dir)
		case len(task.Feedback.Checks) > 0:
			writes("summary.txt", "two\n")(t, dir)
		default:
			writes("summary.txt", "three\n")(t, dir)
		}
		return Result{Summary: "done", Billing: llm.BillingPlan}, nil
	}
	f.reviewer.Func = func(_ context.Context, in ReviewInput) (ReviewResult, error) {
		f.reviewed = append(f.reviewed, in)
		answer := approval(in.Commit)
		if strings.Contains(in.Diff, "+two\n") {
			answer = blockedAnswer(in.Commit, "say three")
		}
		return ReviewResult{Answer: answer, Billing: llm.BillingPlan}, nil
	}
	return f
}

func (f *flow) options(t *testing.T, j journal.Journal) DeliverOptions {
	t.Helper()
	return DeliverOptions{Dir: filepath.Join(t.TempDir(), "wt"), Journal: j, CheckOptions: CheckOptions{Host: true}, Rounds: f.rounds,
		Checks: []Check{check("sh", "-c", "grep -q -e two -e three summary.txt")}}
}

// deliver runs Deliver and reports whether the journal killed the process.
func (f *flow) deliver(t *testing.T, ctx context.Context, opts DeliverOptions) (report Report, err error, dead bool) {
	t.Helper()
	defer validRevisions(t, f.journal)
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(died); !ok {
				panic(p)
			}
			dead = true
		}
	}()
	plan := planFor(f.base)
	report, err = Deliver(ctx, f.checkout, plan, approve(plan), f.coder, f.reviewer, opts)
	return report, err, false
}

func (f *flow) resume(t *testing.T, ctx context.Context, id string, opts ResumeOptions) (Report, error) {
	t.Helper()
	if opts.Dir == "" {
		opts.Dir = filepath.Join(t.TempDir(), "resumed")
	}
	if opts.Journal == nil {
		opts.Journal = f.journal
	}
	if opts.Rounds == nil {
		opts.Rounds = f.rounds
	}
	report, err := Resume(ctx, f.checkout, id, f.coder, f.reviewer, opts)
	validRevisions(t, f.journal)
	if (err == nil) != (report.Outcome == OutcomeApproved) {
		t.Errorf("outcome %q with error %v", report.Outcome, err)
	}
	if err != nil && report.Commit != "" {
		t.Errorf("unapproved report names commit %q", report.Commit)
	}
	return report, err
}

// validRevisions fails unless this package accepts every revision it wrote to j.
func validRevisions(t *testing.T, j journal.Journal) {
	t.Helper()
	if j == nil {
		return
	}
	ids, err := j.List(recordKind)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		last, err := j.Latest(recordKind, id)
		if errors.Is(err, journal.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for n := 1; n <= last.Revision; n++ {
			rec, err := j.Get(recordKind, id, n)
			if err != nil {
				t.Fatal(err)
			}
			var s runState
			if err := decodeState(rec.Payload, &s); err != nil {
				t.Errorf("revision %d of %s was written and is refused: %v\n%s", n, id, err, rec.Payload)
			}
		}
	}
}

// runID is the ID of the only run in j, empty if there is none.
func runID(t *testing.T, j journal.Journal) string {
	t.Helper()
	ids, err := j.List(recordKind)
	if err != nil || len(ids) > 1 {
		t.Fatalf("runs %q: %v", ids, err)
	}
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func latest(t *testing.T, j journal.Journal, id string) (runState, journal.Record) {
	t.Helper()
	s, rec, err := loadState(j, id)
	if err != nil {
		t.Fatal(err)
	}
	return s, rec
}

func revision(t *testing.T, j journal.Journal, id string) int {
	t.Helper()
	_, rec := latest(t, j, id)
	return rec.Revision
}

// snapshot is every file below dir, empty if there is no dir.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == dir {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		fmt.Fprintf(&out, "%s %q\n", path, read(t, path))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// appends counts the records of an undisturbed run.
func appends(t *testing.T) int {
	t.Helper()
	f := newFlow(t)
	c := &crash{Journal: f.journal}
	report, err, _ := f.deliver(t, context.Background(), f.options(t, c))
	want(t, report, err, OutcomeApproved, "")
	if len(report.Rounds) != 3 || len(report.Calls) != 5 || len(f.coded) != 3 || len(f.reviewed) != 2 {
		t.Fatalf("report = %+v", report)
	}
	return c.n
}

// The run dies at every append, before and after the record is stored, by a
// panic or by an append error, and is resumed. It is approved without a call
// having been made twice, or it is refused as uncertain and nothing is done.
func TestResumeAfterCrashAtEveryAppend(t *testing.T) {
	total := appends(t)
	if total != 28 {
		t.Fatalf("%d appends, but the other tests of this file are for 28", total)
	}
	for at := 1; at <= total; at++ {
		for _, after := range []bool{false, true} {
			for _, panics := range []bool{false, true} {
				t.Run(fmt.Sprintf("append %d after=%v panic=%v", at, after, panics), func(t *testing.T) {
					t.Parallel()
					crashAndResume(t, total, at, after, panics)
				})
			}
		}
	}
}

func crashAndResume(t *testing.T, total, at int, after, panics bool) {
	f := newFlow(t)
	gitT(t, f.checkout, "branch", "other")
	dirty(t, f.checkout)
	checkout := state(t, f.checkout)
	c := &crash{Journal: f.journal, at: at, after: after, panics: panics}
	opts := f.options(t, c)
	report, err, dead := f.deliver(t, context.Background(), opts)
	if dead != panics || c.n != at {
		t.Fatalf("dead %v, %d appends: something was written after the failure", dead, c.n)
	}
	if !panics && (!errors.Is(err, errDisk) || report.Outcome == OutcomeApproved || report.Commit != "" || report.RunID == "") {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
	stored := at - 1 // The last record stored.
	if after {
		stored = at
	}
	id := runID(t, f.journal)
	if stored == 0 {
		// Nothing was recorded, so nothing was made: deliver again.
		if _, err := os.Lstat(opts.Dir); id != "" || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("run %q, %v", id, err)
		}
		report, err, _ = f.deliver(t, context.Background(), f.options(t, f.journal))
		want(t, report, err, OutcomeApproved, "")
		return
	}
	if stored == total {
		// The approval was recorded though the process did not learn of it.
		_, err := f.resume(t, context.Background(), id, ResumeOptions{})
		loaded, lerr := Load(f.journal, id)
		if err == nil || !strings.Contains(err.Error(), "approved, which is final") || lerr != nil || loaded.Commit == "" {
			t.Fatalf("err = %v, loaded = %+v, %v", err, loaded, lerr)
		}
		return
	}
	old, other := snapshot(t, opts.Dir), gitT(t, f.checkout, "rev-parse", "other")
	calls := len(f.coded) + len(f.reviewed)

	report, err = f.resume(t, context.Background(), id, ResumeOptions{})
	if errors.Is(err, durable.ErrAmbiguousOutcome) {
		if report.RunID != "" || len(f.coded)+len(f.reviewed) != calls || snapshot(t, opts.Dir) != old {
			t.Errorf("a refused resume did something: %+v", report)
		}
		return
	}
	want(t, report, err, OutcomeApproved, "")

	if len(f.coded) != 3 || len(f.reviewed) != 2 || len(report.Calls) != 5 || len(report.Rounds) != 3 || report.RunID != id {
		t.Errorf("%d coder and %d reviewer calls, %d recorded; %d rounds", len(f.coded), len(f.reviewed), len(report.Calls), len(report.Rounds))
	}
	last := f.reviewed[len(f.reviewed)-1]
	if last.Base != f.base || !strings.Contains(last.Diff, "kept.txt") || len(last.Previous) != 1 || last.Commit != report.Commit {
		t.Errorf("last review input = %+v", last)
	}
	dir := report.Worktree.Path
	if len(report.Sessions) != 2 || report.Worktree.Branch != report.Sessions[0].Branch+"-r2" || dir == opts.Dir ||
		gitT(t, dir, "rev-parse", "HEAD") != report.Commit || report.Rounds[2].Checks[0].Commit != report.Commit {
		t.Errorf("report = %+v", report)
	}
	prev := f.base
	for i, r := range report.Rounds {
		if got := gitT(t, dir, "rev-parse", r.Commit+"^@"); got != prev {
			t.Errorf("round %d parent = %q, want %q", i+1, got, prev)
		}
		prev = r.Commit
	}
	if got := snapshot(t, opts.Dir); got != old {
		t.Errorf("the old worktree changed:\n%s\nwas:\n%s", got, old)
	}
	// The first branch may have been given a commit that was staged there.
	if got := gitT(t, f.checkout, "rev-parse", "other"); got != other {
		t.Errorf("another branch moved to %s", got)
	}
	if got := state(t, f.checkout); got != checkout {
		t.Errorf("checkout changed:\n%s\nwas:\n%s", got, checkout)
	}
}

// interrupted leaves a run that was cancelled during its first checks, so that
// round 1 is committed and has no result.
func interrupted(t *testing.T, f *flow) (Report, DeliverOptions) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := f.options(t, f.journal)
	flag := filepath.Join(t.TempDir(), "started")
	opts.Checks = []Check{check("sh", "-c", "test -e '"+flag+"' || { touch '"+flag+"'; sleep 30; }; grep -q -e two -e three summary.txt")}
	done := make(chan struct{})
	defer func() { <-done }()
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if _, err := os.Stat(flag); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	report, err, _ := f.deliver(t, ctx, opts)
	want(t, report, err, OutcomeInterrupted, "")
	return report, opts
}

func TestResumeInterrupted(t *testing.T) {
	for _, during := range []string{"coder", "checks", "review"} {
		t.Run(during, func(t *testing.T) {
			f := newFlow(t)
			var id string
			if during == "checks" {
				report, _ := interrupted(t, f)
				id = report.RunID
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				code, rev := f.coder.Func, f.reviewer.Func
				if during == "coder" {
					f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
						defer cancel()
						return code(c, dir, task)
					}
				} else {
					f.reviewer.Func = func(c context.Context, in ReviewInput) (ReviewResult, error) {
						defer cancel()
						return rev(c, in)
					}
				}
				report, err, _ := f.deliver(t, ctx, f.options(t, f.journal))
				want(t, report, err, OutcomeInterrupted, "")
				f.coder.Func, f.reviewer.Func = code, rev
				id = report.RunID
			}
			// The context was over, and the outcome was recorded all the same.
			if s, _ := latest(t, f.journal, id); s.Outcome != OutcomeInterrupted || s.Reason == "" {
				t.Fatalf("recorded %q %q", s.Outcome, s.Reason)
			}
			report, err := f.resume(t, context.Background(), id, ResumeOptions{})
			want(t, report, err, OutcomeApproved, "")
			if len(report.Rounds) != 3 {
				t.Errorf("rounds = %+v", report.Rounds)
			}
		})
	}
}

func TestResumeAfterQuota(t *testing.T) {
	f := newFlow(t)
	review := f.reviewer.Func
	f.reviewer.Func = func(context.Context, ReviewInput) (ReviewResult, error) {
		return ReviewResult{Billing: llm.BillingPlan}, llm.ErrQuota
	}
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeLimit, "")
	f.reviewer.Func = review
	var events []Event
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{Progress: gather(t, &events)})
	want(t, report, err, OutcomeApproved, "")
	if len(report.Rounds) != 3 || len(report.Calls) != 6 {
		t.Fatalf("%d rounds, %d calls", len(report.Rounds), len(report.Calls))
	}
	for _, e := range []Event{
		StageStarted{Round: 2, Stage: StageReviewer},
		Reviewed{Round: 2, Verdict: VerdictBlocked, Findings: 1},
		Committed{Round: 3, Commit: report.Commit},
		Reviewed{Round: 3, Verdict: VerdictApprove},
	} {
		if !reported(events, e) {
			t.Errorf("no %#v in %#v", e, events)
		}
	}
}

func TestResumeLeavesUncommittedEdits(t *testing.T) {
	f := newFlow(t)
	code := f.coder.Func
	f.coder.Func = func(_ context.Context, dir string, _ Task) (Result, error) {
		writes("stray.txt", "half done\n")(t, dir)
		return Result{Billing: llm.BillingPlan}, os.ErrInvalid
	}
	opts := f.options(t, f.journal)
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "")
	f.coder.Func = code
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	if got := gitT(t, f.checkout, "ls-tree", "--name-only", report.Commit); strings.Contains(got, "stray") {
		t.Errorf("committed %q", got)
	}
	if got := read(t, filepath.Join(opts.Dir, "stray.txt")); got != "half done\n" {
		t.Errorf("the old worktree holds %q", got)
	}
}

// refused expects Resume to fail with reason and to write and make nothing.
func refused(t *testing.T, f *flow, id string, opts ResumeOptions, reason string) {
	t.Helper()
	if opts.Journal == nil {
		opts.Journal = f.journal
	}
	c := &crash{Journal: opts.Journal}
	opts.Journal = c
	opts.Dir = filepath.Join(t.TempDir(), "refused")
	refs, calls := branches(t, f.checkout), len(f.coded)+len(f.reviewed)
	report, err := f.resume(t, context.Background(), id, opts)
	if err == nil || !strings.Contains(err.Error(), reason) || report.RunID != "" {
		t.Fatalf("err = %v, want %q; report = %+v", err, reason, report)
	}
	if _, err := os.Lstat(opts.Dir); c.n != 0 || !errors.Is(err, fs.ErrNotExist) || branches(t, f.checkout) != refs ||
		len(f.coded)+len(f.reviewed) != calls {
		t.Errorf("a refused resume did something: %d appends, %v", c.n, err)
	}
}

func TestResumeCallLimit(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.MaxCalls = 3
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "3 model calls")
	id := report.RunID
	refused(t, f, id, ResumeOptions{}, "raise MaxCalls")
	refused(t, f, id, ResumeOptions{MaxCalls: 3}, "raise MaxCalls")
	refused(t, f, id, ResumeOptions{MaxCalls: 2}, "lower than")
	refused(t, f, id, ResumeOptions{MaxCalls: 9, Timeout: time.Hour}, "lower than") // Recorded: 2 hours.
	refused(t, f, id, ResumeOptions{MaxCalls: -1}, "negative")
	report, err = f.resume(t, context.Background(), id, ResumeOptions{MaxCalls: 5})
	want(t, report, err, OutcomeApproved, "")
	if s, _ := latest(t, f.journal, id); len(report.Calls) != 5 || s.Limits.MaxCalls != 5 {
		t.Errorf("%d calls, limits %+v", len(report.Calls), s.Limits)
	}
}

func TestResumeTimeCarriesOver(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Timeout = 2 * time.Second
	flag := filepath.Join(t.TempDir(), "started")
	opts.Checks = []Check{check("sh", "-c", "test -e '"+flag+"' || { touch '"+flag+"'; sleep 30; }; grep -q -e two -e three summary.txt")}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "longer than 2s")
	id := report.RunID
	refused(t, f, id, ResumeOptions{}, "raise Timeout")
	refused(t, f, id, ResumeOptions{Timeout: time.Second}, "lower than")
	before, _ := latest(t, f.journal, id)
	report, err = f.resume(t, context.Background(), id, ResumeOptions{Timeout: time.Hour})
	want(t, report, err, OutcomeApproved, "")
	now, _ := latest(t, f.journal, id)
	if before.ActiveNS < opts.Timeout || now.ActiveNS <= before.ActiveNS || now.Limits.Timeout != time.Hour {
		t.Errorf("active %s then %s, limit %s", before.ActiveNS, now.ActiveNS, now.Limits.Timeout)
	}
}

// Time while a run is stopped does not count.
func TestResumeStoppedTimeDoesNotCount(t *testing.T) {
	f := newFlow(t)
	report, _ := interrupted(t, f)
	before, _ := latest(t, f.journal, report.RunID)
	const stopped = 3 * time.Second
	time.Sleep(stopped)
	start := time.Now()
	report, err := f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	now, _ := latest(t, f.journal, report.RunID)
	if added := now.ActiveNS - before.ActiveNS; added <= 0 || added > time.Since(start) {
		t.Errorf("the resumed session added %s", added)
	}
}

func TestResumeDollarLimits(t *testing.T) {
	// A call that was cut off has no known cost.
	f := newFlow(t)
	opts := f.options(t, &crash{Journal: f.journal, at: 3, after: true})
	opts.MaxUSD = 1
	report, err, _ := f.deliver(t, context.Background(), opts)
	if !errors.Is(err, errDisk) {
		t.Fatal(err)
	}
	refused(t, f, report.RunID, ResumeOptions{}, "unknown cost")
	refused(t, f, report.RunID, ResumeOptions{MaxUSD: 100, MaxCalls: 100}, "unknown cost")
	if got, err := Load(f.journal, report.RunID); err != nil || got.MeteredUSD != nil || got.Calls[0].CostUSD != nil || got.Calls[0].Billing != "" {
		t.Errorf("loaded %+v, %v", got, err)
	}

	// It takes its place among the calls all the same.
	f = newFlow(t)
	opts = f.options(t, &crash{Journal: f.journal, at: 3, after: true})
	opts.MaxCalls = 1
	report, err, _ = f.deliver(t, context.Background(), opts)
	if !errors.Is(err, errDisk) {
		t.Fatal(err)
	}
	refused(t, f, report.RunID, ResumeOptions{}, "1 model calls were made; raise MaxCalls")

	// Dollars used up.
	f = newFlow(t)
	code := f.coder.Func
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		res, err := code(c, dir, task)
		cost := 1.0
		res.Billing, res.CostUSD = "", &cost
		return res, err
	}
	opts = f.options(t, f.journal)
	opts.MaxUSD = 1
	report, err, _ = f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "cap")
	// The totals restored from the record are those of the run.
	saved, err := Load(f.journal, report.RunID)
	if err != nil || saved.MeteredUSD == nil || report.MeteredUSD == nil ||
		*saved.MeteredUSD != *report.MeteredUSD || !reflect.DeepEqual(saved.Calls, report.Calls) {
		t.Fatalf("loaded %+v, %v; ran %+v", saved, err, report)
	}
	attempts := len(f.coded) + len(f.reviewed)
	refused(t, f, report.RunID, ResumeOptions{}, "metered calls cost $1.0000 of a $1.0000 cap; raise MaxUSD")
	refused(t, f, report.RunID, ResumeOptions{MaxUSD: 0.5}, "lower than")
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxUSD: 10})
	want(t, report, err, OutcomeApproved, "")
	// The resumed run keeps the saved calls and spend, and adds its own.
	n := len(saved.Calls)
	added := len(f.coded) + len(f.reviewed) - attempts
	if added == 0 || len(report.Calls) != n+added || !reflect.DeepEqual(saved.Calls, report.Calls[:n]) {
		t.Fatalf("saved %+v, %d more attempts; resumed %+v", saved.Calls, added, report.Calls)
	}
	spent := *saved.MeteredUSD
	for _, c := range report.Calls[n:] {
		if c.Billing != llm.BillingPlan {
			if c.CostUSD == nil {
				t.Fatalf("a call of unknown cost: %+v", c)
			}
			spent += *c.CostUSD
		}
	}
	if report.MeteredUSD == nil || *report.MeteredUSD != spent || spent != 3 {
		t.Errorf("metered %v, want %v, of calls %+v", report.MeteredUSD, spent, report.Calls)
	}
}

func TestResumeAndAbandonRefuseFinalOutcomes(t *testing.T) {
	for _, outcome := range []Outcome{OutcomeApproved, OutcomeBlocked, OutcomeFailed, OutcomeAbandoned} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newFlow(t)
			var id string
			if outcome == OutcomeAbandoned {
				report, _ := interrupted(t, f)
				id = report.RunID
				if _, err := Abandon(f.journal, id); err != nil {
					t.Fatal(err)
				}
			} else {
				opts := f.options(t, f.journal)
				switch outcome {
				case OutcomeBlocked:
					opts.Checks = []Check{check("false")}
					f.coder.Func = func(_ context.Context, dir string, _ Task) (Result, error) {
						f.coded = append(f.coded, Task{})
						writes("summary.txt", fmt.Sprintln(len(f.coded)))(t, dir)
						return Result{Billing: llm.BillingPlan}, nil
					}
				case OutcomeFailed:
					opts.Checks = []Check{check("sh", "-c", "echo x >>kept.txt")}
				}
				report, err, _ := f.deliver(t, context.Background(), opts)
				want(t, report, err, outcome, "")
				id = report.RunID
			}
			rev := revision(t, f.journal, id)
			final := "is " + string(outcome) + ", which is final"
			resumed := final
			if outcome == OutcomeBlocked {
				resumed = "the run is blocked" // It could be given another round.
			}
			refused(t, f, id, ResumeOptions{MaxCalls: 50}, resumed)
			if _, err := Abandon(f.journal, id); err == nil || !strings.Contains(err.Error(), final) {
				t.Errorf("abandon: %v", err)
			}
			if got := revision(t, f.journal, id); got != rev {
				t.Errorf("revision %d became %d", rev, got)
			}
		})
	}
}

// writeLog records the outcome of every append of one process.
type writeLog struct {
	journal.Journal
	errs []error
}

func (w *writeLog) Append(rec journal.Record) error {
	err := w.Journal.Append(rec)
	w.errs = append(w.errs, err)
	return err
}

// lost expects a process to have stopped at its first conflict.
func lost(t *testing.T, report Report, err error, w *writeLog) {
	t.Helper()
	if !errors.Is(err, journal.ErrConflict) || report.Outcome == OutcomeApproved || report.Commit != "" {
		t.Errorf("report = %+v, err = %v", report, err)
	}
	for i, e := range w.errs {
		if (e != nil) != (i == len(w.errs)-1) {
			t.Errorf("appends %v: want only the last to fail", w.errs)
			break
		}
	}
}

// A second process cannot take over a run whose first one is at work.
func TestResumeWhileTheRunIsAlive(t *testing.T) {
	for _, during := range []string{"coder", "review"} {
		t.Run(during, func(t *testing.T) {
			f := newFlow(t)
			other := flowOf(t, f.checkout, f.base)
			other.journal, other.rounds = f.journal, f.rounds
			tried := false
			takeOver := func() {
				if tried {
					return
				}
				tried = true
				got, err := other.resume(t, context.Background(), runID(t, f.journal), ResumeOptions{})
				if !errors.Is(err, durable.ErrLocked) || got.RunID != "" {
					t.Errorf("%+v: %v", got, err)
				}
			}
			code, review := f.coder.Func, f.reviewer.Func
			if during == "coder" {
				f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
					takeOver()
					return code(c, dir, task)
				}
			} else {
				f.reviewer.Func = func(c context.Context, in ReviewInput) (ReviewResult, error) {
					takeOver()
					return review(c, in)
				}
			}
			report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
			want(t, report, err, OutcomeApproved, "")
			if s, _ := latest(t, f.journal, report.RunID); !tried || len(s.Sessions) != 1 || len(other.coded)+len(other.reviewed) != 0 {
				t.Errorf("recorded %+v", s)
			}
		})
	}
}

// The same session writes the same state at the same time as another would:
// the token still keeps them apart.
func TestSessionsNeverShareARevision(t *testing.T) {
	f := newFlow(t)
	report, _ := interrupted(t, f)
	s, rec := latest(t, f.journal, report.RunID)
	var logs []runLog
	for range 2 {
		logs = append(logs, runLog{journal: f.journal, id: report.RunID, writer: random(16), created: rec.CreatedAt, revision: rec.Revision, last: rec.RevisionID})
	}
	if err := logs[0].append(s); err != nil {
		t.Fatal(err)
	}
	if err := logs[1].append(s); !errors.Is(err, journal.ErrConflict) {
		t.Errorf("err = %v", err)
	}
}

// A run recorded before the round workflow is read and can be abandoned, and is
// refused by Resume before anything is done.
func TestResumeRefusesARunWithoutTheWorkflow(t *testing.T) {
	f := newFlow(t)
	report, _ := interrupted(t, f)
	id := report.RunID
	old := tamper{f.journal, edit(t, func(m map[string]any) {
		delete(m, "round_workflow")
		delete(m, "check_starts")
	})}
	refused(t, f, id, ResumeOptions{Journal: old}, "recorded before the round workflow")
	got, err := Load(old, id)
	if err != nil || got.RunID != id || got.Outcome != OutcomeInterrupted {
		t.Errorf("%+v: %v", got, err)
	}
	if got, err = Abandon(old, id); err != nil || got.Outcome != OutcomeAbandoned {
		t.Errorf("%+v: %v", got, err)
	}
}

func TestAbandonStopsALiveRun(t *testing.T) {
	f := newFlow(t)
	code := f.coder.Func
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		if _, err := Abandon(f.journal, runID(t, f.journal)); err != nil {
			t.Fatal(err)
		}
		return code(c, dir, task)
	}
	w := &writeLog{Journal: f.journal}
	report, err, _ := f.deliver(t, context.Background(), f.options(t, w))
	lost(t, report, err, w)
	if s, _ := latest(t, f.journal, report.RunID); s.Outcome != OutcomeAbandoned {
		t.Errorf("recorded %q", s.Outcome)
	}
}

// tamper returns the latest record with its payload changed.
type tamper struct {
	journal.Journal
	change func([]byte) []byte
}

func (tm tamper) Latest(kind, id string) (journal.Record, error) {
	rec, err := tm.Journal.Latest(kind, id)
	rec.Payload = tm.change(rec.Payload)
	return rec, err
}

func edit(t *testing.T, change func(map[string]any)) func([]byte) []byte {
	return func(payload []byte) []byte {
		var m map[string]any
		if err := json.Unmarshal(payload, &m); err != nil {
			t.Fatal(err)
		}
		change(m)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func object(m map[string]any, key string) map[string]any { return m[key].(map[string]any) }

func element(m map[string]any, key string, i int) map[string]any {
	return m[key].([]any)[i].(map[string]any)
}

func TestResumeRefusesTamperedRecords(t *testing.T) {
	// Dies when round 2 is committed.
	f := newFlow(t)
	report, _, _ := f.deliver(t, context.Background(), f.options(t, &crash{Journal: f.journal, at: 14, after: true}))
	id := report.RunID
	s, _ := latest(t, f.journal, id)
	// A real commit that is not in the run's chain.
	side := gitT(t, f.checkout, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", f.base+"^{tree}", "-p", f.base, "-m", "side")
	round2 := func(commit string) func(map[string]any) {
		return func(m map[string]any) { element(m, "rounds", 1)["commit"] = commit }
	}
	for name, tt := range map[string]struct {
		change func(map[string]any)
		reason string
		loads  bool // Only the repository shows what is wrong.
	}{
		"changed plan":      {func(m map[string]any) { object(m, "plan")["body"] = "Delete everything." }, "new approval", false},
		"commit not chain":  {round2(side), "chain", true},
		"same commit twice": {round2(s.Rounds[0].Commit), "chain", true},
		"missing commit":    {round2(strings.Repeat("a", 40)), "not a commit", true},
		"missing first": {func(m map[string]any) {
			sha := strings.Repeat("a", 40)
			element(m, "rounds", 0)["commit"] = sha
			element(element(m, "rounds", 0), "checks", 0)["commit"] = sha
		}, "chain", true},
		"not a sha":       {round2("HEAD"), "full commit SHA", false},
		"unknown version": {func(m map[string]any) { m["version"] = 2 }, "version 2 is not supported", false},
		"no version":      {func(m map[string]any) { delete(m, "version") }, "not supported", false},
		"unknown field":   {func(m map[string]any) { m["extra"] = true }, "unknown field", false},
		"unknown nested":  {func(m map[string]any) { object(m, "limits")["extra"] = 1 }, "unknown field", false},
		"unknown stage":   {func(m map[string]any) { element(m, "rounds", 0)["stage"] = "done" }, "unknown stage", false},
		"unknown outcome": {func(m map[string]any) { m["outcome"] = "fine" }, "unknown outcome", false},
		"other branch":    {func(m map[string]any) { element(m, "sessions", 0)["branch"] = "main" }, "not one of this run", false},
		"other start":     {func(m map[string]any) { element(m, "sessions", 0)["start"] = side }, "not one of this run", false},
		"no checks":       {func(m map[string]any) { m["checks"] = []any{} }, "no checks", false},
		"false approval":  {func(m map[string]any) { m["outcome"], m["step"] = "approved", "" }, "approved without", false},
		"negative time":   {func(m map[string]any) { m["active_ns"] = -1 }, "out of range", false},
	} {
		t.Run(name, func(t *testing.T) {
			j := tamper{f.journal, edit(t, tt.change)}
			refused(t, f, id, ResumeOptions{Journal: j}, tt.reason)
			if _, err := Load(j, id); (err == nil) != tt.loads {
				t.Errorf("Load: %v", err)
			}
		})
	}
	t.Run("duplicate key", func(t *testing.T) {
		j := tamper{f.journal, func(p []byte) []byte { return append([]byte(`{"Outcome":"",`), p[1:]...) }}
		refused(t, f, id, ResumeOptions{Journal: j}, "twice")
	})
	t.Run("partial clone", func(t *testing.T) {
		gitT(t, f.checkout, "config", "remote.origin.promisor", "true")
		defer gitT(t, f.checkout, "config", "--unset", "remote.origin.promisor")
		refused(t, f, id, ResumeOptions{}, "partial clone")
	})
	t.Run("other origin", func(t *testing.T) {
		url := gitT(t, f.checkout, "config", "remote.origin.url")
		gitT(t, f.checkout, "config", "remote.origin.url", "https://github.com/example/other.git")
		defer gitT(t, f.checkout, "config", "remote.origin.url", url)
		refused(t, f, id, ResumeOptions{}, "not a clone")
	})
	// Untampered, it goes on.
	report, err := f.resume(t, context.Background(), id, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
}

func TestDeliverFinalRecordFails(t *testing.T) {
	f := newFlow(t)
	report, err, _ := f.deliver(t, context.Background(), f.options(t, &crash{Journal: f.journal, at: 28}))
	want(t, report, err, OutcomeStopped, "the disk is gone")
	if report.Commit != "" || !errors.Is(err, errDisk) {
		t.Errorf("report = %+v", report)
	}
	if s, _ := latest(t, f.journal, report.RunID); s.Outcome != "" {
		t.Errorf("recorded %q", s.Outcome)
	}
}

func TestDeliverJournalRequiredAndRunIDs(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, nil)
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "journal is required")
	if _, serr := os.Lstat(opts.Dir); report.RunID != "" || !errors.Is(serr, fs.ErrNotExist) {
		t.Errorf("run %q, %v", report.RunID, serr)
	}
	first, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, first, err, OutcomeApproved, "")
	gitT(t, f.checkout, "worktree", "remove", "--force", first.Worktree.Path)
	gitT(t, f.checkout, "branch", "-D", first.Worktree.Branch)
	second, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, second, err, OutcomeApproved, "")
	prefix := "develop-issue-7-" + planFor(f.base).Digest()[:12] + "-"
	if first.RunID == second.RunID || !strings.HasPrefix(first.RunID, prefix) || !strings.HasPrefix(second.RunID, prefix) {
		t.Errorf("run IDs %q and %q", first.RunID, second.RunID)
	}
}

func TestJournalHoldsNoEnvironment(t *testing.T) {
	const marker = "agency-marker-5f0c1e"
	for _, name := range []string{"AGENCY_MARKER", "GH_TOKEN", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(name, marker)
	}
	f := newFlow(t)
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := f.options(t, j)
	opts.Checks = append([]Check{check("sh", "-c", "env; env >&2")}, opts.Checks...)
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeApproved, "")
	all := snapshot(t, dir)
	if !strings.Contains(all, "PATH=") || strings.Contains(all, marker) {
		t.Errorf("the journal holds the marker, or not the check's output")
	}
}

// A resumed session's checks see the committed bytes of the files that earlier
// rounds changed, as the session that committed them did, and what checkout
// made of the others.
func TestResumeWithCheckoutConversion(t *testing.T) {
	for name, at := range map[string]int{"after round 1": 9, "round 2 committed": 14} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			commitBase(t, r, func(t *testing.T, dir string) {
				writes(".gitattributes", "*.txt eol=crlf\n*.sh eol=crlf\n", "untouched.txt", "base\n")(t, dir)
				write(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\nfalse\n", 0o755)
				if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
					t.Fatal(err)
				}
			})
			f := flowOf(t, r.checkout, r.base)
			code := f.coder.Func
			f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
				if task.Feedback == nil {
					writes("doc.txt", "changed\n", "a new file.txt", "added\n", "run.sh", "#!/bin/sh\nexit 0\n")(t, dir)
				}
				return code(c, dir, task)
			}
			opts := f.options(t, &crash{Journal: f.journal, at: at, after: true})
			opts.Checks = []Check{check("sh", "-c", `cr=$(printf '\r')
for f in doc.txt 'a new file.txt' run.sh kept.txt summary.txt; do
	if grep -q "$cr" "$f"; then echo "converted: $f" >&2; exit 1; fi
done
grep -q "$cr" untouched.txt && ./run.sh && grep -q -e two -e three summary.txt`)}
			report, _, _ := f.deliver(t, context.Background(), opts)
			report, err := f.resume(t, context.Background(), report.RunID, ResumeOptions{})
			want(t, report, err, OutcomeApproved, "")
			dir := report.Worktree.Path
			for file, content := range map[string]string{"doc.txt": "changed\n", "a new file.txt": "added\n",
				"run.sh": "#!/bin/sh\nexit 0\n", "kept.txt": "round one\n", "untouched.txt": "base\r\n"} {
				if got := read(t, filepath.Join(dir, file)); got != content {
					t.Errorf("%s holds %q, want %q", file, got, content)
				}
			}
			if fi, err := os.Stat(filepath.Join(dir, "run.sh")); err != nil || fi.Mode()&0o100 == 0 {
				t.Errorf("run.sh is not executable: %v", err)
			}
		})
	}
}

// A resumed session does not check or review a tree in which a symlink that
// differs from the plan's base is not the symlink that was committed.
func TestResumeSymlinks(t *testing.T) {
	link := func(t *testing.T, dir, target, name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		link, target string // What round 1 commits, if anything.
		noSymlinks   bool
		refused      bool
	}{
		"added, no symlinks":      {link: "new-link", target: "doc.txt", noSymlinks: true, refused: true},
		"retargeted, no symlinks": {link: "base-link", target: "kept.txt", noSymlinks: true, refused: true},
		"added":                   {link: "new-link", target: "doc.txt"},
		"retargeted":              {link: "base-link", target: "kept.txt"},
		"unchanged, no symlinks":  {noSymlinks: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			commitBase(t, r, func(t *testing.T, dir string) { link(t, dir, "doc.txt", "base-link") })
			f := flowOf(t, r.checkout, r.base)
			code := f.coder.Func
			f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
				if task.Feedback == nil && tt.link != "" {
					link(t, dir, tt.target, tt.link)
				}
				return code(c, dir, task)
			}
			checked := filepath.Join(t.TempDir(), "checked")
			opts := f.options(t, &crash{Journal: f.journal, at: 7, after: true}) // Round 1 is committed, not checked.
			opts.Checks = []Check{check("sh", "-c", "touch '"+checked+"'; grep -q -e two -e three summary.txt")}
			report, _, _ := f.deliver(t, context.Background(), opts)
			if _, err := os.Stat(checked); !errors.Is(err, fs.ErrNotExist) || len(f.reviewed) != 0 {
				t.Fatalf("checked or reviewed before the crash: %v, %d reviews", err, len(f.reviewed))
			}
			if tt.noSymlinks {
				gitT(t, f.checkout, "config", "core.symlinks", "false")
			}
			report, err := f.resume(t, context.Background(), report.RunID, ResumeOptions{})
			if tt.refused {
				want(t, report, err, OutcomeStopped, fmt.Sprintf("checkout did not make the symlink %q as committed (core.symlinks?)", tt.link))
				if _, err := os.Stat(checked); !errors.Is(err, fs.ErrNotExist) || len(f.reviewed) != 0 {
					t.Errorf("checked or reviewed: %v, %d reviews", err, len(f.reviewed))
				}
				return
			}
			want(t, report, err, OutcomeApproved, "")
			links := map[string]string{"base-link": "doc.txt"}
			if tt.link != "" {
				links[tt.link] = tt.target
			}
			for name, target := range links {
				path := filepath.Join(report.Worktree.Path, name)
				if tt.noSymlinks {
					if got := read(t, path); got != target {
						t.Errorf("%s holds %q, want %q", name, got, target)
					}
				} else if got, err := os.Readlink(path); err != nil || got != target {
					t.Errorf("%s: link to %q, %v; want %q", name, got, err, target)
				}
			}
		})
	}
}

// A file too large to put back is an error, not written cut short.
func TestResumeRestoreTooLarge(t *testing.T) {
	r := newRig(t)
	commitBase(t, r, writes(".gitattributes", "*.txt eol=crlf\n"))
	f := flowOf(t, r.checkout, r.base)
	report, _, _ := f.deliver(t, context.Background(), f.options(t, &crash{Journal: f.journal, at: 9, after: true}))
	defer func(n int) { maxRestore = n }(maxRestore)
	maxRestore = 4
	report, err := f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeStopped, "put the committed bytes")
	if got := read(t, filepath.Join(report.Worktree.Path, "kept.txt")); got != "round one\r\n" {
		t.Errorf("kept.txt holds %q", got)
	}
}

func TestResumeDeadlineIncludesValidation(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Timeout = 2 * time.Second
	opts.Checks = []Check{check("sleep", "30")}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "longer than 2s")
	s, _ := latest(t, f.journal, report.RunID)
	// A nanosecond is left, which validation uses up.
	refused(t, f, report.RunID, ResumeOptions{Timeout: s.ActiveNS + time.Nanosecond}, "ran out while it was being checked")
}

func TestDeliverDeadlineIncludesValidation(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Timeout = 2 * time.Second
	validated = func() { time.Sleep(opts.Timeout) }
	defer func() { validated = func() {} }()
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "longer than 2s")
	if _, serr := os.Lstat(opts.Dir); report.RunID != "" || runID(t, f.journal) != "" || !errors.Is(serr, fs.ErrNotExist) {
		t.Errorf("run %q, %v", report.RunID, serr)
	}
}

// moveHead moves HEAD of the worktree just before the first checks run.
type moveHead struct {
	journal.Journal
	move func()
	done bool
}

func (m *moveHead) Append(rec journal.Record) error {
	if !m.done && strings.Contains(string(rec.Payload), `"step":"checks"`) {
		m.done = true
		m.move()
	}
	return m.Journal.Append(rec)
}

// A check that ran on another commit is not recorded as one of the round's.
func TestCheckOnAnotherCommitIsNotRecorded(t *testing.T) {
	f := newFlow(t)
	j := &moveHead{Journal: f.journal}
	opts := f.options(t, j)
	j.move = func() {
		gitT(t, opts.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "side")
	}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeFailed, "ran on commit")
	got, err := Load(f.journal, report.RunID)
	if err != nil || len(got.Rounds) != 1 || len(got.Rounds[0].Checks) != 0 {
		t.Errorf("loaded %+v, %v", got, err)
	}
}

func TestRefusesImpossibleRecords(t *testing.T) {
	// Dies when round 3 is approved and that is not yet the outcome.
	f := newFlow(t)
	opts := f.options(t, &crash{Journal: f.journal, at: 27, after: true})
	opts.Checks = append([]Check{check("true")}, opts.Checks...)
	report, _, _ := f.deliver(t, context.Background(), opts)
	id := report.RunID
	if _, err := Load(f.journal, id); err != nil {
		t.Fatal(err)
	}
	type m = map[string]any
	round := func(r m, i int) m { return element(r, "rounds", i) }
	result := func(r m, i, j int) m { return element(round(r, i), "checks", j) }
	approved := func(change func(m)) func(m) {
		return func(r m) {
			r["outcome"] = "approved"
			change(r)
		}
	}
	firstOnly := func(r m, i int) { round(r, i)["checks"] = round(r, i)["checks"].([]any)[:1] }
	for name, tt := range map[string]struct {
		change func(m)
		reason string
	}{
		"too many calls": {func(r m) { object(r, "limits")["max_calls"] = 4 }, "more calls than the limit"},
		"missing calls":  {func(r m) { delete(r, "calls") }, "fewer calls"},
		"bad model":      {func(r m) { element(r, "calls", 0)["model"] = "a b" }, "unusable model name"},
		"bad served":     {func(r m) { element(r, "calls", 0)["served"] = "`x`" }, "unusable model name"},
		"missing checks": {func(r m) { delete(r, "checks") }, "no checks"},
		"too few coder calls": {func(r m) { element(r, "calls", 0)["role"] = "reviewer" },
			"fewer calls"},
		"too few reviewer calls": {func(r m) { element(r, "calls", 4)["role"] = "coder" }, "fewer calls"},
		"coder step, reviewer's call": {func(r m) {
			r["step"] = "coder"
			element(r, "calls", 4)["billing"] = ""
		}, "without its call"},
		"review step, finished call": {func(r m) { r["step"] = "review" }, "without its call"},
		"review step, costed call": {func(r m) {
			r["step"] = "review"
			element(r, "calls", 4)["billing"] = ""
			element(r, "calls", 4)["cost_usd"] = 1
		}, "without its call"},
		"result of another commit": {func(r m) { result(r, 2, 0)["commit"] = round(r, 0)["commit"] }, "of another commit"},
		"verdict of another commit": {func(r m) { object(round(r, 2), "verdict")["commit"] = round(r, 0)["commit"] },
			"verdict is of another commit"},
		"more results than checks": {func(r m) {
			round(r, 2)["checks"] = append(round(r, 2)["checks"].([]any), result(r, 2, 1))
		}, "more results than checks"},
		"results out of order": {func(r m) {
			c := round(r, 2)["checks"].([]any)
			c[0], c[1] = c[1], c[0]
		}, "not of the recorded check"},
		"failed result not last": {func(r m) { result(r, 2, 0)["error"] = "no" }, "went on after"},
		"failed check with a verdict": {func(r m) {
			round(r, 0)["verdict"] = m{"verdict": "APPROVE", "commit": round(r, 0)["commit"], "findings": nil}
			r["calls"] = append(r["calls"].([]any), element(r, "calls", 4))
		}, "verdict after a failed check"},
		"failed check that passed": {func(r m) { result(r, 0, 1)["error"] = "" }, "no failed check"},
		"blocked, check failed":    {func(r m) { result(r, 1, 1)["error"] = "no" }, "without every check passing"},
		"blocked, check not run":   {func(r m) { firstOnly(r, 1) }, "without every check passing"},
		"approved, check not run":  {approved(func(r m) { firstOnly(r, 2) }), "without every check passing"},
		"approved, check failed":   {approved(func(r m) { result(r, 2, 1)["error"] = "no" }), "without every check passing"},
		"approved, blocking finding": {approved(func(r m) {
			object(round(r, 2), "verdict")["findings"] = object(round(r, 1), "verdict")["findings"]
		}), "without an approving review"},
		"approved, pending step":    {approved(func(r m) { r["step"] = "checks" }), "pending step"},
		"interrupted, pending step": {func(r m) { r["outcome"], r["step"] = "interrupted", "checks" }, "pending step"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &crash{Journal: f.journal}
			j := tamper{c, edit(t, tt.change)}
			refused(t, f, id, ResumeOptions{Journal: j}, tt.reason)
			if _, err := Load(j, id); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("Load: %v, want %q", err, tt.reason)
			}
			if _, err := Abandon(j, id); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("Abandon: %v, want %q", err, tt.reason)
			}
			if c.n != 0 {
				t.Errorf("%d appends", c.n)
			}
		})
	}
}

// cutAppend dies inside an append to the file journal at dir: the file under
// revisions/ is there and the record is not.
type cutAppend struct {
	journal.Journal
	t     *testing.T
	dir   string
	at, n int
}

func (c *cutAppend) Append(rec journal.Record) error {
	if err := c.Journal.Append(rec); err != nil {
		return err
	}
	if c.n++; c.n != c.at {
		return nil
	}
	name := fmt.Sprintf("%08d.json", rec.Revision)
	if err := os.Remove(filepath.Join(c.dir, "records", rec.Kind, rec.ID, name)); err != nil {
		c.t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.dir, "revisions", rec.RevisionID+".json")); err != nil {
		c.t.Fatal(err)
	}
	panic(died{})
}

func TestResumeAfterLeftoverRevision(t *testing.T) {
	f := newFlow(t)
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.journal = j
	// The append that starts the coder of round 2.
	if _, _, dead := f.deliver(t, context.Background(), f.options(t, &cutAppend{Journal: j, t: t, dir: dir, at: 10})); !dead {
		t.Fatal("the process did not die")
	}
	id := runID(t, j)
	if rev := revision(t, j, id); rev != 9 {
		t.Fatalf("latest revision %d", rev)
	}
	report, err := f.resume(t, context.Background(), id, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
}

// "Nothing differs from the base" is about the plan's base, not the commit the
// resumed session started from.
func TestResumeComparesWithThePlanBase(t *testing.T) {
	f := newFlow(t)
	report, _, _ := f.deliver(t, context.Background(), f.options(t, &crash{Journal: f.journal, at: 9, after: true}))
	f.coder.Func = func(_ context.Context, dir string, _ Task) (Result, error) {
		for _, name := range []string{"kept.txt", "summary.txt"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		return Result{Billing: llm.BillingPlan}, nil
	}
	report, err := f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeStopped, "nothing differs from the base")
}

func TestResumeCrashesAgain(t *testing.T) {
	f := newFlow(t)
	report, _, _ := f.deliver(t, context.Background(), f.options(t, &crash{Journal: f.journal, at: 14, after: true}))
	id := report.RunID
	dir := filepath.Join(t.TempDir(), "second")
	// Dies once the second worktree is made.
	second, err := f.resume(t, context.Background(), id, ResumeOptions{Dir: dir, Journal: &crash{Journal: f.journal, at: 2, after: true}})
	if !errors.Is(err, errDisk) || second.Worktree.Path != dir {
		t.Fatalf("report = %+v, err = %v", second, err)
	}
	old := snapshot(t, dir)
	report, err = f.resume(t, context.Background(), id, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	if len(report.Sessions) != 3 || !strings.HasSuffix(report.Worktree.Branch, "-r3") || len(report.Rounds) != 3 || snapshot(t, dir) != old {
		t.Errorf("report = %+v", report)
	}
}

func TestAbandonAndLoad(t *testing.T) {
	f := newFlow(t)
	if _, err := Load(f.journal, "develop-none"); !errors.Is(err, journal.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	// A run whose process died.
	c := &crash{Journal: f.journal, at: 14, after: true, panics: true}
	opts := f.options(t, c)
	f.deliver(t, context.Background(), opts)
	id := runID(t, f.journal)
	rev := revision(t, f.journal, id)
	got, err := Load(f.journal, id)
	if err != nil || got.Outcome != "" || !strings.Contains(got.Reason, "has not finished, or its process died") ||
		got.RunID != id || got.Commit != "" || len(got.Rounds) != 2 || len(got.Calls) != 2 || got.PlanDigest != planFor(f.base).Digest() {
		t.Fatalf("loaded %+v, %v", got, err)
	}
	session := Session{Path: opts.Dir, Branch: planFor(f.base).Branch(), Start: f.base, Exists: true}
	if len(got.Sessions) == 1 {
		session.token = got.Sessions[0].token // Random.
	}
	if !slices.Equal(got.Sessions, []Session{session}) || got.Worktree != (Worktree{Path: opts.Dir, Branch: session.Branch, Base: f.base}) {
		t.Errorf("sessions %+v, worktree %+v", got.Sessions, got.Worktree)
	}
	if revision(t, f.journal, id) != rev {
		t.Error("Load wrote")
	}

	// A second session, whose worktree is then deleted.
	dir := filepath.Join(t.TempDir(), "second")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.reviewer.Func = func(context.Context, ReviewInput) (ReviewResult, error) {
		cancel()
		return ReviewResult{}, context.Canceled
	}
	report, err := f.resume(t, ctx, id, ResumeOptions{Dir: dir})
	want(t, report, err, OutcomeInterrupted, "")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	old, refs, trees := snapshot(t, opts.Dir), branches(t, f.checkout), worktrees(t, f.checkout)
	got, err = Abandon(f.journal, id)
	if err != nil || got.Outcome != OutcomeAbandoned || got.Reason == "" || got.RunID != id || len(got.Sessions) != 2 ||
		!got.Sessions[0].Exists || got.Sessions[1].Exists || got.Sessions[1].Path != dir ||
		got.Sessions[1].Start != got.Rounds[1].Commit || got.Worktree.Path != dir {
		t.Fatalf("abandoned %+v, %v", got, err)
	}
	if snapshot(t, opts.Dir) != old || branches(t, f.checkout) != refs || worktrees(t, f.checkout) != trees {
		t.Error("Abandon changed the repository")
	}
	if again, err := Load(f.journal, id); err != nil || again.Outcome != OutcomeAbandoned {
		t.Errorf("loaded %+v, %v", again, err)
	}
	if _, err := Abandon(f.journal, id); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("abandoned twice: %v", err)
	}
	refused(t, f, id, ResumeOptions{}, "abandoned")
}
