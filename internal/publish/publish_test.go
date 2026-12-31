package publish

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
)

var (
	base = strings.Repeat("a", 40)
	head = strings.Repeat("b", 40)
)

func required() [][]string { return [][]string{{"make", "check"}, {"true"}} }

func approved() develop.Report {
	return develop.Report{
		RunID: "run", Outcome: develop.OutcomeApproved, Commit: head,
		Plan:     develop.Plan{Repo: "acme/tiny", Issue: 7, Base: base, Body: "plan"},
		Worktree: develop.Worktree{Branch: "topic"},
		Rounds: []develop.Round{{
			Commit: head,
			Checks: []develop.CheckResult{{Argv: []string{"make", "check"}, Commit: head}, {Argv: []string{"true"}, Commit: head}},
			Verdict: &develop.Verdict{Verdict: develop.VerdictApprove, Commit: head,
				Findings: []develop.Finding{{Problem: "nit"}}},
		}},
	}
}

func TestEvidence(t *testing.T) {
	if err := Evidence(approved(), required()); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("c", 40)
	for name, c := range map[string]struct {
		change func(r *develop.Report)
		want   string
	}{
		"not approved":       {func(r *develop.Report) { r.Outcome = develop.OutcomeStopped }, "not approved"},
		"short commit":       {func(r *develop.Report) { r.Commit = "bbbb" }, "full SHA"},
		"no rounds":          {func(r *develop.Report) { r.Rounds = nil }, "last round"},
		"round elsewhere":    {func(r *develop.Report) { r.Rounds[0].Commit = other }, "last round"},
		"missing check":      {func(r *develop.Report) { r.Rounds[0].Checks = r.Rounds[0].Checks[:1] }, "are required"},
		"other command":      {func(r *develop.Report) { r.Rounds[0].Checks[1].Argv = []string{"false"} }, "is required"},
		"other order":        {func(r *develop.Report) { slices.Reverse(r.Rounds[0].Checks) }, "is required"},
		"exit code":          {func(r *develop.Report) { r.Rounds[0].Checks[0].ExitCode = 1 }, "did not pass"},
		"check error":        {func(r *develop.Report) { r.Rounds[0].Checks[0].Err = "x" }, "did not pass"},
		"check elsewhere":    {func(r *develop.Report) { r.Rounds[0].Checks[0].Commit = other }, "another commit"},
		"no verdict":         {func(r *develop.Report) { r.Rounds[0].Verdict = nil }, "no review"},
		"blocked verdict":    {func(r *develop.Report) { r.Rounds[0].Verdict.Verdict = develop.VerdictBlocked }, "not APPROVE"},
		"verdict elsewhere":  {func(r *develop.Report) { r.Rounds[0].Verdict.Commit = other }, "another commit"},
		"a blocking finding": {func(r *develop.Report) { r.Rounds[0].Verdict.Findings[0].Blocking = true }, "blocking finding"},
	} {
		r := approved()
		c.change(&r)
		if err := Evidence(r, required()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := Evidence(approved(), nil); err == nil || !strings.Contains(err.Error(), "no checks") {
		t.Errorf("nothing required: %v", err)
	}
}

func proposal() Proposal {
	return New(approved(), "main", []Commit{{SHA: head, Subject: "one"}}, []File{{Status: "A", Path: "a.txt"}})
}

func TestDigest(t *testing.T) {
	want := proposal().Digest()
	if len(want) != 64 || proposal().Digest() != want {
		t.Fatalf("digest %q", want)
	}
	p := proposal()
	p.RunID = "another"
	if p.Digest() != want {
		t.Error("the run ID changes the digest")
	}
	for name, change := range map[string]func(p *Proposal){
		"repo":        func(p *Proposal) { p.Repo += "x" },
		"issue":       func(p *Proposal) { p.Issue++ },
		"base":        func(p *Proposal) { p.Base += "x" },
		"base branch": func(p *Proposal) { p.BaseBranch += "x" },
		"branch":      func(p *Proposal) { p.Branch += "x" },
		"commit":      func(p *Proposal) { p.Commit += "x" },
		"commit sha":  func(p *Proposal) { p.Commits[0].SHA += "x" },
		"subject":     func(p *Proposal) { p.Commits[0].Subject += "x" },
		"commits":     func(p *Proposal) { p.Commits = append(p.Commits, Commit{}) },
		"status":      func(p *Proposal) { p.Files[0].Status = "M" },
		"path":        func(p *Proposal) { p.Files[0].Path += "x" },
		"files":       func(p *Proposal) { p.Files = append(p.Files, File{}) },
		"title":       func(p *Proposal) { p.Title += "x" },
		"body":        func(p *Proposal) { p.Body += "x" },
	} {
		p := proposal()
		change(&p)
		if p.Digest() == want {
			t.Errorf("%s does not change the digest", name)
		}
	}
	for name, pair := range map[string][2]Proposal{
		"fields":  {{Title: "ab", Body: "c"}, {Title: "a", Body: "bc"}},
		"entries": {{Files: []File{{Status: "A", Path: "bc"}}}, {Files: []File{{Status: "Ab", Path: "c"}}}},
	} {
		if pair[0].Digest() == pair[1].Digest() {
			t.Errorf("%s: the same digest", name)
		}
	}
}

func TestCommand(t *testing.T) {
	seen := map[string][]string{}
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"make", "check"}, "`make check`"},
		{[]string{"go", "test", "./..."}, "`go test ./...`"},
		{[]string{"python3", "/home/operator/check.py", "--config=a.yml"}, "`python3 /home/operator/check.py --config=a.yml`"},
		{[]string{"echo", "a b"}, "`echo \"a b\"`"},
		{[]string{"echo", "a", "b"}, "`echo a b`"},
		{[]string{"echo", `"a b"`}, "`echo \"\\\"a b\\\"\"`"},
		{[]string{"echo", ""}, "`echo \"\"`"},
		{[]string{"echo", `""`}, "`echo \"\\\"\\\"\"`"},
		{[]string{"echo", "a\nb"}, "`echo \"a\\nb\"`"},
		{[]string{"echo", `a\nb`}, "`echo a\\nb`"},
		{[]string{"echo", `"a\nb"`}, "`echo \"\\\"a\\\\nb\\\"\"`"},
		{[]string{"echo", "\xff"}, "`echo \"\\xff\"`"},
		{[]string{"echo", "<b>"}, "`echo <b>`"},
		{[]string{"echo", "a`b"}, "``echo a`b``"},
		{[]string{"echo", "``**x**`"}, "``` echo ``**x**` ```"},
	} {
		got := command(c.argv)
		if got != c.want {
			t.Errorf("%q: %s, want %s", c.argv, got, c.want)
		}
		if other, ok := seen[got]; ok {
			t.Errorf("%q and %q give the same span %s", other, c.argv, got)
		}
		seen[got] = c.argv
	}
	r := approved()
	r.Rounds[0].Checks[0].Argv = []string{"python3", "/home/operator/check.py"}
	if body := New(r, "main", nil, nil).Body; !strings.Contains(body, "- `python3 /home/operator/check.py`: passed (exit 0)\n") {
		t.Errorf("body:\n%s", body)
	}
}

func TestBodyOfARerun(t *testing.T) {
	plain := New(approved(), "main", nil, nil).Body
	r := approved()
	r.Rounds[0].Rerun = &develop.Rerun{Reason: "MARKER-reason", Checks: []develop.CheckResult{
		{Argv: []string{"make", "check"}, Commit: head},
		{Argv: []string{"true"}, Commit: head, ExitCode: 1, Err: "MARKER-error", StdoutTail: "MARKER-out"},
	}}
	body := New(r, "main", nil, nil).Body
	line := "\n`true` failed in round 1 and was run again on the same commit, after the coder found nothing to change.\n"
	if want := strings.Replace(plain, "`true`: passed (exit 0)\n", "`true`: passed (exit 0)\n"+line, 1); body != want {
		t.Errorf("body:\n%s\nwant:\n%s", body, want)
	}
	if strings.Contains(plain, "run again") || strings.Contains(body, "MARKER") {
		t.Errorf("plain:\n%s\nbody:\n%s", plain, body)
	}
}

func TestBodyHoldsNoPrivateText(t *testing.T) {
	const mark = "MARKER"
	cost := 98765.25
	r := approved()
	r.RunID, r.Reason, r.CheckImage, r.PlanDigest = mark+"-run", mark+"-reason", mark+"-image", mark+"-digest"
	r.Plan.Body = mark + "-plan"
	r.Worktree.Path = "/" + mark
	r.Sessions = []develop.Session{{Path: "/" + mark, Branch: mark, Start: mark}}
	r.Calls = []develop.Call{{Role: mark, Billing: mark, CostUSD: &cost}}
	r.MaxUSD, r.MeteredUSD = cost, &cost
	r.Rounds[0].Summary = mark + "-summary"
	r.Rounds[0].Checks[0].StdoutTail, r.Rounds[0].Checks[0].StderrTail = mark+"-out", mark+"-err"
	r.Rounds[0].Verdict.Findings = []develop.Finding{{Path: mark + "-path", Problem: mark + "-problem"}}
	p := New(r, "main", []Commit{{SHA: head, Subject: mark + "-subject"}}, []File{{Status: "A", Path: mark + "-file"}})
	for _, text := range []string{p.Title, p.Body} {
		if strings.Contains(text, mark) || strings.Contains(text, "98765") {
			t.Errorf("private text:\n%s", text)
		}
	}
	if p.Title != "Reviewed change for issue #7" || !strings.HasPrefix(p.Body, "Closes #7\n") {
		t.Errorf("%q\n%s", p.Title, p.Body)
	}
	for _, want := range []string{base, head, "`make check`: passed (exit 0)", "`true`: passed (exit 0)",
		"container without network", "after 1 round(s), with 1 non-blocking", "## Not checked", "No person has reviewed",
		"permission to merge"} {
		if !strings.Contains(p.Body, want) {
			t.Errorf("the body lacks %q:\n%s", want, p.Body)
		}
	}
	r.HostChecks = true
	if body := New(r, "main", nil, nil).Body; !strings.Contains(body, "operator's machine") || strings.Contains(body, "container") {
		t.Errorf("host checks:\n%s", body)
	}
	// Only the heading of a plan is published, and only as the title.
	r.Plan.Body = "# Add a HEADING\n\n" + mark + "-plan\n## " + mark + "-section\n"
	p = New(r, "main", nil, nil)
	if p.Title != "Add a HEADING" || strings.Contains(p.Body, "HEADING") || strings.Contains(p.Body, mark+"-plan") ||
		strings.Contains(p.Body, mark+"-section") {
		t.Errorf("%q\n%s", p.Title, p.Body)
	}
}

func TestTitle(t *testing.T) {
	const today = "Reviewed change for issue #7"
	long := strings.Repeat("é", 120)
	for name, c := range map[string]struct{ plan, want string }{
		"a heading":            {"# Add a summary\n\nText.\n", "Add a summary"},
		"blank lines before":   {"\n \t\n# Add a summary\n", "Add a summary"},
		"white space":          {"#  Add \t a   summary \n", "Add a summary"},
		"its issue":            {"# Issue #7: Add a summary\n", "Add a summary"},
		"its issue lower case": {"# issue #7: Add a summary\n", "Add a summary"},
		"another issue":        {"# Issue #8: Add a summary\n", "Issue #8: Add a summary"},
		"a second level":       {"## Add a summary\n# Later\n", today},
		"plain text first":     {"Add a summary.\n# Later\n", today},
		"a mark alone":         {"#\n", today},
		"its issue alone":      {"# Issue #7:\n", today},
		"an empty plan":        {"", today},
		"120 characters":       {"# " + long + "\n", long},
		"121 characters":       {"# " + long + "é\n", today},
	} {
		r := approved()
		r.Plan.Body = c.plan
		if got := New(r, "main", nil, nil).Title; got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// overriddenReport is a run whose review blocked and was overridden.
func overriddenReport() develop.Report {
	r := approved()
	v := r.Rounds[0].Verdict
	v.Verdict = develop.VerdictBlocked
	v.Findings = append(v.Findings, develop.Finding{Blocking: true, Path: "secret.go", Problem: "private detail"})
	r.Override = &develop.Override{Operator: "private-operator", Reason: "private rationale", At: time.Now(), Commit: head, Round: 1,
		Findings: []develop.Finding{v.Findings[1]}}
	return r
}

func TestEvidenceOfAnOverride(t *testing.T) {
	r := overriddenReport()
	if err := Evidence(r, required()); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("c", 40)
	for name, change := range map[string]func(r *develop.Report){
		"no override":       func(r *develop.Report) { r.Override = nil },
		"not approved":      func(r *develop.Report) { r.Outcome = develop.OutcomeBlocked },
		"failed check":      func(r *develop.Report) { r.Rounds[0].Checks[0].ExitCode = 1 },
		"missing check":     func(r *develop.Report) { r.Rounds[0].Checks = r.Rounds[0].Checks[:1] },
		"no operator":       func(r *develop.Report) { r.Override.Operator = " " },
		"another commit":    func(r *develop.Report) { r.Override.Commit = other },
		"another round":     func(r *develop.Report) { r.Override.Round = 2 },
		"other findings":    func(r *develop.Report) { r.Override.Findings = nil },
		"another verdict":   func(r *develop.Report) { r.Rounds[0].Verdict.Commit = other },
		"an approving one":  func(r *develop.Report) { r.Rounds[0].Verdict.Verdict = develop.VerdictApprove },
		"nothing to waive":  func(r *develop.Report) { r.Rounds[0].Verdict.Findings[1].Blocking, r.Override.Findings = false, nil },
		"one more blocking": func(r *develop.Report) { r.Rounds[0].Verdict.Findings[0].Blocking = true },
	} {
		r := overriddenReport()
		change(&r)
		if err := Evidence(r, required()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	body := New(r, "main", nil, nil).Body
	for _, want := range []string{"## Operator override", "did **not** approve", "1 blocking and 1 non-blocking"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q:\n%s", want, body)
		}
	}
	for _, not := range []string{"private", "secret.go", "review approved this exact commit", "No person has reviewed"} {
		if strings.Contains(body, not) {
			t.Errorf("the body holds %q:\n%s", not, body)
		}
	}
}
