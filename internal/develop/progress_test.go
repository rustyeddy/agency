//go:build unix

package develop

import (
	"context"
	"reflect"
	"slices"
	"testing"
)

// gather returns a Progress that appends to events, with the elapsed times,
// which vary, cleared.
func gather(t *testing.T, events *[]Event) func(Event) {
	return func(e Event) {
		if end, ok := e.(StageEnded); ok {
			if end.Elapsed < 0 {
				t.Errorf("elapsed %s", end.Elapsed)
			}
			end.Elapsed = 0
			e = end
		}
		*events = append(*events, e)
	}
}

// reported reports whether events holds want.
func reported(events []Event, want Event) bool {
	return slices.ContainsFunc(events, func(e Event) bool { return reflect.DeepEqual(e, want) })
}

func TestDeliverProgress(t *testing.T) {
	r := newRig(t)
	var events []Event
	r.opts.Progress = gather(t, &events)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	argv := []string{"true"}
	expected := []Event{
		StageStarted{Round: 1, Stage: StageCoder},
		StageEnded{Round: 1, Stage: StageCoder},
		Committed{Round: 1, Commit: report.Commit},
		StageStarted{Round: 1, Stage: StageCheck, Argv: argv},
		StageEnded{Round: 1, Stage: StageCheck, Argv: argv},
		StageStarted{Round: 1, Stage: StageReviewer},
		StageEnded{Round: 1, Stage: StageReviewer},
		Reviewed{Round: 1, Verdict: VerdictApprove},
	}
	if !reflect.DeepEqual(events, expected) {
		t.Errorf("events:\n%#v\nwant:\n%#v", events, expected)
	}
}

func TestDeliverProgressOfAFailedCheck(t *testing.T) {
	r := newRig(t)
	argv := []string{"grep", "two", "summary.txt"}
	r.opts.Checks = []Check{check(argv...)}
	var events []Event
	r.opts.Progress = gather(t, &events)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	failed := slices.IndexFunc(events, func(e Event) bool {
		return reflect.DeepEqual(e, StageEnded{Round: 1, Stage: StageCheck, Argv: argv, Failed: true})
	})
	if failed < 0 || failed+1 >= len(events) || !reflect.DeepEqual(events[failed+1], StageStarted{Round: 2, Stage: StageCoder}) {
		t.Fatalf("events: %#v", events)
	}
	if !reported(events, Committed{Round: 2, Commit: report.Commit}) || !reported(events, Reviewed{Round: 2, Verdict: VerdictApprove}) {
		t.Errorf("events: %#v", events)
	}
}

func TestDeliverProgressOfFormat(t *testing.T) {
	r := newRig(t)
	r.opts.Format = formatting("true")
	var events []Event
	r.opts.Progress = gather(t, &events)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	argv := []string{"sh", "-c", "true"}
	if !reported(events, StageStarted{Round: 1, Stage: StageFormat, Argv: argv}) ||
		!reported(events, StageEnded{Round: 1, Stage: StageFormat, Argv: argv}) {
		t.Errorf("events: %#v", events)
	}
}

func TestModelOf(t *testing.T) {
	for _, tt := range []struct {
		agent any
		want  string
	}{
		{&ClaudeCoder{}, defaultCoderModel},
		{&ClaudeCoder{Model: "a-coder"}, "a-coder"},
		{CodexReviewer{}, defaultReviewerModel},
		{&CodexReviewer{Model: "a-reviewer"}, "a-reviewer"},
		{FakeCoder{}, ""},
		{FakeReviewer{}, ""},
	} {
		if got := modelOf(tt.agent); got != tt.want {
			t.Errorf("%#v: %q, want %q", tt.agent, got, tt.want)
		}
	}
}
