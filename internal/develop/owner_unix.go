//go:build unix

package develop

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// fileID is the device and inode of the file fi describes.
func fileID(fi fs.FileInfo) (dev, ino uint64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}

// checkOwner fails unless fi belongs to the operator and nobody else may write
// to it.
func checkOwner(fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return errors.New("it is not owned by you")
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return errors.New("its group or others can write to it")
	}
	return nil
}
