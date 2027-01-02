//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/journal"
)

// resume is `catalog resume` with the rig's catalog and journal.
func (r *runRig) resume(id string, args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	err = execute(context.Background(), append([]string{"catalog", "resume", id, "--catalog", r.catalog, "--journal", r.journal}, args...), &out, &errOut)
	return out.String(), errOut.String(), err
}

// saved is the one run that `catalog runs --json` lists.
func (r *runRig) saved() flowrun.Saved {
	r.t.Helper()
	out, err := runCLI(r.t, "catalog", "runs", "--journal", r.journal, "--json")
	if err != nil {
		r.t.Fatal(err)
	}
	var list []flowrun.Saved
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 {
		r.t.Fatalf("%v\n%s", err, out)
	}
	return list[0]
}

func TestCatalogRunsWithoutRuns(t *testing.T) {
	dir := t.TempDir()
	if _, err := journal.Open(dir); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "catalog", "runs", "--journal", dir)
	if err != nil || strings.Count(out, "\n") != 1 {
		t.Errorf("%q, %v", out, err)
	}
	wantAll(t, out, "RUN", "WORKFLOW", "VERSION", "STATUS", "STATE", "STARTED")
	if out, err = runCLI(t, "catalog", "runs", "--journal", dir, "--json"); err != nil || out != "[]\n" {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := runCLI(t, "catalog", "runs"); err == nil || !strings.Contains(err.Error(), "--journal is required") {
		t.Error(err)
	}
}

func TestCatalogRunsAndResume(t *testing.T) {
	for name, args := range map[string][]string{"text": nil, "JSON": {"--json"}} {
		t.Run(name, func(t *testing.T) {
			r := newRunRig(t, writeTwice, plainAnswer, "no answer at all", plainAnswer)
			if _, _, err := r.run(); err == nil {
				t.Fatal("no error")
			}
			s := r.saved()
			if s.Workflow != "w" || s.Version != "1" || s.Status != "failed" || s.State != "again" || s.StartedAt.IsZero() {
				t.Errorf("saved = %+v", s)
			}
			out, err := runCLI(t, "catalog", "runs", "--journal", r.journal)
			if err != nil {
				t.Fatal(err)
			}
			wantAll(t, out, s.RunID, "failed", "again", s.StartedAt.UTC().Format("2006-01-02T15:04:05Z"))

			stdout, stderr, err := r.resume(s.RunID, args...)
			if err != nil || r.calls() != 3 {
				t.Fatalf("%v, %d calls\n%s", err, r.calls(), stderr)
			}
			wantAll(t, stderr, "catalog "+r.catalog+"\n", "run "+s.RunID+"\n", "step 2: again: ok (")
			if strings.Contains(stderr, "step 1:") || strings.Contains(stdout, "Resume:") {
				t.Errorf("%s\n%s", stdout, stderr)
			}
			if args == nil {
				wantAll(t, stdout, "Status: finished\n", "Steps: 2\n")
			} else {
				var res flowrun.Result
				if err := json.Unmarshal([]byte(stdout), &res); err != nil || res.Status != "finished" || res.Steps != 2 {
					t.Errorf("%v\n%s", err, stdout)
				}
			}
			if _, _, err := r.resume(s.RunID); err == nil || !strings.Contains(err.Error(), "there is nothing to resume") {
				t.Error(err)
			}
		})
	}
}

func TestCatalogResumeAfterACanceledApproval(t *testing.T) {
	r := newRunRig(t, writeThenApprove, plainAnswer)
	t.Run("canceled", func(t *testing.T) {
		answers(t, strings.NewReader(""))
		stdout, _, err := r.run()
		if err == nil {
			t.Fatal("no error")
		}
		id := r.saved().RunID
		if !strings.HasSuffix(stdout, "\nResume: agency catalog resume "+id+" --journal "+r.journal+"\n") {
			t.Errorf("stdout:\n%s", stdout)
		}
	})
	id := r.saved().RunID
	// The terminal of the tests is none.
	stdout, _, err := r.resume(id)
	if err == nil || !strings.Contains(err.Error(), "must be a terminal") || stdout != "" {
		t.Errorf("%q, %v", stdout, err)
	}
	answers(t, strings.NewReader("granted\n\n"))
	stdout, stderr, err := r.resume(id)
	if err != nil || r.calls() != 1 {
		t.Fatalf("%v, %d calls\n%s", err, r.calls(), stderr)
	}
	wantAll(t, stdout, "Status: finished\n")
	if strings.Contains(stdout, "Resume:") {
		t.Errorf("stdout:\n%s", stdout)
	}
}

func TestCatalogResumeLimitFlags(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		args []string
		want string
	}{
		"calls":  {`{"max_calls_per_run": 1}`, []string{"--max-calls", "2"}, "limits: 2 calls, "},
		"tokens": {`{"max_tokens_per_run": 1}`, []string{"--max-tokens", "100"}, " 100 tokens, "},
		"cost":   {`{"max_calls_per_run": 1}`, []string{"--max-cost", "2.5", "--max-calls", "2"}, "$2.5 of metered calls"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRunRig(t, writeTwice, plainAnswer, plainAnswer)
			file := r.limited(tc.file)
			if _, _, err := r.run(); err == nil {
				t.Fatal("no error")
			}
			id := r.saved().RunID
			if _, _, err := r.resume(id); err == nil || r.calls() != 1 {
				t.Fatalf("%v, %d calls", err, r.calls())
			}
			stdout, stderr, err := r.resume(id, tc.args...)
			if err != nil || r.calls() != 2 {
				t.Fatalf("%v, %d calls\n%s", err, r.calls(), stderr)
			}
			wantAll(t, stdout, "Status: finished\n")
			wantAll(t, stderr, tc.want)
			r.unchanged(file)
		})
	}
	for flag, want := range map[string]string{
		"--max-calls=0":  "--max-calls must be positive",
		"--max-tokens=0": "--max-tokens must be positive",
		"--max-cost=0":   "--max-cost must be a positive amount",
	} {
		r := newRunRig(t, writeThenDone)
		if _, _, err := r.resume("x", flag); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", flag, err)
		}
	}
}
