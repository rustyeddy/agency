package develop

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxLinks bounds the symlinks followed in resolving one path.
const maxLinks = 255

// resolvePath resolves the symlinks in as much of the absolute path as exists
// and appends the rest, so that a path can be compared before it is made. A
// symlink whose target is missing is followed. Any failure other than
// non-existence is an error, as is ".." after a part that does not exist.
func resolvePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%q is not an absolute path", path)
	}
	sep := string(filepath.Separator)
	volume := filepath.VolumeName(path)
	dir, rest := volume+sep, strings.Split(path[len(volume):], sep)
	links, missing := 0, false
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if missing {
				return "", fmt.Errorf("%s: cannot resolve \"..\" after a part that does not exist", path)
			}
			dir = filepath.Dir(dir) // dir holds no symlink, so this is its parent.
			continue
		}
		next := filepath.Join(dir, part)
		if !missing {
			fi, err := os.Lstat(next)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				missing = true
			case err != nil:
				return "", err
			case fi.Mode()&fs.ModeSymlink != 0:
				if links++; links > maxLinks {
					return "", fmt.Errorf("%s: too many symlinks", path)
				}
				target, err := os.Readlink(next)
				if err != nil {
					return "", err
				}
				if filepath.IsAbs(target) {
					volume = filepath.VolumeName(target)
					dir, target = volume+sep, target[len(volume):]
				}
				rest = append(strings.Split(target, sep), rest...)
				continue
			}
		}
		dir = next
	}
	return dir, nil
}

// privateDir returns the directory parts below base, making what is missing with
// mode 0700. base may be reached through symlinks, which are resolved; no part
// may be one, and each must be a directory owned by the operator that no one
// else can write to. Nothing is made below a part that is refused.
//
// base itself and the directories above it are not checked: it is meant to be
// os.UserCacheDir, which is trusted to be one that no other user can change.
// Whoever can rename entries there can replace what is returned.
func privateDir(base string, parts ...string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := resolvePath(base)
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
