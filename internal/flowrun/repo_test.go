//go:build unix

package flowrun

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// checkout is a clone of acme/widgets whose working tree differs from
// origin/main, and that commit.
func checkout(t *testing.T) (dir, commit string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "notes.txt"), "committed\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	commit = git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "update-ref", "refs/remotes/origin/main", commit)
	git(t, dir, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	write(t, filepath.Join(dir, "notes.txt"), "only in the working tree\n")
	return dir, commit
}

// fakeClaude puts a claude on PATH that records where it ran and what it saw
// there, and answers with text.
func fakeClaude(t *testing.T, text string) (seen string) {
	t.Helper()
	seen = t.TempDir()
	result, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text,
		"usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(seen, "stream"), `{"type":"system","subtype":"init","apiKeySource":"none","model":"m","tools":["Glob","Grep","Read"]}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false}}
`+string(result)+"\n")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "claude"), `#!/bin/sh
if [ "$1" = auth ]; then
	echo '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}'
	exit 0
fi
pwd > '`+seen+`/dir'
cat notes.txt > '`+seen+`/notes'
cat > '`+seen+`/stdin'
cat '`+seen+`/stream'
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return seen
}

const oneAgent = `{"drafting": {"do": {"agent": "writer"}, "on": {"ready": "done"}}, "done": {"end": true}}`

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRepositoryWithAPlanProvider(t *testing.T) {
	dir, commit := checkout(t)
	seen := fakeClaude(t, answer("ready", "r", "d"))
	m := newModels(t, "")
	o := options(t, load(t, spec{states: oneAgent, llm: `{"provider": "claude-code", "model": "m"}`}), m)
	o.Checkout, o.GitHub = dir, "acme/widgets"
	before := git(t, dir, "status", "--porcelain")

	res, err := Run(context.Background(), o)
	if err != nil || res.Status != "finished" {
		t.Fatalf("%+v, %v", res, err)
	}
	for _, revision := range []int{1, 2} {
		p := payload(t, o.Journal, "run", res.RunID, revision)
		if p["repository"] != "github.com/acme/widgets" || p["base_branch"] != "main" || p["base_commit"] != commit {
			t.Errorf("run = %v", p)
		}
	}
	snapshot := strings.TrimSpace(read(t, filepath.Join(seen, "dir")))
	if !strings.Contains(snapshot, "agency-snapshot-") {
		t.Errorf("claude ran in %q", snapshot)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Errorf("the snapshot is still there: %v", err)
	}
	if got := read(t, filepath.Join(seen, "notes")); got != "committed\n" {
		t.Errorf("claude saw %q", got)
	}
	if got := read(t, filepath.Join(seen, "stdin")); !strings.Contains(got, "pinned at commit "+commit) {
		t.Errorf("claude was sent %q", got)
	}
	if git(t, dir, "status", "--porcelain") != before || git(t, dir, "rev-parse", "HEAD") != commit ||
		read(t, filepath.Join(dir, "notes.txt")) != "only in the working tree\n" {
		t.Error("the checkout changed")
	}
}

func TestSnapshotIsRemovedWhenTheRunFails(t *testing.T) {
	dir, _ := checkout(t)
	seen := fakeClaude(t, "not an answer")
	m := newModels(t, "")
	o := options(t, load(t, spec{states: oneAgent, llm: `{"provider": "claude-code", "model": "m"}`}), m)
	o.Checkout, o.GitHub = dir, "acme/widgets"
	if res, err := Run(context.Background(), o); err == nil || res.Status != "failed" {
		t.Fatalf("%+v, %v", res, err)
	}
	if _, err := os.Stat(strings.TrimSpace(read(t, filepath.Join(seen, "dir")))); !os.IsNotExist(err) {
		t.Errorf("the snapshot is still there: %v", err)
	}
}

func TestToolsRunInTheRepository(t *testing.T) {
	dir, commit := checkout(t)
	m := newModels(t, "TOOL base", answer("ready", "r", "d"))
	o := options(t, load(t, spec{states: oneAgent, writerTools: []string{"base"},
		extra: `, "tools": [{"id": "base", "description": "d", "command": {"read_only": true, "executable": "echo", "args": ["{base}"], "in_repo": true}}], "grants": {"w": ["base"]}`}), m)
	o.Checkout, o.GitHub = dir, "acme/widgets"
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("%+v, %v", res, err)
	}
	if m.calls() != 2 || !strings.Contains(m.sent[1].body, commit+`\\n`) {
		t.Errorf("requests = %+v", m.sent)
	}
}

func TestRepositoryRefusals(t *testing.T) {
	dir, _ := checkout(t)
	m := newModels(t, "")
	c := load(t, spec{})
	for name, tc := range map[string]struct {
		change func(*Options)
		want   string
	}{
		"wrong origin":   {func(o *Options) { o.GitHub = "acme/other" }, "local origin must be exactly"},
		"journal inside": {func(o *Options) { o.Journal = filepath.Join(dir, "journal") }, "inside the target repository"},
		"not a checkout": {func(o *Options) { o.Checkout = t.TempDir() }, "not a git checkout"},
		"no fetched default": {func(o *Options) {
			o.Checkout, _ = checkout(t) // Its own, as the others share one.
			git(t, o.Checkout, "update-ref", "-d", "refs/remotes/origin/main")
		}, "origin/main"},
	} {
		t.Run(name, func(t *testing.T) {
			o := options(t, c, m)
			o.Checkout, o.GitHub = dir, "acme/widgets"
			tc.change(&o)
			refused(t, o, m, tc.want)
		})
	}
}
