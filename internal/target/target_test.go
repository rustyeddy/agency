package target

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testMap(t *testing.T) Map {
	t.Helper()
	m, err := decode(t, list(one("example", "owner/example", "/work/example"), one("other", "owner/other", "/work/other")))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParse(t *testing.T) {
	m := testMap(t)
	for text, want := range map[string]Ref{
		"example 72":                                  {m.Repos[0], 72, ""},
		"  example   issue 72\n":                      {m.Repos[0], 72, Issue},
		"other pr 9":                                  {m.Repos[1], 9, PR},
		"https://github.com/owner/other/pull/9":       {m.Repos[1], 9, PR},
		"https://github.com/owner/example/issues/300": {m.Repos[0], 300, Issue},
	} {
		if got, err := m.Parse(text); err != nil || got != want {
			t.Errorf("%q = %+v, %v", text, got, err)
		}
	}
}

func TestParseRefusesWhatIsNotExact(t *testing.T) {
	m := testMap(t)
	for text, want := range map[string]string{
		"missing 9": `unknown repository shortcut "missing" in repos.json; known: example, other`,
		"https://github.com/owner/unmapped/issues/9": "owner/unmapped is not in the repository map",
		"": "name a target", "example": "name a target", "example 0": "name a target", "example 072": "name a target",
		"example 72; id": "name a target", "example pull 9": "name a target", "example -1": "name a target",
		"example 72 73": "name a target", "example 99999999999": "name a target",
		"http://github.com/owner/other/issues/9":               "name a target",
		"https://github.com/owner/other/issues/9?x=1":          "name a target",
		"https://github.com/owner/other/issues/9/":             "name a target",
		"https://github.com.evil.example/owner/other/issues/9": "name a target",
	} {
		if got, err := m.Parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q = %+v, %v; want %q", text, got, err, want)
		}
	}
}

// clone is a checkout with the given origin URLs, and a gh that prints reply and
// records its arguments and environment in the returned file.
func clone(t *testing.T, reply string, origins ...string) (dir, log string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_TOKEN", "must-not-reach-gh")
	dir, bin := t.TempDir(), t.TempDir()
	log = filepath.Join(bin, "log")
	cmds := [][]string{{"init", "-q"}, {"remote", "add", "origin", origins[0]}}
	for _, u := range origins[1:] {
		cmds = append(cmds, []string{"remote", "set-url", "--add", "origin", u})
	}
	for _, args := range cmds {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "reply"), []byte(reply), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"args: $*\" >> " + log + "\nenv >> " + log + "\n[ -s " + bin + "/reply ] || { echo 'gh: Not Found (HTTP 404)' >&2; exit 1; }\ncat " + bin + "/reply\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir, log
}

func record(kind, state, extra string) string {
	return `{"number":72,"state":"` + state + `","title":"A <title> & more","html_url":"https://github.com/owner/example/` + kind + `/72"` + extra + `}`
}

func ref(dir, kind string) Ref {
	return Ref{Repo: Repo{Shortcut: "example", GitHub: "owner/example", Checkout: dir}, Number: 72, Kind: kind}
}

func TestResolve(t *testing.T) {
	for name, tc := range map[string]struct{ reply, asked, kind, state, phase, url string }{
		"an open issue":       {record("issues", "open", ""), "", Issue, Open, "issue-delivery-preflight", "issues"},
		"an open PR":          {record("pull", "open", `,"pull_request":{"merged_at":null}`), PR, PR, Open, "review-only", "pull"},
		"a merged PR":         {record("pull", "closed", `,"pull_request":{"merged_at":"2026-01-02T03:04:05Z"}`), "", PR, Merged, "cleanup-only", "pull"},
		"an issue, asked for": {record("issues", "open", ""), Issue, Issue, Open, "issue-delivery-preflight", "issues"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, log := clone(t, tc.reply, "git@github.com:owner/example.git")
			got, err := Resolve(context.Background(), ref(dir, tc.asked))
			want := Target{Shortcut: "example", GitHub: "owner/example", Checkout: dir, Number: 72, Kind: tc.kind, Title: "A <title> & more",
				URL: "https://github.com/owner/example/" + tc.url + "/72", State: tc.state, Phase: tc.phase}
			if err != nil || got != want {
				t.Fatalf("got  %+v, %v\nwant %+v", got, err, want)
			}
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(calls), "args: api --hostname github.com repos/owner/example/issues/72\n") || strings.Contains(string(calls), "must-not-reach-gh") {
				t.Errorf("gh was called with:\n%s", calls)
			}
		})
	}
}

func TestResolveRefusesWhatGitHubDoesNotConfirm(t *testing.T) {
	const origin = "https://github.com/owner/example"
	for name, tc := range map[string]struct{ reply, asked, want string }{
		"a PR asked for as an issue": {record("pull", "open", `,"pull_request":{}`), Issue, "GitHub says pr"},
		"an issue asked for as a PR": {record("issues", "open", ""), PR, "GitHub says issue"},
		"a closed issue":             {record("issues", "closed", ""), "", "not open"},
		"a closed, unmerged PR":      {record("pull", "closed", `,"pull_request":{"merged_at":null}`), "", "not open"},
		"another number":             {strings.Replace(record("issues", "open", ""), `:72,`, `:73,`, 1), "", "did not confirm number 72"},
		"no number":                  {`{"state":"open"}`, "", "did not confirm number 72"},
		"a moved issue":              {strings.Replace(record("issues", "open", ""), "owner/example", "owner/renamed", 1), "", "did not confirm https://"},
		"no title":                   {strings.Replace(record("issues", "open", ""), "title", "other", 1), "", "did not confirm https://"},
		"not JSON":                   {"<html>", "", "unexpected reply"},
		"a gh error":                 {"", "", "HTTP 404"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := clone(t, tc.reply, origin)
			if got, err := Resolve(context.Background(), ref(dir, tc.asked)); err == nil || !strings.Contains(err.Error(), tc.want) || got != (Target{}) {
				t.Fatalf("got %+v, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestResolveAcceptsGitHubOrigins(t *testing.T) {
	for _, origin := range []string{
		"https://github.com/owner/example",
		"https://github.com/owner/example.git",
		"https://someone:hidden@github.com:443/owner/example.git",
		"git@github.com:owner/example.git",
		"github.com:owner/example",
		"ssh://git@github.com/owner/example.git",
		"ssh://git@github.com:22/owner/example",
	} {
		dir, _ := clone(t, record("issues", "open", ""), origin)
		if _, err := Resolve(context.Background(), ref(dir, "")); err != nil {
			t.Errorf("%s: %v", origin, err)
		}
	}
}

func TestResolveStopsBeforeGitHubForTheWrongCheckout(t *testing.T) {
	const right = "https://github.com/owner/example.git"
	for name, tc := range map[string]struct {
		origins []string
		sub     string
		want    string
	}{
		"another repository":     {[]string{"https://github.com/someone/other"}, "", "must be exactly github.com/owner/example"},
		"another host":           {[]string{"https://example.com/owner/example"}, "", "must be exactly"},
		"a second origin URL":    {[]string{right, "https://github.com/someone/other"}, "", "must be exactly"},
		"a file URL":             {[]string{"file://github.com/owner/example"}, "", "must be exactly"},
		"an FTP URL":             {[]string{"ftp://github.com/owner/example"}, "", "must be exactly"},
		"plain HTTP":             {[]string{"http://github.com/owner/example"}, "", "must be exactly"},
		"a query":                {[]string{"https://github.com/owner/example?different=1"}, "", "must be exactly"},
		"an empty query":         {[]string{"https://github.com/owner/example.git?"}, "", "must be exactly"},
		"a fragment":             {[]string{"ssh://git@github.com/owner/example#other"}, "", "must be exactly"},
		"an escaped separator":   {[]string{"https://github.com/owner%2Fexample"}, "", "must be exactly"},
		"a longer path":          {[]string{"git@github.com:/owner/example/"}, "", "must be exactly"},
		"below the checkout top": {[]string{right}, "sub", "not the top of its checkout"},
		"a missing directory":    {[]string{right}, "missing", "checkout of example"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, log := clone(t, record("issues", "open", ""), tc.origins...)
			if tc.sub == "sub" {
				if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Resolve(context.Background(), ref(filepath.Join(dir, tc.sub), "")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(log); err == nil {
				t.Error("gh was called")
			}
		})
	}
}
