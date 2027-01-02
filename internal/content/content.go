// Package content stores large JSON values once, in files named by their digest,
// and puts a reference in their place.
package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	MaxBytes    = 10 << 20 // Of one value, as JSON.
	InlineBytes = 4 << 10  // A larger value is stored.
)

var (
	ErrTooLarge = errors.New("content is too large")
	ErrMissing  = errors.New("content is missing")
	ErrDamaged  = errors.New("content is damaged")
)

var errInvalidReference = errors.New("invalid content reference")

// referenceKey is the one key of a reference.
const referenceKey = "$content"

// Store keeps the values in one directory, which several processes may share.
type Store struct{ dir string }

// New is the store in dir. It creates nothing.
func New(dir string) Store { return Store{dir: dir} }

// Check refuses a value above MaxBytes with ErrTooLarge.
func Check(v json.RawMessage) error {
	if len(v) > MaxBytes {
		return fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(v), MaxBytes)
	}
	return nil
}

// IsReference reports whether Get would read a file.
func IsReference(v json.RawMessage) bool {
	_, ok, err := parse(v)
	return ok && err == nil
}

// Put returns a value of at most InlineBytes bytes as it is, and otherwise
// stores it and returns its reference. A value that could be taken for a
// reference is stored whatever its size.
func (s Store) Put(v json.RawMessage) (json.RawMessage, error) {
	if err := Check(v); err != nil {
		return nil, err
	}
	if len(v) <= InlineBytes && !looksLikeReference(v) {
		return v, nil
	}
	sum := sha256.Sum256(v)
	digest := hex.EncodeToString(sum[:])
	if err := s.write(s.path(digest), v); err != nil {
		return nil, fmt.Errorf("store content: %w", err)
	}
	return json.RawMessage(fmt.Sprintf(`{%q:{"sha256":%q,"size":%d}}`, referenceKey, digest, len(v))), nil
}

// Get returns the value a reference stands for, and any other value as it is.
func (s Store) Get(v json.RawMessage) (json.RawMessage, error) {
	ref, ok, err := parse(v)
	switch {
	case !ok:
		return v, nil
	case err != nil:
		return nil, err
	}
	path := s.path(ref.digest)
	data, err := read(path, ref.size)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrMissing, path)
	}
	if err != nil {
		return nil, fmt.Errorf("read content: %w", err)
	}
	if sum := sha256.Sum256(data); len(data) != ref.size || hex.EncodeToString(sum[:]) != ref.digest {
		return nil, fmt.Errorf("%w: %s", ErrDamaged, path)
	}
	return data, nil
}

func (s Store) path(digest string) string { return filepath.Join(s.dir, digest+".json") }

// read reads at most one byte more than size, which tells a longer file.
func read(path string, size int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(size)+1))
}

// write puts data at path, unless it is there already. The file is renamed into
// place, so that it is never seen half written.
func (s Store) write(path string, data []byte) error {
	if old, err := read(path, len(data)); err == nil && bytes.Equal(old, data) {
		// Whoever wrote it may not have synced the directory yet.
		return syncDir(s.dir)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	t, err := os.CreateTemp(s.dir, "new-*")
	if err != nil {
		return err
	}
	defer os.Remove(t.Name()) // Fails once renamed.
	_, werr := t.Write(data)
	serr := t.Sync()
	cerr := t.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return err
	}
	if err := os.Rename(t.Name(), path); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

type reference struct {
	digest string
	size   int
}

// looksLikeReference reports whether v is an object with the key of a reference.
// It decodes into a map, as a struct would also match other spellings of it.
func looksLikeReference(v json.RawMessage) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(v, &m) != nil {
		return false
	}
	_, ok := m[referenceKey]
	return ok
}

// parse reports whether v looks like a reference and, if it does, whether it is
// exactly one.
func parse(v json.RawMessage) (reference, bool, error) {
	var none reference
	if !looksLikeReference(v) {
		return none, false, nil
	}
	outer, ok := members(v)
	if !ok || len(outer) != 1 {
		return none, true, errInvalidReference
	}
	inner, ok := members(outer[referenceKey])
	if !ok || len(inner) != 2 {
		return none, true, errInvalidReference
	}
	var digest *string
	var size *int
	if json.Unmarshal(inner["sha256"], &digest) != nil || json.Unmarshal(inner["size"], &size) != nil ||
		digest == nil || size == nil || !validDigest(*digest) || *size < 0 || *size > MaxBytes {
		return none, true, errInvalidReference
	}
	return reference{*digest, *size}, true, nil
}

// members are the members of a JSON object. It fails for any other value, and
// for an object with a key given twice.
func members(v json.RawMessage) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(v))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	m := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		key, isKey := t.(string)
		if err != nil || !isKey {
			return nil, false
		}
		var value json.RawMessage
		if _, twice := m[key]; twice || d.Decode(&value) != nil {
			return nil, false
		}
		m[key] = value
	}
	return m, true
}

func validDigest(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
