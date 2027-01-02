package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
)

const exampleCatalog = "../../examples/catalog/agency.json"

// catalogOutput runs a catalog command that must succeed.
func catalogOutput(t *testing.T, file string, args ...string) string {
	t.Helper()
	out, err := runCLI(t, append([]string{"catalog", "--catalog", file}, args...)...)
	if err != nil {
		t.Fatalf("catalog %v: %v", args, err)
	}
	return out
}

func catalogJSON(t *testing.T, v any, file string, args ...string) string {
	t.Helper()
	out := catalogOutput(t, file, append(args, "--json")...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

func wantAll(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeBundle writes a bundle with the one agent "writer" and its skill "s".
func writeBundle(t *testing.T, root, id, instructions, skill string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"workflow": map[string]any{"id": id, "version": "1", "initial": "work", "states": map[string]any{
			"work": map[string]any{"do": map[string]any{"agent": "writer"}, "on": map[string]any{"ok": "done"}},
			"done": map[string]any{"end": true},
		}},
		"agents": map[string]any{"writer": map[string]any{"role": "Writer", "instructions": instructions, "skills": []string{"s"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, id, "workflow.json"), string(data))
	writeFile(t, filepath.Join(root, id, "skills", "s", "SKILL.md"), "---\nname: s\ndescription: A skill.\n---\n"+skill+"\n")
}

// writeCatalog writes an operator's file listing the bundles, on the llm.
func writeCatalog(t *testing.T, root, llm string, bundles ...string) string {
	t.Helper()
	list, err := json.Marshal(bundles)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "agency.json")
	writeFile(t, path, `{"version": 1, "authority": "Read only.", "llm": `+llm+`, "workflows": `+string(list)+`}`)
	return path
}

const testLLM = `{"provider": "claude", "model": "m"}`

func TestCatalogListAndShow(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		wants []string
	}{
		{[]string{"workflow", "list"}, []string{"ID", "VERSION", "document-review", "Draft and review a short document."}},
		{[]string{"workflow", "show", "document-review"}, []string{
			"Initial state: drafting", "drafting: agent writer", "approval: approval release", "done: end",
			"    blocked -> stopped\n    ready -> reviewing\n    max_visits: 3\n    exhausted: stopped\n",
		}},
		{[]string{"agent", "list"}, []string{"NAME", "ROLE", "WORKFLOWS", "writer", "reviewer"}},
		{[]string{"agent", "show", "writer"}, []string{
			"Role: Writer", "Instructions: Write for a reader new to the subject.",
			"Skills: write-draft", "Tools: word-count", "Workflows: document-review",
		}},
		{[]string{"role", "list"}, []string{"PROVIDER", "FALLBACK", "Reviewer", "gpt-6.2-sol", "own", "default"}},
		{[]string{"role", "show", "Reviewer"}, []string{"Route: own", "Provider: openai", "Cost: not read; pass --journal DIR"}},
		{[]string{"role", "show", "Writer"}, []string{"Route: default", "Provider: claude", "Agents: writer (document-review)"}},
		{[]string{"skill", "list"}, []string{"ID", "DESCRIPTION", "write-draft", "review-draft"}},
		{[]string{"skill", "show", "write-draft"}, []string{"ID: write-draft", "Instructions", "Workflows: document-review"}},
	} {
		wantAll(t, catalogOutput(t, exampleCatalog, tc.args...), tc.wants...)
		var v any
		catalogJSON(t, &v, exampleCatalog, tc.args...)
	}

	var workflows []catalog.WorkflowInfo
	catalogJSON(t, &workflows, exampleCatalog, "workflow", "list")
	if len(workflows) != 1 || len(workflows[0].Agents) != 2 || workflows[0].Agents[0].Name != "reviewer" || workflows[0].Dir == "" {
		t.Errorf("workflows = %+v", workflows)
	}
	var one catalog.WorkflowInfo
	catalogJSON(t, &one, exampleCatalog, "workflow", "show", "document-review")
	if one.Initial != "drafting" || one.States["drafting"].MaxVisits != 3 {
		t.Errorf("workflow = %+v", one)
	}

	var agents []catalog.AgentInfo
	out := catalogJSON(t, &agents, exampleCatalog, "agent", "show", "writer")
	if len(agents) != 1 || agents[0].Role != "Writer" || agents[0].Instructions == "" ||
		strings.Join(agents[0].Skills, ",") != "write-draft" || strings.Join(agents[0].Tools, ",") != "word-count" ||
		strings.Join(agents[0].Workflows, ",") != "document-review" {
		t.Errorf("agent writer = %s", out)
	}
	wantAll(t, catalogJSON(t, &agents, exampleCatalog, "agent", "show", "reviewer"), `"tools": []`)

	var role shownRole
	out = catalogJSON(t, &role, exampleCatalog, "role", "show", "Reviewer")
	if !role.OwnRoute || role.Cost != nil || role.Fallback != nil {
		t.Errorf("role Reviewer = %s", out)
	}
	wantAll(t, out, `"cost": null`, `"fallback": null`)
	catalogJSON(t, &role, exampleCatalog, "role", "show", "Writer")
	if role.OwnRoute {
		t.Error("role Writer has its own route")
	}

	var skills []catalog.SkillInfo
	out = catalogJSON(t, &skills, exampleCatalog, "skill", "show", "write-draft")
	if len(skills) != 1 || skills[0].Instructions == "" || strings.Join(skills[0].Workflows, ",") != "document-review" {
		t.Errorf("skill write-draft = %s", out)
	}
}

func TestCatalogFallback(t *testing.T) {
	root := t.TempDir()
	writeBundle(t, root, "one", "Write.", "Do it.")
	file := writeCatalog(t, root, `{"provider": "codex", "model": "plan-model", "fallback":
		{"provider": "openai", "model": "api-model", "api_key_env": "SECRET_KEY_ENV", "input_usd_per_mtok": 1, "output_usd_per_mtok": 2}}`, "one")

	var role shownRole
	out := catalogJSON(t, &role, file, "role", "show", "Writer")
	if role.Provider != "codex" || role.Fallback == nil || *role.Fallback != (catalog.RouteInfo{Provider: "openai", Model: "api-model"}) {
		t.Errorf("role = %s", out)
	}
	for _, args := range [][]string{{"role", "list"}, {"role", "show", "Writer"}} {
		text := catalogOutput(t, file, args...)
		wantAll(t, text, "openai / api-model")
		jsonText := catalogOutput(t, file, append(args, "--json")...)
		for _, s := range []string{text, jsonText} {
			if strings.Contains(s, "SECRET_KEY_ENV") || strings.Contains(s, "api_key_env") {
				t.Errorf("%v shows the key variable:\n%s", args, s)
			}
		}
	}
}

func TestCatalogGroupsDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name                string
		instructions, skill string // Of bundle "two"; "one" has "Write." and "Do it."
		agents, skills      int
	}{
		{"identical", "Write.", "Do it.", 1, 1},
		{"different instructions", "Write well.", "Do it.", 2, 1},
		{"different skill", "Write.", "Do it well.", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeBundle(t, root, "one", "Write.", "Do it.")
			writeBundle(t, root, "two", tc.instructions, tc.skill)
			file := writeCatalog(t, root, testLLM, "two", "one")

			var agents []catalog.AgentInfo
			out := catalogJSON(t, &agents, file, "agent", "show", "writer")
			var skills []catalog.SkillInfo
			skillOut := catalogJSON(t, &skills, file, "skill", "show", "s")
			if len(agents) != tc.agents || len(skills) != tc.skills {
				t.Fatalf("got %d agents and %d skills:\n%s%s", len(agents), len(skills), out, skillOut)
			}
			if tc.agents == 1 && strings.Join(agents[0].Workflows, ",") != "one,two" {
				t.Errorf("workflows = %v", agents[0].Workflows)
			}
			if tc.skills == 1 && strings.Join(skills[0].Workflows, ",") != "one,two" {
				t.Errorf("skill workflows = %v", skills[0].Workflows)
			}
			// Each entry holds the skill content that it is grouped by.
			last := agents[len(agents)-1]
			if len(last.SkillContent) != 1 || last.SkillContent[0].ID != "s" || last.SkillContent[0].Description != "A skill." ||
				!strings.Contains(last.SkillContent[0].Instructions, tc.skill) {
				t.Errorf("skill content:\n%s", out)
			}
			if tc.agents == 2 {
				wantAll(t, catalogOutput(t, file, "agent", "show", "writer"), "Workflows: one\n\nName: writer\n", "Workflows: two\n")
			}
		})
	}
}

func TestCatalogRoleCost(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put := func(id, role string, extra map[string]any) {
		t.Helper()
		at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		p := map[string]any{"run_id": "r1", "agent_id": "a", "role": role, "provider": "p", "model": "m",
			"call": 1, "attempt": 1, "status": "ok", "usage_reported": true, "started_at": at, "finished_at": at}
		for k, v := range extra {
			p[k] = v
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		r := journal.Record{ID: id, Kind: "model_call", Revision: 1, RevisionID: journal.RevisionID(id, 1), SchemaVersion: 1, CreatedAt: at, Payload: data}
		if err := j.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	show := func(journalDir, role string) (shownRole, string, string) {
		t.Helper()
		var got shownRole
		out := catalogJSON(t, &got, exampleCatalog, "role", "show", role, "--journal", journalDir)
		if got.Cost == nil {
			t.Fatalf("no cost:\n%s", out)
		}
		return got, out, catalogOutput(t, exampleCatalog, "role", "show", role, "--journal", journalDir)
	}

	// No calls at all.
	got, out, text := show(dir, "Writer")
	if got.Cost.Attempts != 0 || got.Cost.EstimatedUSD != nil {
		t.Errorf("cost = %s", out)
	}
	wantAll(t, out, `"estimated_cost_usd": null`, `"reported_cost": []`)
	wantAll(t, text, "Attempts: 0", "Estimated cost (USD): -\n", "Reported cost: -\n")

	put("c1", "Writer", map[string]any{"cost_usd": 0.25})
	put("c2", "Writer", map[string]any{"billing": "plan"})
	put("c3", "Writer", map[string]any{"reported_cost": 2, "reported_cost_unit": "credits"})
	put("c4", "Reviewer", nil) // A call without a cost.

	got, out, text = show(dir, "Writer")
	if got.Cost.Attempts != 3 || got.Cost.PlanAttempts != 1 || got.Cost.EstimatedUSD == nil || *got.Cost.EstimatedUSD != 0.25 {
		t.Errorf("cost = %s", out)
	}
	wantAll(t, text, "Plan attempts: 1", "Estimated cost (USD): 0.250000 (1/3)", "Reported cost: 2.000000 credits (1/3)")

	got, out, text = show(dir, "Reviewer")
	if got.Cost.Attempts != 1 || got.Cost.EstimatedUSD != nil || len(got.Cost.Reported) != 0 {
		t.Errorf("cost = %s", out)
	}
	wantAll(t, text, "Estimated cost (USD): unknown (0/1)", "Reported cost: unknown (0/1)")
}

// defaultCatalogDir makes a temporary directory the home, and returns where the
// default catalog of it belongs. The directory is not created.
func defaultCatalogDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return filepath.Join(home, ".config", "agency", "catalog")
}

func TestCatalogDefaultPath(t *testing.T) {
	dir := defaultCatalogDir(t)
	writeBundle(t, dir, "mine", "Write.", "Do it.")
	writeCatalog(t, dir, testLLM, "mine") // A relative entry.

	for _, args := range [][]string{{"catalog", "workflow", "list"}, {"catalog", "workflow", "show", "mine"}} {
		var out, errOut bytes.Buffer
		if err := execute(context.Background(), args, &out, &errOut); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		wantAll(t, out.String(), "mine")
		if errOut.Len() != 0 {
			t.Errorf("%v: wrote %q to standard error", args, errOut.String())
		}
	}

	// A named catalog wins.
	out := catalogOutput(t, exampleCatalog, "workflow", "list")
	wantAll(t, out, "document-review")
	if strings.Contains(out, "mine") {
		t.Errorf("the default was read:\n%s", out)
	}

	_, err := runCLI(t, "catalog", "--catalog", "", "workflow", "list")
	if err == nil || !strings.Contains(err.Error(), "--catalog needs a file") {
		t.Errorf(`--catalog "": error = %v`, err)
	}
}

func TestCatalogDefaultPathErrors(t *testing.T) {
	dir := defaultCatalogDir(t)
	path := filepath.Join(dir, "agency.json")

	_, err := runCLI(t, "catalog", "workflow", "list")
	if err == nil {
		t.Fatal("no error without a default catalog")
	}
	wantAll(t, err.Error(), "no catalog at "+path+": ", "--catalog")

	writeCatalog(t, dir, testLLM, "absent-bundle")
	_, err = runCLI(t, "catalog", "workflow", "list")
	if err == nil {
		t.Fatal("no error with a missing bundle")
	}
	wantAll(t, err.Error(), "absent-bundle")
	if strings.Contains(err.Error(), "no catalog at") {
		t.Errorf("error = %v", err)
	}
}

func TestCatalogErrors(t *testing.T) {
	defaultCatalogDir(t) // Empty, for the case without --catalog.
	missing := filepath.Join(t.TempDir(), "none")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"catalog", "workflow", "list"}, "--catalog"},
		{[]string{"catalog", "--catalog", exampleCatalog, "workflow", "show", "nope"}, `"nope"`},
		{[]string{"catalog", "--catalog", exampleCatalog, "agent", "show", "nope"}, `"nope"`},
		{[]string{"catalog", "--catalog", exampleCatalog, "role", "show", "nope"}, `"nope"`},
		{[]string{"catalog", "--catalog", exampleCatalog, "skill", "show", "nope"}, `"nope"`},
		{[]string{"catalog", "--catalog", exampleCatalog, "role", "show", "Writer", "--journal", missing}, "open journal"},
		{[]string{"catalog", "--catalog", exampleCatalog, "role", "show", "Writer", "--journal", ""}, "--journal"},
		{[]string{"catalog", "--catalog", exampleCatalog, "role", "show", "Writer", "--journal="}, "--journal"},
	} {
		out, err := runCLI(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error = %v, want %q", tc.args, err, tc.want)
		}
		if out != "" {
			t.Errorf("%v: wrote %q", tc.args, out)
		}
	}
}

func TestCatalogShowAttempts(t *testing.T) {
	for name, attempts := range map[string]string{"with": `, "attempts": 3`, "without": ""} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeBundle(t, root, "one", "Write.", "Do it.")
			writeFile(t, filepath.Join(root, "one", "workflow.json"), `{
				"workflow": {"id": "one", "version": "1", "initial": "work", "states": {
					"work": {"do": {"agent": "writer"}, "on": {"ok": "check"}},
					"check": {"do": {"worker": "check-links"`+attempts+`}, "on": {"ok": "done"}},
					"done": {"end": true}
				}},
				"agents": {"writer": {"role": "Writer", "instructions": "Write.", "skills": ["s"]}}
			}`)
			file := writeCatalog(t, root, testLLM, "one")
			text := catalogOutput(t, file, "workflow", "show", "one")
			var w catalog.WorkflowInfo
			out := catalogJSON(t, &w, file, "workflow", "show", "one")
			if attempts == "" {
				wantAll(t, text, "  check: worker check-links\n    ok -> done\n")
				if strings.Contains(text, "attempts") || strings.Contains(out, "attempts") {
					t.Errorf("attempts shown:\n%s%s", text, out)
				}
				return
			}
			wantAll(t, text, "  check: worker check-links\n    ok -> done\n    attempts: 3\n")
			if w.States["check"].Do.Attempts != 3 {
				t.Errorf("workflow = %s", out)
			}
		})
	}
}

func TestCatalogEscapesBundleText(t *testing.T) {
	root := t.TempDir()
	writeBundle(t, root, "one", "First.\nSecond \x1b[31m.", "Do it.")
	file := writeCatalog(t, root, testLLM, "one")
	out := catalogOutput(t, file, "agent", "show", "writer")
	wantAll(t, out, "Instructions:\n  First.\n  Second \\u001b[31m.\n")
	if strings.Contains(out, "\x1b") {
		t.Errorf("control character written:\n%q", out)
	}
}
