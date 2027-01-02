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

// tokenFile is the name of the token file in its directory.
const tokenFile = "token"

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9]{26,}$`)

// LoadToken returns the token kept in dir, which must be private to the user,
// and the path of its file. Without a file it makes one with a new token. An
// existing file that others could have read or written is refused.
func LoadToken(dir string) (token, path string, err error) {
	path = filepath.Join(dir, tokenFile)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if err := makeToken(path); err != nil {
			return "", path, fmt.Errorf("token file %s: %w", path, err)
		}
	}
	token, err = readToken(path)
	if err != nil {
		return "", path, fmt.Errorf("token file %s: %w: delete it, and a new one is made", path, err)
	}
	return token, path, nil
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
