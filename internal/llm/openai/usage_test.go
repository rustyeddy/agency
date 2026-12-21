package openai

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
	for name, tc := range map[string]struct{ usage, status, want string }{
		"no usage object":      {``, "completed", "in=? out=? complete=false"},
		"explicit zeros":       {`,"usage":{"input_tokens":0,"output_tokens":0}`, "completed", "in=0 out=0 complete=true"},
		"input only":           {`,"usage":{"input_tokens":12}`, "completed", "in=12 out=? complete=false"},
		"output only":          {`,"usage":{"output_tokens":9}`, "completed", "in=? out=9 complete=false"},
		"refused, zero output": {`,"usage":{"input_tokens":3,"output_tokens":0}`, "incomplete", "in=3 out=0 complete=true"},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"status":"` + tc.status + `","output":[{"type":"message","content":[{"type":"output_text","text":"x"}]}]` + tc.usage + `}`
			got, err := serve(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
			if (tc.status == "completed") != (err == nil) {
				t.Fatalf("err = %v", err)
			}
			u := got.Usage
			if s := fmt.Sprintf("in=%s out=%s complete=%v", show(u.InputTokens), show(u.OutputTokens), u.Complete()); s != tc.want {
				t.Fatalf("usage %s, want %s", s, tc.want)
			}
		})
	}
}
