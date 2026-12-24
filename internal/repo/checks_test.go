package repo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChecksAt(t *testing.T) {
	const bare = `{"version":1,"default_branch":"main"}`
	settings := func(check string) string {
		return `{"version":1,"default_branch":"main","checks":[` + check + `]}`
	}
	for name, c := range map[string]struct {
		files map[string]string
		want  string // The checks, "|" between them, or a part of the error.
		from  string // Empty for an error.
	}{
		"settings":           {map[string]string{SettingsFile: settings(`"go  test ./...","make lint FLAGS=-v"`), "Makefile": "check:\n"}, "go test ./...|make lint FLAGS=-v", SettingsFile},
		"no settings":        {map[string]string{"Makefile": "check : vet\n"}, "make check", "Makefile"},
		"no checks named":    {map[string]string{SettingsFile: bare, "makefile": "a:\ncheck:\n"}, "make check", "makefile"},
		"first makefile":     {map[string]string{"GNUmakefile": "all:\n", "Makefile": "check:\n"}, "names no checks", ""},
		"an assignment":      {map[string]string{"Makefile": "check := x\n"}, "names no checks", ""},
		"a POSIX assignment": {map[string]string{"Makefile": "check ::= x\ncheck :::= x\n"}, "names no checks", ""},
		"a double colon":     {map[string]string{"Makefile": "check:: vet\n"}, "make check", "Makefile"},
		"nothing":            {nil, `add a "checks" list`, ""},
		"other branch":       {map[string]string{SettingsFile: `{"version":1,"default_branch":"dev"}`, "Makefile": "check:\n"}, `default branch is "dev"`, ""},
		"quotes":             {map[string]string{SettingsFile: settings(`"go test -run 'A B'"`)}, "needs a shell", ""},
		"backslash":          {map[string]string{SettingsFile: settings(`"a b\\ c"`)}, "needs a shell", ""},
		"variable":           {map[string]string{SettingsFile: settings(`"echo $HOME"`)}, "needs a shell", ""},
		"substitution":       {map[string]string{SettingsFile: settings("\"echo `id`\"")}, "needs a shell", ""},
		"pipe":               {map[string]string{SettingsFile: settings(`"a | b"`)}, "needs a shell", ""},
		"and":                {map[string]string{SettingsFile: settings(`"a && b"`)}, "needs a shell", ""},
		"redirect":           {map[string]string{SettingsFile: settings(`"a >x"`)}, "needs a shell", ""},
		"glob":               {map[string]string{SettingsFile: settings(`"gofmt -l *.go"`)}, "needs a shell", ""},
		"comment":            {map[string]string{SettingsFile: settings(`"make # all"`)}, "needs a shell", ""},
		"environment prefix": {map[string]string{SettingsFile: settings(`"CGO_ENABLED=0 go test"`)}, "needs a shell", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			git(t, dir, "init", "-q", "-b", "main")
			for file, text := range c.files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
			r := &Repo{Root: dir}
			sha, err := r.git(context.Background(), "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			checks, from, err := r.ChecksAt(context.Background(), sha, "main")
			if c.from == "" {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%q %v", checks, err)
				}
				return
			}
			var got []string
			for _, argv := range checks {
				got = append(got, strings.Join(argv, " "))
			}
			if err != nil || from != c.from || !slices.Equal(got, strings.Split(c.want, "|")) {
				t.Fatalf("%q from %q, %v", got, from, err)
			}
		})
	}
}
