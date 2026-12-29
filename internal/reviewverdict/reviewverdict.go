// Package reviewverdict is the typed verdict of a review and what makes one
// usable. It authorizes nothing.
package reviewverdict

import (
	"fmt"
	"strings"
)

// The two verdicts a review can give.
const (
	Approve = "APPROVE"
	Blocked = "BLOCKED"
)

// Finding is one thing a reviewer reports.
type Finding struct {
	Blocking bool   `json:"blocking"`
	Path     string `json:"path"` // May be empty for the change as a whole.
	Line     int    `json:"line"` // 0 for no particular line.
	Problem  string `json:"problem"`
}

// Verdict is a reviewer's answer about one commit.
type Verdict struct {
	Verdict  string    `json:"verdict"` // Approve or Blocked.
	Commit   string    `json:"commit"`  // The full SHA of the commit reviewed.
	Findings []Finding `json:"findings"`
}

// Validate reports whether v is a usable verdict about commit.
func Validate(v Verdict, commit string) error {
	for i, f := range v.Findings {
		if err := checkFinding(i, f); err != nil {
			return err
		}
	}
	return checkVerdict(v, commit, "verdict")
}

// checkFinding checks the finding at index i.
func checkFinding(i int, f Finding) error {
	if strings.TrimSpace(f.Problem) == "" || f.Line < 0 {
		return fmt.Errorf("finding %d has an empty problem or a negative line", i+1)
	}
	return nil
}

// checkVerdict checks v apart from the text and line of its findings. The
// errors call v by subject.
func checkVerdict(v Verdict, commit, subject string) error {
	blocking := 0
	for _, f := range v.Findings {
		if f.Blocking {
			blocking++
		}
	}
	switch {
	case v.Commit != commit:
		return fmt.Errorf("the %s is about commit %q, not %s", subject, v.Commit, commit)
	case v.Verdict != Approve && v.Verdict != Blocked:
		return fmt.Errorf("the verdict %q is neither APPROVE nor BLOCKED", v.Verdict)
	case v.Verdict == Approve && blocking > 0:
		return fmt.Errorf("the %s approves but has a blocking finding", subject)
	case v.Verdict == Blocked && blocking == 0:
		return fmt.Errorf("the %s is BLOCKED without a blocking finding", subject)
	}
	return nil
}
