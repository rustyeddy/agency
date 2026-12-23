// Package strictjson checks JSON that must not be read two ways: exactly one
// object, with no key given twice.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// CheckObject fails unless data is exactly one JSON object with no object in it,
// at any depth, holding a key twice. Keys are compared ignoring case, as
// decoding into a struct matches them. The errors quote nothing of the data.
func CheckObject(data []byte) error {
	if !json.Valid(data) || bytes.TrimLeft(data, " \t\r\n")[0] != '{' {
		return errors.New("not one JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // A huge number is not for this check to refuse.
	return checkValue(dec)
}

// checkValue reads the next value of dec, which holds valid JSON.
func checkValue(dec *json.Decoder) error {
	t, err := dec.Token()
	if err != nil {
		return errors.New("the JSON could not be read")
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
				return errors.New("the JSON could not be read")
			}
			if key = foldKey(key); seen[key] {
				return errors.New("an object holds a key twice")
			}
			seen[key] = true
		}
		if err := checkValue(dec); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // The closing delimiter.
		return errors.New("the JSON could not be read")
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
