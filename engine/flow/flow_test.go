package flow_test

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/rustyeddy/agency/engine/flow"
)

const examplePath = "testdata/document-review.json"

func exampleText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return string(data)
}

func example(t *testing.T) flow.Definition {
	t.Helper()
	d, err := flow.Decode(strings.NewReader(exampleText(t)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return d
}

// edit changes one state of a definition.
func edit(d *flow.Definition, name string, change func(*flow.State)) {
	s := d.States[name]
	change(&s)
	d.States[name] = s
}

func TestAgents(t *testing.T) {
	d := example(t)
	edit(&d, "checking", func(s *flow.State) { s.Do = &flow.Do{Agent: "editor"} })
	edit(&d, "approval", func(s *flow.State) { s.Do = &flow.Do{Agent: "writer"} })
	if got, want := d.Agents(), []string{"editor", "writer"}; !slices.Equal(got, want) {
		t.Errorf("Agents() = %q, want %q", got, want)
	}
}

func TestValidateAccepts(t *testing.T) {
	for name, change := range map[string]func(*flow.Definition){
		"the example": func(*flow.Definition) {},
		"longest names": func(d *flow.Definition) {
			d.ID = strings.Repeat("a", 63)
			d.Version = strings.Repeat("~", 63)
		},
		"one attempt":      func(d *flow.Definition) { d.States["checking"].Do.Attempts = 1 },
		"several attempts": func(d *flow.Definition) { d.States["checking"].Do.Attempts = 3 },
		"cycle bounded only by an approval": func(d *flow.Definition) {
			edit(d, "drafting", func(s *flow.State) { s.MaxVisits, s.Exhausted = 0, "" })
			edit(d, "checking", func(s *flow.State) { s.On = map[string]string{"passed": "approval"} })
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := example(t)
			change(&d)
			if err := d.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
		})
	}
}

func TestValidateRefuses(t *testing.T) {
	long := strings.Repeat("a", 64)
	end := func(name string) func(*flow.Definition) {
		return func(d *flow.Definition) { d.States[name] = flow.State{End: true} }
	}
	state := func(name string, change func(*flow.State)) func(*flow.Definition) {
		return func(d *flow.Definition) { edit(d, name, change) }
	}
	outcome := func(name string) func(*flow.Definition) {
		return state("drafting", func(s *flow.State) { s.On[name] = "stopped" })
	}

	for name, test := range map[string]struct {
		change func(*flow.Definition)
		want   []string // Parts of the error.
	}{
		"bad id":             {func(d *flow.Definition) { d.ID = "Review" }, []string{`id "Review"`}},
		"long id":            {func(d *flow.Definition) { d.ID = long }, []string{"id"}},
		"no version":         {func(d *flow.Definition) { d.Version = "" }, []string{"version"}},
		"version with space": {func(d *flow.Definition) { d.Version = "1 2" }, []string{"version"}},
		"version not ASCII":  {func(d *flow.Definition) { d.Version = "1é" }, []string{"version"}},
		"long version":       {func(d *flow.Definition) { d.Version = long }, []string{"version"}},

		"bad state name":  {end("a..b"), []string{`state "a..b"`, "valid"}},
		"long state name": {end(long), []string{long, "valid"}},
		"state named new": {end("new"), []string{`state "new"`, "reserved"}},
		"bad outcome":     {outcome("Ready"), []string{`state "drafting"`, `outcome "Ready"`}},
		"outcome start":   {outcome("start"), []string{`outcome "start"`, "reserved"}},
		"outcome expiry":  {outcome("timer.expired"), []string{`outcome "timer.expired"`, "reserved"}},
		"bad name in do":  {state("drafting", func(s *flow.State) { s.Do = &flow.Do{Agent: "a writer"} }), []string{`state "drafting"`, "a writer"}},
		"long outcome":    {outcome(long), []string{`state "drafting"`, `outcome "` + long + `"`, "valid"}},
		"long agent":      {state("drafting", func(s *flow.State) { s.Do = &flow.Do{Agent: long} }), []string{`state "drafting"`, long, "valid"}},
		"long worker":     {state("checking", func(s *flow.State) { s.Do = &flow.Do{Worker: long} }), []string{`state "checking"`, long, "valid"}},
		"long approval":   {state("approval", func(s *flow.State) { s.Do = &flow.Do{Approval: long} }), []string{`state "approval"`, long, "valid"}},
		"no states":       {func(d *flow.Definition) { d.States = nil }, []string{`initial state "drafting"`}},
		"unknown initial": {func(d *flow.Definition) { d.Initial = "nowhere" }, []string{`initial state "nowhere"`}},
		"unknown target":  {state("drafting", func(s *flow.State) { s.On["ready"] = "nowhere" }), []string{`state "drafting"`, `outcome "ready"`, `"nowhere"`}},
		"bad exhausted":   {state("drafting", func(s *flow.State) { s.Exhausted = "nowhere" }), []string{`state "drafting"`, `"nowhere"`}},

		"end with do":         {state("done", func(s *flow.State) { s.Do = &flow.Do{Agent: "writer"} }), []string{`state "done"`, "end"}},
		"end with on":         {state("done", func(s *flow.State) { s.On = map[string]string{"again": "drafting"} }), []string{`state "done"`, "end"}},
		"end with max_visits": {state("done", func(s *flow.State) { s.MaxVisits = 1 }), []string{`state "done"`, "end"}},
		"end with exhausted":  {state("done", func(s *flow.State) { s.Exhausted = "stopped" }), []string{`state "done"`, "end"}},
		"no do":               {state("checking", func(s *flow.State) { s.Do = nil }), []string{`state "checking"`, "no do"}},
		"empty do":            {state("checking", func(s *flow.State) { s.Do = &flow.Do{} }), []string{`state "checking"`, "exactly one"}},
		"two in do":           {state("checking", func(s *flow.State) { s.Do = &flow.Do{Agent: "a", Worker: "b"} }), []string{`state "checking"`, "exactly one"}},
		"no outcomes":         {state("checking", func(s *flow.State) { s.On = nil }), []string{`state "checking"`, "no outcomes"}},

		"attempts of an agent":    {state("drafting", func(s *flow.State) { s.Do = &flow.Do{Agent: "writer", Attempts: 2} }), []string{`state "drafting"`, "attempts needs a worker"}},
		"attempts of an approval": {state("approval", func(s *flow.State) { s.Do = &flow.Do{Approval: "release", Attempts: 2} }), []string{`state "approval"`, "attempts needs a worker"}},
		"negative attempts":       {state("checking", func(s *flow.State) { s.Do = &flow.Do{Worker: "check-links", Attempts: -1} }), []string{`state "checking"`, "attempts is not positive"}},

		"negative max_visits": {state("checking", func(s *flow.State) { s.MaxVisits = -1 }), []string{`state "checking"`, "negative"}},
		"no exhausted":        {state("drafting", func(s *flow.State) { s.Exhausted = "" }), []string{`state "drafting"`, "needs exhausted"}},
		"no max_visits":       {state("drafting", func(s *flow.State) { s.MaxVisits = 0 }), []string{`state "drafting"`, "positive max_visits"}},
		"bounded exhausted": {func(d *flow.Definition) {
			edit(d, "checking", func(s *flow.State) { s.MaxVisits, s.Exhausted = 1, "stopped" })
			edit(d, "drafting", func(s *flow.State) { s.Exhausted = "checking" })
		}, []string{`state "drafting"`, `"checking"`, "of its own"}},

		"unreachable": {end("orphan"), []string{`state "orphan"`, "not reachable"}},
		"unbounded cycle": {
			state("drafting", func(s *flow.State) { s.MaxVisits, s.Exhausted = 0, "" }),
			[]string{`state "drafting"`, `outcome "ready"`, "cycle"},
		},
		// The only unbounded cycle is c to itself, when b is exhausted.
		"cycle through exhausted": {func(d *flow.Definition) {
			d.Initial = "a"
			d.States = map[string]flow.State{
				"a":    {Do: &flow.Do{Agent: "one"}, On: map[string]string{"x": "b"}},
				"b":    {Do: &flow.Do{Agent: "two"}, On: map[string]string{"y": "done"}, MaxVisits: 1, Exhausted: "c"},
				"c":    {Do: &flow.Do{Agent: "three"}, On: map[string]string{"z": "b"}},
				"done": {End: true},
			}
		}, []string{`state "c"`, `outcome "z"`, "cycle"}},

		// Two invalid states: the first in sorted order is reported.
		"two bad states": {func(d *flow.Definition) {
			edit(d, "drafting", func(s *flow.State) { s.Do = nil })
			edit(d, "checking", func(s *flow.State) { s.Do = nil })
		}, []string{`state "checking"`}},
	} {
		t.Run(name, func(t *testing.T) {
			d := example(t)
			test.change(&d)
			err := d.Validate()
			if err == nil {
				t.Fatal("Validate accepted the definition")
			}
			for _, part := range test.want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q does not contain %q", err, part)
				}
			}
			for range 20 {
				if again := d.Validate(); again == nil || again.Error() != err.Error() {
					t.Fatalf("error changed from %q to %v", err, again)
				}
			}
			if _, compileErr := d.Compile(); compileErr == nil || compileErr.Error() != err.Error() {
				t.Errorf("Compile: %v, want %v", compileErr, err)
			}
		})
	}
}

func TestDecodeSizeLimit(t *testing.T) {
	text := exampleText(t)
	full := text + strings.Repeat(" ", 1<<20-len(text))
	if _, err := flow.Decode(strings.NewReader(full)); err != nil {
		t.Errorf("Decode of 1 MiB: %v", err)
	}
	// Nothing past the limit is read.
	over := strings.NewReader(full + " ")
	_, err := flow.Decode(over)
	if err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("Decode of more than 1 MiB: %v", err)
	}
	if over.Len() != 1 {
		t.Errorf("Decode left %d bytes unread, want 1", over.Len())
	}

	// Without a Len method, the end of the input cannot be told at the limit.
	opaque := struct{ io.Reader }{strings.NewReader(full)}
	if _, err := flow.Decode(opaque); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("Decode of 1 MiB without Len: %v", err)
	}
	opaque = struct{ io.Reader }{strings.NewReader(full[:len(full)-1])}
	if _, err := flow.Decode(opaque); err != nil {
		t.Errorf("Decode of less than 1 MiB without Len: %v", err)
	}
}

func TestDecodeRefuses(t *testing.T) {
	text := exampleText(t)
	replace := func(old, new string) io.Reader {
		if !strings.Contains(text, old) {
			t.Fatalf("the example does not contain %q", old)
		}
		return strings.NewReader(strings.Replace(text, old, new, 1))
	}
	for name, test := range map[string]struct {
		r    io.Reader
		want string
	}{
		"read error":          {iotest.ErrReader(errors.New("boom")), "boom"},
		"empty":               {strings.NewReader(""), "not one JSON object"},
		"not an object":       {strings.NewReader("[]"), "not one JSON object"},
		"two objects":         {strings.NewReader(text + "{}"), "not one JSON object"},
		"trailing text":       {strings.NewReader(text + "x"), "not one JSON object"},
		"key twice":           {replace(`"version": "1",`, `"version": "1", "version": "2",`), "twice"},
		"key twice by case":   {replace(`"version": "1",`, `"version": "1", "Version": "2",`), "twice"},
		"nested key twice":    {replace(`"agent": "writer"`, `"agent": "writer", "agent": "other"`), "twice"},
		"state twice":         {replace(`"done": {"end": true},`, `"done": {"end": true}, "done": {"end": true},`), "twice"},
		"unknown field":       {replace(`"version": "1",`, `"version": "1", "extra": 1,`), "unknown field"},
		"unknown state field": {replace(`"max_visits": 3,`, `"max_visits": 3, "extra": 1,`), "unknown field"},
		"unknown do field":    {replace(`"agent": "writer"`, `"agent": "writer", "extra": 1`), "unknown field"},
		"wrong type":          {replace(`"max_visits": 3`, `"max_visits": "3"`), "decode"},
		"invalid definition":  {replace(`"initial": "drafting"`, `"initial": "nowhere"`), "nowhere"},

		// Fields given with a zero value or null are still given.
		"end with zero max_visits": {replace(`"done": {"end": true}`, `"done": {"end": true, "max_visits": 0}`), "nothing but end"},
		"end with null do":         {replace(`"done": {"end": true}`, `"done": {"end": true, "do": null}`), "nothing but end"},
		"end with null on":         {replace(`"done": {"end": true}`, `"done": {"end": true, "on": null}`), "nothing but end"},
		"end with empty exhausted": {replace(`"done": {"end": true}`, `"done": {"end": true, "exhausted": ""}`), "nothing but end"},
		"end with field by case":   {replace(`"done": {"end": true}`, `"done": {"end": true, "Do": null}`), "nothing but end"},
		"empty second in do":       {replace(`"agent": "writer"`, `"agent": "writer", "worker": ""`), "exactly one"},
		"null second in do":        {replace(`"agent": "writer"`, `"agent": "writer", "approval": null`), "exactly one"},
		"null only in do":          {replace(`"agent": "writer"`, `"agent": null`), "not a valid name"},
		"empty exhausted":          {replace(`"do": {"worker": "check-links"},`, `"do": {"worker": "check-links"}, "exhausted": "",`), "positive max_visits"},
		"null exhausted":           {replace(`"do": {"worker": "check-links"},`, `"do": {"worker": "check-links"}, "exhausted": null,`), "positive max_visits"},

		"attempts of an agent":    {replace(`"agent": "writer"`, `"agent": "writer", "attempts": 2`), "attempts needs a worker"},
		"attempts of an approval": {replace(`"approval": "release"`, `"approval": "release", "attempts": 2`), "attempts needs a worker"},
		"null attempts of agent":  {replace(`"agent": "writer"`, `"agent": "writer", "attempts": null`), "attempts needs a worker"},
		"zero attempts":           {replace(`"worker": "check-links"`, `"worker": "check-links", "attempts": 0`), "attempts is not positive"},
		"null attempts":           {replace(`"worker": "check-links"`, `"worker": "check-links", "attempts": null`), "attempts is not positive"},
		"negative attempts":       {replace(`"worker": "check-links"`, `"worker": "check-links", "attempts": -1`), "attempts is not positive"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := flow.Decode(test.r)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("Decode: %v, want an error containing %q", err, test.want)
			}
		})
	}
}
