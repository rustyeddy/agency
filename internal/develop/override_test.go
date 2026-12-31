package develop

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

// blockedState is a run that the review of its one commit blocked.
func blockedState() runState {
	plan := Plan{Repo: "acme/tiny", Issue: 7, Base: strings.Repeat("a", 40), Body: "plan"}
	head := strings.Repeat("b", 40)
	return runState{
		Plan:         storedPlan(plan),
		Approval:     storedApproval{PlanDigest: plan.Digest(), Approver: "someone", ApprovedAt: time.Now().UTC()},
		Checks:       []storedCheck{{Argv: []string{"one"}}, {Argv: []string{"two"}}},
		CheckOptions: storedCheckOptions{Host: true},
		Limits:       storedLimits{MaxCalls: 6, Timeout: time.Hour},
		Sessions:     []storedSession{{Path: "/nowhere", Branch: sessionBranch(plan, 1), Start: plan.Base, Token: "t"}},
		Rounds: []storedRound{{Stage: stageBlocked, Commit: head,
			Checks: []storedResult{{Argv: []string{"one"}, Commit: head}, {Argv: []string{"two"}, Commit: head}},
			Verdict: &Verdict{Verdict: VerdictBlocked, Commit: head, Findings: []Finding{
				{Blocking: true, Path: "a", Line: 1, Problem: "wrong"}, {Problem: "nit"}, {Blocking: true, Problem: "worse"}}}}},
		Calls:   []storedCall{{Role: "coder"}, {Role: "reviewer"}},
		Outcome: OutcomeBlocked, Reason: "blocked",
	}
}

const overrideRun = "develop-issue-7-x"

func recordState(t *testing.T, s runState) (*journal.Files, *runLog) {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := &runLog{journal: j, id: overrideRun, writer: "w", created: time.Now().UTC()}
	if err := log.append(s); err != nil {
		t.Fatal(err)
	}
	return j, log
}

func revisionOf(t *testing.T, j journal.Journal) int {
	t.Helper()
	rec, err := j.Latest(recordKind, overrideRun)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Revision
}

func TestOverride(t *testing.T) {
	j, _ := recordState(t, blockedState())
	plan, err := PlanOverride(j, overrideRun, "op", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	if revisionOf(t, j) != 1 || len(plan.Findings) != 2 || len(plan.Checks) != 2 || plan.Commit != strings.Repeat("b", 40) {
		t.Fatalf("%+v", plan)
	}
	for name, c := range map[string][3]string{
		"another reason":   {"op", "other", plan.Digest()},
		"another operator": {"other", "accepted", plan.Digest()},
		"no digest":        {"op", "accepted", ""},
	} {
		if _, err := ApplyOverride(j, overrideRun, c[0], c[1], c[2]); !errors.Is(err, ErrOverrideDigest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if revisionOf(t, j) != 1 {
		t.Fatal("a refusal wrote")
	}

	report, err := ApplyOverride(j, overrideRun, "op", "accepted", plan.Digest())
	if err != nil {
		t.Fatal(err)
	}
	loadedReport, err := Load(j, overrideRun)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []Report{report, loadedReport} {
		v, o := r.Rounds[0].Verdict, r.Override
		if r.Outcome != OutcomeApproved || r.Commit != plan.Commit || r.Reason != "blocked" || v.Verdict != VerdictBlocked ||
			len(v.Findings) != 3 || o == nil || o.Operator != "op" || o.Reason != "accepted" || o.Round != 1 ||
			o.At.IsZero() || !slices.Equal(o.Findings, plan.Findings) {
			t.Fatalf("%+v %+v", r, o)
		}
	}
	if _, err := ApplyOverride(j, overrideRun, "op", "accepted", plan.Digest()); err == nil || revisionOf(t, j) != 2 {
		t.Errorf("overridden twice: %v", err)
	}
}

// The digest is of one revision of the record.
func TestOverridePinsTheRevision(t *testing.T) {
	j, log := recordState(t, blockedState())
	plan, err := PlanOverride(j, overrideRun, "op", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	if err := log.append(blockedState()); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyOverride(j, overrideRun, "op", "accepted", plan.Digest()); !errors.Is(err, ErrOverrideDigest) {
		t.Errorf("%v", err)
	}
}

func TestOverrideRefuses(t *testing.T) {
	other := strings.Repeat("c", 40)
	for name, change := range map[string]func(s *runState){
		"stopped": func(s *runState) { s.Outcome = OutcomeStopped },
		"failed":  func(s *runState) { s.Outcome = OutcomeFailed },
		"no outcome": func(s *runState) {
			s.Outcome = ""
		},
		"a failed check": func(s *runState) {
			r := &s.Rounds[0]
			r.Stage, r.Verdict, r.Checks[1].Err, r.Checks[1].ExitCode = stageCheckFailed, nil, "failed", 1
		},
		"a nonzero exit":      func(s *runState) { s.Rounds[0].Checks[1].ExitCode = 1 },
		"a missing check":     func(s *runState) { s.Rounds[0].Checks = s.Rounds[0].Checks[:1] },
		"another command":     func(s *runState) { s.Rounds[0].Checks[0].Argv = []string{"two"} },
		"a check elsewhere":   func(s *runState) { s.Rounds[0].Checks[0].Commit = other },
		"a verdict elsewhere": func(s *runState) { s.Rounds[0].Verdict.Commit = other },
		"an approving verdict": func(s *runState) {
			s.Rounds[0].Verdict.Verdict = VerdictApprove
		},
		"a later unfinished round": func(s *runState) { s.Rounds = append(s.Rounds, storedRound{}) },
	} {
		s := blockedState()
		change(&s)
		j, _ := recordState(t, s)
		if _, err := PlanOverride(j, overrideRun, "op", "accepted"); err == nil {
			t.Errorf("%s: planned", name)
		}
	}
	j, _ := recordState(t, blockedState())
	for _, c := range [][2]string{{" ", "why"}, {"op", "\n\t"}, {"op", "\xff"}} {
		if _, err := PlanOverride(j, overrideRun, c[0], c[1]); err == nil {
			t.Errorf("%q: planned", c)
		}
	}
}

// A record with an override that is not of its review is not read.
func TestOverrideRecordIsStrict(t *testing.T) {
	for name, change := range map[string]func(s *runState){
		"a blocked outcome": func(s *runState) { s.Outcome = OutcomeBlocked },
		"no operator":       func(s *runState) { s.Override.Operator = " " },
		"no reason":         func(s *runState) { s.Override.Reason = "" },
		"no time":           func(s *runState) { s.Override.At = time.Time{} },
		"another commit":    func(s *runState) { s.Override.Commit = strings.Repeat("c", 40) },
		"another round":     func(s *runState) { s.Override.Round = 2 },
		"a finding left":    func(s *runState) { s.Override.Findings = s.Override.Findings[:1] },
		"a changed finding": func(s *runState) { s.Override.Findings[0].Problem = "mild" },
		"a failed check":    func(s *runState) { s.Rounds[0].Checks[0].ExitCode = 1 },
		"no override":       func(s *runState) { s.Override = nil },
	} {
		s := blockedState()
		s.Outcome = OutcomeApproved
		s.Override = &Override{Operator: "op", Reason: "why", At: time.Now().UTC(), Commit: s.Rounds[0].Commit, Round: 1,
			Findings: blocking(s.Rounds[0].Verdict.Findings)}
		if err := s.validate(); err != nil {
			t.Fatal(err)
		}
		change(&s)
		j, _ := recordState(t, s)
		if _, err := Load(j, overrideRun); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}
