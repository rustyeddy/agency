package reviewverdict

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/internal/strictjson"
)

// Parse reads a reviewer's answer about commit. The answer is one JSON object,
// at most wrapped in one Markdown code fence, with exactly the keys of Verdict
// and Finding, each given once. Anything else is an error: an answer that
// cannot be used is never an approval.
func Parse(answer, commit string) (Verdict, error) {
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
	v.Findings = []Finding{}
	for i, r := range raw {
		var f Finding
		if err := fields(r, map[string]any{"blocking": &f.Blocking, "path": &f.Path, "line": &f.Line, "problem": &f.Problem}); err != nil {
			return Verdict{}, fmt.Errorf("finding %d: %w", i+1, err)
		}
		if err := checkFinding(i, f); err != nil {
			return Verdict{}, err
		}
		v.Findings = append(v.Findings, f)
	}
	if err := checkVerdict(v, commit, "answer"); err != nil {
		return Verdict{}, err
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
