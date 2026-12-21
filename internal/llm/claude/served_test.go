package claude

import (
	"context"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// A Messages-format response from a gateway that answered with another model
// and states its own cost, with cache tokens reported outside input_tokens.
const gatewayBody = `{"id":"gen-1","model":"vendor/other-model","provider":"UpstreamCo","stop_reason":"end_turn",
"usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20,"cost":0.0123,"is_byok":false,"cost_details":{"upstream_inference_cost":null}},
"content":[{"type":"text","text":"ok"}]}`

func TestServedFactsAndGatewayUsage(t *testing.T) {
	got, err := serveGateway(t, 200, gatewayBody, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Served != (llm.Served{Model: "vendor/other-model", Provider: "UpstreamCo", ID: "gen-1"}) {
		t.Fatalf("served = %+v", got.Served)
	}
	u := got.Usage
	// Cache tokens are added to the input total, exactly once.
	if (u.InputTokens == nil || *u.InputTokens != 150) || (u.OutputTokens == nil || *u.OutputTokens != 50) || *u.CacheReadTokens != 30 || *u.CacheWriteTokens != 20 {
		t.Fatalf("usage = %+v", u)
	}
	if c, ok := u.TrustedCost(); !ok || c != 0.0123 {
		t.Fatalf("cost = %v %v", c, ok)
	}
}

func TestDirectClaudeResponseHasNoProviderOrCost(t *testing.T) {
	got, err := serve(t, 200, `{"id":"msg_1","model":"served-model","stop_reason":"end_turn","usage":{"input_tokens":4,"output_tokens":2},"content":[{"type":"text","text":"ok"}]}`, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	u := got.Usage
	if got.Served != (llm.Served{Model: "served-model", ID: "msg_1"}) || (u.InputTokens == nil || *u.InputTokens != 4) || u.CacheReadTokens != nil || u.ReportedCost != nil || u.CostUnit != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestNullCostIsUnknownAndRefusedResponsesKeepFacts(t *testing.T) {
	body := `{"id":"gen-2","model":"vendor/m","provider":"UpstreamCo","stop_reason":"max_tokens","usage":{"input_tokens":9,"output_tokens":8,"cost":null,"is_byok":null},"content":[{"type":"text","text":"cut"}]}`
	got, err := serveGateway(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	if err == nil {
		t.Fatal("want refusal")
	}
	if got.Served.Model != "vendor/m" || got.Served.Provider != "UpstreamCo" || got.Served.ID != "gen-2" || got.Usage.Total() != 17 {
		t.Fatalf("refused response lost facts: %+v", got)
	}
	if got.Usage.ReportedCost != nil || got.Usage.CostUnit != "" {
		t.Fatalf("null cost must stay unknown: %+v", got.Usage)
	}
}

// A direct Claude agent ignores gateway-only fields, even from a compatible
// endpoint that sends them.
func TestDirectClaudeIgnoresCostAndProvider(t *testing.T) {
	got, err := serve(t, 200, gatewayBody, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Served.Provider != "" || got.Usage.ReportedCost != nil || got.Usage.BYOK != nil || got.Usage.CostUnit != "" {
		t.Fatalf("got %+v", got)
	}
}
