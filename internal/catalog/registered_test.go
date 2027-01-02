package catalog

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/workflow"
)

func leave(roles []any, tools ...any) object {
	o := object{"roles": roles}
	if tools != nil {
		o["tools"] = tools
	}
	return o
}

func TestRegisteredAccepted(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"roles and tools": func(f *fixture) { f.operator["registered"] = leave([]any{"Writer", "Researcher"}, "count") },
		"no tools":        func(f *fixture) { f.operator["registered"] = leave([]any{"Writer"}) },
		"a route used only by it": func(f *fixture) {
			f.operator["roles"].(object)["Researcher"] = object{"provider": "claude", "model": "m"}
			f.operator["registered"] = leave([]any{"Researcher"})
		},
		"no workflows": func(f *fixture) {
			delete(f.operator, "workflows")
			delete(f.operator, "grants")
			f.operator["registered"] = leave([]any{"Reviewer"}, "count")
		},
		"empty workflows": func(f *fixture) {
			f.operator["workflows"] = []any{}
			delete(f.operator, "grants")
			f.operator["registered"] = leave([]any{"Reviewer"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			change(f)
			c, err := Load(f.write(t))
			if err != nil {
				t.Fatal(err)
			}
			if c.Operator.Registered == nil {
				t.Error("no leave")
			}
		})
	}
}

func TestRegisteredRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fixture)
		want   []string
	}{
		"no roles": {func(f *fixture) { f.operator["registered"] = leave([]any{}) }, []string{"registered", "at least one role"}},
		"roles left out": {func(f *fixture) { f.operator["registered"] = object{} },
			[]string{"registered", "at least one role"}},
		"role twice": {func(f *fixture) { f.operator["registered"] = leave([]any{"Writer", "Writer"}) },
			[]string{`role "Writer"`, "twice"}},
		"role without a route": {func(f *fixture) {
			delete(f.operator, "llm")
			f.operator["roles"].(object)["Writer"] = object{"provider": "claude", "model": "m"}
			f.operator["registered"] = leave([]any{"Researcher"})
		}, []string{`registered: role "Researcher"`, "no llm"}},
		"tool not declared": {func(f *fixture) { f.operator["registered"] = leave([]any{"Writer"}, "absent") },
			[]string{`registered: tool "absent"`, "not declared"}},
		"tool without a command": {func(f *fixture) { f.operator["registered"] = leave([]any{"Writer"}, "listed") },
			[]string{`registered: tool "listed"`, "no command"}},
		"tool twice": {func(f *fixture) { f.operator["registered"] = leave([]any{"Writer"}, "count", "count") },
			[]string{`registered: tool "count"`, "twice"}},
		"unknown field": {func(f *fixture) { f.operator["registered"] = object{"roles": []any{"Writer"}, "extra": 1} },
			[]string{"registered", `unknown field "extra"`}},
		"route used without it": {func(f *fixture) {
			f.operator["roles"].(object)["Researcher"] = object{"provider": "claude", "model": "m"}
		}, []string{`role "Researcher"`}},
		"no workflows without it": {func(f *fixture) { delete(f.operator, "workflows") },
			[]string{"at least one workflow"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			tc.change(f)
			refused(t, f.write(t), tc.want...)
		})
	}
}

// value is the fixture's bundle as DecodeBundle reads it.
func (f *fixture) value() object {
	f.bundle["skills"] = object{"draft": draftSkill}
	return f.bundle
}

func TestDecodeBundleAsLoadBundle(t *testing.T) {
	path := newFixture().write(t)
	want, err := LoadBundle(filepath.Join(filepath.Dir(path), "one"))
	if err != nil {
		t.Fatal(err)
	}
	want.Dir = ""
	got, err := DecodeBundle(strings.NewReader(encode(t, newFixture().value())))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bundle = %+v, want %+v", got, want)
	}
}

func TestDecodeBundleRefusals(t *testing.T) {
	skills := func(f *fixture) object { return f.bundle["skills"].(object) }
	for name, tc := range map[string]struct {
		change func(*fixture)
		text   func(string) string // Of the encoded value; may be nil.
		want   []string
	}{
		"missing skill": {change: func(f *fixture) { delete(skills(f), "draft") },
			want: []string{"flow-one@1", `agent "writer"`, `skill "draft"`, "not given"}},
		"skill not named": {change: func(f *fixture) { skills(f)["extra"] = draftSkill },
			want: []string{"flow-one@1", `skill "extra"`, "not named"}},
		"badly formed skill": {change: func(f *fixture) { skills(f)["draft"] = "no frontmatter" },
			want: []string{`skill "draft"`, "frontmatter"}},
		"skill id": {change: func(f *fixture) {
			f.agent("writer")["skills"] = []any{"../x"}
			f.bundle["skills"] = object{"../x": draftSkill}
		}, want: []string{`invalid skill id "../x"`}},
		"skill type": {change: func(f *fixture) { skills(f)["draft"] = 1 },
			want: []string{`skills["draft"]`}},
		"missing agent": {change: func(f *fixture) { delete(f.bundle["agents"].(object), "writer") },
			want: []string{`agent "writer"`, "not declared"}},
		"unused agent": {change: func(f *fixture) {
			f.bundle["agents"].(object)["spare"] = object{"role": "Writer", "instructions": "Do nothing."}
		}, want: []string{`agent "spare"`, "declared but not named by any step"}},
		"bad agent": {change: func(f *fixture) { f.agent("writer")["role"] = " " },
			want: []string{"flow-one@1", "no role"}},
		"agent field": {change: func(f *fixture) { f.agent("writer")["model"] = "m" },
			want: []string{`agent "writer"`, `unknown field "model"`}},
		"bad definition": {change: func(f *fixture) { f.bundle["workflow"].(object)["initial"] = "absent" },
			want: []string{`initial state "absent"`}},
		"unknown field": {change: func(f *fixture) { f.bundle["extra"] = 1 },
			want: []string{`unknown field "extra"`}},
		"doubled field": {text: func(s string) string { return `{"description":"x",` + s[1:] },
			want: []string{"key twice"}},
		"trailing data": {text: func(s string) string { return s + "{}" },
			want: []string{"not one JSON object"}},
		"too large": {text: func(s string) string { return s + strings.Repeat(" ", 1<<20) },
			want: []string{"larger than"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.value()
			if tc.change != nil {
				tc.change(f)
			}
			text := encode(t, f.bundle)
			if tc.text != nil {
				text = tc.text(text)
			}
			_, err := DecodeBundle(strings.NewReader(text))
			if err == nil {
				t.Fatal("accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestCheckRegistered(t *testing.T) {
	c, err := Load(newFixture().write(t))
	if err != nil {
		t.Fatal(err)
	}
	b := c.Bundles[0]
	b.Dir = ""
	roles := []string{"Writer", "Reviewer"}
	for name, tc := range map[string]struct {
		change func(*Operator)
		want   string // Empty if accepted.
	}{
		"allowed": {func(o *Operator) {
			o.Registered, o.Grants = &Registered{Roles: roles, Tools: []string{"count"}}, nil
		}, ""},
		"no leave": {func(*Operator) {}, "allows no registered workflows"},
		"role": {func(o *Operator) { o.Registered = &Registered{Roles: []string{"Writer"}, Tools: []string{"count"}} },
			`role "Reviewer" is not allowed`},
		// The catalog grants the tool to a workflow of the same ID.
		"tool": {func(o *Operator) { o.Registered = &Registered{Roles: roles} }, `tool "count" is not allowed`},
		"tool not declared": {func(o *Operator) {
			o.Registered, o.Tools = &Registered{Roles: roles, Tools: []string{"count"}}, nil
		}, `tool "count" is not declared`},
		"no route": {func(o *Operator) {
			o.Registered, o.LLM = &Registered{Roles: roles, Tools: []string{"count"}}, nil
		}, `role "Writer" has no entry`},
		"plan without fallback": {func(o *Operator) {
			o.Registered = &Registered{Roles: roles, Tools: []string{"count"}}
			o.LLM = &workflow.LLM{Provider: "codex", Model: "m"}
		}, "add a fallback"},
	} {
		o := c.Operator
		o.Tools = slices.Clone(o.Tools)
		tc.change(&o)
		err := o.CheckRegistered(b)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "bundle flow-one@1: ")):
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := c.Operator.CheckBundle(b); err != nil {
		t.Errorf("CheckBundle: %v", err)
	}
}

func TestRolesWithRegistered(t *testing.T) {
	f := newFixture()
	f.operator["registered"] = leave([]any{"Writer", "Researcher"})
	c, err := Load(f.write(t))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	var names []string
	for _, r := range c.Roles() {
		names = append(names, r.Name)
		got[r.Name] = r.Registered
		if r.Agents == nil {
			t.Errorf("%s: agents are nil", r.Name)
		}
	}
	want := map[string]bool{"Researcher": true, "Reviewer": false, "Writer": true}
	if !slices.Equal(names, []string{"Researcher", "Reviewer", "Writer"}) || !reflect.DeepEqual(got, want) {
		t.Errorf("roles = %v, %v", names, got)
	}
}
