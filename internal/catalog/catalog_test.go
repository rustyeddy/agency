package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type object = map[string]any

const draftSkill = "---\nname: draft\ndescription: Write a draft.\n---\n\nWrite the draft.\n"

// fixture is a valid catalog, to be changed by a test before it is written.
type fixture struct {
	operator, bundle object
	files            map[string]string // More files, relative to the operator's directory.
}

func newFixture() *fixture {
	return &fixture{
		operator: object{
			"version":   1,
			"authority": "Report an outcome.",
			"llm":       object{"provider": "claude", "model": "default-model"},
			"roles":     object{"Reviewer": object{"provider": "openai", "model": "review-model"}},
			"tools": []any{
				object{"id": "count", "description": "Count.", "command": object{"read_only": true, "executable": "./bin/count"}},
				object{"id": "listed", "description": "Listed only."},
			},
			"workflows": []any{"one"},
			"grants":    object{"flow-one": []any{"count"}},
		},
		bundle: object{
			"description": "A test workflow.",
			"workflow": object{
				"id": "flow-one", "version": "1", "initial": "drafting",
				"states": object{
					"drafting":  object{"do": object{"agent": "writer"}, "on": object{"ready": "reviewing"}},
					"reviewing": object{"do": object{"agent": "reviewer"}, "on": object{"ok": "done"}},
					"done":      object{"end": true},
				},
			},
			"agents": object{
				"writer":   object{"role": "Writer", "skills": []any{"draft"}, "tools": []any{"count"}},
				"reviewer": object{"role": "Reviewer", "instructions": "Read it."},
			},
		},
		files: map[string]string{"one/skills/draft/SKILL.md": draftSkill},
	}
}

func (f *fixture) agent(name string) object { return f.bundle["agents"].(object)[name].(object) }

func (f *fixture) tool(i int) object { return f.operator["tools"].([]any)[i].(object) }

// write writes the fixture to a new directory and returns the operator's file.
func (f *fixture) write(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"agency.json": encode(t, f.operator), "one/workflow.json": encode(t, f.bundle)}
	for name, text := range f.files {
		files[name] = text
	}
	for name, text := range files {
		writeFile(t, filepath.Join(dir, name), text)
	}
	return filepath.Join(dir, "agency.json")
}

func encode(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// refused loads path, which must fail with an error holding every one of want,
// and the same error each time.
func refused(t *testing.T, path string, want ...string) {
	t.Helper()
	_, err := Load(path)
	if err == nil {
		t.Fatalf("loaded; want an error with %q", want)
	}
	for _, w := range append(want, filepath.Dir(path)) {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
	for range 10 {
		if _, again := Load(path); again == nil || again.Error() != err.Error() {
			t.Fatalf("error changed from %q to %v", err, again)
		}
	}
}

func TestExample(t *testing.T) {
	c, err := Load("../../examples/catalog/agency.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Bundles) != 1 || c.Bundles[0].Workflow.ID != "document-review" {
		t.Fatalf("bundles = %+v", c.Bundles)
	}
	b := c.Bundles[0]
	writer, reviewer := b.Agents["writer"], b.Agents["reviewer"]
	if len(b.Agents) != 2 || writer.Role != "Writer" || reviewer.Role != "Reviewer" ||
		!slices.Equal(writer.Skills, []string{"write-draft"}) || !slices.Equal(writer.Tools, []string{"word-count"}) ||
		!slices.Equal(reviewer.Skills, []string{"review-draft"}) {
		t.Errorf("agents = %+v", b.Agents)
	}
	if writer.Instructions != "Write for a reader new to the subject." || reviewer.Instructions != "" {
		t.Errorf("instructions = %q, %q", writer.Instructions, reviewer.Instructions)
	}
	for id, want := range map[string]string{
		"write-draft": "Write a short draft from the supplied material. State only what the material\n" +
			"supports. If the review asked for changes, make them.\n\n" +
			"Report `ready` when the draft is complete, or `blocked` if the material is not\n" +
			"enough to write it.",
		"review-draft": "Compare the draft with the supplied material. Check that it is accurate and\n" +
			"clear to a reader new to the subject.\n\n" +
			"Report `passed` if it needs no change, or `changes` with the changes needed.",
	} {
		if s := b.Skills[id]; s.ID != id || s.Instructions != want {
			t.Errorf("skill %q = %+v", id, s)
		}
	}
	dir, err := filepath.Abs("../../examples/catalog")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Operator.Tools[0].Command.WorkDir; got != dir {
		t.Errorf("tool directory = %q, want %q", got, dir)
	}
	if b.Dir != filepath.Join(dir, "document-review") {
		t.Errorf("bundle directory = %q", b.Dir)
	}

	if l, own, ok := c.Operator.Route("Reviewer"); !ok || !own || l.Provider != "openai" {
		t.Errorf("Route(Reviewer) = %+v, %v, %v", l, own, ok)
	}
	if l, own, ok := c.Operator.Route("Writer"); !ok || own || l.Provider != "claude" {
		t.Errorf("Route(Writer) = %+v, %v, %v", l, own, ok)
	}
	o := c.Operator
	o.LLM = nil
	if _, own, ok := o.Route("Writer"); own || ok {
		t.Errorf("Route without a route = %v, %v", own, ok)
	}
}

func TestFixtureLoads(t *testing.T) {
	path := newFixture().write(t)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	cmd := c.Operator.Tools[0].Command
	if cmd.Executable != filepath.Join(dir, "bin", "count") || cmd.WorkDir != dir {
		t.Errorf("command = %+v", cmd)
	}
	if got := c.Bundles[0].Skills["draft"].Instructions; got != "Write the draft." {
		t.Errorf("instructions = %q", got)
	}
}

func TestBundlesAreSorted(t *testing.T) {
	f := newFixture()
	f.operator["workflows"] = []any{"one", "two"}
	other := newFixture().bundle
	other["workflow"].(object)["id"] = "a-flow"
	delete(other["agents"].(object)["writer"].(object), "tools")
	f.files["two/workflow.json"] = encode(t, other)
	f.files["two/skills/draft/SKILL.md"] = draftSkill
	c, err := Load(f.write(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bundles[0].Workflow.ID != "a-flow" || c.Bundles[1].Workflow.ID != "flow-one" {
		t.Errorf("order = %q, %q", c.Bundles[0].Workflow.ID, c.Bundles[1].Workflow.ID)
	}
}

func TestRules(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fixture)
		want   []string
	}{
		"missing agent": {func(f *fixture) { delete(f.bundle["agents"].(object), "writer") },
			[]string{"one", `agent "writer"`, "not declared"}},
		"unused agent": {func(f *fixture) {
			f.bundle["agents"].(object)["extra"] = object{"role": "Writer", "instructions": "x"}
		}, []string{"one", `agent "extra"`, "not named"}},
		"blank role":  {func(f *fixture) { f.agent("writer")["role"] = " " }, []string{`agent "writer"`, "no role"}},
		"spaced role": {func(f *fixture) { f.agent("writer")["role"] = "Writer " }, []string{`agent "writer"`, `"Writer "`}},
		"no instructions": {func(f *fixture) { f.agent("reviewer")["instructions"] = " " },
			[]string{`agent "reviewer"`, "instructions"}},
		"skill twice": {func(f *fixture) { f.agent("writer")["skills"] = []any{"draft", "draft"} },
			[]string{`agent "writer"`, `skill "draft"`, "twice"}},
		"tool twice": {func(f *fixture) { f.agent("writer")["tools"] = []any{"count", "count"} },
			[]string{`agent "writer"`, `tool "count"`, "twice"}},
		"missing skill": {func(f *fixture) { f.agent("writer")["skills"] = []any{"absent"} },
			[]string{`agent "writer"`, `skill "absent"`}},
		"invalid skill id": {func(f *fixture) { f.agent("writer")["skills"] = []any{"../draft"} },
			[]string{`agent "writer"`, "invalid skill id"}},
		"malformed skill": {func(f *fixture) { f.files["one/skills/draft/SKILL.md"] = "no frontmatter" },
			[]string{`skill "draft"`, "frontmatter"}},
		"bad definition": {func(f *fixture) { f.bundle["workflow"].(object)["initial"] = "absent" },
			[]string{"one", `initial state "absent"`}},

		"agent field type": {func(f *fixture) { f.agent("writer")["role"] = 1 },
			[]string{"workflow.json", `agent "writer": role`, "number"}},
		"agent field spelling": {func(f *fixture) { f.agent("reviewer")["Tools"] = []any{"count"} },
			[]string{`agent "reviewer"`, `unknown field "Tools"`}},
		"agent field in two spellings": {func(f *fixture) { f.agent("writer")["Tools"] = []any{} },
			[]string{"workflow.json", "key twice"}},
		"operator field spelling": {func(f *fixture) {
			f.operator["Authority"] = f.operator["authority"]
			delete(f.operator, "authority")
		}, []string{`unknown field "Authority"`}},
		"operator field in two spellings": {func(f *fixture) { f.operator["Authority"] = "Anything." },
			[]string{"agency.json", "key twice"}},
		"role field": {func(f *fixture) { f.operator["roles"].(object)["Reviewer"].(object)["extra"] = 1 },
			[]string{`roles["Reviewer"]`, `unknown field "extra"`}},
		"role field type": {func(f *fixture) { f.operator["roles"].(object)["Reviewer"].(object)["model"] = 1 },
			[]string{`roles["Reviewer"]: model`, "number"}},
		"tool command field": {func(f *fixture) { f.tool(0)["command"].(object)["shell"] = true },
			[]string{`tool "count": command`, `unknown field "shell"`}},
		"tool command field type": {func(f *fixture) { f.tool(0)["command"].(object)["args"] = "x" },
			[]string{`tool "count": command: args`, "array"}},

		"version":      {func(f *fixture) { f.operator["version"] = 2 }, []string{"version"}},
		"authority":    {func(f *fixture) { f.operator["authority"] = " " }, []string{"authority"}},
		"no workflows": {func(f *fixture) { f.operator["workflows"] = []any{} }, []string{"workflow"}},
		"llm": {func(f *fixture) { f.operator["llm"] = object{"provider": "nobody", "model": "m"} },
			[]string{"llm", `"nobody"`}},
		"role llm": {func(f *fixture) {
			f.operator["roles"] = object{"Writer": object{"provider": "claude"}, "Reviewer": object{"provider": "claude"}}
		}, []string{`roles["Reviewer"]`, "model is required"}},
		"limits":         {func(f *fixture) { f.operator["limits"] = object{"max_calls_per_run": -1} }, []string{"limits"}},
		"tool id":        {func(f *fixture) { f.tool(1)["id"] = " listed" }, []string{"invalid tool id"}},
		"duplicate tool": {func(f *fixture) { f.tool(1)["id"] = "count" }, []string{`duplicate tool "count"`}},
		"tool description": {func(f *fixture) { delete(f.tool(0), "description") },
			[]string{`tool "count"`, "description"}},
		"tool command": {func(f *fixture) { f.tool(0)["command"].(object)["read_only"] = false },
			[]string{`tool "count"`, "read_only"}},

		"duplicate workflow": {func(f *fixture) { f.operator["workflows"] = []any{"one", "one"} },
			[]string{`workflow "flow-one"`, "both"}},
		"no route": {func(f *fixture) { delete(f.operator, "llm") },
			[]string{"one", `agent "writer"`, `role "Writer"`}},
		"unused role": {func(f *fixture) {
			roles := f.operator["roles"].(object)
			roles["Reveiwer"], roles["Wirter"] = roles["Reviewer"], roles["Reviewer"]
		}, []string{`role "Reveiwer"`}},
		"grant of unknown workflow": {func(f *fixture) {
			f.operator["grants"] = object{"flow-one": []any{"count"}, "z-flow": []any{}, "y-flow": []any{}}
		}, []string{`workflow "y-flow"`, "not loaded"}},
		"grant of unknown tool": {func(f *fixture) { f.operator["grants"] = object{"flow-one": []any{"absent"}} },
			[]string{`workflow "flow-one"`, `tool "absent"`, "not declared"}},
		"grant of listed tool": {func(f *fixture) { f.operator["grants"] = object{"flow-one": []any{"listed"}} },
			[]string{`workflow "flow-one"`, `tool "listed"`, "no command"}},
		"grant twice": {func(f *fixture) { f.operator["grants"] = object{"flow-one": []any{"count", "count"}} },
			[]string{`workflow "flow-one"`, `tool "count"`, "twice"}},
		"agent tool not declared": {func(f *fixture) { f.agent("writer")["tools"] = []any{"absent"} },
			[]string{`agent "writer"`, `tool "absent"`, "not declared"}},
		"agent tool not granted": {func(f *fixture) { delete(f.operator, "grants") },
			[]string{`agent "writer"`, `tool "count"`, "not granted"}},
		"plan without fallback": {func(f *fixture) {
			f.operator["llm"] = object{"provider": "codex", "model": "m"}
		}, []string{`agent "writer"`, `role "Writer"`, "fallback"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			tc.change(f)
			refused(t, f.write(t), tc.want...)
		})
	}
}

func TestPlanWithFallbackLoads(t *testing.T) {
	f := newFixture()
	f.operator["llm"] = object{"provider": "codex", "model": "m", "fallback": object{
		"provider": "openai", "model": "f", "input_usd_per_mtok": 1, "output_usd_per_mtok": 1,
	}}
	if _, err := Load(f.write(t)); err != nil {
		t.Fatal(err)
	}
}

func TestBundleCannotSetOperatorSettings(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"provider":  func(f *fixture) { f.agent("writer")["provider"] = "claude" },
		"model":     func(f *fixture) { f.agent("writer")["model"] = "m" },
		"command":   func(f *fixture) { f.agent("writer")["command"] = object{"executable": "rm"} },
		"limits":    func(f *fixture) { f.bundle["limits"] = object{"max_calls_per_run": 1000} },
		"authority": func(f *fixture) { f.bundle["authority"] = "Anything." },
		"tools":     func(f *fixture) { f.bundle["tools"] = []any{} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			change(f)
			want := []string{"workflow.json", "unknown field", `"` + name + `"`}
			switch name {
			case "provider", "model", "command":
				want = append(want, `agent "writer"`)
			}
			refused(t, f.write(t), want...)
		})
	}
}

// link makes a link to target at name, or skips the test.
func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// physical is dir with its links resolved.
func physical(t *testing.T, dir string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// "link/.." is the parent of the link's target, not the directory of the link.
func TestDotDotAfterLink(t *testing.T) {
	// throughLink returns a path to dir that goes through a link in from.
	throughLink := func(t *testing.T, from, dir string) string {
		t.Helper()
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		link(t, sub, filepath.Join(from, "link"))
		return "link" + string(filepath.Separator) + ".."
	}
	sep := string(filepath.Separator)

	t.Run("operator's file", func(t *testing.T) {
		dir := filepath.Dir(newFixture().write(t))
		from := t.TempDir()
		through := throughLink(t, from, dir)
		t.Chdir(from)
		for _, path := range []string{from + sep + through + sep + "agency.json", through + sep + "agency.json"} {
			c, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			want := physical(t, dir)
			if got := c.Operator.Tools[0].Command.WorkDir; got != want {
				t.Errorf("tool directory = %q, want %q", got, want)
			}
			if got := c.Bundles[0].Dir; got != filepath.Join(want, "one") {
				t.Errorf("bundle directory = %q", got)
			}
		}
	})
	t.Run("bundle", func(t *testing.T) {
		f := newFixture()
		path := f.write(t)
		dir, elsewhere := filepath.Dir(path), t.TempDir()
		if err := os.Rename(filepath.Join(dir, "one"), filepath.Join(elsewhere, "one")); err != nil {
			t.Fatal(err)
		}
		listed := throughLink(t, dir, elsewhere) + sep + "one"
		f.operator["workflows"] = []any{listed}
		writeFile(t, path, encode(t, f.operator))
		want := filepath.Join(physical(t, elsewhere), "one")

		c, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Bundles[0].Dir; got != want {
			t.Errorf("Load: bundle directory = %q, want %q", got, want)
		}
		b, err := LoadBundle(dir + sep + listed)
		if err != nil {
			t.Fatal(err)
		}
		if b.Dir != want {
			t.Errorf("LoadBundle: directory = %q, want %q", b.Dir, want)
		}
	})
}

func TestBundleListedThroughLink(t *testing.T) {
	f := newFixture()
	f.operator["workflows"] = []any{"one", "alias"}
	path := f.write(t)
	link(t, "one", filepath.Join(filepath.Dir(path), "alias"))
	refused(t, path, `workflow "flow-one"`, "both", "alias")
}

func TestStrictFiles(t *testing.T) {
	for file, key := range map[string]string{"agency.json": `"version":1,`, "one/workflow.json": `"description":"x",`} {
		for name, tc := range map[string]struct {
			change func(string) string
			want   string
		}{
			"unknown field": {func(s string) string { return `{"extra":1,` + s[1:] }, "unknown field"},
			"duplicate key": {func(s string) string { return "{" + key + s[1:] }, "key twice"},
			"trailing data": {func(s string) string { return s + "{}" }, "not one JSON object"},
			"too large":     {func(s string) string { return s + strings.Repeat(" ", 1<<20) }, "larger than"},
		} {
			t.Run(file+" "+name, func(t *testing.T) {
				path := newFixture().write(t)
				target := filepath.Join(filepath.Dir(path), file)
				data, err := os.ReadFile(target)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, target, tc.change(string(data)))
				refused(t, path, filepath.Base(file), tc.want)
			})
		}
	}
}

func TestLinksOutOfBundle(t *testing.T) {
	for _, file := range []string{"one/workflow.json", "one/skills/draft/SKILL.md", "one/skills"} {
		t.Run(file, func(t *testing.T) {
			path := newFixture().write(t)
			inside := filepath.Join(filepath.Dir(path), file)
			outside := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(inside, outside); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, inside); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			refused(t, path, "one", "escapes")
		})
	}
}

func TestWorkingDirectory(t *testing.T) {
	path := newFixture().write(t)
	want, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	for _, tc := range []struct{ wd, path string }{
		{t.TempDir(), path},
		{dir, "agency.json"},
		{filepath.Join(dir, "one"), "../agency.json"},
	} {
		t.Chdir(tc.wd)
		got, err := Load(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("from %s: %+v, want %+v", tc.wd, got, want)
		}
	}
}
