package model

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/accounting"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
)

// RestoreRun takes up the usage the journal recorded for a run, so that the
// limits apply to it and to what the run uses from now on. Call it before the
// run's first new call. A call that was cut off before its record was written is
// not counted.
func (r *Runtime) RestoreRun(runID string) error {
	if err := r.restoreRun(runID); err != nil {
		return fmt.Errorf("restore run %s: %w", runID, err)
	}
	return nil
}

func (r *Runtime) restoreRun(runID string) error {
	switch {
	case r.Journal == nil:
		return errors.New("no journal")
	case runID == "":
		return errors.New("run ID is empty")
	}
	calls, err := readRun(r.Journal, "model_call", runID, func(p recordedCall) (string, int) { return p.RunID, p.Call })
	if err != nil {
		return err
	}
	tools, err := readRun(r.Journal, "tool_call", runID, func(p toolRecord) (string, int) { return p.RunID, p.ToolCall })
	if err != nil {
		return err
	}
	l := &ledger{toolCalls: len(tools)}
	for _, p := range calls {
		l.models.Start(p.accounted())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ledgers[runID] != nil {
		return errors.New("the run already has a ledger")
	}
	r.ledgers[runID] = l
	return nil
}

// RecordedCall reads the payload of a model_call record: its run, when the call
// ended, and the call as a tally counts it, which is as RestoreRun does. A
// payload without a run or an end is an error: its call has no day.
func RecordedCall(payload json.RawMessage) (runID string, ended time.Time, call accounting.Call, err error) {
	var p recordedCall
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", time.Time{}, accounting.Call{}, fmt.Errorf("decode model_call record: %w", err)
	}
	switch {
	case p.RunID == "":
		return "", time.Time{}, accounting.Call{}, errors.New("model_call record: no run_id")
	case p.FinishedAt.IsZero():
		return "", time.Time{}, accounting.Call{}, errors.New("model_call record: no finished_at")
	}
	return p.RunID, p.FinishedAt, p.accounted(), nil
}

// readRun reads the payloads of a run's records of one kind, in the order of
// their numbers, which must be 1 to n. key returns a payload's run and number.
func readRun[T any](j journal.Journal, kind, runID string, key func(T) (string, int)) ([]T, error) {
	ids, err := j.List(kind)
	if err != nil {
		return nil, fmt.Errorf("list %s records: %w", kind, err)
	}
	type numbered struct {
		n int
		p T
	}
	var found []numbered
	for _, id := range ids {
		if !strings.HasPrefix(id, runID+"/") {
			continue
		}
		rec, err := j.Latest(kind, id)
		if err != nil {
			return nil, fmt.Errorf("read %s record %q: %w", kind, id, err)
		}
		var p T
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s record %q: %w", kind, id, err)
		}
		owner, n := key(p)
		if owner != runID {
			return nil, fmt.Errorf("%s record %q belongs to run %q", kind, id, owner)
		}
		found = append(found, numbered{n, p})
	}
	slices.SortStableFunc(found, func(a, b numbered) int { return cmp.Compare(a.n, b.n) })
	out := make([]T, len(found))
	for i, f := range found {
		switch want := i + 1; {
		case f.n == want:
			out[i] = f.p
		case f.n > want:
			return nil, fmt.Errorf("%s number %d is missing", kind, want)
		case f.n < 1:
			return nil, fmt.Errorf("%s number %d is invalid", kind, f.n)
		default:
			return nil, fmt.Errorf("%s number %d is used twice", kind, f.n)
		}
	}
	return out, nil
}

// recordedCall is a callRecord as read back. It shadows the fields whose
// absence means something other than their zero value.
type recordedCall struct {
	callRecord
	UsageReported *bool           `json:"usage_reported"`
	UsageComplete *bool           `json:"usage_complete"`
	Billing       json.RawMessage `json:"billing"` // Empty only when absent; null is kept.
}

// accounted is the recorded call as the tally counts it. The estimate is the
// recorded one, never computed again from current prices.
func (p recordedCall) accounted() accounting.Call {
	in, out, estimate := p.InputTokens, p.OutputTokens, p.CostUSD
	// Records without usage_complete cannot tell a missing count from 0, and
	// those without usage_reported a missing cost either (see docs/journal.md).
	if p.UsageComplete == nil {
		in, out = positive(in), positive(out)
		if p.UsageReported == nil {
			estimate = positive(estimate)
		}
	}
	u, _ := llm.Usage{InputTokens: in, OutputTokens: out,
		CacheReadTokens: p.CacheReadTokens, CacheWriteTokens: p.CacheWriteTokens, ReasoningTokens: p.ReasoningTokens,
		ReportedCost: p.ReportedCost, CostUnit: p.ReportedCostUnit, BYOK: p.BYOK}.Sanitize()
	return accounting.Call{Role: p.Role,
		Requested: accounting.Route{Provider: p.Provider, Model: p.Model},
		Served:    accounting.Route{Provider: p.ServedProvider, Model: p.ServedModel},
		Billing:   recordedBilling(p.Billing), Usage: tallyUsage(u), CostUSD: countedCost(u, estimate)}
}

// recordedBilling reads the journal's billing field, which is absent for
// metered use. A value that is present but not "plan", empty and null
// included, confirms nothing.
func recordedBilling(raw json.RawMessage) accounting.Billing {
	if len(raw) == 0 {
		return accounting.Metered
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s == llm.BillingPlan {
		return accounting.Plan
	}
	return accounting.Unconfirmed
}

// positive is p, or nil when it is a 0 that may stand for an unknown value.
func positive[T int | float64](p *T) *T {
	if p != nil && *p == 0 {
		return nil
	}
	return p
}
