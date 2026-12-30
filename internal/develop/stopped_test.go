//go:build unix

package develop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claudecode"
	"github.com/rustyeddy/agency/internal/llm/codex"
)

func TestStoppedRunsResume(t *testing.T) {
	for name, tt := range map[string]struct {
		// stop breaks the first session and returns what mends it.
		stop                func(t *testing.T, f *flow, opts *DeliverOptions) (mend func())
		reason              string
		is                  error
		coded, reviewedMore int // Calls of the resumed session, when it matters.
	}{
		"check not run": {stop: func(t *testing.T, f *flow, opts *DeliverOptions) func() {
			path := filepath.Join(t.TempDir(), "check")
			opts.Checks = []Check{check(path)}
			return func() {
				write(t, path, "#!/bin/sh\ngrep -q -e two -e three summary.txt\n", 0o755)
			}
		}, reason: "could not be run"},
		"coder error": {stop: func(_ *testing.T, f *flow, _ *DeliverOptions) func() {
			work := f.coder.Func
			f.coder.Func = func(context.Context, string, Task) (Result, error) { return Result{}, os.ErrInvalid }
			return func() { f.coder.Func = work }
		}, is: os.ErrInvalid},
		"no change": {stop: func(_ *testing.T, f *flow, _ *DeliverOptions) func() {
			work := f.coder.Func
			f.coder.Func = func(context.Context, string, Task) (Result, error) { return Result{Billing: llm.BillingPlan}, nil }
			return func() { f.coder.Func = work }
		}, reason: "no change"},
		"login refused": {stop: func(_ *testing.T, f *flow, _ *DeliverOptions) func() {
			work := f.coder.Func
			f.coder.Func = func(context.Context, string, Task) (Result, error) {
				return Result{}, llm.MayPass(claudecode.ErrAPIBilling)
			}
			return func() { f.coder.Func = work }
		}, is: llm.ErrRefused},
		// Git cannot rebuild the index to look: that says nothing about the files.
		"git fails while looking": {stop: func(t *testing.T, _ *flow, opts *DeliverOptions) func() {
			flag, good := filepath.Join(t.TempDir(), "locked"), opts.Checks[0].Argv[2]
			opts.Checks = []Check{check("sh", "-c", "test -e '"+flag+"' || { touch '"+flag+`' "$(git rev-parse --git-dir)/index.lock"; }; `+good)}
			return func() {}
		}, reason: "index.lock"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFlow(t)
			opts := f.options(t, f.journal)
			mend := tt.stop(t, f, &opts)
			report, err, _ := f.deliver(t, context.Background(), opts)
			want(t, report, err, OutcomeStopped, tt.reason)
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("err = %v", err)
			}
			mend()
			report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxCalls: 20})
			want(t, report, err, OutcomeApproved, "")
		})
	}
}

func TestUnusableReviewStopsAndIsReviewedAgain(t *testing.T) {
	f := newFlow(t)
	work := f.reviewer.Func
	f.reviewer.Func = func(context.Context, ReviewInput) (ReviewResult, error) {
		return ReviewResult{Answer: "APPROVE", Billing: llm.BillingPlan}, nil
	}
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeStopped, "unusable")
	coded, commit := len(f.coded), report.Rounds[len(report.Rounds)-1].Commit

	var first ReviewInput
	f.reviewer.Func = func(c context.Context, in ReviewInput) (ReviewResult, error) {
		if first.Commit == "" {
			first = in
		}
		return work(c, in)
	}
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxCalls: 20})
	want(t, report, err, OutcomeApproved, "")
	// The committed round is checked and reviewed again, not coded again.
	if first.Commit != commit || len(first.Checks) != 1 || len(f.coded) != coded+1 {
		t.Errorf("reviewed %s with %d checks, want %s; %d coder calls after %d", first.Commit, len(first.Checks), commit, len(f.coded), coded)
	}
}

func TestStopAndResumeKeepFixRounds(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Checks = []Check{check("false")}
	work, calls := f.coder.Func, 0
	f.coder.Func = func(c context.Context, dir string, task Task) (Result, error) {
		if calls++; calls == 3 {
			return Result{}, os.ErrInvalid
		}
		writes("round.txt", fmt.Sprintln(calls))(t, dir)
		return work(c, dir, task)
	}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "")
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeBlocked, "after 2 fix rounds")
	if len(report.Rounds) != maxFixRounds+1 || calls != 4 {
		t.Errorf("%d rounds, %d coder calls", len(report.Rounds), calls)
	}
}

func TestAbandonAStoppedRun(t *testing.T) {
	f := newFlow(t)
	f.coder.Func = func(context.Context, string, Task) (Result, error) { return Result{}, os.ErrInvalid }
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeStopped, "")
	got, err := Abandon(f.journal, report.RunID)
	if err != nil || got.Outcome != OutcomeAbandoned {
		t.Fatalf("%+v %v", got, err)
	}
	refused(t, f, report.RunID, ResumeOptions{}, "final")
}

// A refusal on billing or tool policy is final, whatever else happened.
func TestRefusalOutcomes(t *testing.T) {
	for name, tt := range map[string]struct {
		err       error
		cancelled bool
		want      Outcome
	}{
		"API billing":             {claudecode.ErrAPIBilling, false, OutcomeFailed},
		"extra usage":             {claudecode.ErrExtraUsage, false, OutcomeFailed},
		"tool policy":             {claudecode.ErrToolPolicy, false, OutcomeFailed},
		"tool use":                {codex.ErrToolUse, false, OutcomeFailed},
		"with a quota error":      {errors.Join(claudecode.ErrExtraUsage, llm.ErrQuota), false, OutcomeFailed},
		"cancelled":               {claudecode.ErrExtraUsage, true, OutcomeFailed},
		"may pass":                {llm.MayPass(codex.ErrAPIBilling), false, OutcomeStopped},
		"may pass, cancelled":     {llm.MayPass(codex.ErrToolUse), true, OutcomeInterrupted},
		"may pass, over the plan": {errors.Join(llm.MayPass(claudecode.ErrAPIBilling), llm.ErrQuota), false, OutcomeStopped},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFlow(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.coder.Func = func(context.Context, string, Task) (Result, error) {
				if tt.cancelled {
					cancel()
				}
				return Result{}, tt.err
			}
			report, err, _ := f.deliver(t, ctx, f.options(t, f.journal))
			want(t, report, err, tt.want, "")
			if !tt.want.Resumable() {
				refused(t, f, report.RunID, ResumeOptions{}, "is failed, which is final")
			}
		})
	}
}

// Evidence seen before an interruption is not lost to it.
func TestMovedHeadIsFinalThoughInterrupted(t *testing.T) {
	r := newRig(t)
	flag := filepath.Join(t.TempDir(), "moved")
	r.opts.Checks = []Check{check("sh", "-c", "git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m x; touch '"+flag+"'; sleep 30")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(flag); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	report, err := r.deliver(t, ctx)
	want(t, report, err, OutcomeFailed, "HEAD moved")
}

func TestLeavingTheWorktreeIsFinal(t *testing.T) {
	for name, tt := range map[string]struct {
		act    step
		reason string
	}{
		"detached": {func(t *testing.T, dir string) { gitT(t, dir, "checkout", "-q", "--detach") }, "no longer on branch"},
		"branch deleted": {func(t *testing.T, dir string) {
			gitT(t, dir, "update-ref", "-d", gitT(t, dir, "symbolic-ref", "HEAD"))
		}, "was deleted"},
		"no .git": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
		}, ".git"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.steps = []step{tt.act}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, tt.reason)
		})
	}
}

func TestFailingToLookIsNotFinal(t *testing.T) {
	checkout, base := newCheckout(t)
	wt, err := CreateWorktree(context.Background(), checkout, base, "look", filepath.Join(t.TempDir(), "wt"))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := openTree(context.Background(), wt, base, Identity{})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, look := range map[string]func() error{
		"cancelled": func() error { return tr.intact(cancelled, base) },
		"unreadable .git": func() error {
			path := filepath.Join(wt.Path, ".git")
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Chmod(path, 0o644) }()
			if _, err := os.ReadFile(path); err == nil {
				return os.ErrPermission // Root reads it anyway.
			}
			return tr.onBranch(context.Background(), base)
		},
	} {
		if err := look(); err == nil || isFinal(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What a wrong parent, or a changed file, says does not change.
	err = parentIs("parent "+strings.Repeat("a", 40)+"\n\n", "sha", base)
	if !isFinal(err) || !strings.HasPrefix(err.Error(), "commit sha does not have") {
		t.Errorf("parentIs: %v", err)
	}
}

// The first record after final evidence already says failed: a process that dies
// right after it leaves nothing to resume.
func TestFinalEvidenceIsRecordedAtOnce(t *testing.T) {
	moves := []Check{check("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")}
	for name, tt := range map[string]struct {
		spoil    func(r *rig)
		revision int // The one after the step.
	}{
		"coder refused":    {func(r *rig) { r.coder = FakeCoder{Err: claudecode.ErrExtraUsage} }, 4},
		"check moves HEAD": {func(r *rig) { r.opts.Checks = moves }, 9},
		"reviewer refused": {func(r *rig) { r.reviewer = FakeReviewer{Err: codex.ErrToolUse} }, 11},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			tt.spoil(r)
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, "")
			rec, err := r.opts.Journal.Get(recordKind, report.RunID, tt.revision)
			if err != nil {
				t.Fatal(err)
			}
			var s runState
			if err := decodeState(rec.Payload, &s); err != nil {
				t.Fatal(err)
			}
			if s.Outcome != OutcomeFailed || s.Reason == "" {
				t.Errorf("revision %d has outcome %q, reason %q", tt.revision, s.Outcome, s.Reason)
			}
		})
	}
}

// An unusable answer does not hide what happened to the worktree meanwhile.
func TestUnusableReviewAndChangedWorktreeIsFinal(t *testing.T) {
	r := newRig(t)
	r.reviews = []func(ReviewInput) string{func(ReviewInput) string {
		writes("summary.txt", "changed\n")(t, r.dir)
		return "APPROVE"
	}}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeFailed, "files differ")
	if !strings.Contains(report.Reason, "unusable") {
		t.Errorf("reason = %q", report.Reason)
	}
}

func TestReportSaysWhichWorktreesExist(t *testing.T) {
	r := newRig(t)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	if len(report.Sessions) != 1 || !report.Sessions[0].Exists {
		t.Errorf("sessions = %+v", report.Sessions)
	}
}
