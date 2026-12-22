package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCommand(t *testing.T) {
	dir := tinyRepo(t)
	bin, m := t.TempDir(), filepath.Join(t.TempDir(), "repos.json")
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/tiny.git\n", 0o600)
	write(m, `{"version":1,"repos":[{"shortcut":"tiny","github":"acme/tiny","checkout":"`+dir+`"}]}`, 0o600)
	write(filepath.Join(bin, "gh"), `#!/bin/sh
echo '{"number":7,"state":"open","title":"Fix <a> & b","html_url":"https://github.com/acme/tiny/issues/7"}'
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENCY_REPOS", m)

	want := `{
  "alias": "tiny",
  "repo": "acme/tiny",
  "checkout": "` + dir + `",
  "number": 7,
  "kind": "issue",
  "title": "Fix <a> & b",
  "url": "https://github.com/acme/tiny/issues/7",
  "state": "open",
  "phase": "issue-delivery-preflight"
}
`
	for _, args := range [][]string{{"tiny", "7"}, {"tiny issue 7"}, {"https://github.com/acme/tiny/issues/7"}} {
		if out, err := runCLI(t, append([]string{"resolve"}, args...)...); err != nil || out != want {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	for args, want := range map[string]string{"tiny pr 7": "GitHub says issue", "tony 7": "unknown repository shortcut", "tiny": "name a target"} {
		if out, err := runCLI(t, "resolve", args); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
}
