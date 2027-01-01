package inbound

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf16"
)

const replacementEscape = "fffd"

// storable changes what Postgres refuses in a jsonb, and JSON allows, to
// U+FFFD: NUL characters, UTF-16 surrogates without their other half, and
// bytes that are not UTF-8. A refusal would lose the event, because the
// sender would send the same bytes again. The rest stays as it is, and so
// does a body that is not JSON.
func storable(body []byte) json.RawMessage {
	if !json.Valid(body) {
		return body
	}
	body = bytes.ToValidUTF8(bytes.Clone(body), []byte("\uFFFD"))
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		// In valid JSON, a backslash starts an escape of 2 bytes, or of 6 when
		// a u follows.
		unit, ok := escapedUnit(body[i:])
		if !ok {
			i++
			continue
		}
		if utf16.IsSurrogate(unit) {
			if low, ok := escapedUnit(body[i+6:]); ok && utf16.DecodeRune(unit, low) != '\uFFFD' {
				i += 11
				continue
			}
		}
		if unit == 0 || utf16.IsSurrogate(unit) {
			copy(body[i+2:], replacementEscape)
		}
		i += 5
	}
	return body
}

// escapedUnit reads the UTF-16 unit of a \uXXXX escape at the start of b.
func escapedUnit(b []byte) (rune, bool) {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return 0, false
	}
	unit, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	return rune(unit), err == nil
}
