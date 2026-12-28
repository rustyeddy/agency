//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

const planBody = "# Add a summary command\n\n## Goal\n\nIssue #7.\n\n## Changes\n\nAdd it.\n"

// plannerRig is a devRig of a public repository, with a fake claude.
type plannerRig struct {
	*devRig
	seen string // Where claude leaves "stdin" and "calls".
}

func newPlannerRig(t *testing.T, status string, blocks ...string) *plannerRig {
	t.Helper()
	r := &plannerRig{devRig: newDevRig(t), seen: t.TempDir()}
	r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"main","private":false}`)
	r.write(filepath.Join(r.gh, "posted"), `{"id":55}`)
	r.write(filepath.Join(r.gh, "comment"), string(comment(t, 55, "OWNER", "alice", "## Plan\n\n"+planBody)))
	answer, err := json.Marshal(map[string]any{"status": status, "reason": "because", "findings": append([]string{}, blocks...)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": string(answer),
		"usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	if err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.seen, "stream"), `{"type":"system","subtype":"init","apiKeySource":"none","model":"claude-sonnet-5-6","tools":["Glob","Grep","Read"],"permissionMode":"dontAsk"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":99999999999,"rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.25,"resetsAt":99999999999,"status":"allowed"}}}}
`+string(result)+"\n")
	bin := t.TempDir()
	claude := `#!/bin/sh
if [ "$1" = auth ]; then
	echo '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}'
	exit 0
fi
echo x >> '` + r.seen + `/calls'
cat > '` + r.seen + `/stdin'
cat '` + r.seen + `/stream'
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(claude), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	r.issue(`,"body":"There is no summary.","comments":1`) // As GitHub has it: a number.
	r.comments("comments", comment(t, 1, "NONE", "eve", "Please also do this."))
	return r
}

func ready(t *testing.T) *plannerRig {
	return newPlannerRig(t, "ready", "# Add a summary command", "## Goal\n\nIssue #7.", "## Changes\r\n\r\nAdd it.\n")
}

func TestPlanIssueToFile(t *testing.T) {
	r := ready(t)
	file := filepath.Join(t.TempDir(), "plan.md")
	out, err := runCLI(t, "plan", "tiny", "7", "--file", file)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != planBody {
		t.Fatalf("%v: %q", err, data)
	}
	if got := r.commentPosts(); len(got) != 0 {
		t.Errorf("posted %q", got)
	}
	asked, err := os.ReadFile(filepath.Join(r.seen, "stdin"))
	if err != nil || !strings.Contains(string(asked), "There is no summary.") || !strings.Contains(string(asked), "Please also do this.") || !strings.Contains(string(asked), "untrusted evidence") {
		t.Errorf("%v: %s", err, asked)
	}
	// `develop start` takes it.
	r.plan = file
	if out, err := r.start("--host-checks"); err != nil || !strings.Contains(out, "| # Add a summary command\n") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestPlanIssuePost(t *testing.T) {
	for name, c := range map[string]struct {
		reply string
		post  bool
	}{"yes": {"y\n", true}, "no": {"n\n", false}, "enter": {"\n", false}, "end of input": {"", false}} {
		t.Run(name, func(t *testing.T) {
			r := ready(t)
			answers(t, strings.NewReader(c.reply))
			out, err := runCLI(t, "plan", issueURL)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, want := range []string{"Visibility: PUBLIC", "| ## Plan\n| \n| # Add a summary command\n"} {
				if !strings.Contains(out, want) {
					t.Errorf("the preview lacks %q:\n%s", want, out)
				}
			}
			if calls, err := os.ReadFile(filepath.Join(r.seen, "calls")); err != nil || string(calls) != "x\n" {
				t.Errorf("model calls: %v %q", err, calls)
			}
			posted := r.commentPosts()
			if !c.post {
				if len(posted) != 0 || !strings.Contains(out, "Nothing was done.") {
					t.Errorf("%q\n%s", posted, out)
				}
				drafts := r.drafts(t)
				if len(drafts) != 1 {
					t.Fatalf("drafts %q", drafts)
				}
				checkDraft(t, drafts[0])
				if !strings.Contains(out, "The draft is saved for editing: "+drafts[0]+"\n") {
					t.Errorf("no path:\n%s", out)
				}
				return
			}
			if drafts := r.drafts(t); len(drafts) != 0 {
				t.Errorf("drafts %q", drafts)
			}
			if len(posted) != 1 || !slices.Contains(posted[0], "repos/acme/tiny/issues/7/comments") || posted[0][len(posted[0])-1] != "body=## Plan\n\n"+planBody {
				t.Errorf("posted %q", posted)
			}
			if !strings.Contains(out, "Comment:  "+issueURL+"#issuecomment-55\n") {
				t.Errorf("%s", out)
			}
		})
	}
}

// drafts are the plans saved in the default journal directory.
func (r *plannerRig) drafts(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(r.state, "agency", "plan-journal", "plan-*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func checkDraft(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != planBody {
		t.Errorf("%v: %q", err, data)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v: %v", err, fi)
	}
}

func TestPlanIssueDraftKeptOnError(t *testing.T) {
	for name, c := range map[string]struct {
		in     io.Reader
		stdout io.Writer
		want   string
	}{
		"prompt":  {iotest.ErrReader(errors.New("input is broken")), io.Discard, "input is broken"},
		"preview": {strings.NewReader("y\n"), failingWriter{}, "stdout is closed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ready(t)
			answers(t, c.in)
			err := execute(context.Background(), []string{"plan", "tiny", "7"}, c.stdout, io.Discard)
			drafts := r.drafts(t)
			if len(drafts) != 1 {
				t.Fatalf("%v: drafts %q", err, drafts)
			}
			checkDraft(t, drafts[0])
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), drafts[0]) {
				t.Errorf("%v", err)
			}
			if got := r.commentPosts(); len(got) != 0 {
				t.Errorf("posted %q", got)
			}
		})
	}
}

func TestPlanIssueDraftKeptOnFailedPost(t *testing.T) {
	r := ready(t)
	r.write(filepath.Join(r.gh, "fail-comment"), "")
	answers(t, strings.NewReader("y\n"))
	out, err := runCLI(t, "plan", "tiny", "7")
	drafts := r.drafts(t)
	if len(drafts) != 1 {
		t.Fatalf("%v: drafts %q\n%s", err, drafts, out)
	}
	checkDraft(t, drafts[0])
	if err == nil || !strings.Contains(err.Error(), "may now be on the issue") || !strings.Contains(err.Error(), drafts[0]) {
		t.Errorf("%v", err)
	}
}

func TestPlanIssueRefused(t *testing.T) {
	exists := filepath.Join(t.TempDir(), "there.md")
	if err := os.WriteFile(exists, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		status string
		blocks []string
		args   []string
		want   string
		called bool
	}{
		"clobber":     {"ready", nil, []string{"tiny", "7", "--file", exists}, "is not overwritten", false},
		"empty file":  {"ready", nil, []string{"tiny", "7", "--file", ""}, "--file names no file", false},
		"no terminal": {"ready", nil, []string{"tiny", "7"}, "needs a terminal", false},
		"workflow":    {"ready", nil, []string{"tiny", "7", "--workflow", "plan"}, "--workflow does not apply", false},
		"config":      {"ready", nil, []string{"tiny", "7", "--config", exampleConfig}, "--config does not apply", false},
		"file alone":  {"ready", nil, []string{"--file", "x.md"}, "needs an issue", false},
		"from alone":  {"ready", nil, []string{"--from", "x.md"}, "needs an issue", false},
		"approve":     {"ready", nil, []string{"tiny", "7", "--approve", "x"}, "--approve needs --from", false},
		"blocked":     {"blocked", []string{"Which one?"}, []string{"tiny", "7", "--file", "new"}, `"Which one?"`, true},
		"no title":    {"ready", []string{"## Goal"}, []string{"tiny", "7", "--file", "new"}, "# Title", true},
		"hidden":      {"ready", []string{"# T", "a\u200bb"}, []string{"tiny", "7", "--file", "new"}, "U+200B", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlannerRig(t, c.status, c.blocks...)
			file := filepath.Join(t.TempDir(), "new.md")
			args := append([]string{"plan"}, c.args...)
			if args[len(args)-1] == "new" {
				args[len(args)-1] = file
			}
			out, err := runCLI(t, args...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(r.seen, "stdin")); (err == nil) != c.called {
				t.Errorf("model called: %v", err == nil)
			}
			if _, err := os.Lstat(file); err == nil {
				t.Error("a file was written")
			}
			if got := r.commentPosts(); len(got) != 0 {
				t.Errorf("posted %q", got)
			}
		})
	}
	if data, _ := os.ReadFile(exists); string(data) != "mine\n" {
		t.Errorf("overwritten: %q", data)
	}
}

func TestPlanIssueWithASecretIsNotPosted(t *testing.T) {
	r := newPlannerRig(t, "ready", "# T", "key AKIA"+"ABCDEFGHIJKLMNOP") // Split, so that publishing this file is not refused.
	answers(t, strings.NewReader("y\n"))
	out, err := runCLI(t, "plan", "tiny", "7")
	if err == nil || !strings.Contains(err.Error(), "an AWS access key ID") || len(r.commentPosts()) != 0 {
		t.Fatalf("%v\n%s", err, out)
	}
}
