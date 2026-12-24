package publish

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/develop"
)

// The secrets here are built as the test runs, so that no file holds one.
func secrets() map[string]struct{ found, not []string } {
	n := func(prefix, c string, count int) string { return prefix + strings.Repeat(c, count) }
	short := func(c string, count int, prefixes ...string) (found, not []string) {
		for _, p := range prefixes {
			found, not = append(found, n(p, c, count)), append(not, n(p, c, count-1))
		}
		return found, not
	}
	type set = struct{ found, not []string }
	of := func(c string, count int, prefixes ...string) set {
		found, not := short(c, count, prefixes...)
		return set{found, not}
	}
	aws := of("A", 16, "AKIA", "ASIA")
	aws.not = append(aws.not, n("AKIA", "A", 17), n("xAKIA", "A", 16))
	openai := of("a", 40, "sk-proj-", "sk-svcacct-", "sk-admin-")
	openai.found = append(openai.found, n("sk-", "a", 48))
	openai.not = append(openai.not, n("sk-", "a", 47), n("sk-", "a", 49), n("task-", "a", 48))
	begin, end := "-----BEGIN ", "-----"
	return map[string]set{
		"a private key": {
			[]string{begin + "PRIVATE KEY" + end, begin + "RSA PRIVATE KEY" + end, begin + "PGP PRIVATE KEY BLOCK" + end},
			[]string{begin + "PUBLIC KEY" + end, begin + "PRIVATE KEY" + "----"},
		},
		"a GitHub token": func() set {
			s := of("a", 36, "ghp_", "gho_", "ghu_", "ghs_", "ghr_")
			p := of("_", 60, "github_pat_")
			return set{append(s.found, p.found...), append(s.not, p.not...)}
		}(),
		"a GitLab token":       of("a", 20, "glpat-"),
		"an npm token":         of("a", 36, "npm_"),
		"an AWS access key ID": aws,
		"an Anthropic key":     of("a", 32, "sk-ant-"),
		"an OpenRouter key":    of("0", 64, "sk-or-v1-"),
		"an OpenAI key":        openai,
		"a Slack token":        of("1", 20, "xoxa-", "xoxb-", "xoxe-", "xoxo-", "xoxp-", "xoxr-", "xoxs-"),
		"a Google API key":     of("a", 35, "AIza"),
		"a Stripe key":         of("a", 20, "sk_live_", "rk_live_"),
	}
}

func TestScanSecrets(t *testing.T) {
	for what, s := range secrets() {
		for _, secret := range s.found {
			line := "key = " + secret + " # x"
			problems := Scan([]Scanned{{SHA: head, Message: "subject\n\n" + line, Changes: []Change{
				{Status: "A", Mode: "100644", Path: "a.txt", Lines: []Line{{3, line}}},
				{Status: "M", Mode: "100644", Path: "dir/" + secret, Lines: []Line{{1, "clean"}}},
				{Status: "A", Mode: "120000", Path: secret + "/.env"},
			}}})
			want := []Problem{
				{head, "", 0, what + " in the commit message"},
				{head, "a.txt", 3, what},
				{head, "dir/[redacted]", 0, what + " in the path"},
				{head, "[redacted]", 0, what + " in the path"},
				{head, "[redacted]", 0, "a symlink"},
				{head, "[redacted]", 0, "a file whose name usually holds credentials"},
			}
			if !slices.Equal(problems, want) {
				t.Errorf("%s: %+v", what, problems)
			}
			if strings.Contains(fmt.Sprintf("%+v", problems), secret) {
				t.Errorf("%s: a problem holds the secret", what)
			}
		}
		for _, text := range s.not {
			if problems := Scan([]Scanned{{SHA: head, Message: text, Changes: []Change{
				{Status: "A", Mode: "100644", Path: "a", Lines: []Line{{1, text}}},
			}}}); len(problems) != 0 {
				t.Errorf("%s: found %d characters: %+v", what, len(text), problems)
			}
		}
	}
}

func TestScanFiles(t *testing.T) {
	const credentials = "a file whose name usually holds credentials"
	const workflow = "a GitHub workflow or action"
	file := func(path string) Change { return Change{Status: "A", Mode: "100644", Path: path} }
	for _, c := range []struct {
		change Change
		want   string // Empty means allowed.
	}{
		{Change{Status: "A", Mode: "120000", Path: "l"}, "a symlink"},
		{Change{Status: "A", Mode: "160000", Path: "s"}, "a submodule"},
		{Change{Status: "A", Mode: "100644", Path: "b", Binary: true}, "a binary file"},
		{Change{Status: "A", Mode: "100644", Path: "b", Size: 1<<20 + 1}, "a file over 1 MiB"},
		{Change{Status: "A", Mode: "100644", Path: "b", Size: 1 << 20}, ""},
		{file(".github/workflows/ci.yml"), workflow},
		{file(".GitHub/Actions/x/action.yml"), workflow},
		{Change{Status: "D", Mode: "000000", Path: ".github/workflows/ci.yml"}, workflow},
		{file(".github/dependabot.yml"), ""},
		{Change{Status: "D", Mode: "000000", Path: ".env"}, ""},
		{file(".env"), credentials},
		{file("a/.ENV.local"), credentials},
		{file("a/b.PEM"), credentials},
		{file("x.key"), credentials},
		{file("x.p12"), credentials},
		{file("x.pfx"), credentials},
		{file("x.jks"), credentials},
		{file("x.keystore"), credentials},
		{file("x.kdbx"), credentials},
		{file("id_rsa"), credentials},
		{file("id_dsa"), credentials},
		{file("id_ecdsa"), credentials},
		{file("id_ed25519"), credentials},
		{file(".netrc"), credentials},
		{file("_netrc"), credentials},
		{file(".npmrc"), credentials},
		{file(".pypirc"), credentials},
		{file(".git-credentials"), credentials},
		{file(".htpasswd"), credentials},
		{file("credentials"), credentials},
		{file("credentials.json"), credentials},
		{file(".credentials.json"), credentials},
		{file(".env.example"), ""},
		{file(".env.sample"), ""},
		{file(".ENV.template"), ""},
		{file("id_rsa.pub"), ""},
		{file("environment"), ""},
		{file("credentials.go"), ""},
	} {
		var want []Problem
		if c.want != "" {
			want = []Problem{{Commit: head, Path: c.change.Path, What: c.want}}
		}
		if got := Scan([]Scanned{{SHA: head, Changes: []Change{c.change}}}); !slices.Equal(got, want) {
			t.Errorf("%+v: %+v", c.change, got)
		}
	}
}

func TestBodyModels(t *testing.T) {
	const asked = "(as requested; the provider did not say)"
	const said = "(reported by the provider)"
	for name, c := range map[string]struct {
		calls             []develop.Call
		written, reviewed string
	}{
		"reported": {
			[]develop.Call{{Role: "coder", Model: "a", Served: "a-1"}, {Role: "reviewer", Model: "b", Served: "b-1"}},
			"`a-1` " + said, "`b-1` " + said,
		},
		"requested": {
			[]develop.Call{{Role: "coder", Model: "a"}, {Role: "reviewer", Model: "b"}},
			"`a` " + asked, "`b` " + asked,
		},
		"two, and only the last review": {
			[]develop.Call{{Role: "coder", Model: "a"}, {Role: "reviewer", Model: "b"},
				{Role: "coder", Model: "v/c"}, {Role: "coder", Model: "a"}, {Role: "reviewer", Model: "d"}},
			"`a` " + asked + ", `v/c` " + asked, "`d` " + asked,
		},
		"one name, requested and reported": {
			[]develop.Call{{Role: "coder", Model: "a"}, {Role: "coder", Model: "b"},
				{Role: "coder", Model: "x", Served: "a"}, {Role: "coder", Model: "a"}, {Role: "reviewer", Model: "d"}},
			"`a` " + said + ", `b` " + asked, "`d` " + asked,
		},
		"a call that was cut off": {
			[]develop.Call{{Role: "coder"}, {Role: "coder", Model: "a"}, {Role: "reviewer"}},
			"not recorded, `a` " + asked, "not recorded",
		},
		"no calls": {nil, "not recorded", "not recorded"},
	} {
		r := approved()
		r.Calls = c.calls
		body := New(r, "main", nil, nil).Body
		for _, want := range []string{"Written by: " + c.written + "\n", "Reviewed by: " + c.reviewed + "\n",
			"searched for well-known secret formats and unexpected files, which does not prove that there are none"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the body lacks %q:\n%s", name, want, body)
			}
		}
	}
}
