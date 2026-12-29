package reviewverdict

import "testing"

// Parse and Validate share the rules but name what they checked differently.
func TestDiagnostics(t *testing.T) {
	for _, tt := range []struct {
		verdict, commit, findings string
		v                         Verdict
		parsed, validated         string
	}{
		{"APPROVE", "b", `[]`, Verdict{Verdict: Approve, Commit: "b"},
			`the answer is about commit "b", not a`, `the verdict is about commit "b", not a`},
		{"APPROVE", "a", `[{"blocking":true,"path":"","line":0,"problem":"p"}]`,
			Verdict{Verdict: Approve, Commit: "a", Findings: []Finding{{Blocking: true, Problem: "p"}}},
			"the answer approves but has a blocking finding", "the verdict approves but has a blocking finding"},
		{"BLOCKED", "a", `[]`, Verdict{Verdict: Blocked, Commit: "a"},
			"the answer is BLOCKED without a blocking finding", "the verdict is BLOCKED without a blocking finding"},
	} {
		answer := `{"verdict":"` + tt.verdict + `","commit":"` + tt.commit + `","findings":` + tt.findings + `}`
		if _, err := Parse(answer, "a"); err == nil || err.Error() != tt.parsed {
			t.Errorf("Parse(%s): %v, want %q", answer, err, tt.parsed)
		}
		if err := Validate(tt.v, "a"); err == nil || err.Error() != tt.validated {
			t.Errorf("Validate(%+v): %v, want %q", tt.v, err, tt.validated)
		}
	}
}

func TestParsedFindingsAreNotNil(t *testing.T) {
	v, err := Parse(`{"verdict":"APPROVE","commit":"a","findings":[]}`, "a")
	if err != nil || v.Findings == nil {
		t.Fatalf("%+v, %v", v, err)
	}
}
