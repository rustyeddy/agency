//go:build unix

package transport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenMadeAndKept(t *testing.T) {
	dir := t.TempDir()
	token, path, err := LoadToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode().Perm() != 0o600 || path != filepath.Join(dir, "token") {
		t.Fatal(path, fi, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != token+"\n" || len(token) < 26 {
		t.Fatalf("%q, %v", data, err)
	}
	if again, _, err := LoadToken(dir); err != nil || again != token {
		t.Errorf("%q, %v", again, err)
	}
}

func TestTokenLongKeptWhole(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("a", 5<<10)
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(long+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, _, err := LoadToken(dir); err != nil || token != long {
		t.Errorf("%d letters, %v", len(token), err)
	}
}

// A test cannot give a file away, so the user is another one.
func TestTokenOfAnotherUser(t *testing.T) {
	dir := t.TempDir()
	_, path, err := LoadToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := userID
	userID = func() int { return old() + 1 }
	t.Cleanup(func() { userID = old })
	token, _, err := LoadToken(dir)
	if err == nil || token != "" {
		t.Fatalf("%q, %v", token, err)
	}
	for _, want := range []string{path, "not owned by you", "delete it"} {
		if !strings.Contains(err.Error(), want) {
			t.Error(err)
		}
	}
}

func TestTokenRefused(t *testing.T) {
	good := strings.Repeat("a1", 13)
	file := func(text string, mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, prepare := range map[string]func(*testing.T, string){
		"empty":                    file("", 0o600),
		"short":                    file(good[:25]+"\n", 0o600),
		"two tokens":               file(good+"\n"+good+"\n", 0o600),
		"other letters":            file(good+"-\n", 0o600),
		"second token after 4 KiB": file(strings.Repeat("a", 4<<10)+"\n"+good+"\n", 0o600),
		"bad letter after 4 KiB":   file(strings.Repeat("a", 4<<10)+"-\n", 0o600),
		"group reads":              file(good+"\n", 0o640),
		"others read":              file(good+"\n", 0o604),
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target")
			file(good+"\n", 0o600)(t, target)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"dangling symlink": func(t *testing.T, path string) {
			if err := os.Symlink(filepath.Join(t.TempDir(), "none"), path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "token")
			prepare(t, path)
			token, _, err := LoadToken(dir)
			if err == nil || token != "" {
				t.Fatalf("%q, %v", token, err)
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete it") {
				t.Error(err)
			}
		})
	}
}
