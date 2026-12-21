package codex

import (
	"fmt"
	"testing"
)

func show(p *int) string {
	if p == nil {
		return "?"
	}
	return fmt.Sprint(*p)
}

// Counts the CLI leaves out stay unknown; details are never invented as 0.
func TestUsageKeepsAbsentApartFromZero(t *testing.T) {
	for name, tc := range map[string]struct{ usage, want string }{
		"no usage":       {``, "in=? out=? cached=? reasoning=?"},
		"explicit zeros": {`,"usage":{"input_tokens":0,"output_tokens":0,"cached_input_tokens":0,"reasoning_output_tokens":0}`, "in=0 out=0 cached=0 reasoning=0"},
		"input only":     {`,"usage":{"input_tokens":12}`, "in=12 out=? cached=? reasoning=?"},
	} {
		t.Run(name, func(t *testing.T) {
			u := parse([]byte(`{"type":"turn.completed"` + tc.usage + "}\n")).usage
			if s := fmt.Sprintf("in=%s out=%s cached=%s reasoning=%s", show(u.InputTokens), show(u.OutputTokens), show(u.CacheReadTokens), show(u.ReasoningTokens)); s != tc.want {
				t.Fatalf("usage %s, want %s", s, tc.want)
			}
		})
	}
}
