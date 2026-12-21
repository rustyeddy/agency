package claude

import (
	"context"
	"fmt"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

func show(p *int) string {
	if p == nil {
		return "?"
	}
	return fmt.Sprint(*p)
}

// An absent count stays unknown, a reported 0 stays 0, and one count never
// stands in for the other, on accepted and refused responses alike.
func TestUsageKeepsAbsentApartFromZero(t *testing.T) {
	for name, tc := range map[string]struct{ usage, stop, want string }{
		"no usage object":      {``, "end_turn", "in=? out=? cache_read=? complete=false"},
		"empty usage object":   {`,"usage":{}`, "end_turn", "in=? out=? cache_read=? complete=false"},
		"explicit zeros":       {`,"usage":{"input_tokens":0,"output_tokens":0}`, "end_turn", "in=0 out=0 cache_read=? complete=true"},
		"input only":           {`,"usage":{"input_tokens":12}`, "end_turn", "in=12 out=? cache_read=? complete=false"},
		"output only":          {`,"usage":{"output_tokens":9}`, "end_turn", "in=? out=9 cache_read=? complete=false"},
		"cache without input":  {`,"usage":{"output_tokens":9,"cache_read_input_tokens":5}`, "end_turn", "in=? out=9 cache_read=5 complete=false"},
		"null counts":          {`,"usage":{"input_tokens":null,"output_tokens":null}`, "end_turn", "in=? out=? cache_read=? complete=false"},
		"refused, zero output": {`,"usage":{"input_tokens":3,"output_tokens":0}`, "max_tokens", "in=3 out=0 cache_read=? complete=true"},
		// A negative input stays negative, for the runtime to reject, rather
		// than being masked by the cache counts added to it.
		"negative input with cache": {`,"usage":{"input_tokens":-200,"output_tokens":5,"cache_read_input_tokens":123}`, "end_turn", "in=-200 out=5 cache_read=123 complete=true"},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"stop_reason":"` + tc.stop + `","content":[{"type":"text","text":"x"}]` + tc.usage + `}`
			got, err := serve(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
			if (tc.stop == "end_turn") != (err == nil) {
				t.Fatalf("err = %v", err)
			}
			u := got.Usage
			if s := fmt.Sprintf("in=%s out=%s cache_read=%s complete=%v", show(u.InputTokens), show(u.OutputTokens), show(u.CacheReadTokens), u.Complete()); s != tc.want {
				t.Fatalf("usage %s, want %s", s, tc.want)
			}
		})
	}
}
