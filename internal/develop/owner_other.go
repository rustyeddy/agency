//go:build !unix

package develop

import (
	"errors"
	"io/fs"
)

// fileID is unknown here; no container is run anyway.
func fileID(fs.FileInfo) (dev, ino uint64) { return 0, 0 }

// checkOwner fails: ownership cannot be checked here, so no container is run.
func checkOwner(fs.FileInfo) error {
	return errors.New("directory ownership cannot be checked on this system")
}
