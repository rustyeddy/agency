package publish

// The search of what would be pushed for likely secrets and unexpected files.
// There is no way to ignore a problem.

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// maxFileBytes is the size above which a file is unexpected.
const maxFileBytes = 1 << 20

// Scanned is one commit to be searched.
type Scanned struct {
	SHA     string
	Message string
	Changes []Change // Compared with the commit's parent.
}

// Change is what a commit does to one path.
type Change struct {
	Status string
	Mode   string // Of the new side.
	Path   string
	Size   int64
	Binary bool
	Lines  []Line // The added ones.
}

// Line is one added line.
type Line struct {
	Number int
	Text   string
}

// Problem is why a commit must not be published. It never holds the text that
// was matched.
type Problem struct {
	Commit string
	Path   string // Empty for the commit message. Cut short before a secret.
	Line   int    // Zero for none.
	What   string
}

// secretFormats are the well-known formats of secrets, with their real lengths.
var secretFormats = []struct {
	what    string
	pattern *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)},
	{"a GitHub token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{60,}`)},
	{"a GitLab token", regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`)},
	{"an npm token", regexp.MustCompile(`npm_[A-Za-z0-9]{36}`)},
	{"an AWS access key ID", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"an Anthropic key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{32,}`)},
	{"an OpenRouter key", regexp.MustCompile(`sk-or-v1-[0-9a-fA-F]{64}`)},
	{"an OpenAI key", regexp.MustCompile(`sk-(?:proj|svcacct|admin)-[A-Za-z0-9_-]{40,}|\bsk-[A-Za-z0-9]{48}\b`)},
	{"a Slack token", regexp.MustCompile(`xox[abeoprs]-[A-Za-z0-9-]{20,}`)},
	{"a Google API key", regexp.MustCompile(`AIza[A-Za-z0-9_-]{35}`)},
	{"a Stripe key", regexp.MustCompile(`(?:sk|rk)_live_[A-Za-z0-9]{20,}`)},
}

// secretIn says which secret text holds, and where the first one starts. What is
// empty if it holds none.
func secretIn(text string) (what string, start int) {
	start = len(text)
	for _, f := range secretFormats {
		if at := f.pattern.FindStringIndex(text); at != nil && at[0] < start {
			what, start = f.what, at[0]
		}
	}
	return what, start
}

// Scan searches each commit's message, paths and added lines for secrets and its
// changes for unexpected files. Every commit is searched by itself, as a push
// sends them all, whatever a later one removes.
func Scan(commits []Scanned) []Problem {
	var problems []Problem
	for _, c := range commits {
		for _, line := range strings.Split(c.Message, "\n") {
			if what, _ := secretIn(line); what != "" {
				problems = append(problems, Problem{Commit: c.SHA, What: what + " in the commit message"})
			}
		}
		for _, change := range c.Changes {
			shown := change.Path
			inPath, start := secretIn(change.Path)
			if inPath != "" {
				shown = change.Path[:start] + "[redacted]"
			}
			add := func(line int, what string) {
				problems = append(problems, Problem{Commit: c.SHA, Path: shown, Line: line, What: what})
			}
			if inPath != "" {
				add(0, inPath+" in the path")
			}
			for _, what := range unexpected(change) {
				add(0, what)
			}
			for _, l := range change.Lines {
				if what, _ := secretIn(l.Text); what != "" {
					add(l.Number, what)
				}
			}
		}
	}
	return problems
}

// unexpected says why the file of c is one that is not published.
func unexpected(c Change) []string {
	var why []string
	switch {
	case c.Mode == "120000":
		why = append(why, "a symlink")
	case c.Mode == "160000":
		why = append(why, "a submodule")
	case c.Size > maxFileBytes:
		why = append(why, "a file over 1 MiB")
	case c.Binary:
		why = append(why, "a binary file")
	}
	name := strings.ToLower(c.Path)
	if strings.HasPrefix(name, ".github/workflows/") || strings.HasPrefix(name, ".github/actions/") {
		why = append(why, "a GitHub workflow or action")
	}
	if c.Status != "D" && credentialsName(path.Base(name)) {
		why = append(why, "a file whose name usually holds credentials")
	}
	return why
}

// credentialsName reports whether name, in lower case, usually holds credentials.
func credentialsName(name string) bool {
	switch name {
	case ".env.example", ".env.sample", ".env.template":
		return false
	case ".env", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", ".netrc", "_netrc", ".npmrc", ".pypirc",
		".git-credentials", ".htpasswd", "credentials", "credentials.json", ".credentials.json":
		return true
	}
	return strings.HasPrefix(name, ".env.") ||
		slices.Contains([]string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx"}, path.Ext(name))
}
