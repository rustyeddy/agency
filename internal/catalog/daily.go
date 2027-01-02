package catalog

import (
	"errors"
	"fmt"
	"time"
)

// Daily is the cap per day on the spending of all hosted runs together. Both
// maximums are required.
type Daily struct {
	MaxTokens  int     `json:"max_tokens"`
	MaxCostUSD float64 `json:"max_cost_usd"`
	// TimeZone is the IANA name of the zone a day begins in; empty means the
	// local zone of the computer.
	TimeZone string `json:"time_zone,omitempty"`
}

// Location is the zone a day of the cap begins in.
func (d Daily) Location() (*time.Location, error) {
	if d.TimeZone == "" {
		return time.Local, nil // LoadLocation("") is UTC.
	}
	// LoadLocation takes "Local" too, which is no IANA name.
	if d.TimeZone == "Local" {
		return nil, fmt.Errorf("daily: time_zone %q: not an IANA name; omit time_zone for the local zone", d.TimeZone)
	}
	loc, err := time.LoadLocation(d.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("daily: time_zone %q: %w", d.TimeZone, err)
	}
	return loc, nil
}

func (d Daily) validate() error {
	// A 0 is refused, so that it is never taken as "no limit".
	switch {
	case d.MaxTokens <= 0:
		return errors.New("daily: max_tokens is required and must be above 0")
	case d.MaxCostUSD <= 0:
		return errors.New("daily: max_cost_usd is required and must be above 0")
	}
	_, err := d.Location()
	return err
}
