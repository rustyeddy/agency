package develop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/internal/strictjson"
)

// The two verdicts a review can give.
const (
	VerdictApprove = "APPROVE"
	VerdictBlocked = "BLOCKED"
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
	Verdict  string    `json:"verdict"` // VerdictApprove or VerdictBlocked.
	Commit   string    `json:"commit"`  // The full SHA of the commit reviewed.
	Findings []Finding `json:"findings"`
}

// ReviewInput is what a Reviewer is given.
type ReviewInput struct {
	Plan     Plan
	Base     string
	Commit   string
	Diff     string // The whole diff from Base to Commit.
	Checks   []CheckResult
	Previous []Finding // The findings of the previous review, if any.
	// Rerun is set if a check of Commit failed before Checks, its second run.
	Rerun *Rerun
}

// ReviewResult is what a Reviewer reports.
type ReviewResult struct {
	// Answer is the reviewer's text: one JSON object holding a Verdict.
	Answer string
	// Billing and CostUSD are as in Result.
	Billing string
	CostUSD *float64
	// Model and Served are as in Result.
	Model, Served string
}

// Reviewer reviews one commit. It changes nothing.
type Reviewer interface {
	Review(ctx context.Context, in ReviewInput) (ReviewResult, error)
}

// FakeReviewer is a Reviewer for tests. If Func is set it is the whole
// behavior; otherwise Result and Err are returned.
type FakeReviewer struct {
	Func   func(ctx context.Context, in ReviewInput) (ReviewResult, error)
	Result ReviewResult
	Err    error
}

// Review implements Reviewer.
func (f FakeReviewer) Review(ctx context.Context, in ReviewInput) (ReviewResult, error) {
	if f.Func != nil {
		return f.Func(ctx, in)
	}
	return f.Result, f.Err
}

// parseVerdict reads a reviewer's answer about commit. The answer is one JSON
// object, at most wrapped in one Markdown code fence, with exactly the keys of
// Verdict and Finding, each given once. Anything else is an error: an answer
// that cannot be used is never an approval.
func parseVerdict(answer, commit string) (Verdict, error) {
	body := strings.TrimSpace(answer)
	if rest, ok := strings.CutPrefix(body, "```"); ok {
		info, rest, _ := strings.Cut(rest, "\n")
		rest, closed := strings.CutSuffix(rest, "\n```")
		if info = strings.TrimSpace(info); (info != "" && info != "json") || !closed {
			return Verdict{}, errors.New("the answer has an unusable code fence")
		}
		body = rest
	}
	if err := strictjson.CheckObject([]byte(body)); err != nil {
		return Verdict{}, fmt.Errorf("the answer is not one strict JSON object: %w", err)
	}
	var v Verdict
	var raw []json.RawMessage
	err := fields([]byte(body), map[string]any{"verdict": &v.Verdict, "commit": &v.Commit, "findings": &raw})
	if err != nil {
		return Verdict{}, err
	}
	blocking := 0
	v.Findings = []Finding{}
	for i, r := range raw {
		var f Finding
		if err := fields(r, map[string]any{"blocking": &f.Blocking, "path": &f.Path, "line": &f.Line, "problem": &f.Problem}); err != nil {
			return Verdict{}, fmt.Errorf("finding %d: %w", i+1, err)
		}
		if strings.TrimSpace(f.Problem) == "" || f.Line < 0 {
			return Verdict{}, fmt.Errorf("finding %d has an empty problem or a negative line", i+1)
		}
		if f.Blocking {
			blocking++
		}
		v.Findings = append(v.Findings, f)
	}
	switch {
	case v.Commit != commit:
		return Verdict{}, fmt.Errorf("the answer is about commit %q, not %s", v.Commit, commit)
	case v.Verdict == VerdictApprove && blocking > 0:
		return Verdict{}, errors.New("the answer approves but has a blocking finding")
	case v.Verdict == VerdictBlocked && blocking == 0:
		return Verdict{}, errors.New("the answer is BLOCKED without a blocking finding")
	case v.Verdict != VerdictApprove && v.Verdict != VerdictBlocked:
		return Verdict{}, fmt.Errorf("the verdict %q is neither APPROVE nor BLOCKED", v.Verdict)
	}
	return v, nil
}

// fields decodes the object data, which must have exactly the keys of to,
// spelled exactly, none of them null.
func fields(data []byte, to map[string]any) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return errors.New("not a JSON object")
	}
	for key := range m {
		if _, ok := to[key]; !ok {
			return fmt.Errorf("unknown key %q", key)
		}
	}
	keys := make([]string, 0, len(to))
	for key := range to {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		raw, ok := m[key]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("key %q is missing or null", key)
		}
		if err := json.Unmarshal(raw, to[key]); err != nil {
			return fmt.Errorf("key %q has the wrong type", key)
		}
	}
	return nil
}
