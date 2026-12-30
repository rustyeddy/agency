package delivery

import (
	"testing"

	"github.com/rustyeddy/agency/internal/publish"
)

func TestRecordPublication(t *testing.T) {
	s := Service{JournalDir: t.TempDir()}
	p := publish.Proposal{Repo: "acme/tiny", RunID: "run", Branch: "agency/x", Commit: "c"}
	for range 2 {
		if err := s.recordPublication(p, 3); err != nil {
			t.Fatal(err)
		}
	}
	other := p
	other.Commit = "e"
	for name, err := range map[string]error{
		"another number": s.recordPublication(p, 4),
		"another commit": s.recordPublication(other, 3),
		"none found":     s.checkRecorded(p, 0),
		"other found":    s.checkRecorded(p, 4),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// The first record stands.
	if err := s.checkRecorded(p, 3); err != nil {
		t.Error(err)
	}
}
