//go:build unix

package transport

import (
	"io/fs"
	"os"
	"syscall"
)

// ownFile reports whether the file belongs to the user.
func ownFile(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
