package inbound

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	replacementEscape = "fffd"
	// maxNumberLength is how long a number of a payload can be when it is
	// written out in full, as Postgres does.
	maxNumberLength = 1000
)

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

// numbersFit reports whether Postgres can hold the numbers of data, which is
// valid JSON. It writes each one out in full, so a few bytes such as 1e-16000
// take 16,000, and it refuses more digits after the point than 16,383. All
// exponents together can add as much as a payload can hold.
func numbersFit(data json.RawMessage) bool {
	added := 0
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c == '"':
			for i++; data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
		case c == '-' || '0' <= c && c <= '9':
			start := i
			for i+1 < len(data) && strings.IndexByte("+-.eE0123456789", data[i+1]) >= 0 {
				i++
			}
			literal := string(data[start : i+1])
			exponent := 0
			if e := strings.IndexAny(literal, "eE"); e >= 0 {
				var err error
				if exponent, err = strconv.Atoi(literal[e+1:]); err != nil {
					return false
				}
			}
			// Before the sign goes, because the lowest int has no positive.
			if exponent < -maxNumberLength || exponent > maxNumberLength {
				return false
			}
			exponent = max(exponent, -exponent)
			added += exponent
			if len(literal)+exponent > maxNumberLength || added > maxBodyBytes {
				return false
			}
		}
	}
	return true
}
