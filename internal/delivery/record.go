package delivery

// What the journal keeps about publications and abandoned revisions, besides the
// runs themselves.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

const (
	publicationKind = "publication"        // By run ID.
	abandonedKind   = "revision_abandoned" // By revision name.
)

// publicationRecord is the pull request that a run was first published as.
type publicationRecord struct {
	Repo   string `json:"repo"`
	Pull   int    `json:"pull"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

// appendOnce records v as the only revision of id, keeping an earlier one.
func appendOnce(j journal.Journal, kind, id string, v any) error {
	_, err := j.Latest(kind, id)
	if !errors.Is(err, journal.ErrNotFound) {
		return err
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return j.Append(journal.Record{ID: id, Kind: kind, Revision: 1, RevisionID: id + "@1",
		SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now().UTC(), Payload: payload})
}

// publicationOf reads the pull request the run of the repository repoName, on
// branch, was published as.
func publicationOf(j journal.Journal, runID, repoName, branch string) (publicationRecord, error) {
	var p publicationRecord
	rec, err := j.Latest(publicationKind, runID)
	if errors.Is(err, journal.ErrNotFound) {
		return p, fmt.Errorf("the journal does not record which pull request run %s was published as, so none can be taken for it: "+
			"`agency develop publish %s` records it, if the pull request still has the title and body that publish gave it", runID, runID)
	}
	if err == nil {
		err = json.Unmarshal(rec.Payload, &p)
	}
	if err == nil && (p.Pull <= 0 || !strings.EqualFold(p.Repo, repoName) || p.Branch != branch) {
		err = errors.New("the record is not of this run")
	}
	if err != nil {
		return publicationRecord{}, fmt.Errorf("read the publication of run %s: %w", runID, err)
	}
	return p, nil
}
