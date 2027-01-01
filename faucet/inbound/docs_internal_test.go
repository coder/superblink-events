package inbound

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The docs state numbers that come from the constants of this package. A
// change to a constant fails here until the docs say the new number.
func TestDocsStateTheNumbersThatTheConstantsGive(t *testing.T) {
	t.Parallel()
	minutes, kib := int(timestampTolerance/time.Minute), maxBodyBytes>>10
	for _, p := range []struct {
		file, format string
		args         []any
	}{
		{"webhook-sources.md", "`webhook-timestamp` is more than %d minutes from the server's clock", []any{minutes}},
		{"webhook-sources.md", "The payload is over %d KiB", []any{kib}},
		{"webhook-sources.md", "a number that takes more than %d,%03d digits to write out", []any{maxNumberLength / 1000, maxNumberLength % 1000}},
		{"security.md", "It refuses a time more than %d minutes from its own", []any{minutes}},
		{"security.md", "and its body is at most %d KiB", []any{kib}},
	} {
		doc, err := os.ReadFile("../../docs/" + p.file)
		require.NoError(t, err)
		require.Contains(t, string(doc), fmt.Sprintf(p.format, p.args...), p.file)
	}
}
