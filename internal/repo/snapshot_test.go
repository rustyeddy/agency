package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotHoldsOnlyThePinnedCommit(t *testing.T) {
	f := newFixture(t, fixtureOpts{lang: "go"})
	s, err := Prepare(context.Background(), Options{Path: f.Dir, Issue: 7})
	if err != nil {
		t.Fatal(err)
	}
	s.Head = f.Head // As if a pull request had been resolved.
	// The checkout is on main, dirty, with an untracked file.
	write(t, filepath.Join(f.Dir, "main.go"), "package main // DIRTY\n")
	write(t, filepath.Join(f.Dir, "untracked.txt"), "UNTRACKED\n")
	dir, cleanup, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || !strings.Contains(string(got), "// changed") || strings.Contains(string(got), "DIRTY") {
		t.Fatalf("main.go = %q, %v: want the pinned head's content", got, err)
	}
	for _, absent := range []string{"untracked.txt", ".git", "escape"} { // escape is a symlink.
		if _, err := os.Lstat(filepath.Join(dir, absent)); err == nil {
			t.Errorf("%s is in the snapshot", absent)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Errorf("tracked file missing: %v", err)
	}
	// Without a resolved head the base commit is used.
	s.Head = ""
	d2, c2, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d2, "main.go")); strings.Contains(string(b), "// changed") {
		t.Errorf("base snapshot has the head's change")
	}
	c2()
	cleanup()
	if _, err := os.Stat(dir); err == nil {
		t.Error("cleanup left the snapshot")
	}
	s.Head, s.Base = "", ""
	if _, _, err := s.Snapshot(context.Background()); err == nil {
		t.Error("no commit must fail")
	}
}
