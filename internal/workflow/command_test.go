package workflow

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func cmdConfig(command string) string {
	return `{"agents":[{"id":"a","role":"R","tools":["t"]}],"workflows":[{"id":"w","agents":["a"]}],
"tools":[{"id":"t","description":"d","command":` + command + `}]}`
}

func TestCommandDeclarationValidation(t *testing.T) {
	ok := `"read_only":true,"executable":"echo"`
	for name, tc := range map[string]struct{ command, want string }{
		"valid":               {`{` + ok + `}`, ""},
		"no ack":              {`{"executable":"echo"}`, "read_only"},
		"ack false":           {`{"read_only":false,"executable":"echo"}`, "read_only"},
		"no executable":       {`{"read_only":true}`, "executable is required"},
		"unknown key":         {`{` + ok + `,"shell":true}`, "unknown field"},
		"unknown param key":   {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","required":true,"sh":1}]}`, "unknown field"},
		"negative timeout":    {`{` + ok + `,"timeout_seconds":-1}`, "timeout_seconds"},
		"huge output":         {`{` + ok + `,"max_output_bytes":99999999}`, "max_output_bytes"},
		"bad env":             {`{` + ok + `,"env":["A=B"]}`, "env"},
		"dup env":             {`{` + ok + `,"env":["A","A"]}`, "env"},
		"bad type":            {`{` + ok + `,"params":[{"name":"x","type":"float","description":"d"}]}`, "type must be"},
		"dup param":           {`{` + ok + `,"params":[{"name":"x","type":"integer","description":"d","flag":"-n"},{"name":"x","type":"integer","description":"d","flag":"-m"}]}`, "unique"},
		"optional positional": {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d"}]}`, "must be required"},
		"bool no flag":        {`{` + ok + `,"params":[{"name":"x","type":"boolean","description":"d"}]}`, "needs a flag"},
		"flag with equals":    {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","flag":"--a=b"}]}`, "flag"},
		"flag not a flag":     {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","flag":"a"}]}`, "flag"},
		"unanchored":          {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","required":true,"pattern":"a+"}]}`, "anchored"},
		"bad regexp":          {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","required":true,"pattern":"^(a$"}]}`, "pattern"},
		"enum on integer":     {`{` + ok + `,"params":[{"name":"x","type":"integer","description":"d","flag":"-n","enum":["1"]}]}`, "only to strings"},
		"dash enum":           {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","required":true,"enum":["-rf"]}]}`, "starts with '-'"},
		"dash enum flag ok":   {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","flag":"--x","enum":["-a"]}]}`, ""},
		"long max_length":     {`{` + ok + `,"params":[{"name":"x","type":"string","description":"d","required":true,"max_length":99999}]}`, "max_length"},
		"in_repo":             {`{` + ok + `,"in_repo":true,"args":["{head}","{base}","{pr}"]}`, ""},
		"in_repo and workdir": {`{` + ok + `,"in_repo":true,"workdir":"x"}`, "exclusive"},
		"unknown placeholder": {`{` + ok + `,"in_repo":true,"args":["{token}"]}`, "unknown placeholder"},
		"braces elsewhere":    {`{` + ok + `,"args":["{token}"]}`, ""},
		"control in arg":      {`{` + ok + `,"args":["a\u0000b"]}`, "control"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader(cmdConfig(tc.command)))
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := Decode(strings.NewReader(`{"limits":{"max_tool_calls_per_run":-1},"agents":[{"id":"a","role":"R"}],"workflows":[{"id":"w","agents":["a"]}]}`)); err == nil {
		t.Fatal("negative max_tool_calls_per_run accepted")
	}
}

func TestArgvMapsAndRefuses(t *testing.T) {
	spec := &CommandSpec{ReadOnly: true, Executable: "x", Args: []string{"sub", "--fixed"}, Params: []Param{
		{Name: "path", Type: "string", Description: "d", Required: true, Pattern: `^[a-z/]+$`, MaxLength: 8},
		{Name: "mode", Type: "string", Description: "d", Flag: "--mode", Enum: []string{"a", "b"}},
		{Name: "count", Type: "integer", Description: "d", Flag: "-n"},
		{Name: "all", Type: "boolean", Description: "d", Flag: "--all"},
	}}
	got, err := spec.Argv(json.RawMessage(`{"count":-3,"all":true,"mode":"b","path":"a/b"}`))
	if want := []string{"sub", "--fixed", "a/b", "--mode=b", "-n=-3", "--all"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("argv = %q, %v", got, err)
	}
	if got, err = spec.Argv(json.RawMessage(`{"path":"a","all":false}`)); err != nil || !slices.Equal(got, []string{"sub", "--fixed", "a"}) {
		t.Fatalf("argv = %q, %v", got, err)
	}
	for name, in := range map[string]string{
		"empty":          ``,
		"null":           `null`,
		"array":          `[]`,
		"trailing":       `{"path":"a"} {}`,
		"missing":        `{}`,
		"unknown":        `{"path":"a","extra":"x"}`,
		"flag-like":      `{"path":"-rf"}`,
		"flag-like enum": `{"path":"a","mode":"c"}`,
		"wrong type":     `{"path":1}`,
		"null string":    `{"path":null}`,
		"empty string":   `{"path":""}`,
		"nul":            `{"path":"a\u0000b"}`,
		"newline":        `{"path":"a\nb"}`,
		"too long":       `{"path":"aaaaaaaaa"}`,
		"pattern":        `{"path":"A"}`,
		"float int":      `{"path":"a","count":1.5}`,
		"string int":     `{"path":"a","count":"1"}`,
		"string bool":    `{"path":"a","all":"true"}`,
		"invalid utf8":   "{\"path\":\"a\xff\"}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := spec.Argv(json.RawMessage(in)); !errors.Is(err, ErrToolRefused) {
				t.Fatalf("err = %v, want ErrToolRefused", err)
			}
		})
	}
}

func TestSchemaDescribesParams(t *testing.T) {
	spec := &CommandSpec{Params: []Param{{Name: "f", Type: "string", Description: "d", Required: true, Enum: []string{"a"}}}}
	var s map[string]any
	if err := json.Unmarshal(spec.Schema(), &s); err != nil || s["additionalProperties"] != false || s["type"] != "object" {
		t.Fatalf("schema = %s, %v", spec.Schema(), err)
	}
	if !strings.Contains(string(spec.Schema()), `"maxLength":256`) || !strings.Contains(string(spec.Schema()), `"required":["f"]`) {
		t.Fatalf("schema = %s", spec.Schema())
	}
}

func TestLoadResolvesCommandPathsAgainstTheConfigFile(t *testing.T) {
	dir := t.TempDir()
	cfg := `{"skills_dir":"s","agents":[{"id":"a","role":"R"}],"workflows":[{"id":"w","agents":["a"]}],"tools":[
{"id":"rel","description":"d","command":{"read_only":true,"executable":"bin/x","workdir":"data"}},
{"id":"bare","description":"d","command":{"read_only":true,"executable":"echo"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "w.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(filepath.Join(dir, "w.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Tools[0].Command; got.Executable != filepath.Join(dir, "bin/x") || got.WorkDir != filepath.Join(dir, "data") {
		t.Fatalf("%+v", got)
	}
	if got := c.Tools[1].Command; got.Executable != "echo" || got.WorkDir != dir {
		t.Fatalf("%+v", got)
	}
}

// Anchors bind to one alternative each, so the pattern is matched as a group.
func TestPatternMatchesTheWholeValue(t *testing.T) {
	c := CommandSpec{Params: []Param{{Name: "f", Type: "string", Required: true, Pattern: `^a\.txt|b\.txt$`}}}
	for value, ok := range map[string]bool{"a.txt": true, "b.txt": true, "a.txt/../../x": false, "../../x/b.txt": false} {
		if _, err := c.Argv(json.RawMessage(`{"f":"` + value + `"}`)); (err == nil) != ok {
			t.Errorf("%q: %v", value, err)
		}
	}
}
