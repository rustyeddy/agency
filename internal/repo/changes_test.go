package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChangesAndMessage(t *testing.T) {
	ctx := context.Background()
	r, commit := lineRepo(t)
	in := func(name string) string { return filepath.Join(r.Root, name) }
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t, in(".gitattributes"), "*.dat binary\n")
	write(t, in("multi"), "1\n2\n3\n4\n5\n")
	write(t, in("gone"), "x\n")
	do(os.Symlink("multi", in("typed")))
	base := commit("base")

	write(t, in("added"), "a\nb\n")
	write(t, in("multi"), "1\nTWO\n3\n4\n5\nSIX\n")
	do(os.Remove(in("gone")))
	do(os.Remove(in("typed")))
	write(t, in("typed"), "now a file\n")
	do(os.Symlink("multi", in("link")))
	do(os.Mkdir(in("sub"), 0o755))
	git(t, r.Root, "update-index", "--add", "--cacheinfo", "160000,"+base+",sub")
	write(t, in("big"), strings.Repeat("x", maxChangeBytes+1))
	write(t, in("marked.dat"), "plain\n")
	write(t, in("nul"), "a\x00b\n")
	write(t, in("odd"), "++ x\n@@ -1 +1 @@\ndiff --git a b\n-- y\n")
	write(t, in("noeol"), "one\ntwo")
	write(t, in("new\nline"), "n\n")
	write(t, in(":(top)x"), "p\n")
	head := commit("subject\n\nbody line")

	got, err := r.Changes(ctx, base, head)
	do(err)
	file := func(status string, size int64, lines ...Line) Change {
		return Change{Status: status, Mode: "100755", Size: size, Lines: lines}
	}
	want := map[string]Change{
		"added":      file("A", 4, Line{1, "a"}, Line{2, "b"}),
		"multi":      file("M", 16, Line{2, "TWO"}, Line{6, "SIX"}),
		"gone":       {Status: "D", Mode: "000000"},
		"typed":      file("T", 11, Line{1, "now a file"}),
		"link":       {Status: "A", Mode: "120000"},
		"sub":        {Status: "A", Mode: "160000"},
		"big":        file("A", maxChangeBytes+1),
		"marked.dat": file("A", 6, Line{1, "plain"}),
		"nul":        {Status: "A", Mode: "100755", Size: 4, Binary: true, Lines: []Line{{1, "a\x00b"}}},
		"odd":        file("A", 37, Line{1, "++ x"}, Line{2, "@@ -1 +1 @@"}, Line{3, "diff --git a b"}, Line{4, "-- y"}),
		"noeol":      file("A", 7, Line{1, "one"}, Line{2, "two"}),
		"new\nline":  file("A", 2, Line{1, "n"}),
		":(top)x":    file("A", 2, Line{1, "p"}),
	}
	if len(got) != len(want) {
		t.Errorf("%d changes, want %d", len(got), len(want))
	}
	for _, c := range got {
		w := want[c.Path]
		w.Path = c.Path
		if !reflect.DeepEqual(c, w) {
			t.Errorf("%q: %+v, want %+v", c.Path, c, w)
		}
	}

	message, err := r.Message(ctx, head)
	if err != nil || message != "subject\n\nbody line\n" {
		t.Errorf("message %q, %v", message, err)
	}

	for i := range maxChangedPaths {
		write(t, in(fmt.Sprintf("many/%d", i)), "x\n")
	}
	most := commit("200")
	if got, err := r.Changes(ctx, head, most); err != nil || len(got) != maxChangedPaths {
		t.Errorf("200 paths: %d %v", len(got), err)
	}
	if _, err := r.Changes(ctx, base, most); err == nil || !strings.Contains(err.Error(), "more than 200") {
		t.Errorf("over 200 paths: %v", err)
	}

	for _, bad := range []string{"", "HEAD", base[:12], "--all"} {
		_, perr := r.Changes(ctx, bad, head)
		_, cerr := r.Changes(ctx, base, bad)
		_, merr := r.Message(ctx, bad)
		for _, err := range []error{perr, cerr, merr} {
			if err == nil || !strings.Contains(err.Error(), "full 40-hex") {
				t.Errorf("SHA %q: %v", bad, err)
			}
		}
	}
	absent := strings.Repeat("a", 40)
	if _, err := r.Changes(ctx, base, absent); err == nil {
		t.Error("read a commit that is not there")
	}
	if _, err := r.Message(ctx, absent); err == nil {
		t.Error("read a message that is not there")
	}
}

func TestAddedLinesRefusesAnUnfitPatch(t *testing.T) {
	for _, patch := range []string{
		"@@ -0,0 +1,2 @@\n+a\n",
		"@@ -0,0 +1 @@\n+a\n+b\n",
		"@@ -1 +0,0 @@\n+a\n",
		"@@ bad @@\n",
	} {
		if _, err := addedLines(patch); err == nil {
			t.Errorf("%q was read", patch)
		}
	}
}
