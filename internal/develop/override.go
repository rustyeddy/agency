package develop

// An operator override: the decision of a person to waive every blocking finding
// of the review of one commit, whose checks passed. It is recorded beside the
// review, which is kept as it is.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rustyeddy/agency/internal/journal"
)

// Override is an operator's waiver of the blocking findings of one review. It is
// not an approval by a model, and the review's verdict stays as it was.
type Override struct {
	Operator string    `json:"operator"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	Commit   string    `json:"commit"`
	Round    int       `json:"round"`    // Of the review, counted from 1.
	Findings []Finding `json:"findings"` // Every blocking finding of that review.
}

// maxOverrideText is the most bytes of an operator's name or reason.
const maxOverrideText = 4000

// OverridePlan is what an override of a run would record.
type OverridePlan struct {
	RunID            string        `json:"run_id"`
	Repo             string        `json:"repo"`
	Issue            int           `json:"issue"`
	Commit           string        `json:"commit"`
	Round            int           `json:"round"`
	Checks           []CheckResult `json:"checks"`
	Findings         []Finding     `json:"findings"` // The blocking ones.
	Operator, Reason string

	revision   int
	revisionID string
	record     string // The SHA-256 of the record's payload.
}

// Digest is the lowercase hex SHA-256 of the revision of the record that was
// read and of everything that the override would record, the time excepted.
func (p OverridePlan) Digest() string {
	fields := []string{"agency/develop/override/v1", p.RunID, p.Repo, strconv.Itoa(p.Issue),
		strconv.Itoa(p.revision), p.revisionID, p.record, p.Commit, strconv.Itoa(p.Round), p.Operator, p.Reason}
	// Neither can fail: they hold only strings and numbers.
	checks, _ := json.Marshal(p.Checks)
	findings, _ := json.Marshal(p.Findings)
	fields = append(fields, string(checks), string(findings))
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func overrideText(what, s string) error {
	switch {
	case strings.TrimSpace(s) == "":
		return fmt.Errorf("the %s is blank", what)
	case !utf8.ValidString(s):
		return fmt.Errorf("the %s is not UTF-8", what)
	case len(s) > maxOverrideText:
		return fmt.Errorf("the %s is longer than %d bytes", what, maxOverrideText)
	}
	return nil
}

// overridable fails unless s, apart from its outcome, is of a run whose last
// round was committed, passed every check of the run and was blocked by its
// review.
func (s *runState) overridable() error {
	n := len(s.Rounds)
	if n == 0 {
		return errors.New("the run has no round")
	}
	r := s.Rounds[n-1]
	if r.Stage != stageBlocked {
		return errors.New("its last round was not blocked by a review")
	}
	if !fullSHA.MatchString(r.Commit) {
		return errors.New("its last round has no full commit SHA")
	}
	if len(s.Checks) == 0 || len(r.Checks) != len(s.Checks) {
		return errors.New("not every required check ran")
	}
	for i, c := range r.Checks {
		if !slices.Equal(c.Argv, s.Checks[i].Argv) || c.Commit != r.Commit || c.ExitCode != 0 || c.Err != "" {
			return fmt.Errorf("required check %d did not pass on the commit", i+1)
		}
	}
	v := r.Verdict
	if v == nil || v.Verdict != VerdictBlocked || v.Commit != r.Commit || len(blocking(v.Findings)) == 0 {
		return errors.New("the commit has no blocking review")
	}
	return nil
}

// validateOverride fails unless the override of s, which it must have, is one of
// its last review.
func (s *runState) validateOverride() error {
	o := s.Override
	if s.Outcome != OutcomeApproved {
		return errors.New("an operator override of a run that is not approved")
	}
	if err := s.overridable(); err != nil {
		return fmt.Errorf("operator override: %w", err)
	}
	if err := errors.Join(overrideText("operator", o.Operator), overrideText("reason", o.Reason)); err != nil {
		return fmt.Errorf("operator override: %w", err)
	}
	r := s.Rounds[len(s.Rounds)-1]
	if o.At.IsZero() || o.Round != len(s.Rounds) || o.Commit != r.Commit || !slices.Equal(o.Findings, blocking(r.Verdict.Findings)) {
		return errors.New("an operator override that is not of the last review")
	}
	return nil
}

// PlanOverride returns what an override of the run would record. It only reads.
func PlanOverride(j journal.Journal, runID, operator, reason string) (OverridePlan, error) {
	p, _, _, err := planOverride(j, runID, operator, reason)
	return p, err
}

func planOverride(j journal.Journal, runID, operator, reason string) (OverridePlan, runState, journal.Record, error) {
	fail := func(err error) (OverridePlan, runState, journal.Record, error) {
		return OverridePlan{}, runState{}, journal.Record{}, fmt.Errorf("override run %s: %w", runID, err)
	}
	if err := errors.Join(overrideText("operator", operator), overrideText("reason", reason)); err != nil {
		return fail(err)
	}
	s, rec, err := loadState(j, runID)
	if err != nil {
		return fail(err)
	}
	if s.Outcome != OutcomeBlocked {
		return fail(fmt.Errorf("only a blocked run can be overridden, and its outcome is %q", s.Outcome))
	}
	if err := s.overridable(); err != nil {
		return fail(err)
	}
	r := s.Rounds[len(s.Rounds)-1]
	sum := sha256.Sum256(rec.Payload)
	p := OverridePlan{RunID: runID, Repo: s.Plan.Repo, Issue: s.Plan.Issue, Commit: r.Commit, Round: len(s.Rounds),
		Findings: blocking(r.Verdict.Findings), Operator: operator, Reason: reason,
		revision: rec.Revision, revisionID: rec.RevisionID, record: hex.EncodeToString(sum[:])}
	for _, c := range r.Checks {
		p.Checks = append(p.Checks, CheckResult(c))
	}
	return p, s, rec, nil
}

// ErrOverrideDigest is that of an override whose digest is not the plan's.
var ErrOverrideDigest = errors.New("what would be overridden is not what was approved")

// ApplyOverride reads the run again and, if digest is that of its plan, appends
// a revision that records the override and the outcome approved. The revision
// follows the one that was read, so it fails if another was appended since.
func ApplyOverride(j journal.Journal, runID, operator, reason, digest string) (Report, error) {
	p, s, rec, err := planOverride(j, runID, operator, reason)
	if err != nil {
		return Report{}, err
	}
	if digest != p.Digest() {
		return Report{}, ErrOverrideDigest
	}
	s.Outcome = OutcomeApproved
	s.Override = &Override{Operator: operator, Reason: reason, At: time.Now().UTC(), Commit: p.Commit,
		Round: p.Round, Findings: p.Findings}
	if err := s.validate(); err != nil {
		return Report{}, fmt.Errorf("override run %s: %w", runID, err)
	}
	log := runLog{journal: j, id: runID, writer: random(16), created: rec.CreatedAt, revision: rec.Revision, last: rec.RevisionID}
	if err := log.append(s); err != nil {
		return Report{}, fmt.Errorf("override run %s: %w", runID, err)
	}
	return loaded(runID, s), nil
}
