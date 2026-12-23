package claudecode

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// checkObject fails unless line is exactly one JSON object with no object in it,
// at any depth, holding a key twice. Keys are compared ignoring case, as
// decoding into a struct matches them. The errors quote nothing of the line.
func checkObject(line []byte) error {
	if !json.Valid(line) || bytes.TrimLeft(line, " \t\r\n")[0] != '{' {
		return errors.New("a line is not one JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber() // A huge number is not for this check to refuse.
	return checkValue(dec)
}

// checkValue reads the next value of dec, which holds valid JSON.
func checkValue(dec *json.Decoder) error {
	t, err := dec.Token()
	if err != nil {
		return errors.New("a line could not be read")
	}
	d, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for dec.More() {
		if d == '{' {
			t, err := dec.Token()
			key, ok := t.(string)
			if err != nil || !ok {
				return errors.New("a line could not be read")
			}
			if key = foldKey(key); seen[key] {
				return errors.New("a line holds an object with a key twice")
			}
			seen[key] = true
		}
		if err := checkValue(dec); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // The closing delimiter.
		return errors.New("a line could not be read")
	}
	return nil
}

// foldKey maps every rune to the least of those equal to it ignoring case.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, key)
}

// checkResult is the Strict check of one event that parse read as a result:
// subtype and is_error, and a success must have a string result. Keys must be
// spelled exactly, which a map decides and struct decoding does not.
func checkResult(line []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return errors.New("malformed result event")
	}
	var typ, subtype, result *string
	var isError *bool
	var errs []string
	for _, f := range []struct {
		name string
		to   any
	}{{"type", &typ}, {"subtype", &subtype}, {"is_error", &isError}, {"result", &result}, {"errors", &errs}} {
		if raw, ok := m[f.name]; ok && json.Unmarshal(raw, f.to) != nil {
			return errors.New("malformed result event: bad " + f.name)
		}
	}
	switch {
	case typ == nil || *typ != "result":
		return errors.New("malformed result event: no type")
	case subtype == nil || *subtype == "":
		return errors.New("the result event has no subtype")
	case isError == nil:
		return errors.New("the result event has no is_error")
	case *subtype == "success" && !*isError && result == nil:
		return errors.New("the successful result event has no result string")
	}
	return nil
}
