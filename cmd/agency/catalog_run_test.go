//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/flowrun"
)

// runRig is a catalog whose agents run on a fake claude.
type runRig struct {
	t                *testing.T
	catalog, journal string
	seen             string // Where claude leaves "calls" and "stdin.N", and reads "stream.N".
}

const (
	writeThenDone    = `{"work": {"do": {"agent": "writer"}, "on": {"ok": "done"}}, "done": {"end": true}}`
	writeThenApprove = `{"work": {"do": {"agent": "writer"}, "on": {"ok": "approval"}},
		"approval": {"do": {"approval": "publish"}, "on": {"changes": "work", "granted": "done"}}, "done": {"end": true}}`
	workThenApprove = `{"work": {"do": {"agent": "writer"}, "on": {"ok": "building"}},
		"building": {"do": {"worker": "x"}, "on": {"ok": "approval"}},
		"approval": {"do": {"approval": "publish"}, "on": {"changes": "work", "granted": "done"}}, "done": {"end": true}}`
)

func newRunRig(t *testing.T, states string, answers ...string) *runRig {
	t.Helper()
	root := t.TempDir()
	r := &runRig{t: t, journal: filepath.Join(root, "journal"), seen: t.TempDir()}
	writeFile(t, filepath.Join(root, "w", "workflow.json"), `{"workflow": {"id": "w", "version": "1", "initial": "work", "states": `+states+`},
		"agents": {"writer": {"role": "Writer", "instructions": "Write."}}}`)
	r.catalog = writeCatalog(t, root, `{"provider": "claude-code", "model": "m"}`, "w")
	for i, a := range answers {
		result, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": a,
			"usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(r.seen, "stream."+strconv.Itoa(i+1)), `{"type":"system","subtype":"init","apiKeySource":"none","model":"m","tools":["Glob","Grep","Read"]}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false}}
`+string(result)+"\n")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
if [ "$1" = auth ]; then
	echo '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}'
	exit 0
fi
echo x >> '`+r.seen+`/calls'
n=$(($(wc -l < '`+r.seen+`/calls')))
cat > '`+r.seen+`/stdin.'$n
if [ -f '`+r.seen+`/slow' ]; then sleep 1; fi
cat '`+r.seen+`/stream.'$n
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return r
}

// run is `catalog run w` with the rig's catalog and journal.
func (r *runRig) run(args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	err = execute(context.Background(), append([]string{"catalog", "run", "w", "--catalog", r.catalog, "--journal", r.journal}, args...), &out, &errOut)
	return out.String(), errOut.String(), err
}

func (r *runRig) calls() int {
	data, _ := os.ReadFile(filepath.Join(r.seen, "calls"))
	return strings.Count(string(data), "\n")
}

func (r *runRig) sent(n int) string {
	data, err := os.ReadFile(filepath.Join(r.seen, fmt.Sprintf("stdin.%d", n)))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(data)
}

const (
	plainAnswer = `{"outcome":"ok","reason":"done","output":"THE DOCUMENT"}`
	// An escape sequence, a carriage return and a right-to-left override.
	hostileAnswer = `{"outcome":"ok","reason":"a\rb","output":"\u001b[31mred\nnext\u202e"}`
)

func TestCatalogRunText(t *testing.T) {
	r := newRunRig(t, writeThenDone, hostileAnswer)
	stdout, stderr, err := r.run("--input", "the topic")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	wantAll(t, stdout, "Run: ", "Workflow: w (version 1)\n", "Status: finished\n", "Final state: done\n", "Steps: 1\n",
		"State: work\nOutcome: ok\n", `Reason: a\u000db`, "Content:\n  \\u001b[31mred\n  next\\u202e\n",
		"Cost: agency metrics --journal "+r.journal+" --run ", " --by step\n")
	if strings.ContainsAny(stdout+stderr, "\x1b\r\u202e") {
		t.Errorf("control characters in:\n%q\n%q", stdout, stderr)
	}
	if strings.Contains(stdout, "step 1:") || strings.Contains(stderr, "THE DOCUMENT") {
		t.Errorf("progress and result are mixed:\n%s\n---\n%s", stdout, stderr)
	}
	wantAll(t, stderr, "run ", "step 1: work: agent writer (claude-code / m)\n", "step 1: work: ok (")
	if !strings.Contains(r.sent(1), "Workflow input:\nthe topic\n") {
		t.Errorf("sent %q", r.sent(1))
	}
}

func TestCatalogRunDefaultPath(t *testing.T) {
	r := newRunRig(t, writeThenDone, plainAnswer)
	dir := defaultCatalogDir(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	// The rig's catalog lists its bundle by a relative path.
	if err := os.Rename(filepath.Dir(r.catalog), dir); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	journal := filepath.Join(t.TempDir(), "journal") // The rig's was beside its catalog.
	err := execute(context.Background(), []string{"catalog", "run", "w", "--journal", journal}, &out, &errOut)
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	line := "catalog " + filepath.Join(dir, "agency.json") + "\n"
	if !strings.HasPrefix(errOut.String(), line) {
		t.Errorf("standard error does not begin with %q:\n%s", line, errOut.String())
	}
	wantAll(t, out.String(), "Status: finished\n")
	if strings.Contains(out.String(), line) {
		t.Errorf("standard output has the catalog line:\n%s", out.String())
	}
}

func TestCatalogRunJSONAndInputFile(t *testing.T) {
	r := newRunRig(t, writeThenDone, plainAnswer)
	input := filepath.Join(t.TempDir(), "in")
	writeFile(t, input, "from a file")
	stdout, stderr, err := r.run("--input-file", input, "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	var res flowrun.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if res.Status != "finished" || res.FinalState != "done" || res.Steps != 1 || res.Outputs["work"] == nil {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(r.sent(1), "Workflow input:\nfrom a file\n") {
		t.Errorf("sent %q", r.sent(1))
	}
	out, err := runCLI(t, "metrics", "--journal", r.journal, "--run", res.RunID, "--by", "step")
	if err != nil || !strings.Contains(out, res.RunID+" / 1 / work") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestCatalogRunLargeInputFile(t *testing.T) {
	r := newRunRig(t, writeThenDone, plainAnswer)
	input := filepath.Join(t.TempDir(), "in")
	text := strings.Repeat("a", 1<<20+1)
	writeFile(t, input, text)
	stdout, stderr, err := r.run("--input-file", input)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	wantAll(t, stdout, "Status: finished\n", "Content: THE DOCUMENT\n")
	if !strings.Contains(r.sent(1), "Workflow input:\n"+text+"\n") {
		t.Error("the agent was not sent the input")
	}
}

func TestCatalogRunFailurePrintsTheResult(t *testing.T) {
	r := newRunRig(t, writeThenDone, "no answer at all")
	stdout, stderr, err := r.run()
	if err == nil {
		t.Fatalf("no error:\n%s", stderr)
	}
	wantAll(t, stdout, "Status: failed\n", "Final state: work\n", "Error: ", "invalid agent answer")
	wantAll(t, stderr, "step 1: work: failed (")
}

func TestCatalogRunStillRunning(t *testing.T) {
	old := progressInterval
	t.Cleanup(func() { progressInterval = old })
	progressInterval = 100 * time.Millisecond
	r := newRunRig(t, writeThenDone, plainAnswer)
	writeFile(t, filepath.Join(r.seen, "slow"), "")
	_, stderr, err := r.run()
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	wantAll(t, stderr, "step 1: work: still running (")
}

func TestCatalogRunApproval(t *testing.T) {
	r := newRunRig(t, writeThenApprove, plainAnswer, plainAnswer)
	// An empty and a part of an outcome are asked for again.
	answers(t, strings.NewReader("\ngrant\nchanges\nshorter\ngranted\n\n"))
	stdout, stderr, err := r.run()
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	wantAll(t, stderr, "step 2: approval: waiting for you\n", "Approval: publish\n", "State: work\nOutcome: ok\nReason: done\nContent: THE DOCUMENT\n",
		"Outcome (changes, granted): ", "Reason (optional): ", "step 2: approval: changes (", "step 4: approval: granted (")
	if n := strings.Count(stderr, "Outcome (changes, granted): "); n != 4 {
		t.Errorf("asked %d times:\n%s", n, stderr)
	}
	if strings.Contains(stdout, "Outcome (") || !strings.Contains(stdout, "Status: finished\n") {
		t.Errorf("stdout:\n%s", stdout)
	}
	wantAll(t, stdout, "State: approval\nOutcome: granted\n")
	if !strings.Contains(r.sent(2), "shorter") {
		t.Errorf("sent %q", r.sent(2))
	}
}

func TestCatalogRunApprovalNotAnswered(t *testing.T) {
	for name, input := range map[string]string{"unknown": "yes\nno\ny\ngranted\n", "end of input": ""} {
		t.Run(name, func(t *testing.T) {
			r := newRunRig(t, writeThenApprove, plainAnswer)
			answers(t, strings.NewReader(input))
			stdout, stderr, err := r.run()
			if !errors.Is(err, flowrun.ErrNotAnswered) {
				t.Fatalf("%v\n%s", err, stderr)
			}
			if n := strings.Count(stderr, "Outcome (changes, granted): "); n != 3 {
				t.Errorf("asked %d times:\n%s", n, stderr)
			}
			wantAll(t, stdout, "Status: canceled\n", "Final state: approval\n")
		})
	}
}

func TestCatalogRunRefusals(t *testing.T) {
	dir := t.TempDir()
	big, binary := filepath.Join(dir, "big"), filepath.Join(dir, "binary")
	writeFile(t, big, strings.Repeat("a", maxInputBytes+1))
	writeFile(t, binary, "\xff")
	for name, tc := range map[string]struct {
		states string
		args   []string
		want   string
	}{
		"both inputs":    {writeThenDone, []string{"--input", "a", "--input-file", big}, "exclusive"},
		"large file":     {writeThenDone, []string{"--input-file", big}, "larger than"},
		"not UTF-8":      {writeThenDone, []string{"--input-file", binary}, "not valid UTF-8"},
		"no file":        {writeThenDone, []string{"--input-file", filepath.Join(dir, "none")}, "--input-file"},
		"no terminal":    {writeThenApprove, nil, "must be a terminal"},
		"worker":         {workThenApprove, nil, `state "building" needs worker "x"`},
		"no journal":     {writeThenDone, []string{"--journal", ""}, "--journal is required"},
		"unknown target": {writeThenDone, []string{"--repo", "nope"}, "unknown repository shortcut"},
		"zero calls":     {writeThenDone, []string{"--max-calls", "0"}, "--max-calls must be positive"},
		"negative calls": {writeThenDone, []string{"--max-calls=-1"}, "--max-calls must be positive"},
		"zero tokens":    {writeThenDone, []string{"--max-tokens", "0"}, "--max-tokens must be positive"},
		"minus tokens":   {writeThenDone, []string{"--max-tokens=-1"}, "--max-tokens must be positive"},
		"zero cost":      {writeThenDone, []string{"--max-cost", "0"}, "--max-cost must be a positive amount"},
		"negative cost":  {writeThenDone, []string{"--max-cost=-1"}, "--max-cost must be a positive amount"},
		"NaN cost":       {writeThenDone, []string{"--max-cost", "NaN"}, "--max-cost must be a positive amount"},
		"infinite cost":  {writeThenDone, []string{"--max-cost", "+Inf"}, "--max-cost must be a positive amount"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRunRig(t, tc.states, plainAnswer)
			mapFile := filepath.Join(t.TempDir(), "repos.json")
			writeFile(t, mapFile, `{"version": 1, "repos": [{"shortcut": "w", "github": "acme/widgets", "checkout": "/nonexistent"}]}`)
			t.Setenv("AGENCY_REPOS", mapFile)
			stdout, _, err := r.run(tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || stdout != "" {
				t.Errorf("%q, %v; want %q", stdout, err, tc.want)
			}
			if _, err := os.Stat(r.journal); err == nil || r.calls() != 0 {
				t.Errorf("journal written or %d calls", r.calls())
			}
		})
	}
}

// A host offers worker steps, and this command still refuses them, before it
// calls an agent or writes anything.
func TestCatalogRunRefusesAWorkerStep(t *testing.T) {
	r := newRunRig(t, `{"work": {"do": {"agent": "writer"}, "on": {"ok": "building"}},
		"building": {"do": {"worker": "build"}, "on": {"built": "done"}}, "done": {"end": true}}`, plainAnswer)
	stdout, stderr, err := r.run("--input", "the topic")
	if err == nil || !strings.Contains(err.Error(), `state "building" needs worker "build"`) || stdout != "" {
		t.Errorf("%q, %v\n%s", stdout, err, stderr)
	}
	if _, err := os.Stat(r.journal); !errors.Is(err, os.ErrNotExist) || r.calls() != 0 {
		t.Errorf("journal: %v, %d calls", err, r.calls())
	}
}

const writeTwice = `{"work": {"do": {"agent": "writer"}, "on": {"ok": "again"}},
	"again": {"do": {"agent": "writer"}, "on": {"ok": "done"}}, "done": {"end": true}}`

// limited gives the rig's catalog file these limits, and returns its bytes.
func (r *runRig) limited(limits string) []byte {
	r.t.Helper()
	writeFile(r.t, r.catalog, `{"version": 1, "authority": "Read only.", "llm": {"provider": "claude-code", "model": "m"},
		"workflows": ["w"], "limits": `+limits+`}`)
	data, err := os.ReadFile(r.catalog)
	if err != nil {
		r.t.Fatal(err)
	}
	return data
}

// unchanged checks that the catalog file still has these bytes.
func (r *runRig) unchanged(want []byte) {
	r.t.Helper()
	if got, err := os.ReadFile(r.catalog); err != nil || !bytes.Equal(got, want) {
		r.t.Errorf("catalog file = %s, %v", got, err)
	}
}

func TestCatalogRunRaisesALimit(t *testing.T) {
	r := newRunRig(t, writeTwice, plainAnswer, plainAnswer)
	file := r.limited(`{"max_calls_per_run": 1, "max_tokens_per_run": 5000, "max_tool_calls_per_run": 7, "max_cost_usd_per_run": 0.5}`)
	stdout, stderr, err := r.run("--max-calls", "2")
	if err != nil || r.calls() != 2 {
		t.Fatalf("%v, %d calls\n%s", err, r.calls(), stderr)
	}
	wantAll(t, stdout, "Status: finished\n")
	wantAll(t, stderr, "limits: 2 calls, 5000 tokens, 7 tool calls, $0.5 of metered calls\n")
	r.unchanged(file)
}

func TestCatalogRunLowersALimit(t *testing.T) {
	r := newRunRig(t, writeTwice, plainAnswer, plainAnswer)
	file := r.limited(`{"max_calls_per_run": 5, "max_tokens_per_run": 5000, "max_tool_calls_per_run": 7}`)
	stdout, stderr, err := r.run("--max-calls", "1")
	if err == nil || !strings.Contains(err.Error(), "call limit of 1") || r.calls() != 1 {
		t.Fatalf("%v, %d calls\n%s", err, r.calls(), stderr)
	}
	wantAll(t, stdout, "Status: failed\n")
	wantAll(t, stderr, "limits: 1 calls, 5000 tokens, 7 tool calls, no cost limit\n")
	r.unchanged(file)
}

func TestCatalogRunShowsTheLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"defaults": {nil, "limits: 25 calls, 200000 tokens, 20 tool calls, no cost limit\n"},
		"flags": {[]string{"--max-calls", "9", "--max-tokens", "1000", "--max-cost", "2.5"},
			"limits: 9 calls, 1000 tokens, 20 tool calls, $2.5 of metered calls\n"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRunRig(t, writeThenDone, plainAnswer)
			stdout, stderr, err := r.run(tc.args...)
			if err != nil {
				t.Fatalf("%v\n%s", err, stderr)
			}
			wantAll(t, stderr, "\n"+tc.want)
			if strings.Contains(stdout, "limits:") {
				t.Errorf("stdout:\n%s", stdout)
			}
		})
	}
}

func TestCatalogRunCostLimitNeedsPrices(t *testing.T) {
	r := newRunRig(t, writeThenDone, plainAnswer)
	writeCatalog(t, filepath.Dir(r.catalog), testLLM, "w")
	stdout, _, err := r.run("--max-cost", "1")
	if err == nil || !strings.Contains(err.Error(), "input_usd_per_mtok") || stdout != "" {
		t.Errorf("%q, %v", stdout, err)
	}
	if _, err := os.Stat(r.journal); err == nil || r.calls() != 0 {
		t.Errorf("journal written or %d calls", r.calls())
	}
}

func TestCatalogRunRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base"},
		{"update-ref", "refs/remotes/origin/main", "HEAD"},
		{"remote", "add", "origin", "git@github.com:acme/widgets.git"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mapFile := filepath.Join(t.TempDir(), "repos.json")
	writeFile(t, mapFile, `{"version": 1, "repos": [{"shortcut": "wid", "github": "acme/widgets", "checkout": "`+dir+`"}]}`)
	t.Setenv("AGENCY_REPOS", mapFile)
	r := newRunRig(t, writeThenDone, plainAnswer)
	if _, stderr, err := r.run("--repo", "wid"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if !strings.Contains(r.sent(1), "Target repository: github.com/acme/widgets") {
		t.Errorf("sent %q", r.sent(1))
	}
}
