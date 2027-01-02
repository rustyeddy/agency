package transport

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The names of the token files in their directory.
const (
	tokenFile         = "token"
	operatorTokenFile = "operator-token"
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9]{26,}$`)

// Tokens are those of the executing API: that of clients and workers, and that
// of the operator, which is good for every request.
type Tokens struct{ Client, Operator string }

// TokenFiles are the paths of the files of Tokens.
type TokenFiles struct{ Client, Operator string }

// LoadTokens returns the tokens kept in dir, which must be private to the user,
// and the paths of their files. Without a file it makes one with a new token. An
// existing file that others could have read or written is refused, and so are
// two equal tokens.
func LoadTokens(dir string) (Tokens, TokenFiles, error) {
	files := TokenFiles{Client: filepath.Join(dir, tokenFile), Operator: filepath.Join(dir, operatorTokenFile)}
	client, err := loadToken(files.Client)
	if err != nil {
		return Tokens{}, files, err
	}
	operator, err := loadToken(files.Operator)
	if err != nil {
		return Tokens{}, files, err
	}
	// Otherwise every client would be the operator.
	if client == operator {
		return Tokens{}, files, fmt.Errorf("token files %s and %s hold the same token: delete one, and a new one is made",
			files.Client, files.Operator)
	}
	return Tokens{Client: client, Operator: operator}, files, nil
}

// ReadOperatorToken returns the operator's token kept in dir. It makes none.
func ReadOperatorToken(dir string) (string, error) {
	path := filepath.Join(dir, operatorTokenFile)
	token, err := readToken(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no operator token at %s: is `agency serve --execute` running? It makes one: %w", path, err)
	}
	if err != nil {
		return "", fmt.Errorf("token file %s: %w: delete it, and `agency serve --execute` makes a new one", path, err)
	}
	return token, nil
}

// loadToken reads the token of path, which it makes if there is no file.
func loadToken(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if err := makeToken(path); err != nil {
			return "", fmt.Errorf("token file %s: %w", path, err)
		}
	}
	token, err := readToken(path)
	if err != nil {
		return "", fmt.Errorf("token file %s: %w: delete it, and a new one is made", path, err)
	}
	return token, nil
}

// makeToken writes a new token to path, unless there is a file by now.
func makeToken(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, werr := f.WriteString(rand.Text() + "\n")
	// The umask may have taken bits of the owner.
	err = errors.Join(f.Chmod(0o600), werr, f.Sync(), f.Close())
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func readToken(path string) (string, error) {
	// Looked at before it is opened: opening a pipe would wait.
	before, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", errors.New("it is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return "", err
	case !os.SameFile(before, fi):
		return "", errors.New("it changed while it was read")
	case !ownFile(fi):
		return "", errors.New("it is not owned by you")
	case fi.Mode().Perm()&0o077 != 0:
		return "", errors.New("its group or others have permissions on it")
	}
	// All of it: the file holds the token and nothing else.
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	token := strings.TrimSuffix(string(data), "\n")
	if !tokenPattern.MatchString(token) {
		return "", errors.New("it does not hold one token of at least 26 letters or digits")
	}
	return token, nil
}
