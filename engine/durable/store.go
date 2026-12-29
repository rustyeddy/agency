package durable

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/internal/journal"
)

const (
	recordKind     = "instance"
	locksDir       = "locks"
	snapshotFormat = 1
	maxInstance    = 64
)

// ErrLocked reports that an instance already has an execution owner.
var ErrLocked = errors.New("durable: instance is locked by another owner")

// Store is a directory holding the saved state of durable instances. It needs
// no server. Give it a directory of its own, and create one with [OpenStore].
// Its files are safe to read but must not be edited.
type Store struct {
	dir   string
	files *journal.Files
}

// OpenStore opens the store in dir, creating it if it does not exist.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("durable: empty store directory")
	}
	files, err := journal.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("durable: open store: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, locksDir), 0o755); err != nil {
		return nil, fmt.Errorf("durable: open store: %w", err)
	}
	return &Store{dir: dir, files: files}, nil
}

// snapshot is the complete saved state of one instance. Every commit stores all
// of it, so that one record is one atomic commit. Opaque payloads are []byte,
// encoded as base64, because the journal reformats raw JSON.
type snapshot struct {
	Format   int                    `json:"format"`
	Version  string                 `json:"definition_version"`
	State    engine.State           `json:"state"`
	Revision uint64                 `json:"revision"` // of the machine
	Data     []byte                 `json:"data"`
	Inbox    []storedEvent          `json:"inbox"` // unprocessed, oldest first
	Seen     map[string]bool        `json:"seen"`  // accepted event IDs
	Actions  []storedAction         `json:"actions"`
	Timers   map[string]storedTimer `json:"timers"`
}

type storedEvent struct {
	ID        string           `json:"id"`
	Type      engine.EventType `json:"type"`
	Source    string           `json:"source"`
	Target    string           `json:"target"`
	Timestamp time.Time        `json:"timestamp"`
	CauseID   string           `json:"cause_id"`
	Data      []byte           `json:"data"`
}

type actionStatus string

const (
	statusPending actionStatus = "pending"
	statusStarted actionStatus = "started"
	statusDone    actionStatus = "done"
)

type storedAction struct {
	ID       string       `json:"id"`
	CauseID  string       `json:"cause_id"`
	Type     string       `json:"type"`
	Data     []byte       `json:"data"`
	Status   actionStatus `json:"status"`
	Evidence []byte       `json:"evidence"`
}

type storedTimer struct {
	Latest    uint64          `json:"latest"` // highest generation started
	Armed     bool            `json:"armed"`
	Deadline  time.Time       `json:"deadline"`
	Cancelled map[uint64]bool `json:"cancelled"` // above Latest, cancelled early
}

func toStored(e engine.Event) storedEvent {
	return storedEvent{ID: e.ID, Type: e.Type, Source: e.Source, Target: e.Target, Timestamp: e.Timestamp, CauseID: e.CauseID, Data: e.Data}
}

func (e storedEvent) event() engine.Event {
	return engine.Event{ID: e.ID, Type: e.Type, Source: e.Source, Target: e.Target, Timestamp: e.Timestamp, CauseID: e.CauseID, Data: e.Data}
}

// accept appends an event to the inbox and records its ID.
func (s *snapshot) accept(e engine.Event) {
	if s.Seen == nil {
		s.Seen = make(map[string]bool)
	}
	s.Seen[e.ID] = true
	s.Inbox = append(s.Inbox, toStored(e))
}

func decodeSnapshot(payload []byte) (snapshot, error) {
	var s snapshot
	if err := json.Unmarshal(payload, &s); err != nil {
		return snapshot{}, fmt.Errorf("durable: decode snapshot: %w", err)
	}
	if s.Format != snapshotFormat {
		return snapshot{}, fmt.Errorf("durable: unsupported snapshot format %d (this build supports %d)", s.Format, snapshotFormat)
	}
	return s, nil
}

// position locates the latest record of an instance. The zero value is that of
// an instance with no record. seq counts commits, not machine revisions.
type position struct {
	seq        int
	revisionID string
}

func checkInstance(id string) error {
	if id == "" || id == "." || id == ".." || len(id) > maxInstance || strings.TrimSpace(id) != id || !utf8.ValidString(id) {
		return fmt.Errorf("durable: invalid instance ID %q", id)
	}
	return nil
}

// load returns the latest snapshot payload of an instance. It reports false if
// there is none.
func (s *Store) load(instance string) ([]byte, position, bool, error) {
	r, err := s.files.Latest(recordKind, instance)
	if errors.Is(err, journal.ErrNotFound) {
		return nil, position{}, false, nil
	}
	if err != nil {
		return nil, position{}, false, fmt.Errorf("durable: load instance %q: %w", instance, err)
	}
	return r.Payload, position{seq: r.Revision, revisionID: r.RevisionID}, true, nil
}

// append commits a snapshot payload after base. It returns an error matching
// [engine.ErrStaleRevision] if base is no longer the latest.
func (s *Store) append(instance string, base position, payload []byte, now time.Time) (position, error) {
	// A new random part for every attempt: two writers with identical payloads
	// cannot both succeed, and an attempt interrupted part way through cannot
	// block its sequence number.
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return position{}, fmt.Errorf("durable: commit instance %q: %w", instance, err)
	}
	next := position{seq: base.seq + 1}
	next.revisionID = fmt.Sprintf("%s@%d-%s", instance, next.seq, hex.EncodeToString(random[:]))
	err := s.files.Append(journal.Record{
		ID:                   instance,
		Kind:                 recordKind,
		Revision:             next.seq,
		RevisionID:           next.revisionID,
		SchemaVersion:        journal.SchemaVersion,
		CreatedAt:            now,
		SupersedesRevisionID: base.revisionID,
		Payload:              payload,
	})
	if errors.Is(err, journal.ErrConflict) {
		return position{}, fmt.Errorf("durable: commit instance %q: %w: %v", instance, engine.ErrStaleRevision, err)
	}
	if err != nil {
		return position{}, fmt.Errorf("durable: commit instance %q: %w", instance, err)
	}
	// The journal syncs only the directories holding the new files. The first
	// record also creates the instance directory and possibly those above it.
	if next.seq == 1 {
		if err := s.syncParents(); err != nil {
			return position{}, fmt.Errorf("durable: commit instance %q: %w", instance, err)
		}
	}
	return next, nil
}

// syncParents makes the directory entries above the instance records durable.
func (s *Store) syncParents() error {
	records := filepath.Join(s.dir, "records")
	for _, dir := range []string{filepath.Join(records, recordKind), records, s.dir} {
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) lockPath(instance string) string {
	return filepath.Join(s.dir, locksDir, url.PathEscape(instance)+".lock")
}
