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
	tokens, files, err := LoadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	if files != (TokenFiles{Client: filepath.Join(dir, "token"), Operator: filepath.Join(dir, "operator-token")}) {
		t.Fatal(files)
	}
	for path, token := range map[string]string{files.Client: tokens.Client, files.Operator: tokens.Operator} {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatal(path, fi, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != token+"\n" || len(token) < 26 {
			t.Fatalf("%q, %v", data, err)
		}
	}
	if tokens.Client == tokens.Operator {
		t.Error("the tokens are equal")
	}
	if again, _, err := LoadTokens(dir); err != nil || again != tokens {
		t.Errorf("%v, %v", again, err)
	}
}

func TestOperatorTokenRead(t *testing.T) {
	dir := t.TempDir()
	tokens, _, err := LoadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReadOperatorToken(dir); err != nil || got != tokens.Operator {
		t.Errorf("%q, %v", got, err)
	}
}

func TestTokensEqual(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"token", "operator-token"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("a", 26)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tokens, _, err := LoadTokens(dir)
	if err == nil || !strings.Contains(err.Error(), "the same token") || tokens != (Tokens{}) {
		t.Errorf("%v, %v", tokens, err)
	}
}

func TestOperatorTokenRefusedAndNotMade(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "operator-token")
	if token, err := ReadOperatorToken(dir); err == nil || token != "" || !strings.Contains(err.Error(), path) {
		t.Errorf("%q, %v", token, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("a token was made", err)
	}
	if err := os.WriteFile(path, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"read": func() error { _, err := ReadOperatorToken(dir); return err },
		"load": func() error { _, _, err := LoadTokens(dir); return err },
	} {
		if err := read(); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete it") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTokenLongKeptWhole(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("a", 5<<10)
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(long+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tokens, _, err := LoadTokens(dir); err != nil || tokens.Client != long {
		t.Errorf("%d letters, %v", len(tokens.Client), err)
	}
}

// A test cannot give a file away, so the user is another one.
func TestTokenOfAnotherUser(t *testing.T) {
	dir := t.TempDir()
	_, files, err := LoadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := files.Client
	old := userID
	userID = func() int { return old() + 1 }
	t.Cleanup(func() { userID = old })
	tokens, _, err := LoadTokens(dir)
	if err == nil || tokens != (Tokens{}) {
		t.Fatalf("%v, %v", tokens, err)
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
			tokens, _, err := LoadTokens(dir)
			if err == nil || tokens != (Tokens{}) {
				t.Fatalf("%v, %v", tokens, err)
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete it") {
				t.Error(err)
			}
		})
	}
}
