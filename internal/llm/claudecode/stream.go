package claudecode

import (
	"encoding/json"
	"errors"
)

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
