package develop

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// privateDir returns the directory parts below base, making what is missing with
// mode 0700. base may be reached through symlinks, which are resolved; no part
// may be one, and each must be a directory owned by the operator that no one
// else can write to. Nothing is made below a part that is refused.
func privateDir(base string, parts ...string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	for _, part := range parts {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		fi, err := os.Lstat(dir)
		switch {
		case err != nil:
			return "", err
		case fi.Mode()&fs.ModeSymlink != 0:
			return "", fmt.Errorf("%s is a symlink", dir)
		case !fi.IsDir():
			return "", fmt.Errorf("%s is not a directory", dir)
		}
		if err := checkOwner(fi); err != nil {
			return "", fmt.Errorf("%s: %w", dir, err)
		}
	}
	return dir, nil
}
