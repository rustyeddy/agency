//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Python example worker runs against `serve --execute`.
func TestPythonWorker(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		if _, ci := os.LookupEnv("CI"); ci {
			t.Fatal("python3 is not installed")
		}
		t.Skip("python3 is not installed")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	written := func(text string) string {
		data, err := json.Marshal(map[string]string{"outcome": "written", "reason": "done", "output": text})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	r := newRunRig(t, writeThenDone, written("Pumps move heat."),
		written(strings.TrimSpace(strings.Repeat("word ", 201))))
	data, err := os.ReadFile(r.catalog)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.catalog, strings.TrimSuffix(strings.TrimSpace(string(data)), "}")+
		`, "registered": {"roles": ["Writer"]}}`)
	capRig(t, r)
	s := startServe(t, r)

	// worker runs the example, and returns its output and exit status.
	worker := func(request, out string) (string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// -B, so that nothing is written into the checkout.
		cmd := exec.CommandContext(ctx, python, "-B", filepath.Join("..", "..", "examples", "python-worker", "worker.py"),
			"How a heat pump works", "--server", strings.TrimPrefix(s.base, "http://"),
			"--out", out, "--request-id", request)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if stderr.Len() > 0 {
			t.Logf("worker: %s", stderr.String())
		}
		return stdout.String(), cmd.ProcessState.ExitCode()
	}
	// runID is that of the run the output names.
	runID := func(output string) string {
		t.Helper()
		lines := strings.Split(output, "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[1], "run ") {
			t.Fatalf("output %q", output)
		}
		return strings.TrimPrefix(lines[1], "run ")
	}

	out := filepath.Join(t.TempDir(), "explanation.txt")
	first, code := worker("short", out)
	id := runID(first)
	if code != 0 || first != "request short\nrun "+id+"\nfinished done\n" {
		t.Fatalf("%d %q", code, first)
	}
	if text, err := os.ReadFile(out); err != nil || string(text) != "Pumps move heat.\n" {
		t.Errorf("the file: %q %v", text, err)
	}
	wantAll(t, r.sent(1), "at most 200 words", "Workflow input:\nHow a heat pump works\n")
	status, run := s.call("GET", "/api/v1/runs/"+id, "")
	outputs, _ := run["outputs"].(map[string]any)
	saving, err := json.Marshal(outputs["saving"])
	if err != nil || status != 200 || string(saving) != `{"outcome":"saved","output":{"words":3},"reason":"3 words"}` {
		t.Errorf("%d %s %v", status, saving, err)
	}

	again, code := worker("short", out)
	if code != 0 || again != first || r.calls() != 1 {
		t.Errorf("again: %d %q, %d calls", code, again, r.calls())
	}

	long := filepath.Join(t.TempDir(), "explanation.txt")
	output, code := worker("long", long)
	if code == 0 || !strings.HasSuffix(output, "\nfinished rejected\n") || r.calls() != 2 {
		t.Errorf("too long: %d %q, %d calls", code, output, r.calls())
	}
	if _, err := os.Stat(long); !os.IsNotExist(err) {
		t.Errorf("a file was written for a text that is too long: %v", err)
	}
}
