package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
)

// Update is what would be published of an approved revision: new commits on the
// branch of an existing pull request.
type Update struct {
	Repo     string
	RunID    string
	Revision int    // Which revision of the run.
	Request  string // The digest the revision was approved with.
	Pull     int
	URL      string
	Branch   string
	Old      string // What the branch must be at.
	New      string
	Commits  []Commit // From Old to New, oldest first.
	Files    []File
}

// Digest is the lowercase hex SHA-256 of a version tag and every field of u,
// encoded as that of a Proposal is.
func (u Update) Digest() string {
	fields := []string{"agency/publish/update/v1", u.Repo, u.RunID, strconv.Itoa(u.Revision), u.Request,
		strconv.Itoa(u.Pull), u.URL, u.Branch, u.Old, u.New, strconv.Itoa(len(u.Commits))}
	for _, c := range u.Commits {
		fields = append(fields, c.SHA, c.Subject)
	}
	fields = append(fields, strconv.Itoa(len(u.Files)))
	for _, f := range u.Files {
		fields = append(fields, f.Status, f.Path)
	}
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}
