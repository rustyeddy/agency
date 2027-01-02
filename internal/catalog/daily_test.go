package catalog

import (
	"testing"
	"time"
)

func TestDailyAccepted(t *testing.T) {
	for name, zone := range map[string]string{"with a zone": "America/New_York", "without a zone": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			daily := object{"max_tokens": 1000, "max_cost_usd": 0.5}
			want := time.Local.String()
			if zone != "" {
				daily["time_zone"], want = zone, zone
			}
			f.operator["daily"] = daily
			c, err := Load(f.write(t))
			if err != nil {
				t.Fatal(err)
			}
			d := c.Operator.Daily
			if d == nil || d.MaxTokens != 1000 || d.MaxCostUSD != 0.5 {
				t.Fatalf("daily = %+v", d)
			}
			if loc, err := d.Location(); err != nil || loc.String() != want {
				t.Errorf("location = %v, %v; want %s", loc, err, want)
			}
		})
	}
}

func TestDailyRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		daily object
		want  []string
	}{
		"null":            {nil, []string{"daily", "must be an object"}},
		"local by name":   {object{"max_tokens": 1, "max_cost_usd": 5, "time_zone": "Local"}, []string{"daily", "Local"}},
		"no tokens":       {object{"max_cost_usd": 5}, []string{"daily", "max_tokens"}},
		"zero tokens":     {object{"max_tokens": 0, "max_cost_usd": 5}, []string{"daily", "max_tokens"}},
		"negative tokens": {object{"max_tokens": -1, "max_cost_usd": 5}, []string{"daily", "max_tokens"}},
		"no cost":         {object{"max_tokens": 1}, []string{"daily", "max_cost_usd"}},
		"zero cost":       {object{"max_tokens": 1, "max_cost_usd": 0}, []string{"daily", "max_cost_usd"}},
		"negative cost":   {object{"max_tokens": 1, "max_cost_usd": -5}, []string{"daily", "max_cost_usd"}},
		"unknown zone":    {object{"max_tokens": 1, "max_cost_usd": 5, "time_zone": "Mars/Olympus"}, []string{"daily", "Mars/Olympus"}},
		"unknown field":   {object{"max_tokens": 1, "max_cost_usd": 5, "extra": 1}, []string{"daily", `unknown field "extra"`}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.operator["daily"] = tc.daily
			refused(t, f.write(t), tc.want...)
		})
	}
}
