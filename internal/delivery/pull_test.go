package delivery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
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

// A record with no number still says that the run was published.
func TestRecordWithoutNumber(t *testing.T) {
	s := Service{JournalDir: t.TempDir()}
	p := publish.Proposal{Repo: "acme/tiny", RunID: "run", Branch: "agency/x", Commit: "c"}
	if err := s.recordPublication(p, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.checkRecorded(p, 0); err == nil {
		t.Error("no error with no pull request found")
	}
}

// A pull request with no usable number is not taken for none.
func TestFindPullWithoutNumber(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, number := range []int{0, -1} {
		h := pullHost{service: Service{JournalDir: t.TempDir()}, local: &repo.Repo{Root: bin}, name: "acme/tiny",
			remote: repo.OnRemote{Pull: &repo.PullRequest{Number: number}}}
		if _, err := h.Find(t.Context(), sdlc.PullPins{Branch: "agency/x"}); err == nil {
			t.Errorf("number %d: no error", number)
		}
	}
}
