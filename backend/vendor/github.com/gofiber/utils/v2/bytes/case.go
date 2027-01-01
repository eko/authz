package bytes

import (
	"github.com/gofiber/utils/v2/internal/caseconv"
)

// ToLower converts an ASCII byte slice to lower-case without modifying the input.
// If b has no upper-case letter it is returned itself, not a copy, so a write to
// the result then writes to b.
func ToLower(b []byte) []byte {
	return caseconv.ToLowerBytes(b)
}

// ToUpper converts an ASCII byte slice to upper-case without modifying the input.
// If b has no lower-case letter it is returned itself, not a copy, so a write to
// the result then writes to b.
func ToUpper(b []byte) []byte {
	return caseconv.ToUpperBytes(b)
}

// Sub-word inputs convert in place here, not in caseconv: at these lengths the call
// costs more than the table lookups. Delegating them measured +65%/+60% (benchstat
// n=15, interleaved, Go 1.26, linux/amd64; the http-get cases reproduce it).

// UnsafeToLower converts an ASCII byte slice to lower-case in-place.
// The passed slice content is modified and the same slice is returned.
func UnsafeToLower(b []byte) []byte {
	if len(b) < caseconv.WordLen {
		table := caseconv.ToLowerTable
		for i := range b {
			b[i] = table[b[i]]
		}
		return b
	}
	caseconv.ToLowerInPlace(b)
	return b
}

// UnsafeToUpper converts an ASCII byte slice to upper-case in-place.
// The passed slice content is modified and the same slice is returned.
func UnsafeToUpper(b []byte) []byte {
	if len(b) < caseconv.WordLen {
		table := caseconv.ToUpperTable
		for i := range b {
			b[i] = table[b[i]]
		}
		return b
	}
	caseconv.ToUpperInPlace(b)
	return b
}
