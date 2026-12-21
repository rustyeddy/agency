package claudecode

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

// Counts the CLI leaves out stay unknown; cache counts are added to the input
// total only when the input count itself was reported.
func TestUsageKeepsAbsentApartFromZero(t *testing.T) {
	for name, tc := range map[string]struct{ usage, want string }{
		"no usage":            {``, "in=? out=? cache_read=?"},
		"explicit zeros":      {`,"usage":{"input_tokens":0,"output_tokens":0}`, "in=0 out=0 cache_read=?"},
		"input with cache":    {`,"usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3}`, "in=4 out=2 cache_read=3"},
		"cache without input": {`,"usage":{"output_tokens":2,"cache_read_input_tokens":3}`, "in=? out=2 cache_read=3"},
	} {
		t.Run(name, func(t *testing.T) {
			u := parse([]byte(`{"type":"result","subtype":"success","result":"x"` + tc.usage + "}\n")).usage
			if s := fmt.Sprintf("in=%s out=%s cache_read=%s", show(u.InputTokens), show(u.OutputTokens), show(u.CacheReadTokens)); s != tc.want {
				t.Fatalf("usage %s, want %s", s, tc.want)
			}
		})
	}
}
