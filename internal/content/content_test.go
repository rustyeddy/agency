package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// value is a JSON string of n bytes, quotes included.
func value(n int) json.RawMessage {
	return json.RawMessage(`"` + strings.Repeat("a", n-2) + `"`)
}

func store(t *testing.T) (Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "content")
	return New(dir), dir
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func put(t *testing.T, s Store, v json.RawMessage) json.RawMessage {
	t.Helper()
	ref, err := s.Put(v)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func get(t *testing.T, s Store, v json.RawMessage) json.RawMessage {
	t.Helper()
	got, err := s.Get(v)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func digest(v []byte) string {
	sum := sha256.Sum256(v)
	return hex.EncodeToString(sum[:])
}

func TestPutAtTheInlineSize(t *testing.T) {
	s, dir := store(t)
	small := value(InlineBytes)
	if got := put(t, s, small); !bytes.Equal(got, small) || IsReference(got) {
		t.Errorf("stored a value of %d bytes", len(small))
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the directory was created")
	}
	if got := put(t, s, nil); got != nil {
		t.Errorf("empty = %s", got)
	}

	large := value(InlineBytes + 1)
	ref := put(t, s, large)
	want := fmt.Sprintf(`{"$content":{"sha256":"%s","size":%d}}`, digest(large), len(large))
	if string(ref) != want || !IsReference(ref) {
		t.Fatalf("reference = %s, want %s", ref, want)
	}
	if got := get(t, s, ref); !bytes.Equal(got, large) {
		t.Errorf("got %d bytes", len(got))
	}
	put(t, s, large)
	if got := names(t, dir); len(got) != 1 || got[0] != digest(large)+".json" {
		t.Errorf("files = %v", got)
	}
	if info, err := os.Stat(filepath.Join(dir, digest(large)+".json")); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Errorf("mode = %v, %v", info, err)
	}
}

func TestPutAtTheMaximum(t *testing.T) {
	s, dir := store(t)
	v := value(MaxBytes + 1)
	_, err := s.Put(v)
	if !errors.Is(err, ErrTooLarge) || !errors.Is(Check(v), ErrTooLarge) ||
		!strings.Contains(err.Error(), fmt.Sprint(MaxBytes+1)) || !strings.Contains(err.Error(), fmt.Sprint(MaxBytes)) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("something was written")
	}
	v = value(MaxBytes)
	if err := Check(v); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, put(t, s, v)); !bytes.Equal(got, v) {
		t.Errorf("got %d bytes", len(got))
	}
}

func TestValuesThatLookLikeAReference(t *testing.T) {
	sum := strings.Repeat("0", 64)
	for name, v := range map[string]string{
		"valid":       `{"$content":{"sha256":"` + sum + `","size":1}}`,
		"invalid":     `{"$content":"x"}`,
		"null":        `{"$content":null}`,
		"second key":  `{"$content":{"sha256":"` + sum + `","size":1},"a":1}`,
		"doubled key": `{"$content":1,"$content":{"sha256":"` + sum + `","size":1}}`,
		"escaped key": `{"\u0024content":{"sha256":"` + sum + `","size":1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := store(t)
			ref := put(t, s, json.RawMessage(v))
			if string(ref) == v || !IsReference(ref) || len(names(t, dir)) != 1 {
				t.Fatalf("reference = %s", ref)
			}
			if got := get(t, s, ref); string(got) != v {
				t.Errorf("got %s", got)
			}
		})
	}
	for name, v := range map[string]string{
		"deeper":     `{"a":{"$content":1}}`,
		"in a list":  `[{"$content":1}]`,
		"other case": `{"$Content":1}`,
		"a string":   `"$content"`,
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := store(t)
			if got := put(t, s, json.RawMessage(v)); string(got) != v || IsReference(got) || len(names(t, dir)) != 0 {
				t.Errorf("put = %s", got)
			}
			if got := get(t, s, json.RawMessage(v)); string(got) != v {
				t.Errorf("get = %s", got)
			}
		})
	}
}

func TestGetOfABadFile(t *testing.T) {
	v := value(InlineBytes + 1)
	changed := bytes.Clone(v)
	changed[1] = 'b'
	for name, tc := range map[string]struct {
		data []byte // Nil removes the file.
		want error
	}{
		"missing":    {nil, ErrMissing},
		"shortened":  {v[:len(v)-1], ErrDamaged},
		"lengthened": {append(bytes.Clone(v), ' '), ErrDamaged},
		"changed":    {changed, ErrDamaged},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := store(t)
			ref := put(t, s, v)
			path := filepath.Join(dir, digest(v)+".json")
			var err error
			if tc.data == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, tc.data, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ref); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), path) {
				t.Errorf("%v", err)
			}
			// Put repairs it.
			put(t, s, v)
			if got := get(t, s, ref); !bytes.Equal(got, v) || len(names(t, dir)) != 1 {
				t.Errorf("got %d bytes, files %v", len(got), names(t, dir))
			}
		})
	}
}

func TestGetOfAMalformedReference(t *testing.T) {
	sum := strings.Repeat("a", 64)
	ref := func(inner string) string { return `{"$content":` + inner + `}` }
	of := func(digest, size string) string { return ref(`{"sha256":` + digest + `,"size":` + size + `}`) }
	s, _ := store(t)
	for _, v := range []string{
		ref(`null`), ref(`"x"`), ref(`[]`), ref(`{}`),
		ref(`{"sha256":"` + sum + `"}`),
		ref(`{"size":1}`),
		ref(`{"sha256":"` + sum + `","size":1,"a":1}`),
		ref(`{"SHA256":"` + sum + `","size":1}`),
		ref(`{"sha256":"` + sum + `","size":1,"size":1}`),
		`{"$content":{"sha256":"` + sum + `","size":1},"a":1}`,
		`{"$content":1,"$content":{"sha256":"` + sum + `","size":1}}`,
		of(`"../x"`, `1`),
		of(`"../`+sum[3:]+`"`, `1`),
		of(`"`+strings.ToUpper(sum)+`"`, `1`),
		of(`"`+sum[1:]+`"`, `1`),
		of(`null`, `1`),
		of(`"`+sum+`"`, `null`),
		of(`"`+sum+`"`, `-1`),
		of(`"`+sum+`"`, `1.5`),
		of(`"`+sum+`"`, `"1"`),
		of(`"`+sum+`"`, fmt.Sprint(MaxBytes+1)),
	} {
		if _, err := s.Get(json.RawMessage(v)); err == nil || err.Error() != "invalid content reference" {
			t.Errorf("%s: %v", v, err)
		}
		if IsReference(json.RawMessage(v)) {
			t.Errorf("%s is a reference", v)
		}
	}
}

func TestPutOfTheSameValueAtOnce(t *testing.T) {
	s, dir := store(t)
	v := value(1 << 20)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref, err := s.Put(v)
			if err == nil {
				_, err = s.Get(ref)
			}
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("files = %v", got)
	}
}
