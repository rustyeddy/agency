//go:build !unix

package transport

import "io/fs"

// ownFile cannot tell here, so no token file is used.
func ownFile(fs.FileInfo) bool { return false }
