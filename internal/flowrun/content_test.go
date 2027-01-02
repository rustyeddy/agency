//go:build unix

package flowrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Large values, each marked to tell them apart.
var (
	largeInput = "INPUT-" + strings.Repeat("i", content.InlineBytes)
	largeDraft = "DRAFT-ONE-" + strings.Repeat("d", content.InlineBytes)
	largeNotes = "NOTES-" + strings.Repeat("n", content.InlineBytes)
)

func largeModels(t *testing.T) *models {
	t.Helper()
	return newModels(t, answer("ready", "r", largeDraft), answer("passed", "r", largeNotes))
}

func largeOptions(t *testing.T, m *models) Options {
	t.Helper()
	o := options(t, load(t, spec{}), m)
	o.Input, _ = json.Marshal(largeInput)
	return o
}

// checked approves, after it checked that it was given the values themselves.
func checked(t *testing.T, asked *int) func(context.Context, Approval) (Decision, error) {
	return func(_ context.Context, a Approval) (Decision, error) {
		*asked++
		if !strings.Contains(string(a.Input), largeInput) || !strings.Contains(string(a.Outputs["drafting"]), largeDraft) ||
			!strings.Contains(string(a.Outputs["reviewing"]), largeNotes) {
			t.Errorf("the approval was not given the values")
		}
		return Decision{Outcome: "granted"}, nil
	}
}

// values checks a finished run with large values.
func values(t *testing.T, res Result, err error) {
	t.Helper()
	finished(t, res, err)
	for state, want := range map[string]string{"drafting": largeDraft, "reviewing": largeNotes} {
		var a model.Answer
		if err := json.Unmarshal(res.Outputs[state], &a); err != nil || a.Output != want {
			t.Errorf("%s = %.80s, %v", state, res.Outputs[state], err)
		}
	}
}

// contentFile is the file that holds the value with this mark.
func contentFile(t *testing.T, dir, mark string) string {
	t.Helper()
	var found []string
	for path, data := range files(t, filepath.Join(dir, contentDir)) {
		if strings.Contains(data, mark) {
			found = append(found, path)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s is in %v", mark, found)
	}
	return found[0]
}

func TestLargeContentIsStoredOnce(t *testing.T) {
	m := largeModels(t)
	o := largeOptions(t, m)
	asked := 0
	o.Approve = checked(t, &asked)
	res, err := Run(context.Background(), o)
	values(t, res, err)
	if asked != 1 || !strings.Contains(m.sent[0].prompt, largeInput) || !strings.Contains(m.sent[1].prompt, largeInput) ||
		!strings.Contains(m.sent[1].prompt, largeDraft) {
		t.Errorf("asked %d, or an agent was not given the values", asked)
	}
	for _, mark := range []string{largeInput, largeDraft, largeNotes} {
		contentFile(t, o.Journal, mark)
		// Neither a record nor the saved state holds it.
		err := filepath.WalkDir(o.Journal, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Base(filepath.Dir(path)) == contentDir {
				return err
			}
			data, err := os.ReadFile(path)
			if strings.Contains(string(data), mark[:20]) {
				t.Errorf("%s holds %s", path, mark[:6])
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	isReference := func(v any) bool {
		data, err := json.Marshal(v)
		return err == nil && content.IsReference(data)
	}
	saved, found, err := durable.Peek[flow.Data](filepath.Join(o.Journal, storeDir), res.RunID)
	if err != nil || !found || !content.IsReference(saved.Data.Input) {
		t.Fatalf("saved input: %v, %v", found, err)
	}
	for _, state := range []string{"drafting", "reviewing"} {
		if !content.IsReference(saved.Data.Outputs[state]) {
			t.Errorf("saved output of %s is no reference", state)
		}
	}
	first := payload(t, o.Journal, "run", res.RunID, 1)
	if !isReference(first["input"]) || first["objective"] != "" {
		t.Errorf("objective = %.80v", first["objective"])
	}
	for _, step := range []string{"1", "2"} {
		if p := payload(t, o.Journal, "step", res.RunID+"/step-"+step, 1); !isReference(p["output"]) {
			t.Errorf("step %s: output is no reference", step)
		}
	}
}

func TestResumeWithLargeContent(t *testing.T) {
	t.Run("killed during the approval", func(t *testing.T) {
		m := largeModels(t)
		o := largeOptions(t, m)
		dir := filepath.Join(t.TempDir(), "copy")
		o.Approve = func(context.Context, Approval) (Decision, error) {
			copyDir(t, o.Journal, dir)
			return Decision{Outcome: "granted"}, nil
		}
		if _, err := Run(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		r := again(o, dir)
		asked := 0
		r.Approve = checked(t, &asked)
		res, err := Resume(context.Background(), onlyRun(t, dir), r)
		values(t, res, err)
		if asked != 1 || m.calls() != 2 {
			t.Errorf("asked %d, %d calls", asked, m.calls())
		}
	})
	t.Run("killed between the step record and the commit", func(t *testing.T) {
		m := largeModels(t)
		o := largeOptions(t, m)
		dir := filepath.Join(t.TempDir(), "copy")
		o.wrapJournal = func(j journal.Journal) journal.Journal {
			return copying{Journal: j, do: func() { copyDir(t, o.Journal, dir) }, when: func(r journal.Record) bool {
				return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-2")
			}}
		}
		if _, err := Run(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		r := again(o, dir)
		asked := 0
		r.Approve = checked(t, &asked)
		res, err := Resume(context.Background(), onlyRun(t, dir), r)
		values(t, res, err)
		if asked != 1 || m.calls() != 2 {
			t.Errorf("asked %d, %d calls", asked, m.calls())
		}
	})
}

// damage removes or changes a file, and returns what puts it back.
func damage(t *testing.T, path string, remove bool) func() {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if remove {
		err = os.Remove(path)
	} else {
		err = os.WriteFile(path, []byte("x"), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContentThatCannotBeReadStopsTheStep(t *testing.T) {
	for name, tc := range map[string]struct {
		mark   string
		after  string // The step whose record is followed by the damage.
		remove bool
		want   error
		in     string // What the error names.
		calls  int    // Before the resume.
	}{
		"input before an agent, missing":    {largeInput, "1", true, content.ErrMissing, "the input", 1},
		"output before an agent, damaged":   {largeDraft, "1", false, content.ErrDamaged, `the output of state "drafting"`, 1},
		"output before an approval":         {largeDraft, "2", true, content.ErrMissing, `the output of state "drafting"`, 2},
		"input before an approval, damaged": {largeInput, "2", false, content.ErrDamaged, "the input", 2},
	} {
		t.Run(name, func(t *testing.T) {
			m := largeModels(t)
			o := largeOptions(t, m)
			var restore func()
			o.wrapJournal = func(j journal.Journal) journal.Journal {
				return copying{Journal: j, do: func() {
					restore = damage(t, contentFile(t, o.Journal, tc.mark), tc.remove)
				}, when: func(r journal.Record) bool {
					return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-"+tc.after)
				}}
			}
			asked := 0
			o.Approve = checked(t, &asked)
			res, err := Run(context.Background(), o)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.in) || res.Status != "failed" {
				t.Fatalf("%+v, %v", res.Status, err)
			}
			if m.calls() != tc.calls || asked != 0 {
				t.Errorf("%d calls, asked %d", m.calls(), asked)
			}
			failed := map[string]string{"1": "2", "2": "3"}[tc.after]
			if p := payload(t, o.Journal, "step", res.RunID+"/step-"+failed, 1); p["status"] != "failed" {
				t.Errorf("step = %v", p)
			}
			restore()
			r := again(o, o.Journal)
			r.Approve = checked(t, &asked)
			res, err = Resume(context.Background(), res.RunID, r)
			values(t, res, err)
			if asked != 1 || m.calls() != 2 {
				t.Errorf("asked %d, %d calls", asked, m.calls())
			}
		})
	}
}

func TestOutputMissingForTheResult(t *testing.T) {
	m := largeModels(t)
	o := largeOptions(t, m)
	var restore func()
	o.wrapJournal = func(j journal.Journal) journal.Journal {
		return copying{Journal: j, do: func() {
			restore = damage(t, contentFile(t, o.Journal, largeDraft), true)
		}, when: func(r journal.Record) bool {
			return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-3")
		}}
	}
	res, err := Run(context.Background(), o)
	if !errors.Is(err, content.ErrMissing) || res.Status != "failed" || res.FinalState != "done" ||
		res.Error != err.Error() || len(res.Outputs) != 2 || res.Outputs["drafting"] != nil {
		t.Fatalf("%s %s, %v, %d outputs", res.Status, res.FinalState, err, len(res.Outputs))
	}
	if p := payload(t, o.Journal, "run", res.RunID, 2); p["status"] != "failed" {
		t.Errorf("run = %v", p)
	}
	restore()
	r := again(o, o.Journal)
	r.Approve = func(context.Context, Approval) (Decision, error) {
		t.Error("asked again")
		return Decision{}, ErrNotAnswered
	}
	res, err = Resume(context.Background(), res.RunID, r)
	values(t, res, err)
	if m.calls() != 2 || revisions(t, o.Journal, "run", res.RunID) != 3 {
		t.Errorf("%d calls", m.calls())
	}
}

// savedInline makes a run as a version before content was stored did: the first
// record, and an instance that has accepted the input. It returns its ID.
func savedInline(t *testing.T, o Options) string {
	t.Helper()
	input := o.Input
	r, cleanup, err := prepare(context.Background(), o, o.Catalog.Bundles[0], repo.Options{})
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	const id = "OLDRUN"
	rec := r.runRecord(id, workflow.StartStopwatch(nil))
	rec.Bundle, rec.Input = saveBundle(r.bundle), input
	if err := r.append("run", id, 1, rec.StartedAt, rec); err != nil {
		t.Fatal(err)
	}
	inst, err := r.open(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.Submit(context.Background(), engine.Event{ID: startEventID, Type: flow.EventStart, Target: id, Data: input}); err != nil {
		t.Fatal(err)
	}
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
	return id
}

// An input saved inline is used as given, even if it looks like a reference.
func TestResumeOfInlineInputLikeAReference(t *testing.T) {
	const other = `"ANOTHER-RUNS-CONTENT"`
	sum := sha256.Sum256([]byte(other))
	digest := hex.EncodeToString(sum[:])
	for name, input := range map[string]string{
		"not a valid one": `{"$content":1}`,
		"of a file":       fmt.Sprintf(`{"$content":{"sha256":%q,"size":%d}}`, digest, len(other)),
	} {
		t.Run(name, func(t *testing.T) {
			m := happy(t)
			o := options(t, load(t, spec{}), m)
			o.Input = json.RawMessage(input)
			dir := filepath.Join(o.Journal, contentDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, digest+".json"), []byte(other), 0o600); err != nil {
				t.Fatal(err)
			}
			id := savedInline(t, o)

			resumed := again(o, o.Journal)
			resumed.Approve = func(_ context.Context, a Approval) (Decision, error) {
				if string(a.Input) != input {
					t.Errorf("approval input = %s", a.Input)
				}
				return Decision{Outcome: "granted"}, nil
			}
			res, err := Resume(context.Background(), id, resumed)
			finished(t, res, err)
			if strings.Contains(m.sent[0].prompt, "ANOTHER-RUNS-CONTENT") || !strings.Contains(m.sent[0].prompt, "$content") {
				t.Errorf("prompt = %s", m.sent[0].prompt)
			}
			for revision := 1; revision <= 3; revision++ {
				if got := payload(t, o.Journal, "run", id, revision)["objective"]; got != input {
					t.Errorf("revision %d: objective = %v", revision, got)
				}
			}
		})
	}
}

// A run saved before large values were stored has them in its records and state.
func TestResumeOfInlineValues(t *testing.T) {
	m := largeModels(t)
	o := largeOptions(t, m)
	id := savedInline(t, o)

	resumed := again(o, o.Journal)
	asked := 0
	resumed.Approve = checked(t, &asked)
	res, err := Resume(context.Background(), id, resumed)
	values(t, res, err)
	if asked != 1 || m.calls() != 2 || !strings.Contains(m.sent[0].prompt, largeInput) {
		t.Errorf("asked %d, %d calls", asked, m.calls())
	}
	// The new outputs are stored, and the input stays where it is.
	contentFile(t, o.Journal, largeDraft)
	if got := files(t, filepath.Join(o.Journal, contentDir)); len(got) != 2 {
		t.Errorf("%d content files", len(got))
	}
}

func TestTooLarge(t *testing.T) {
	huge := strings.Repeat("x", content.MaxBytes)
	t.Run("input", func(t *testing.T) {
		m := newModels(t, "")
		o := options(t, load(t, spec{}), m)
		o.Input, _ = json.Marshal(huge)
		refused(t, o, m, "the input: content is too large: ")
	})
	t.Run("output", func(t *testing.T) {
		m := largeModels(t)
		o := largeOptions(t, m)
		o.Approve = func(context.Context, Approval) (Decision, error) {
			return Decision{Outcome: "granted", Reason: huge}, nil
		}
		res, err := Run(context.Background(), o)
		ended(t, o, res, err, "failed", "succeeded", "succeeded", "failed")
		if !errors.Is(err, content.ErrTooLarge) || !strings.Contains(err.Error(), `the output of state "approval"`) {
			t.Errorf("%v", err)
		}
	})
}

func TestObjectiveOfAStoredInput(t *testing.T) {
	for name, tc := range map[string]struct {
		input, want string
	}{
		"inline": {`"short"`, "short"},
		"stored": {`"` + largeInput + `"`, ""},
		// Small, but stored: it could be taken for a reference.
		"like a reference": {`{"$content":1}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			o := options(t, load(t, spec{}), newModels(t, answer("ready", "r", "d"), answer("passed", "r", "")))
			o.Input = json.RawMessage(tc.input)
			res, err := Run(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			for revision := 1; revision <= 2; revision++ {
				if got, _ := payload(t, o.Journal, "run", res.RunID, revision)["objective"].(string); got != tc.want {
					t.Errorf("objective = %.80q, want %q", got, tc.want)
				}
			}
		})
	}
}
