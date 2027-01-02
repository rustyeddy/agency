package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/rustyeddy/agency/accounting"
)

func TestRecordedCall(t *testing.T) {
	const head = `{"run_id":"run1","finished_at":"2027-01-02T03:04:05Z","usage_reported":true,"usage_complete":true,` +
		`"input_tokens":100,"output_tokens":50`
	for name, tc := range map[string]struct {
		fields  string
		billing accounting.Billing
		spent   float64
		unknown bool
	}{
		"plan":           {`,"billing":"plan"`, accounting.Plan, 0, false},
		"reported cost":  {`,"cost_usd":0.25,"reported_cost":0.5,"reported_cost_unit":"credits"`, accounting.Metered, 0.5, false},
		"estimated cost": {`,"cost_usd":0.25`, accounting.Metered, 0.25, false},
		"unknown cost":   {``, accounting.Metered, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			runID, ended, call, err := RecordedCall(json.RawMessage(head + tc.fields + `}`))
			if err != nil {
				t.Fatal(err)
			}
			if runID != "run1" || !ended.Equal(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)) || call.Billing != tc.billing {
				t.Errorf("%q, %v, %+v", runID, ended, call)
			}
			var tally accounting.Tally
			tally.Start(call)
			if u := tally.Totals(); u.Tokens != 150 || u.SpentUSD != tc.spent || u.UnknownCost != tc.unknown {
				t.Errorf("totals = %+v", u)
			}
		})
	}
	for _, payload := range []string{`{"run_id":`, `null`, `{}`, `{"run_id":"run1"}`,
		`{"run_id":"run1","finished_at":null}`, `{"finished_at":"2027-01-02T03:04:05Z"}`} {
		if _, _, _, err := RecordedCall(json.RawMessage(payload)); err == nil {
			t.Errorf("%s was read", payload)
		}
	}
}
