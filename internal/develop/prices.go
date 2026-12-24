package develop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pricesURL   = "https://openrouter.ai/api/v1/models"
	pricesLimit = 8 << 20
	// maxRate is the largest plausible price of one token, in dollars.
	maxRate = 0.001
)

// Price is what a model costs per token, in US dollars: the highest rate of each
// direction that applies to it.
type Price struct{ Input, Output float64 }

// PriceSource says what a model costs. An error refuses paid use of it.
type PriceSource interface {
	Price(ctx context.Context, model string) (Price, error)
}

// Prices is the PriceSource that reads OpenRouter's public list of models. The
// list is read once, when first needed; a failure is not kept. The request holds
// no key, follows no redirect and is bounded in size and time.
type Prices struct {
	URL    string       // Empty means OpenRouter's list; for tests.
	Client *http.Client // Nil means http.DefaultClient.

	mu     sync.Mutex
	models map[string][]map[string]json.RawMessage // The pricing objects by model ID.
}

var _ PriceSource = (*Prices)(nil)

// Price implements PriceSource. Input is the highest of the prompt, cache read
// and cache write rates, and output of the completion and reasoning rates, the
// long-prompt overrides included.
func (p *Prices) Price(ctx context.Context, model string) (Price, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.models == nil {
		models, err := p.read(ctx)
		if err != nil {
			return Price{}, fmt.Errorf("read OpenRouter's prices: %w", err)
		}
		p.models = models
	}
	objects, ok := p.models[model]
	if !ok {
		return Price{}, fmt.Errorf("OpenRouter lists no price for %s", model)
	}
	price, err := highest(objects)
	if err != nil {
		return Price{}, fmt.Errorf("OpenRouter's price for %s is unusable: %w", model, err)
	}
	return price, nil
}

func (p *Prices) read(ctx context.Context) (map[string][]map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url, client := p.URL, p.Client
	if url == "" {
		url = pricesURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d; redirects are never followed", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, pricesLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > pricesLimit {
		return nil, fmt.Errorf("the list is larger than %d bytes", pricesLimit)
	}
	var list struct {
		Data []struct {
			ID        string                       `json:"id"`
			Pricing   map[string]json.RawMessage   `json:"pricing"`
			Overrides []map[string]json.RawMessage `json:"overrides"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	models := map[string][]map[string]json.RawMessage{}
	for _, m := range list.Data {
		if _, twice := models[m.ID]; twice {
			models[m.ID] = nil // Unusable: which would be charged is not known.
			continue
		}
		objects := []map[string]json.RawMessage{m.Pricing}
		if raw, ok := m.Pricing["overrides"]; ok && string(raw) != "null" {
			var more []map[string]json.RawMessage
			if json.Unmarshal(raw, &more) != nil {
				objects = []map[string]json.RawMessage{nil}
			}
			objects = append(objects, more...)
		}
		models[m.ID] = append(objects, m.Overrides...)
	}
	return models, nil
}

// highest is the price of a model whose pricing is objects: its own first, then
// the overrides. The first must give a positive prompt and completion rate, and
// every rate anywhere must be readable and not negative.
func highest(objects []map[string]json.RawMessage) (Price, error) {
	var price Price
	if len(objects) == 0 || objects[0] == nil {
		return price, errors.New("no one pricing")
	}
	for i, o := range objects {
		for name, raw := range o {
			input := name == "prompt" || strings.HasPrefix(name, "input_cache")
			output := name == "completion" || name == "internal_reasoning"
			if !input && !output && name != "request" {
				continue // Images, searches and the like, which are not used.
			}
			rate, err := rateOf(raw)
			switch {
			case err != nil:
				return Price{}, fmt.Errorf("%s: %w", name, err)
			case name == "request" && rate != 0:
				return Price{}, errors.New("there is a fee per request, which is not counted")
			case input:
				price.Input = max(price.Input, rate)
			case output:
				price.Output = max(price.Output, rate)
			}
		}
		if i > 0 {
			continue
		}
		for _, name := range []string{"prompt", "completion"} {
			if rate, err := rateOf(o[name]); err != nil || rate == 0 {
				return Price{}, fmt.Errorf("%s is missing or zero", name)
			}
		}
	}
	return price, nil
}

// rateOf reads a price, given as a number or a string holding one.
func rateOf(raw json.RawMessage) (float64, error) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > maxRate {
		return 0, errors.New("not a plausible price")
	}
	return v, nil
}
