//go:build !unix

package develop

import (
	"errors"
	"io/fs"
)

// checkOwner fails: ownership cannot be checked here, so no container is run.
func checkOwner(fs.FileInfo) error {
	return errors.New("directory ownership cannot be checked on this system")
}
