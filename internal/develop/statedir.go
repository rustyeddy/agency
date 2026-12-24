package develop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// StatePath names the directory parts below the permanent directory of this
// program's state: agency under $XDG_STATE_HOME, or else under
// $HOME/.local/state. A relative XDG_STATE_HOME is ignored, as the XDG
// specification says. It makes nothing.
func StatePath(parts ...string) (string, error) {
	base, below, err := stateBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(append(append([]string{base}, below...), parts...)...), nil
}

// StateDir makes the directory that StatePath names and returns it, symlinks
// resolved. Every directory from agency down is private: made with mode 0700,
// and refused if it is a symlink, not the operator's, or writable by others.
func StateDir(parts ...string) (string, error) {
	base, below, err := stateBase()
	if err != nil {
		return "", err
	}
	dir, err := privateDir(base, append(below, parts...)...)
	if err != nil {
		return "", fmt.Errorf("state directory: %w", err)
	}
	return dir, nil
}

// stateBase is the trusted directory, and the private parts below it.
func stateBase() (string, []string, error) {
	if x := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(x) {
		return x, []string{"agency"}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", nil, errors.New("state directory: neither XDG_STATE_HOME nor HOME is an absolute path")
	}
	return filepath.Join(home, ".local", "state"), []string{"agency"}, nil
}
