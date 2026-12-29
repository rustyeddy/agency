package repo

import (
	"context"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tree is every file under dir with its content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files[path] = mustRead(t, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestPushFastForward(t *testing.T) {
	ctx := context.Background()
	r, commit := lineRepo(t)
	base := commit("base")
	write(t, filepath.Join(r.Root, "file"), "one\n")
	old := commit("old")
	write(t, filepath.Join(r.Root, "file"), "two\n")
	next := commit("next")
	bare := filepath.Join(t.TempDir(), "bare.git")
	git(t, r.Root, "init", "-q", "--bare", bare)
	git(t, r.Root, "push", "-q", bare, old+":refs/heads/agency/x", base+":refs/heads/agency/moved")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ref := func(name string) string {
		t.Helper()
		return git(t, r.Root, "--git-dir="+bare, "rev-parse", "refs/heads/"+name)
	}

	// The remote is not at old, though the update would be a fast-forward.
	if err := r.PushFastForward(ctx, bare, old, next, "agency/moved"); err == nil || ref("agency/moved") != base {
		t.Errorf("a moved branch: %v", err)
	}
	// Not a descendant of old.
	if err := r.PushFastForward(ctx, bare, next, old, "agency/x"); err == nil || ref("agency/x") != old {
		t.Errorf("backwards: %v", err)
	}
	// It does not create a branch.
	if err := r.PushFastForward(ctx, bare, old, next, "agency/new"); err == nil {
		t.Error("a branch was made")
	}
	if err := r.PushFastForward(ctx, bare, old, next, "agency/x"); err != nil || ref("agency/x") != next {
		t.Errorf("%v", err)
	}
}

func TestPush(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	r, commit := lineRepo(t)
	base := commit("base")
	bare := filepath.Join(t.TempDir(), "bare.git")
	git(t, r.Root, "init", "-q", "--bare", bare)
	git(t, r.Root, "push", "-q", bare, base+":refs/heads/main", base+":refs/heads/agency/old")
	write(t, filepath.Join(r.Root, "file"), "one\n")
	head := commit("head")

	// A gh that records that it was asked for a login.
	bin, marks := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho \"$*\" >> "+marks+"/gh\nprintf 'username=u\\npassword=p\\n'\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Settings of the checkout that would change or observe a push from it.
	write(t, filepath.Join(r.Root, ".git", "hooks", "pre-push"), "#!/bin/sh\necho ran > "+marks+"/hook\nexit 1\n")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.git")
	git(t, r.Root, "init", "-q", "--bare", elsewhere)
	git(t, r.Root, "config", "url."+elsewhere+".insteadOf", bare)
	git(t, r.Root, "config", "url."+elsewhere+"-push.pushInsteadOf", bare)
	git(t, r.Root, "config", "remote.origin.pushurl", elsewhere)
	git(t, r.Root, "config", "credential.helper", "!echo ran > "+marks+"/helper; true")

	t.Setenv("TMPDIR", tmp)
	clean := func() {
		t.Helper()
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Errorf("temporary files are left: %v %v", left, err)
		}
	}
	before := tree(t, r.Root)
	ref := func(name string) string {
		t.Helper()
		return git(t, r.Root, "--git-dir="+bare, "rev-parse", "refs/heads/"+name)
	}

	if err := r.Push(ctx, bare, head, "agency/new"); err != nil {
		t.Fatal(err)
	}
	clean()
	if got := ref("agency/new"); got != head {
		t.Errorf("agency/new is at %s, not %s", got, head)
	}
	// A branch already at the commit is not made by this push, which fails.
	if err := r.Push(ctx, bare, head, "agency/new"); err == nil || !strings.Contains(err.Error(), "may already exist") {
		t.Errorf("a branch at the commit: %v", err)
	}
	clean()
	// An existing branch, here at an ancestor, does not move.
	if err := r.Push(ctx, bare, head, "agency/old"); err == nil || !strings.Contains(err.Error(), "the push failed: \"") {
		t.Errorf("an existing branch: %v", err)
	}
	clean()
	if got := ref("agency/old"); got != base {
		t.Errorf("agency/old moved to %s", got)
	}

	// Over HTTP, the login is asked of gh and of nothing else.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="t"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	if err := r.Push(ctx, server.URL+"/a/b.git", head, "agency/http"); err == nil || len(err.Error()) > 4100 {
		t.Errorf("refused login: %v", err)
	}
	clean()
	if got := mustRead(t, filepath.Join(marks, "gh")); !strings.Contains(got, "auth git-credential get") {
		t.Errorf("gh was asked: %q", got)
	}

	for name, c := range map[string]struct{ url, sha, branch, want string }{
		"outside agency/": {bare, head, "feature", "under agency/"},
		"bad branch":      {bare, head, "agency/a..b", "under agency/"},
		"short SHA":       {bare, head[:12], "agency/x", "40-hex"},
		"a ref as SHA":    {bare, "HEAD", "agency/x", "40-hex"},
		"password":        {"https://u:secret@example.com/a/b.git", head, "agency/x", "user or password"},
		"user":            {"https://u@example.com/a/b.git", head, "agency/x", "user or password"},
	} {
		err := r.Push(ctx, c.url, c.sha, c.branch)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	clean()

	for _, mark := range []string{"hook", "helper"} {
		if _, err := os.Stat(filepath.Join(marks, mark)); !os.IsNotExist(err) {
			t.Errorf("the checkout's %s ran: %v", mark, err)
		}
	}
	if !maps.Equal(before, tree(t, r.Root)) {
		t.Error("the checkout changed")
	}
	if got := git(t, r.Root, "--git-dir="+elsewhere, "for-each-ref"); got != "" {
		t.Errorf("pushed elsewhere: %s", got)
	}
}
