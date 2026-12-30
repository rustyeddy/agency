package develop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrTargetBusy says that a run or a revision of the issue is active.
var ErrTargetBusy = errors.New("another run, revision or publish is active")

// targetLockName is the file of the lock of an issue of a repository.
func targetLockName(repoName string, issue int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", strings.ToLower(repoName), issue))
	return hex.EncodeToString(sum[:16]) + ".lock"
}
