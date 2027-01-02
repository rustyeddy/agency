package transport

// The requests of workers, and those of the operator.

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/strictjson"
)

const (
	// maxSmallBytes is the largest body of a request that holds no output.
	maxSmallBytes = 64 << 10
	maxNameRunes  = 200
)

// assignmentView is the answer to a claim, the only one that holds its secret.
type assignmentView struct {
	flowrun.Offer
	Version  string                     `json:"workflow_version"`
	Claim    string                     `json:"claim"`
	Expires  time.Time                  `json:"expires"`
	Outcomes []string                   `json:"outcomes"`
	Input    json.RawMessage            `json:"input"`
	Outputs  map[string]json.RawMessage `json:"outputs"`
}

// stepHandler answers a request about a step of a run.
type stepHandler func(w http.ResponseWriter, r *http.Request, runID string, step uint64)

// stepNumber is the number of a step in its plain form.
func stepNumber(text string) (uint64, bool) {
	n, err := strconv.ParseUint(text, 10, 64)
	return n, err == nil && strconv.FormatUint(n, 10) == text
}

func (a api) offers(w http.ResponseWriter, r *http.Request) {
	list := a.host.Offers(r.URL.Query().Get("worker"))
	if list == nil { // Only a closed host has no list.
		failWith(w, flowrun.ErrHostClosed)
		return
	}
	write(w, http.StatusOK, map[string]any{"offers": list})
}

// fields are the members of the body of a request.
type fields map[string]json.RawMessage

// readFields reads a body of at most limit bytes that is one JSON object with no
// key twice and no field but those named, and answers if it cannot.
func readFields(w http.ResponseWriter, r *http.Request, limit int64, names ...string) (fields, bool) {
	body, ok := readBody(w, r, limit)
	if !ok {
		return nil, false
	}
	var f fields
	err := strictjson.CheckObject(body)
	switch {
	case err != nil:
	case !utf8.Valid(body):
		err = errors.New("the body is not valid UTF-8")
	case json.Unmarshal(body, &f) != nil:
		err = errors.New("not one JSON object")
	default:
		for name := range f {
			if !slices.Contains(names, name) {
				err = errors.New("unknown field: the fields are " + strings.Join(names, ", "))
			}
		}
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	return f, true
}

// text is a string that must be there.
func (f fields) text(name string) (s string, err error) {
	err = required(f[name], name, &s)
	return s, err
}

// optionalText is a string that may be left out.
func (f fields) optionalText(name string) (string, error) {
	if f[name] == nil {
		return "", nil
	}
	return f.text(name)
}

// name is that of a worker process or of the operator.
func (f fields) name(name string) (string, error) {
	s, err := f.text(name)
	if err == nil && (strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > maxNameRunes ||
		strings.ContainsFunc(s, unicode.IsControl)) {
		err = errors.New(name + " must be 1 to 200 characters, not blank and without control characters")
	}
	return s, err
}

// notBlank is a string that must be there and say something.
func (f fields) notBlank(name string) (string, error) {
	s, err := f.text(name)
	if err == nil && strings.TrimSpace(s) == "" {
		err = errors.New(name + " must not be blank")
	}
	return s, err
}

// duration is that of a claim, from the field seconds.
func (f fields) duration() (time.Duration, error) {
	value := f["seconds"]
	if value == nil {
		return durable.DefaultClaim, nil
	}
	var n int64
	if required(value, "seconds", &n) != nil || n < 1 || n > int64(durable.MaxClaim/time.Second) {
		return 0, errors.New("seconds must be a whole number from 1 to 3600")
	}
	return time.Duration(n) * time.Second, nil
}

// badField answers with the first of errs, if there is one.
func badField(w http.ResponseWriter, errs ...error) bool {
	for _, err := range errs {
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
	}
	return false
}

// tooLarge answers if the output is over its limit.
func tooLarge(w http.ResponseWriter, output json.RawMessage) bool {
	if len(output) <= content.MaxBytes {
		return false
	}
	fail(w, http.StatusRequestEntityTooLarge, "the output is too large")
	return true
}

// done answers a request that has nothing to tell.
func done(w http.ResponseWriter, err error) {
	if err != nil {
		failWith(w, err)
		return
	}
	write(w, http.StatusOK, map[string]any{"ok": true})
}

func (a api) claim(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxSmallBytes, "worker", "seconds")
	if !ok {
		return
	}
	worker, err := f.name("worker")
	d, derr := f.duration()
	if badField(w, err, derr) {
		return
	}
	got, err := a.host.Claim(r.Context(), runID, step, worker, d)
	if err != nil {
		failWith(w, err)
		return
	}
	v := assignmentView{Offer: got.Offer, Version: got.Version, Claim: got.Token, Expires: got.Expires,
		Outcomes: got.Outcomes, Input: got.Input, Outputs: got.Outputs}
	if v.Outputs == nil {
		v.Outputs = map[string]json.RawMessage{}
	}
	write(w, http.StatusOK, v)
}

func (a api) renew(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxSmallBytes, "claim", "seconds")
	if !ok {
		return
	}
	claim, err := f.text("claim")
	d, derr := f.duration()
	if badField(w, err, derr) {
		return
	}
	expires, err := a.host.Renew(r.Context(), runID, step, claim, d)
	if err != nil {
		failWith(w, err)
		return
	}
	write(w, http.StatusOK, map[string]any{"expires": expires})
}

func (a api) report(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxStartBytes, "claim", "outcome", "reason", "output")
	if !ok {
		return
	}
	claim, err := f.text("claim")
	outcome, oerr := f.text("outcome")
	reason, rerr := f.optionalText("reason")
	if badField(w, err, oerr, rerr) || tooLarge(w, f["output"]) {
		return
	}
	done(w, a.host.Report(r.Context(), runID, step, claim,
		flowrun.WorkerResult{Outcome: outcome, Reason: reason, Output: f["output"]}))
}

func (a api) decide(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxSmallBytes, "outcome", "reason")
	if !ok {
		return
	}
	outcome, err := f.text("outcome")
	reason, rerr := f.optionalText("reason")
	if badField(w, err, rerr) {
		return
	}
	done(w, a.host.Decide(r.Context(), runID, step, flowrun.Decision{Outcome: outcome, Reason: reason}))
}

func (a api) offerAgain(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxSmallBytes, "by", "reason")
	if !ok {
		return
	}
	by, err := f.name("by")
	reason, rerr := f.notBlank("reason")
	if badField(w, err, rerr) {
		return
	}
	done(w, a.host.OfferAgain(r.Context(), runID, step, by, reason))
}

func (a api) settle(w http.ResponseWriter, r *http.Request, runID string, step uint64) {
	f, ok := readFields(w, r, maxStartBytes, "by", "reason", "outcome", "output")
	if !ok {
		return
	}
	by, err := f.name("by")
	reason, rerr := f.notBlank("reason")
	outcome, oerr := f.text("outcome")
	if badField(w, err, rerr, oerr) || tooLarge(w, f["output"]) {
		return
	}
	done(w, a.host.Settle(r.Context(), runID, step, by, reason,
		flowrun.WorkerResult{Outcome: outcome, Reason: reason, Output: f["output"]}))
}

func (a api) resume(w http.ResponseWriter, r *http.Request, runID string) {
	body, ok := readBody(w, r, maxSmallBytes)
	if !ok {
		return
	}
	if len(body) > 0 {
		fail(w, http.StatusBadRequest, "the request has no body")
		return
	}
	done(w, a.host.Resume(r.Context(), runID))
}
