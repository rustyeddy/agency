package openai

import (
	"context"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

func TestServedFactsAndTokenDetails(t *testing.T) {
	a := serveBody(t, `{"id":"resp_1","model":"served-model-2026","status":"completed",
"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":10},"output_tokens":80,"output_tokens_details":{"reasoning_tokens":60}},
"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`, nil)
	got, err := a.Run(context.Background(), llm.Request{Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	u := got.Usage
	// Cached tokens are already inside input_tokens, reasoning inside output_tokens.
	if (u.InputTokens == nil || *u.InputTokens != 120) || (u.OutputTokens == nil || *u.OutputTokens != 80) || *u.CacheReadTokens != 40 || *u.CacheWriteTokens != 10 || *u.ReasoningTokens != 60 {
		t.Fatalf("usage = %+v", u)
	}
	if got.Served != (llm.Served{Model: "served-model-2026", ID: "resp_1"}) || u.ReportedCost != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestRefusedResponseKeepsServedFacts(t *testing.T) {
	a := serveBody(t, `{"id":"resp_2","model":"m-x","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":6},"output":[]}`, nil)
	got, err := a.Run(context.Background(), llm.Request{Prompt: "p"})
	if err == nil || got.Served.Model != "m-x" || got.Served.ID != "resp_2" || got.Usage.Total() != 11 || got.Usage.ReasoningTokens != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
}
