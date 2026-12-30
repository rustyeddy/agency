package develop

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// git status would refresh the index for a file whose time alone differs, which
// holds must not let it do.
func TestHoldsDoesNotWriteTheIndex(t *testing.T) {
	dir, _ := newCheckout(t)
	file := filepath.Join(dir, "doc.txt")
	write(t, file, "staged\n", 0o644)
	gitT(t, dir, "add", "doc.txt")
	staged := gitT(t, dir, "write-tree")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before := read(t, index)

	tr := &tree{wt: Worktree{Path: dir}}
	same, err := tr.holds(context.Background(), staged)
	if err != nil || !same {
		t.Fatalf("holds = %t, %v", same, err)
	}
	if read(t, index) != before {
		t.Error("the index was written")
	}
}
