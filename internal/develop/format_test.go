//go:build unix

package develop

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// formatting is a format command that runs script with sh.
func formatting(script string) []Check { return []Check{check("sh", "-c", script)} }

func TestDeliverFormats(t *testing.T) {
	r := newRig(t)
	r.opts.Format = formatting(`printf 'ONE\n' > summary.txt`)
	r.opts.Checks = []Check{check("grep", "ONE", "summary.txt")}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	if got := gitT(t, r.checkout, "cat-file", "blob", report.Commit+":summary.txt"); got != "ONE" {
		t.Errorf("committed %q", got)
	}
	if len(r.tasks) != 1 || len(report.Rounds) != 1 || len(report.Calls) != 2 || !strings.Contains(r.inputs[0].Diff, "+ONE\n") {
		t.Errorf("report = %+v, review input = %+v", report, r.inputs[0])
	}
	got, lerr := Load(r.opts.Journal, report.RunID)
	for _, rounds := range [][]Round{report.Rounds, got.Rounds} {
		if lerr != nil || len(rounds) != 1 || len(rounds[0].Format) != 1 || rounds[0].Format[0].Commit != r.base ||
			rounds[0].Format[0].Err != "" {
			t.Errorf("rounds = %+v, %v", rounds, lerr)
		}
	}
}

func TestDeliverWithoutFormatRecordsNone(t *testing.T) {
	r := newRig(t)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	if _, rec := latest(t, r.opts.Journal, report.RunID); strings.Contains(string(rec.Payload), `"format"`) {
		t.Errorf("payload = %s", rec.Payload)
	}
}

func TestDeliverFormatFails(t *testing.T) {
	for name, first := range map[string]Check{
		"fails":       check("false"),
		"not on PATH": check("no-such-command-agency"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			later := filepath.Join(t.TempDir(), "later")
			r.opts.Format = []Check{first, check("touch", later)}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeApproved, "")
			if got := report.Rounds[0].Format; len(got) != 1 || got[0].Err == "" || len(report.Rounds[0].Checks) != 1 {
				t.Errorf("round = %+v", report.Rounds[0])
			}
			if _, err := os.Stat(later); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the later command ran: %v", err)
			}
		})
	}
}

// With no Podman there is no result; the checks stop the run after the commit.
func TestDeliverFormatCannotRun(t *testing.T) {
	r := newRig(t)
	r.opts.CheckOptions = CheckOptions{Image: "example.com/image", PodmanPath: filepath.Join(t.TempDir(), "none")}
	r.opts.Format = []Check{check("true"), check("true")}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "could not be run")
	round := report.Rounds[0]
	if round.Commit == "" || len(round.Format) != 1 || round.Format[0].ExitCode != -1 || round.Format[0].Commit != r.base ||
		round.Format[0].Err == "" {
		t.Errorf("round = %+v", round)
	}
}

func TestDeliverFormatChangesTooMuch(t *testing.T) {
	for name, tt := range map[string]struct{ script, reason string }{
		"changes": {"echo x >> doc.txt", `"doc.txt"`},
		"adds":    {"echo x > extra.txt", `"extra.txt"`},
		"deletes": {"rm doc.txt", `"doc.txt"`},
		"type":    {"rm summary.txt && ln -s doc.txt summary.txt", `"summary.txt"`},
		"ignored": {"echo x > cache.local", "a format command left new ignored files"},
		"head": {"git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m x",
			"after a format command: HEAD moved"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.steps = []step{writes(".gitignore", "*.local\n", "summary.txt", "one\n")}
			r.opts.Format = formatting(tt.script)
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, tt.reason)
			if report.Rounds[0].Commit != "" || report.Rounds[0].Checks != nil || len(r.inputs) != 0 {
				t.Errorf("round = %+v, %d reviews", report.Rounds[0], len(r.inputs))
			}
		})
	}
}

// What an earlier round changed may be formatted, though the coder left it.
func TestDeliverFormatsEarlierRoundsFile(t *testing.T) {
	r := newRig(t)
	r.steps = []step{writes("summary.txt", "one\n"), writes("other.txt", "two\n")}
	r.reviews = []func(ReviewInput) string{
		func(in ReviewInput) string { return blockedAnswer(in.Commit, "no") },
		func(in ReviewInput) string { return approval(in.Commit) },
	}
	r.opts.Format = formatting("test ! -e other.txt || echo formatted >> summary.txt")
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	if got := gitT(t, r.checkout, "cat-file", "blob", report.Commit+":summary.txt"); got != "one\nformatted" {
		t.Errorf("committed %q", got)
	}
}

func TestDeliverNoChangeIsNotFormatted(t *testing.T) {
	r := newRig(t)
	r.steps = nil
	ran := filepath.Join(t.TempDir(), "ran")
	r.opts.Format = []Check{check("touch", ran)}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "no change")
	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) || report.Rounds[0].Format != nil {
		t.Errorf("formatted: %v, %+v", err, report.Rounds[0])
	}
}

func TestResumeInterruptedFormat(t *testing.T) {
	f := newFlow(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	flag := filepath.Join(t.TempDir(), "started")
	opts := f.options(t, f.journal)
	opts.Format = formatting("test -e '" + flag + "' || { touch '" + flag + "'; sleep 30; }; echo formatted >> kept.txt")
	done := make(chan struct{})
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
	cancel()
	<-done
	want(t, report, err, OutcomeInterrupted, "")
	got, err := Load(f.journal, report.RunID)
	if err != nil || len(got.Rounds) != 1 || got.Rounds[0].Commit != "" || len(got.Rounds[0].Format) != 1 {
		t.Fatalf("loaded %+v, %v", got, err)
	}
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{})
	want(t, report, err, OutcomeApproved, "")
	if got := gitT(t, f.checkout, "cat-file", "blob", report.Rounds[0].Commit+":kept.txt"); got != "round one\nformatted" {
		t.Errorf("committed %q", got)
	}
}

func TestRefusesImpossibleFormatResults(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Format = []Check{check("true"), check("true", "again")}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeApproved, "")
	if _, err := Load(f.journal, report.RunID); err != nil {
		t.Fatal(err)
	}
	type m = map[string]any
	round := func(r m, i int) m { return element(r, "rounds", i) }
	result := func(r m, i, j int) m { return element(round(r, i), "format", j) }
	for name, tt := range map[string]struct {
		change func(m)
		reason string
	}{
		"more results than commands": {func(r m) {
			round(r, 0)["format"] = append(round(r, 0)["format"].([]any), result(r, 0, 1))
		}, "more format results than commands"},
		"other command":   {func(r m) { result(r, 0, 1)["argv"] = []any{"false"} }, "not of the recorded command"},
		"after a failure": {func(r m) { result(r, 0, 0)["error"] = "no" }, "went on after"},
		"after an exit":   {func(r m) { result(r, 0, 0)["exit_code"] = 1 }, "went on after"},
		"own commit":      {func(r m) { result(r, 0, 0)["commit"] = round(r, 0)["commit"] }, "of another commit"},
		"the base, later": {func(r m) { result(r, 1, 0)["commit"] = f.base }, "of another commit"},
	} {
		t.Run(name, func(t *testing.T) {
			j := tamper{f.journal, edit(t, tt.change)}
			if _, err := Load(j, report.RunID); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("Load: %v, want %q", err, tt.reason)
			}
		})
	}
}
