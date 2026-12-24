package develop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claude"
)

const (
	reviewMaxTokens = 16000
	// reviewExpectedTokens is the answer a review is expected to give.
	reviewExpectedTokens = 4000
)

// OpenRouterReviewer is the PaidReviewer: openai/gpt-6.2-sol on OpenRouter's
// Messages endpoint, with no tools, sent what CodexReviewer sends and read the
// same way. The plan and the diff are sent to OpenRouter and to the provider it
// routes to.
//
// The hard maximum of a call counts every byte of the request as a token of
// input, and reviewMaxTokens of output, at the highest listed rates.
type OpenRouterReviewer struct {
	KeyEnv   string // The name of the variable holding the OpenRouter key.
	Getenv   func(string) string
	Prices   PriceSource
	Client   *http.Client
	Endpoint string // For tests.
}

var _ PaidReviewer = OpenRouterReviewer{}

// dated is the suffix of a dated snapshot of a model.
var dated = regexp.MustCompile(`^-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// sameModel reports whether served is the model asked for: its slug, with or
// without the maker, or a dated snapshot of it.
func sameModel(served, asked string) bool {
	_, bare, _ := strings.Cut(asked, "/")
	for _, name := range []string{asked, bare} {
		if rest, ok := strings.CutPrefix(served, name); ok && (rest == "" || dated.MatchString(rest)) {
			return true
		}
	}
	return false
}

// notServed reports whether err means that no model saw the request, so that it
// cost nothing: OpenRouter could not be reached, or refused it. After a timeout
// or a server's error that is not known.
func notServed(err error) bool {
	var status *llm.StatusError
	if errors.As(err, &status) {
		return status.Status >= 400 && status.Status < 500 && status.Status != http.StatusRequestTimeout
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// prepare builds the request of in and what it may cost.
func (r OpenRouterReviewer) prepare(ctx context.Context, in ReviewInput) (req llm.Request, q Quote, key string, err error) {
	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	key = getenv(r.KeyEnv)
	if err := CheckKey(key); err != nil {
		return req, q, "", err
	}
	if r.Prices == nil {
		return req, q, "", errors.New("no prices")
	}
	price, err := r.Prices.Price(ctx, PaidReviewerModel)
	if err != nil {
		return req, q, "", err
	}
	if req, err = reviewRequest(in); err != nil {
		return req, q, "", err
	}
	// As it is sent, so escapes are counted, with room for the rest of the body.
	sent, err := json.Marshal([]string{req.Instructions, req.Prompt})
	if err != nil {
		return req, q, "", fmt.Errorf("encode the request: %w", err)
	}
	size := float64(len(sent) + 256)
	q = Quote{Expected: size/3*price.Input + reviewExpectedTokens*price.Output,
		Least: size*price.Input + reviewMaxTokens*price.Output}
	return req, q, key, nil
}

// QuoteReview implements PaidReviewer.
func (r OpenRouterReviewer) QuoteReview(ctx context.Context, in ReviewInput) (Quote, error) {
	_, q, _, err := r.prepare(ctx, in)
	if err != nil {
		return Quote{}, fmt.Errorf("openrouter reviewer: %w", err)
	}
	return q, nil
}

// ReviewPaid implements PaidReviewer.
func (r OpenRouterReviewer) ReviewPaid(ctx context.Context, in ReviewInput, room Room) (ReviewResult, error) {
	out := ReviewResult{Billing: llm.BillingMetered}
	req, q, key, err := r.prepare(ctx, in)
	if err == nil && !(q.Expected <= room.Left+moneySlack && q.Least <= room.Ceiling+moneySlack) {
		err = fmt.Errorf("%w: the call is expected to cost $%.4f and may cost $%.4f", errLimit, q.Expected, q.Least)
	}
	if err != nil {
		out.CostUSD = new(float64) // Nothing was sent.
		return out, fmt.Errorf("openrouter reviewer: %w", err)
	}
	agent := claude.NewOpenRouter(key, PaidReviewerModel)
	agent.MaxTokens, agent.Client, agent.Endpoint = reviewMaxTokens, r.Client, r.Endpoint
	res, err := agent.Run(ctx, req)
	out.Model, out.Served = PaidReviewerModel, res.Served.Model
	if usd, ok := res.Usage.TrustedCost(); ok {
		out.CostUSD = &usd
	} else if err != nil && notServed(err) {
		out.CostUSD = new(float64)
	}
	other := res.Served.Model != "" && !sameModel(res.Served.Model, PaidReviewerModel)
	switch {
	case other:
		err = fmt.Errorf("another model answered: %q", res.Served.Model)
	case err != nil:
		err = fmt.Errorf("the review is unusable: %w", err)
	case res.Served.Model == "":
		err = errors.New("the answer has no model, so nothing says which one gave it")
	default:
		out.Answer = res.Text
		return out, nil
	}
	// A provider's error text may repeat what it was sent. A new error, so that
	// nothing of the original can be reached through it.
	err = errors.New("openrouter reviewer: " + llm.Redact(strings.ReplaceAll(err.Error(), key, "[redacted]")))
	if other {
		err = final(err)
	}
	return out, err
}
