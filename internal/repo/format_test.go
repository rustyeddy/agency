package repo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFormatAt(t *testing.T) {
	settings := func(format string) string {
		return `{"version":1,"default_branch":"main","format":[` + format + `]}`
	}
	for name, c := range map[string]struct {
		files map[string]string
		want  string // The commands, "|" between them; empty for none.
		err   string // A part of the error.
	}{
		"commands":     {files: map[string]string{SettingsFile: settings(`"gofmt  -w cmd","make fmt"`)}, want: "gofmt -w cmd|make fmt"},
		"none":         {files: map[string]string{SettingsFile: `{"version":1,"default_branch":"main"}`, "Makefile": "format:\n"}},
		"no settings":  {files: map[string]string{"Makefile": "format:\n"}},
		"shell":        {files: map[string]string{SettingsFile: settings(`"gofmt -w *.go"`)}, err: `format command "gofmt -w *.go" needs a shell`},
		"other branch": {files: map[string]string{SettingsFile: `{"version":1,"default_branch":"dev"}`}, err: `default branch is "dev"`},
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
			commands, err := r.FormatAt(context.Background(), sha, "main")
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("%q %v", commands, err)
				}
				return
			}
			var got []string
			for _, argv := range commands {
				got = append(got, strings.Join(argv, " "))
			}
			var want []string
			if c.want != "" {
				want = strings.Split(c.want, "|")
			}
			if err != nil || !slices.Equal(got, want) || (c.want == "" && commands != nil) {
				t.Fatalf("%q, %v", got, err)
			}
		})
	}
}

func TestDecodeSettingsFormat(t *testing.T) {
	decode := func(format string) (Settings, error) {
		return DecodeSettings([]byte(`{"version":1,"default_branch":"main","format":[` + format + `]}`))
	}
	entries := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`"a",`, n), ",")
	}
	if s, err := decode(entries(16)); err != nil || len(s.Format) != 16 {
		t.Fatalf("%q, %v", s.Format, err)
	}
	for name, format := range map[string]string{
		"too many": entries(17),
		"blank":    `" "`,
		"too long": `"` + strings.Repeat("a", 257) + `"`,
		"control":  `"a\tb"`,
	} {
		if _, err := decode(format); err == nil || !strings.Contains(err.Error(), "format") || strings.Contains(err.Error(), "checks") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
