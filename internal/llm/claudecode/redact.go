package claudecode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
)

const redacted = "[redacted]"

// secret is every written form of a token that is removed from what leaves the
// adapter. Its zero value removes nothing.
type secret struct {
	forms []string // Longest first.
}

// newSecret lists token as it is, as JSON may escape it (with and without HTML
// escaping, with "\/", and with a \uXXXX for every character). Any other mixture
// of escapes, and any other encoding, is not recognised.
func newSecret(token string) secret {
	if token == "" {
		return secret{}
	}
	forms := []string{token}
	quoted := func(s string) string { return strings.TrimSuffix(strings.TrimPrefix(s, `"`), `"`) }
	if b, err := json.Marshal(token); err == nil {
		forms = append(forms, quoted(string(b)))
	}
	var plain strings.Builder
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(token); err == nil {
		p := quoted(strings.TrimSuffix(plain.String(), "\n"))
		forms = append(forms, p, strings.ReplaceAll(p, "/", `\/`))
	}
	var lower, upper strings.Builder
	for _, u := range utf16.Encode([]rune(token)) {
		fmt.Fprintf(&lower, `\u%04x`, u)
		fmt.Fprintf(&upper, `\u%04X`, u)
	}
	forms = append(forms, lower.String(), upper.String())
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return secret{forms: slices.Compact(forms)}
}

func (s secret) text(v string) string {
	for _, f := range s.forms {
		v = strings.ReplaceAll(v, f, redacted)
	}
	return v
}

// active reports that a token is in use.
func (s secret) active() bool { return len(s.forms) > 0 }

// stderrNote is what an error says of stderr: its end, or with a token only that
// there was some, since no search finds every way a token can be written.
func (s secret) stderrNote(stderr []byte) string {
	msg := excerpt(stderr)
	if msg == "" || !s.active() {
		return msg
	}
	return fmt.Sprintf("the CLI wrote to stderr (%d bytes, withheld in token mode)", len(stderr))
}

func (s secret) quota(q *llm.Quota) *llm.Quota {
	if q == nil || len(s.forms) == 0 {
		return q
	}
	c := *q
	c.Source, c.Status, c.OverageStatus = s.text(c.Source), s.text(c.Status), s.text(c.OverageStatus)
	c.Windows = slices.Clone(c.Windows)
	for i := range c.Windows {
		c.Windows[i].Name = s.text(c.Windows[i].Name)
	}
	return &c
}

// sentinels are the errors a callError can still be matched against.
var sentinels = []error{ErrAPIBilling, ErrExtraUsage, ErrToolPolicy, ErrBudget, ErrPaidUnverified, llm.ErrQuota, llm.ErrRefused, llm.ErrMayPass, llm.ErrQuotaUnknown,
	proc.ErrTimeout, context.Canceled, context.DeadlineExceeded, fs.ErrNotExist, fs.ErrPermission}

// callError is an error of a call that used a token. It holds the redacted text
// and which sentinels the original matched, and nothing of the original, so no
// way of formatting or unwrapping it can show the token.
type callError struct {
	msg     string
	matched []error
}

func (e *callError) Error() string        { return e.msg }
func (e *callError) Is(target error) bool { return slices.Contains(e.matched, target) }

func (s secret) error(err error) error {
	if err == nil || !s.active() {
		return err
	}
	return redactedError(s.text(err.Error()), err)
}

// withhold is err, or with a token an error saying only msg, which must be
// fixed text, that still matches err's sentinels.
func (s secret) withhold(msg string, err error) error {
	if err == nil || !s.active() {
		return err
	}
	return redactedError(msg, err)
}

// redactedError says msg and matches the sentinels err matches.
func redactedError(msg string, err error) error {
	e := &callError{msg: msg}
	for _, t := range sentinels {
		if errors.Is(err, t) {
			e.matched = append(e.matched, t)
		}
	}
	return e
}

// response is the last thing done to what RunIn returns: it removes the token
// from the response's strings and from the error, wherever they came from.
func (s secret) response(r llm.Response, err error) (llm.Response, error) {
	r.Text = s.text(r.Text)
	r.Served.Model = s.text(r.Served.Model)
	r.Served.Provider = s.text(r.Served.Provider)
	r.Served.ID = s.text(r.Served.ID)
	r.Quota = s.quota(r.Quota)
	return r, s.error(err)
}

// errUnsetToken never repeats TokenEnv: a token may have been given there by
// mistake, and nothing tells that from the name of an unset variable.
var errUnsetToken = errors.New("claude code: the token variable named by TokenEnv is empty or not set")
