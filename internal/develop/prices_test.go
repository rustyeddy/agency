package develop

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func priceList(pricing string) string {
	return `{"data":[{"id":"other/model","pricing":{"prompt":"-1","completion":"-1"}},{"id":"a/m","pricing":` + pricing + `}]}`
}

func TestPrices(t *testing.T) {
	const plain = `{"prompt":"0.000002","completion":"0.00001"}`
	for _, tt := range []struct {
		name, body    string
		input, output float64 // Zero means refused.
	}{
		{"plain", priceList(plain), 2e-6, 1e-5},
		{"cache write is higher", priceList(`{"prompt":"0.000002","completion":"0.00001","input_cache_read":"0.0000002","input_cache_write":"0.0000025"}`), 2.5e-6, 1e-5},
		{"override", priceList(`{"prompt":"0.000002","completion":"0.00001","overrides":[{"min_prompt_tokens":200000,"prompt":"0.000004","completion":"0.000015"}]}`), 4e-6, 1.5e-5},
		{"override beside pricing", `{"data":[{"id":"a/m","pricing":` + plain + `,"overrides":[{"input_cache_write":"0.000005"}]}]}`, 5e-6, 1e-5},
		{"numbers", priceList(`{"prompt":2e-6,"completion":1e-5}`), 2e-6, 1e-5},
		{"other fees ignored", priceList(`{"prompt":"0.000002","completion":"0.00001","image":"-1","request":"0"}`), 2e-6, 1e-5},
		{"no model", `{"data":[]}`, 0, 0},
		{"missing", priceList(`{"prompt":"0.000002"}`), 0, 0},
		{"no pricing", priceList(`null`), 0, 0},
		{"zero", priceList(`{"prompt":"0","completion":"0.00001"}`), 0, 0},
		{"negative", priceList(`{"prompt":"-1","completion":"0.00001"}`), 0, 0},
		{"unreadable", priceList(`{"prompt":"free","completion":"0.00001"}`), 0, 0},
		{"not a number", priceList(`{"prompt":"NaN","completion":"0.00001"}`), 0, 0},
		{"huge price", priceList(`{"prompt":"2","completion":"0.00001"}`), 0, 0},
		{"bad cache rate", priceList(`{"prompt":"0.000002","completion":"0.00001","input_cache_write":""}`), 0, 0},
		{"bad override", priceList(`{"prompt":"0.000002","completion":"0.00001","overrides":[{"prompt":"-1"}]}`), 0, 0},
		{"overrides of another shape", priceList(`{"prompt":"0.000002","completion":"0.00001","overrides":{}}`), 0, 0},
		{"request fee", priceList(`{"prompt":"0.000002","completion":"0.00001","request":"0.001"}`), 0, 0},
		{"listed twice", `{"data":[{"id":"a/m","pricing":` + plain + `},{"id":"a/m","pricing":` + plain + `}]}`, 0, 0},
		{"not JSON", `nope`, 0, 0},
		{"huge list", priceList(plain) + strings.Repeat(" ", pricesLimit), 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
					t.Errorf("%s %v", r.Method, r.Header)
				}
				w.Write([]byte(tt.body))
			}))
			defer server.Close()
			p := &Prices{URL: server.URL}
			got, err := p.Price(context.Background(), "a/m")
			if tt.input == 0 {
				if err == nil {
					t.Fatalf("price = %+v", got)
				}
				return
			}
			if err != nil || math.Abs(got.Input-tt.input) > 1e-15 || math.Abs(got.Output-tt.output) > 1e-15 {
				t.Fatalf("price = %+v, %v", got, err)
			}
			if _, err := p.Price(context.Background(), "a/m"); err != nil || reads != 1 {
				t.Errorf("read %d times: %v", reads, err)
			}
		})
	}
}

func TestPricesFollowNoRedirectAndKeepNoFailure(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		w.Write([]byte(priceList(`{"prompt":"0.000002","completion":"0.00001"}`)))
	}))
	defer target.Close()
	status := http.StatusFound
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusOK {
			w.Write([]byte(priceList(`{"prompt":"0.000002","completion":"0.00001"}`)))
			return
		}
		http.Redirect(w, r, target.URL, status)
	}))
	defer server.Close()
	p := &Prices{URL: server.URL}
	if _, err := p.Price(context.Background(), "a/m"); err == nil || followed {
		t.Fatalf("followed %t, err %v", followed, err)
	}
	status = http.StatusOK
	if _, err := p.Price(context.Background(), "a/m"); err != nil {
		t.Fatal(err)
	}
}
