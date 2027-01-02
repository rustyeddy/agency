//go:build unix

package flowrun

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/workflow"
)

// copyDir copies the journal directory, which leaves what a process killed at
// this moment would. It may be called from any goroutine.
func copyDir(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Error(err)
	}
}

// copying is a journal that calls do before or after it stores a record.
type copying struct {
	journal.Journal
	when   func(journal.Record) bool
	before bool
	do     func()
}

func (c copying) Append(r journal.Record) error {
	match := c.when(r)
	if match && c.before {
		c.do()
	}
	err := c.Journal.Append(r)
	if match && !c.before {
		c.do()
	}
	return err
}

// again is the options that resume a run of o in the journal dir.
func again(o Options, dir string) Options {
	o.Journal, o.Workflow, o.Input = dir, "", nil
	o.Progress, o.wrapJournal = nil, nil
	o.Approve = decide("granted")
	return o
}

func onlyRun(t *testing.T, dir string) string {
	t.Helper()
	ids := records(t, dir, "run")
	if len(ids) != 1 {
		t.Fatalf("runs = %v", ids)
	}
	return ids[0]
}

func revisions(t *testing.T, dir, kind, id string) int {
	t.Helper()
	j, err := journal.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := j.Latest(kind, id)
	if err != nil {
		t.Fatal(err)
	}
	return r.Revision
}

// finished checks a resumed run of reviewStates that went straight to done.
func finished(t *testing.T, res Result, err error) {
	t.Helper()
	if err != nil || res.Status != "finished" || res.FinalState != "done" || res.Steps != 3 || len(res.Outputs) != 3 {
		t.Fatalf("%+v, %v", res, err)
	}
	if !strings.Contains(string(res.Outputs["drafting"]), "DRAFT-ONE") {
		t.Errorf("drafting = %s", res.Outputs["drafting"])
	}
}

func happy(t *testing.T) *models {
	t.Helper()
	return newModels(t, answer("ready", "r", "DRAFT-ONE"), answer("passed", "r", ""))
}

func TestResumeAfterAKillDuringAnApproval(t *testing.T) {
	m := happy(t)
	o := options(t, load(t, spec{}), m)
	o.Input = []byte(`"the topic"`)
	dir := filepath.Join(t.TempDir(), "copy")
	o.Approve = func(context.Context, Approval) (Decision, error) {
		copyDir(t, o.Journal, dir)
		return Decision{Outcome: "granted"}, nil
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	id := onlyRun(t, dir)

	r := again(o, dir)
	asked := 0
	r.Approve = func(_ context.Context, a Approval) (Decision, error) {
		asked++
		if a.Step != 3 || len(a.Outputs) != 2 || string(a.Input) != `"the topic"` {
			t.Errorf("approval = %+v", a)
		}
		return Decision{Outcome: "granted"}, nil
	}
	res, err := Resume(context.Background(), id, r)
	finished(t, res, err)
	if asked != 1 || m.calls() != 2 || res.RunID != id {
		t.Errorf("asked %d, %d calls, %+v", asked, m.calls(), res)
	}
	first, running, last := payload(t, dir, "run", id, 1), payload(t, dir, "run", id, 2), payload(t, dir, "run", id, 3)
	if first["bundle"] == nil || first["input"] != "the topic" {
		t.Errorf("first = %v", first)
	}
	if running["status"] != "running" || last["status"] != "finished" || revisions(t, dir, "run", id) != 3 {
		t.Errorf("running = %v, last = %v", running, last)
	}
	for _, p := range []map[string]any{running, last} {
		if p["bundle"] != nil || p["input"] != nil || p["objective"] != "the topic" || p["started_at"] != first["started_at"] {
			t.Errorf("run = %v", p)
		}
	}
	// The first session's time is unknown.
	if last["elapsed_ns"] != nil {
		t.Errorf("last = %v", last)
	}
}

func TestResumeAfterAKillDuringAnAgentCall(t *testing.T) {
	m := happy(t)
	o := options(t, load(t, spec{}), m)
	dir := filepath.Join(t.TempDir(), "copy")
	m.reply = func(n int, _ *http.Request) string {
		if n == 0 {
			return answer("ready", "r", "DRAFT-ONE")
		}
		if n == 1 {
			copyDir(t, o.Journal, dir)
		}
		return answer("passed", "r", "")
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	res, err := Resume(context.Background(), onlyRun(t, dir), again(o, dir))
	finished(t, res, err)
	if m.calls() != 3 || !strings.Contains(m.sent[2].system, "REVIEWER-INSTRUCTIONS") {
		t.Errorf("%d calls", m.calls())
	}
}

func TestResumeAfterAKillBetweenTheStepRecordAndTheCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		step  string
		calls int // Of the resumed run.
		asked int
	}{
		"agent":    {"1", 1, 1},
		"approval": {"3", 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			m := happy(t)
			// The resumed run of the agent case calls only the reviewer.
			o := options(t, load(t, spec{}), m)
			dir := filepath.Join(t.TempDir(), "copy")
			o.wrapJournal = func(j journal.Journal) journal.Journal {
				return copying{Journal: j, do: func() { copyDir(t, o.Journal, dir) }, when: func(r journal.Record) bool {
					return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-"+tc.step)
				}}
			}
			if _, err := Run(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			id := onlyRun(t, dir)
			before := m.calls()
			r := again(o, dir)
			asked := 0
			r.Approve = func(context.Context, Approval) (Decision, error) {
				asked++
				return Decision{Outcome: "granted"}, nil
			}
			res, err := Resume(context.Background(), id, r)
			finished(t, res, err)
			if m.calls()-before != tc.calls || asked != tc.asked {
				t.Errorf("%d calls, asked %d", m.calls()-before, asked)
			}
			if n := revisions(t, dir, "step", id+"/step-"+tc.step); n != 1 {
				t.Errorf("step has %d revisions", n)
			}
		})
	}
}

func TestResumeAfterAKillAtTheEdgesOfARun(t *testing.T) {
	for name, tc := range map[string]struct {
		revision int // Of the run record.
		before   bool
		state    string
		calls    int // Of the resumed run.
		last     int // Revision of the finished run record.
	}{
		"before the instance exists": {1, false, "", 2, 3},
		// The saved state is an end state, so only the final record is written.
		"before the final record": {2, true, "done", 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			m := happy(t)
			m.reply = func(n int, _ *http.Request) string {
				if n%2 == 0 {
					return answer("ready", "r", "DRAFT-ONE")
				}
				return answer("passed", "r", "")
			}
			o := options(t, load(t, spec{}), m)
			dir := filepath.Join(t.TempDir(), "copy")
			o.wrapJournal = func(j journal.Journal) journal.Journal {
				return copying{Journal: j, before: tc.before, do: func() { copyDir(t, o.Journal, dir) },
					when: func(r journal.Record) bool { return r.Kind == "run" && r.Revision == tc.revision }}
			}
			if _, err := Run(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			id := onlyRun(t, dir)
			s, err := Load(dir, id)
			if err != nil || s.Status != "running" || s.State != tc.state || !s.NeedsApproval {
				t.Fatalf("%+v, %v", s, err)
			}
			before := m.calls()
			r := again(o, dir)
			if tc.calls == 0 {
				r.Approve = func(context.Context, Approval) (Decision, error) {
					t.Error("asked again")
					return Decision{}, ErrNotAnswered
				}
			}
			res, err := Resume(context.Background(), id, r)
			finished(t, res, err)
			if m.calls()-before != tc.calls {
				t.Errorf("%d calls", m.calls()-before)
			}
			p := payload(t, dir, "run", id, tc.last)
			if p["status"] != "finished" || p["steps"] != float64(3) || p["elapsed_ns"] != nil {
				t.Errorf("run = %v", p)
			}
			if n := revisions(t, dir, "run", id); n != tc.last {
				t.Errorf("run has %d revisions", n)
			}
		})
	}
}

func TestResumeARunThatEndedEarly(t *testing.T) {
	for name, tc := range map[string]struct {
		status, step string
		setup        func(*Options, *models, context.CancelFunc)
	}{
		"unanswered approval": {"canceled", "3", func(o *Options, _ *models, _ context.CancelFunc) {
			o.Approve = func(context.Context, Approval) (Decision, error) { return Decision{}, ErrNotAnswered }
		}},
		"invalid answer": {"failed", "2", func(_ *Options, m *models, _ context.CancelFunc) {
			m.reply = func(n int, _ *http.Request) string {
				return []string{answer("ready", "r", "DRAFT-ONE"), "not an answer", answer("passed", "r", "")}[min(n, 2)]
			}
		}},
		"canceled context": {"canceled", "2", func(_ *Options, m *models, cancel context.CancelFunc) {
			m.reply = func(n int, r *http.Request) string {
				if n == 1 {
					cancel()
					<-r.Context().Done()
					return ""
				}
				return []string{answer("ready", "r", "DRAFT-ONE"), "", answer("passed", "r", "")}[min(n, 2)]
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := happy(t)
			o := options(t, load(t, spec{}), m)
			tc.setup(&o, m, cancel)
			res, err := Run(ctx, o)
			if err == nil || res.Status != tc.status {
				t.Fatalf("%+v, %v", res, err)
			}
			id := res.RunID
			res, err = Resume(context.Background(), id, again(o, o.Journal))
			finished(t, res, err)
			if n := revisions(t, o.Journal, "step", id+"/step-"+tc.step); n != 2 {
				t.Errorf("step has %d revisions", n)
			}
			if p := payload(t, o.Journal, "step", id+"/step-"+tc.step, 2); p["status"] != "succeeded" {
				t.Errorf("step = %v", p)
			}
			var runs []map[string]any
			for revision := 1; revision <= 4; revision++ {
				runs = append(runs, payload(t, o.Journal, "run", id, revision))
			}
			for i, want := range []string{"running", tc.status, "running", "finished"} {
				if runs[i]["status"] != want || runs[i]["started_at"] != runs[0]["started_at"] {
					t.Errorf("revision %d = %v", i+1, runs[i])
				}
			}
			first, _ := runs[1]["elapsed_ns"].(float64)
			total, ok := runs[3]["elapsed_ns"].(float64)
			if !ok || total < first || runs[2]["elapsed_ns"] != nil || runs[3]["error"] != nil {
				t.Errorf("elapsed %v then %v", runs[1], runs[3])
			}
		})
	}
}

func TestResumeKeepsTheLimitsOfTheWholeRun(t *testing.T) {
	m := happy(t)
	o := options(t, load(t, spec{extra: `, "limits": {"max_calls_per_run": 1}`}), m)
	res, err := Run(context.Background(), o)
	if !errors.Is(err, model.ErrBudgetExceeded) {
		t.Fatal(err)
	}
	id := res.RunID
	res, err = Resume(context.Background(), id, again(o, o.Journal))
	if !errors.Is(err, model.ErrBudgetExceeded) || res.Status != "failed" || m.calls() != 1 {
		t.Fatalf("%+v, %v, %d calls", res, err, m.calls())
	}
	r := again(o, o.Journal)
	r.Catalog.Operator.Limits.MaxCallsPerRun = 2
	res, err = Resume(context.Background(), id, r)
	finished(t, res, err)
	calls := records(t, o.Journal, "model_call")
	if m.calls() != 2 || len(calls) != 2 {
		t.Fatalf("%d calls, %v", m.calls(), calls)
	}
	var numbers []float64
	for _, c := range calls {
		numbers = append(numbers, payload(t, o.Journal, "model_call", c, 1)["call"].(float64))
	}
	slices.Sort(numbers)
	if !reflect.DeepEqual(numbers, []float64{1, 2}) {
		t.Errorf("calls = %v", numbers)
	}
}

func TestResumeUsesTheSavedBundleAndTheRoutesOfNow(t *testing.T) {
	m := newModels(t, "not an answer", answer("ready", "r", "DRAFT-ONE"), answer("passed", "r", ""))
	o := options(t, load(t, spec{}), m)
	res, err := Run(context.Background(), o)
	if err == nil {
		t.Fatal("no error")
	}
	b := o.Catalog.Bundles[0]
	writer := b.Agents["writer"]
	writer.Instructions = "CHANGED-INSTRUCTIONS"
	b.Agents["writer"] = writer
	skill := b.Skills["s"]
	skill.Instructions = "CHANGED-SKILL"
	b.Skills["s"] = skill
	o.Catalog.Bundles[0].Workflow = load(t, spec{states: oneAgent}).Bundles[0].Workflow
	o.Catalog.Operator.LLM = &workflow.LLM{Provider: "claude", Model: "m2"}

	res, err = Resume(context.Background(), res.RunID, again(o, o.Journal))
	finished(t, res, err)
	got := m.sent[1]
	if !strings.Contains(got.system, "WRITER-INSTRUCTIONS") || !strings.Contains(got.system, skillText) ||
		strings.Contains(got.body, "CHANGED") || !strings.Contains(got.body, `"m2"`) {
		t.Errorf("sent %s", got.body)
	}
}

// files is every file below dir, with its content.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		out[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// notResumed checks that a run is refused with nothing written or called.
func notResumed(t *testing.T, id string, o Options, m *models, want ...string) {
	t.Helper()
	before, calls := files(t, o.Journal), m.calls()
	res, err := Resume(context.Background(), id, o)
	if err == nil || res.RunID != "" {
		t.Fatalf("%+v, %v", res, err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%v; want %q", err, w)
		}
	}
	if !reflect.DeepEqual(files(t, o.Journal), before) || m.calls() != calls {
		t.Error("something was written or called")
	}
}

func TestResumeRefusals(t *testing.T) {
	granted := spec{writerTools: []string{"t"},
		extra: `, "tools": [{"id": "t", "description": "d", "command": {"read_only": true, "executable": "true"}}], "grants": {"w": ["t"]}`}
	m := newModels(t, "not an answer")
	o := options(t, load(t, granted), m)
	res, err := Run(context.Background(), o)
	if err == nil {
		t.Fatal("no error")
	}
	id := res.RunID

	t.Run("finished", func(t *testing.T) {
		m := happy(t)
		o := options(t, load(t, spec{}), m)
		res, err := Run(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		r := again(o, o.Journal)
		r.Catalog.Bundles, r.Approve = nil, nil // Said before anything else.
		notResumed(t, res.RunID, r, m, "is finished: there is nothing to resume")
	})
	t.Run("unknown run", func(t *testing.T) {
		notResumed(t, "nope", again(o, o.Journal), m, "no run nope in the journal")
	})
	t.Run("no bundle", func(t *testing.T) {
		j, err := journal.Open(o.Journal)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Append(journal.Record{ID: "old", Kind: "run", Revision: 1, RevisionID: journal.RevisionID("old", 1),
			SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now(), Payload: []byte(`{"id":"old","status":"running"}`)}); err != nil {
			t.Fatal(err)
		}
		notResumed(t, "old", again(o, o.Journal), m, "run old has no saved state: it cannot be resumed")
		list, err := List(o.Journal)
		if err != nil || len(list) != 1 || list[0].RunID != id || list[0].Status != "failed" || list[0].State != "drafting" {
			t.Errorf("%+v, %v", list, err)
		}
	})
	t.Run("workflow gone", func(t *testing.T) {
		r := again(o, o.Journal)
		r.Catalog.Bundles = nil
		notResumed(t, id, r, m, `workflow "w" is not in the catalog any more`)
	})
	t.Run("tool no longer granted", func(t *testing.T) {
		r := again(o, o.Journal)
		r.Catalog.Operator.Grants = nil
		notResumed(t, id, r, m, `tool "t" is not granted to workflow "w"`)
	})
}

// failedInARepository is a run over a checkout that failed at its first step.
func failedInARepository(t *testing.T, m *models, s spec) (o Options, id, commit string) {
	t.Helper()
	dir, commit := checkout(t)
	o = options(t, load(t, s), m)
	o.Checkout, o.GitHub = dir, "acme/widgets"
	res, err := Run(context.Background(), o)
	if err == nil || res.RunID == "" {
		t.Fatalf("%+v, %v", res, err)
	}
	return o, res.RunID, commit
}

func TestResumeRefusesARepositoryItCannotUse(t *testing.T) {
	m := newModels(t, "not an answer")
	o, id, commit := failedInARepository(t, m, spec{states: oneAgent})

	r := again(o, o.Journal)
	r.Checkout = ""
	notResumed(t, id, r, m, "a checkout of it is required")

	other := t.TempDir()
	git(t, other, "init", "-q", "-b", "main")
	write(t, filepath.Join(other, "other.txt"), "another history\n")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-q", "-m", "other")
	git(t, other, "update-ref", "refs/remotes/origin/main", "HEAD")
	git(t, other, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	r = again(o, o.Journal)
	r.Checkout = other
	notResumed(t, id, r, m, commit, "is missing from the checkout", "never fetches")
}

func TestResumeUsesTheRecordedCommit(t *testing.T) {
	m := newModels(t, "not an answer", "TOOL base", answer("ready", "r", "d"))
	o, id, commit := failedInARepository(t, m, spec{states: oneAgent, writerTools: []string{"base"},
		extra: `, "tools": [{"id": "base", "description": "d", "command": {"read_only": true, "executable": "echo", "args": ["{base}"], "in_repo": true}}], "grants": {"w": ["base"]}`})
	git(t, o.Checkout, "commit", "-q", "-am", "moved on")
	moved := git(t, o.Checkout, "rev-parse", "HEAD")
	git(t, o.Checkout, "update-ref", "refs/remotes/origin/main", moved)

	res, err := Resume(context.Background(), id, again(o, o.Journal))
	if err != nil || res.Status != "finished" {
		t.Fatalf("%+v, %v", res, err)
	}
	if m.calls() != 3 || !strings.Contains(m.sent[2].body, commit+`\\n`) || strings.Contains(m.sent[2].body, moved) {
		t.Errorf("requests = %+v", m.sent)
	}
	if p := payload(t, o.Journal, "run", id, 4); p["base_commit"] != commit {
		t.Errorf("run = %v", p)
	}
	s, err := Load(o.Journal, id)
	if err != nil || s.GitHub != "acme/widgets" || s.NeedsApproval {
		t.Errorf("%+v, %v", s, err)
	}
}

// A run can be resumed as soon as its first record is written, before Run owns
// its instance. Run then writes nothing more.
func TestRunLeavesARunThatWasResumedAtOnce(t *testing.T) {
	// resumeAtOnce runs o, and calls do when the first record is stored.
	resumeAtOnce := func(t *testing.T, o Options, do func(), want string) {
		t.Helper()
		o.wrapJournal = func(j journal.Journal) journal.Journal {
			return copying{Journal: j, do: do,
				when: func(r journal.Record) bool { return r.Kind == "run" && r.Revision == 1 }}
		}
		res, err := Run(context.Background(), o)
		if err == nil || !strings.Contains(err.Error(), want) || res.RunID != "" {
			t.Fatalf("%+v, %v", res, err)
		}
	}
	t.Run("still under way", func(t *testing.T) {
		m := happy(t)
		o := options(t, load(t, spec{}), m)
		asked, answerNow := make(chan struct{}), make(chan struct{})
		var res Result
		var err error
		done := make(chan struct{})
		resume := func() {
			r := again(o, o.Journal)
			r.Approve = func(context.Context, Approval) (Decision, error) {
				close(asked)
				<-answerNow
				return Decision{Outcome: "granted"}, nil
			}
			id := onlyRun(t, o.Journal)
			go func() {
				defer close(done)
				res, err = Resume(context.Background(), id, r)
			}()
			select {
			case <-asked:
			case <-done:
				t.Errorf("not asked: %+v, %v", res, err)
			}
		}
		resumeAtOnce(t, o, resume, "is being carried out by another process")
		id := onlyRun(t, o.Journal)
		if n := revisions(t, o.Journal, "run", id); n != 2 {
			t.Errorf("run has %d revisions", n)
		}
		close(answerNow)
		<-done
		finished(t, res, err)
		if n := revisions(t, o.Journal, "run", id); n != 3 || m.calls() != 2 {
			t.Errorf("run has %d revisions, %d calls", n, m.calls())
		}
	})
	t.Run("already done", func(t *testing.T) {
		m := happy(t)
		o := options(t, load(t, spec{}), m)
		resume := func() {
			res, err := Resume(context.Background(), onlyRun(t, o.Journal), again(o, o.Journal))
			finished(t, res, err)
		}
		resumeAtOnce(t, o, resume, "was resumed by another process")
		if n := revisions(t, o.Journal, "run", onlyRun(t, o.Journal)); n != 3 || m.calls() != 2 {
			t.Errorf("run has %d revisions, %d calls", n, m.calls())
		}
	})
}

func TestARunUnderWayIsNotResumedTwice(t *testing.T) {
	m := happy(t)
	o := options(t, load(t, spec{}), m)
	var id string
	o.Progress = func(e Event) {
		if s, ok := e.(RunStarted); ok {
			id = s.RunID
		}
	}
	o.Approve = func(context.Context, Approval) (Decision, error) {
		notResumed(t, id, again(o, o.Journal), m, "is being carried out by another process")
		return Decision{Outcome: "granted"}, nil
	}
	res, err := Run(context.Background(), o)
	finished(t, res, err)
}
