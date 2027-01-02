//go:build unix

package transport

import (
	"io/fs"
	"os"
	"syscall"
)

// userID is the user's; a test can be another, as it cannot give a file away.
var userID = os.Geteuid

// ownFile reports whether the file belongs to the user.
func ownFile(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == userID()
}
