//go:build unix

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestDevelopMaxRoundsPreview(t *testing.T) {
	r := newDevRig(t)
	preview := func(args ...string) string {
		t.Helper()
		out, err := r.start(append([]string{"--host-checks"}, args...)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return out
	}
	plain := preview()
	if !strings.Contains(plain, "Limits:     6 model calls, 2h0m0s\n") || preview("--max-rounds", "3") != plain {
		t.Errorf("%s", plain)
	}
	if out := preview("--max-rounds", "4"); !strings.Contains(out, "Limits:     6 model calls, 4 rounds, 2h0m0s\n") {
		t.Errorf("%s", out)
	}
	for _, args := range [][]string{{"--max-rounds", "-1"}, {"--max-rounds", "11"}} {
		if out, err := r.start(append([]string{"--host-checks"}, args...)...); err == nil || !strings.Contains(err.Error(), "--max-rounds") {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	r.nothingWritten()
}

func TestDevelopBlockedHint(t *testing.T) {
	r := newDevRig(t)
	run := blockedRun(r) // Its three rounds used the six calls.
	resume := func(args ...string) (string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := execute(context.Background(), append([]string{"develop", "resume", run.RunID, "--json"}, args...), &stdout, &stderr)
		return stderr.String(), err
	}
	if _, err := resume(); err == nil || !strings.Contains(err.Error(), "--max-rounds 4") {
		t.Fatal(err)
	}

	r.write(r.plan, "Another plan.\n")
	var stdout, stderr bytes.Buffer
	err := execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks",
		"--approve", r.digest(), "--json"}, &stdout, &stderr)
	if err == nil {
		t.Fatalf("approved: %s", stdout.String())
	}
	id := decodeReport(t, stdout.String()).RunID
	for _, want := range []string{
		"to give it another round: agency develop resume " + id + " --max-rounds 4 --max-calls 10\n",
		"to waive the findings instead: agency develop override " + id + ` --reason "..."` + "\n",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}

	// Enough calls are left for the next round.
	out, err := resume("--max-rounds", "4", "--max-calls", "10")
	if err == nil || !strings.Contains(out, "agency develop resume "+run.RunID+" --max-rounds 5\n") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestDevelopNoBlockedHintAfterApproval(t *testing.T) {
	r := newDevRig(t)
	var stdout, stderr bytes.Buffer
	err := execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks",
		"--max-rounds", "4", "--approve", r.digest(), "--json"}, &stdout, &stderr)
	if err != nil || strings.Contains(stderr.String(), "another round") || strings.Contains(stderr.String(), "waive") {
		t.Errorf("%v\n%s", err, stderr.String())
	}
}
