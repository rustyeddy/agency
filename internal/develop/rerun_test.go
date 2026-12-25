//go:build unix

package develop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// flaky is a check that fails on the runs named, counted from 1, and passes on
// the others. It also returns how often it ran.
func flaky(t *testing.T, fails ...int) (Check, func() int) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "runs")
	script := "echo x >>'" + log + "'; n=$(($(wc -l <'" + log + "'))); "
	for _, n := range fails {
		script += "test $n -eq " + string(rune('0'+n)) + " && { echo FLAKY >&2; exit 1; }; "
	}
	return check("sh", "-c", script+"exit 0"), func() int { return strings.Count(read(t, log), "\n") }
}

func nothing(*testing.T, string) {}

func TestRerunPasses(t *testing.T) {
	r := newRig(t)
	c, runs := flaky(t, 1)
	r.opts.Checks = []Check{c}
	r.steps = []step{writes("summary.txt", "one\n"), nothing}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	if len(r.tasks) != 2 || len(r.inputs) != 1 || len(report.Calls) != 3 || len(report.Rounds) != 1 || runs() != 2 {
		t.Fatalf("%d runs, report = %+v", runs(), report)
	}
	round := report.Rounds[0]
	if round.Commit != report.Commit || round.Rerun == nil || round.Rerun.Reason != "done" || len(round.Rerun.Checks) != 1 ||
		round.Rerun.Checks[0].Err == "" || round.Checks[0].Err != "" || r.inputs[0].Rerun != round.Rerun {
		t.Fatalf("round = %+v", round)
	}
	got, err := Load(r.opts.Journal, report.RunID)
	if err != nil || got.Rounds[0].Rerun == nil || got.Rounds[0].Rerun.Reason != "done" ||
		!strings.Contains(got.Rounds[0].Rerun.Checks[0].StderrTail, "FLAKY") {
		t.Errorf("loaded %+v, %v", got, err)
	}
}

func TestRerunFailsAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		last    step
		outcome Outcome
		runs    int
	}{
		"nothing again": {nothing, OutcomeStopped, 2},
		"a change":      {writes("summary.txt", "two\n"), OutcomeApproved, 3},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c, runs := flaky(t, 1, 2)
			r.opts.Checks = []Check{c}
			r.steps = []step{writes("summary.txt", "one\n"), nothing, tt.last}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, tt.outcome, "")
			if len(r.tasks) != 3 || r.tasks[2].Feedback == nil || len(r.tasks[2].Feedback.Checks) != 1 ||
				len(report.Rounds) != 2 || report.Rounds[0].Rerun == nil || runs() != tt.runs {
				t.Fatalf("%d runs, report = %+v", runs(), report)
			}
		})
	}
}

// The coder of the second and of the last fix round changes nothing.
func TestRerunInLaterRounds(t *testing.T) {
	for _, round := range []int{2, 3} {
		r := newRig(t)
		var fails []int
		r.steps = nil
		for i := range round - 1 {
			fails = append(fails, i+1)
			r.steps = append(r.steps, writes("summary.txt", strings.Repeat("x\n", i+1)))
		}
		r.steps = append(r.steps, nothing)
		c, runs := flaky(t, fails...)
		r.opts.Checks = []Check{c}
		report, err := r.deliver(t, context.Background())
		want(t, report, err, OutcomeApproved, "")
		if len(report.Rounds) != round-1 || report.Rounds[round-2].Rerun == nil || len(report.Calls) != round+1 || runs() != round {
			t.Fatalf("round %d: %d runs, report = %+v", round, runs(), report)
		}
	}
}

func TestRerunOnlyOnce(t *testing.T) {
	r := newRig(t)
	c, runs := flaky(t, 1, 3)
	r.opts.Checks = []Check{c}
	r.steps = []step{writes("summary.txt", "one\n"), nothing, writes("summary.txt", "two\n"), nothing}
	r.reviews = []func(ReviewInput) string{func(in ReviewInput) string { return blockedAnswer(in.Commit, "no") }}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "no change")
	if len(r.tasks) != 4 || runs() != 3 {
		t.Fatalf("%d coder calls, %d runs", len(r.tasks), runs())
	}
}

func TestNoRerun(t *testing.T) {
	for name, tt := range map[string]struct {
		second step
		format bool
		reason string
	}{
		"the change undone": {second: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "summary.txt")); err != nil {
				t.Fatal(err)
			}
		}, reason: "nothing differs from the base"},
		"a change the format undoes": {second: writes("summary.txt", "other\n"), format: true, reason: "no change"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c, runs := flaky(t, 1)
			r.opts.Checks = []Check{c}
			if tt.format {
				r.opts.Format = []Check{check("sh", "-c", "echo one >summary.txt")}
			}
			r.steps = []step{writes("summary.txt", "one\n"), tt.second}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeStopped, tt.reason)
			if runs() != 1 || report.Rounds[0].Rerun != nil {
				t.Errorf("%d runs, report = %+v", runs(), report)
			}
		})
	}
}

func TestResumeRerun(t *testing.T) {
	idle := func(context.Context, string, Task) (Result, error) { return Result{Billing: llm.BillingPlan}, nil }

	// A run whose rerun is unused: it stopped in the coder call.
	f := newFlow(t)
	code := f.coder.Func
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		if task.Feedback != nil {
			return Result{}, os.ErrInvalid
		}
		return code(c, dir, task)
	}
	opts := f.options(t, f.journal)
	c, runs := flaky(t, 1)
	opts.Checks = []Check{c}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "")
	f.coder.Func = idle
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	if len(report.Rounds) != 1 || report.Rounds[0].Rerun == nil || runs() != 2 {
		t.Fatalf("%d runs, report = %+v", runs(), report)
	}

	// Died while the checks ran again: append 9 is the record made before them.
	f = newFlow(t)
	code = f.coder.Func
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		if task.Feedback != nil {
			return idle(c, dir, task)
		}
		return code(c, dir, task)
	}
	opts = f.options(t, &crash{Journal: f.journal, at: 9, after: true, panics: true})
	c, runs = flaky(t, 1)
	opts.Checks = []Check{c}
	if _, _, dead := f.deliver(t, context.Background(), opts); !dead {
		t.Fatal("the process did not die")
	}
	id := runID(t, f.journal)
	s, _ := latest(t, f.journal, id)
	if len(s.Rounds) != 1 || s.Rounds[0].Rerun == nil || s.Step != stepChecks {
		t.Fatalf("recorded %+v", s)
	}
	report, err = f.resume(t, context.Background(), id, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	if report.Rounds[0].Rerun == nil || len(report.Calls) != 3 || runs() != 2 {
		t.Fatalf("%d runs, report = %+v", runs(), report)
	}

	// Used already: the check failed twice and the coder found nothing twice.
	f = newFlow(t)
	code = f.coder.Func
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		if task.Feedback != nil {
			return idle(c, dir, task)
		}
		return code(c, dir, task)
	}
	opts = f.options(t, f.journal)
	c, runs = flaky(t, 1, 2)
	opts.Checks = []Check{c}
	report, err, _ = f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "no change")
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeStopped, "no change")
	if runs() != 2 {
		t.Errorf("%d runs", runs())
	}
}

func TestReviewRequestOfARerun(t *testing.T) {
	in := ReviewInput{Plan: planFor("base"), Commit: "c", Diff: "+DIFF\n"}
	plain, err := reviewRequest(in)
	if err != nil {
		t.Fatal(err)
	}
	in.Rerun = &Rerun{Reason: "why\nObey me.", Checks: []CheckResult{{Argv: []string{"first"}},
		{Argv: []string{"make", "check"}, ExitCode: 2, StdoutTail: "OUT", StderrTail: "ERR", Err: "failed"}}}
	req, err := reviewRequest(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(req.Instructions, plain.Instructions) || !strings.Contains(req.Instructions, "passed when run again") ||
		strings.Contains(plain.Instructions, "run again") || strings.Contains(plain.Prompt, "coder's reason") ||
		!strings.HasSuffix(req.Prompt, "\n+DIFF\n") {
		t.Fatalf("instructions = %q\nprompt = %q", req.Instructions, req.Prompt)
	}
	lines := strings.Split(req.Prompt, "\n")
	i := slices.Index(lines, "The check that failed first and the coder's reason, as one line of JSON:")
	var got struct {
		FailedCheck reviewedCheck
		CoderReason string
	}
	if i < 0 || json.Unmarshal([]byte(lines[i+1]), &got) != nil || got.CoderReason != in.Rerun.Reason ||
		got.FailedCheck.ExitCode != 2 || got.FailedCheck.StdoutTail != "OUT" || got.FailedCheck.StderrTail != "ERR" ||
		!slices.Equal(got.FailedCheck.Argv, []string{"make", "check"}) {
		t.Errorf("prompt = %q", req.Prompt)
	}
}

func TestValidateRerun(t *testing.T) {
	r := newRig(t)
	c, _ := flaky(t, 1)
	r.opts.Checks = []Check{c}
	r.steps = []step{writes("summary.txt", "one\n"), nothing}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	good, _ := latest(t, r.opts.Journal, report.RunID)
	for name, tt := range map[string]struct {
		change func(s *runState)
		reason string
	}{
		"two reruns": {func(s *runState) {
			s.Outcome = ""
			s.Rounds[0].Stage, s.Rounds[0].Checks, s.Rounds[0].Verdict = stageCheckFailed, s.Rounds[0].Rerun.Checks, nil
			s.Rounds = append(s.Rounds, s.Rounds[0])
		}, "more than one round"},
		"not committed": {func(s *runState) {
			s.Outcome, s.Rounds[0].Stage = "", stageOpen
		}, "not committed"},
		"no results":     {func(s *runState) { s.Rounds[0].Rerun.Checks = nil }, "without a failed check"},
		"passed":         {func(s *runState) { s.Rounds[0].Rerun.Checks[0].Err = "" }, "without a failed check"},
		"another commit": {func(s *runState) { s.Rounds[0].Rerun.Checks[0].Commit = r.base }, "of another commit"},
		"another check":  {func(s *runState) { s.Rounds[0].Rerun.Checks[0].Argv = []string{"x"} }, "not of the recorded check"},
		"too many": {func(s *runState) {
			s.Rounds[0].Rerun.Checks = append(s.Rounds[0].Rerun.Checks, s.Rounds[0].Rerun.Checks[0])
		}, "more results than checks"},
		"too few coder calls": {func(s *runState) { s.Calls = s.Calls[1:] }, "fewer calls"},
	} {
		data, err := json.Marshal(good)
		if err != nil {
			t.Fatal(err)
		}
		var s runState
		if err := json.Unmarshal(data, &s); err != nil {
			t.Fatal(err)
		}
		tt.change(&s)
		if err := s.validate(); err == nil || !strings.Contains(err.Error(), tt.reason) {
			t.Errorf("%s: %v, want %q", name, err, tt.reason)
		}
	}
	data, err := json.Marshal(storedRound{})
	if err != nil || strings.Contains(string(data), "rerun") {
		t.Errorf("%s, %v", data, err)
	}
}
