package llm

import (
	"fmt"
	"testing"
)

func TestSanitizeDropsNegativeCountsAndKeepsTheRest(t *testing.T) {
	cost := 0.02
	u := Usage{InputTokens: Count(-10), OutputTokens: Count(5), CacheReadTokens: Count(-1), ReasoningTokens: Count(0),
		ReportedCost: &cost, CostUnit: CostUnitCredits}
	got, dropped := u.Sanitize()
	if fmt.Sprint(dropped) != "[input_tokens cache_read_tokens]" {
		t.Fatalf("dropped = %v", dropped)
	}
	if got.InputTokens != nil || got.CacheReadTokens != nil || *got.OutputTokens != 5 || *got.ReasoningTokens != 0 {
		t.Fatalf("sanitized = %+v", got)
	}
	if c, ok := got.TrustedCost(); !ok || c != cost {
		t.Fatalf("charge = %v, %v", c, ok)
	}
	if got.Complete() || !got.Reported() || got.Total() != 5 {
		t.Fatalf("complete %v reported %v total %d", got.Complete(), got.Reported(), got.Total())
	}
	if _, d := (Usage{InputTokens: Count(0), OutputTokens: Count(0)}).Sanitize(); d != nil {
		t.Fatalf("explicit zeros are valid: dropped %v", d)
	}
}

func TestLowerBoundCountsDetailsOnlyForAMissingTotal(t *testing.T) {
	for name, tc := range map[string]struct {
		u    Usage
		want int
	}{
		"nothing":                {Usage{}, 0},
		"details only":           {Usage{CacheReadTokens: Count(100), CacheWriteTokens: Count(20), ReasoningTokens: Count(7)}, 127},
		"input known":            {Usage{InputTokens: Count(130), CacheReadTokens: Count(100), ReasoningTokens: Count(7)}, 137},
		"both known":             {Usage{InputTokens: Count(130), OutputTokens: Count(9), CacheReadTokens: Count(100), ReasoningTokens: Count(7)}, 139},
		"output known, no input": {Usage{OutputTokens: Count(9), CacheWriteTokens: Count(4), ReasoningTokens: Count(7)}, 13},
	} {
		if got := tc.u.LowerBound(); got != tc.want {
			t.Errorf("%s: LowerBound = %d, want %d", name, got, tc.want)
		}
	}
}
