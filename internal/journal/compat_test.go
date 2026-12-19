package journal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustyeddy/agency/internal/workflow"
)

// TestReadsJournalWrittenByPreviousEngine opens testdata/old-engine, a journal
// frozen from a dry run of the engine before it was moved into this module, and
// checks that current code can still list, read and decode every record.
func TestReadsJournalWrittenByPreviousEngine(t *testing.T) {
	dir := t.TempDir()
	// Work on a copy so the frozen fixture is never modified.
	err := filepath.WalkDir("testdata/old-engine", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("testdata/old-engine", path)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	j := open(t, dir)

	ids, err := j.List("run")
	if err != nil || len(ids) != 1 {
		t.Fatalf("runs = %v, %v", ids, err)
	}
	r, err := j.Latest("run", ids[0])
	if err != nil || r.Revision != 2 || r.SupersedesRevisionID != ids[0]+"@1" {
		t.Fatalf("latest run = %+v, %v", r, err)
	}
	run := payload[workflow.Run](t, r)
	if run.Status != "succeeded" || run.Workflow != "review" || run.Mode != "dry-run" || len(run.Results) != 3 || run.FinishedAt.IsZero() {
		t.Fatalf("run = %+v", run)
	}
	first, err := j.Get("run", ids[0], 1)
	if err != nil || payload[workflow.Run](t, first).Status != "running" {
		t.Fatalf("first revision = %+v, %v", first, err)
	}
	steps, err := j.List("step")
	if err != nil || len(steps) != 3 {
		t.Fatalf("steps = %v, %v", steps, err)
	}
	for _, id := range steps {
		s, err := j.Latest("step", id)
		if err != nil {
			t.Fatal(err)
		}
		step := payload[workflow.Step](t, s)
		if step.Status != "succeeded" || len(step.Skills) != 1 || len(step.Skills[0].SHA256) != 64 {
			t.Fatalf("step %s = %+v", id, step)
		}
	}
}
