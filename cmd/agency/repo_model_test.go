//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// planned runs the shipped plan workflow on a tiny repository with models: a
// claude that answers answer, on a plan, and a gh that knows the issue. seen
// is where claude left its directory, in "pwd", the files there, in "ls", and
// what it was asked, in "stdin".
func planned(t *testing.T, answer string) (out, journal, seen string, err error) {
	t.Helper()
	dir := tinyRepo(t)
	data, err := os.ReadFile(sdlcConfig)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c["skills_dir"], err = filepath.Abs(filepath.Join(filepath.Dir(sdlcConfig), "skills")); err != nil {
		t.Fatal(err)
	}
	// Roles with tools need a fallback. It is for a used up plan, so nothing
	// calls it here.
	c["llm"] = map[string]any{"provider": "claude-code", "model": "a-model", "fallback": map[string]any{
		"provider": "openrouter", "model": "a/model", "input_usd_per_mtok": 1, "output_usd_per_mtok": 1}}
	t.Setenv("OPENROUTER_API_KEY", "not-a-key")
	if data, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	seen = t.TempDir()
	config := filepath.Join(seen, "workflow.json")
	result, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": answer,
		"usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"type":"system","subtype":"init","apiKeySource":"none","model":"a-model","tools":["Glob","Grep","Read"],"permissionMode":"dontAsk"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":99999999999,"rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.25,"resetsAt":99999999999,"status":"allowed"}}}}
` + string(result) + "\n"
	for path, text := range map[string]string{
		config:                        string(data),
		filepath.Join(seen, "stream"): stream,
		filepath.Join(bin, "gh"):      "#!/bin/sh\n[ \"$1 $2\" = 'issue view' ] && echo \"the text of the issue: $5\"\n",
		filepath.Join(bin, "claude"): `#!/bin/sh
if [ "$1" = auth ]; then
	echo '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}'
	exit 0
fi
pwd > '` + seen + `/pwd'
ls -A > '` + seen + `/ls'
cat > '` + seen + `/stdin'
cat '` + seen + `/stream'
`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	journal = filepath.Join(t.TempDir(), "journal")
	// Not in the commit, so not for the model.
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "run", "--runtime", "model", "--repo", dir, "--issue", "4", "--workflow", "plan", "--config", config, "--journal", journal)
	return out, journal, seen, err
}

// A run with models gets a snapshot of the base commit, which is removed, the
// tools with the run's values, and the journal; its report counts the reads.
func TestModelRunWithARepository(t *testing.T) {
	for name, tc := range map[string]struct{ answer, status string }{
		"ready":     {`{"status":"ready","reason":"done","findings":["a plan"]}`, "succeeded"},
		"no answer": {"nothing", "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			out, journal, seen, err := planned(t, tc.answer)
			if (err == nil) != (tc.status == "succeeded") {
				t.Fatalf("%v\n%s", err, out)
			}
			var got struct {
				Run  struct{ Mode, Status string }
				Repo struct {
					Repository string   `json:"repository"`
					Incomplete []string `json:"incomplete_because"`
				}
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got.Run.Mode != "research" || got.Run.Status != tc.status || got.Repo.Repository != "example.com/acme/tiny" || len(got.Repo.Incomplete) != 0 {
				t.Errorf("%s", out)
			}
			read := func(name string) string {
				data, err := os.ReadFile(filepath.Join(seen, name))
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(data))
			}
			if got := read("ls"); got != "README.md" {
				t.Errorf("the model saw the files %q", got)
			}
			if _, err := os.Stat(read("pwd")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the snapshot %s is still there: %v", read("pwd"), err)
			}
			if asked := read("stdin"); !strings.Contains(asked, "the text of the issue: 4") {
				t.Errorf("the model was not given the issue: %s", asked)
			}
			records := ""
			for _, data := range fileBytes(t, journal) {
				records += data
			}
			for _, kind := range []string{"run", "model_call", "tool_call", "repo_check"} {
				if !strings.Contains(records, `"kind": "`+kind+`"`) && !strings.Contains(records, `"kind":"`+kind+`"`) {
					t.Errorf("the journal has no %s", kind)
				}
			}
		})
	}
}

// What the flags are missing is said in their terms.
func TestRunFlagErrors(t *testing.T) {
	dir := tinyRepo(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	noJournal := configWith(t, nil)
	for want, args := range map[string][]string{
		"model runtime requires a journal: set journal_dir in the config file or pass --journal":                          {"run", "--runtime", "model", "--config", noJournal},
		"tools [issue-view pr-view pr-checks pr-diff repo-file repo-tree] run in the target repository: pass --repo PATH": {"run", "--pr", "3", "--config", sdlcConfig},
		"--repo given, but no tool in the configuration declares in_repo":                                                 {"run", "--repo", dir, "--config", exampleConfig},
		"--pr, --issue and --base need --repo":                                                                            {"plan", "--base", "main", "--config", sdlcConfig},
		"--repo needs exactly one of --pr (review) and --issue (plan)":                                                    {"run", "--runtime", "model", "--repo", dir, "--config", sdlcConfig},
	} {
		if out, err := runCLI(t, args...); err == nil || err.Error() != want || out != "" {
			t.Errorf("%v:\n got %v\nwant %s", args, err, want)
		}
	}
}
