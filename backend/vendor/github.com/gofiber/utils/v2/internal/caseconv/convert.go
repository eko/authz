package caseconv

import (
	"encoding/binary"

	"github.com/gofiber/utils/v2/internal/unsafeconv"
	"github.com/gofiber/utils/v2/swar"
)

// The four converters below are one body, written out for a string and for a byte slice and for
// each direction; a change to one is a change to all four, and the tests compare each of them
// with a byte loop at every length and position. As a single generic function the body took a
// dictionary ahead of its argument, which costs a call of it a load and, where the argument is
// returned as it came, a move of each of its words: 0.26 ns of the 1.8 ns that an empty byte
// slice took, and 0.3 ns of the 8 ns of one of 65 bytes (benchstat, Go 1.26, linux/amd64).
//
// Each returns s with its ASCII letters in the other case: s itself if it has none to convert,
// and else a copy that is not written again, so that it may be a string.
//
// Up to 64 bytes, as a path, a host or most header values have, and most often nothing to
// convert: the words, the last ones overlapping the first, are tested in one branch. From 16
// bytes on the first word has a branch of its own, as an input in mixed case mostly starts with
// a letter to convert. An input of under 16 bytes that has one is converted as the words or the
// bytes that were read for the test, with no call but the one that allocates.

// ToLowerString is strings.ToLower.
func ToLowerString(s string) string {
	n := len(s)
	switch {
	case n < WordLen:
		if n == 0 {
			return s
		}
		if n >= 4 {
			// 4 to 7 bytes are one word of two 4-byte windows that overlap, and are converted
			// as that word.
			w := uint64(load4(s, 0)) | uint64(load4(s, n-4))<<32
			if upperBits(w)&swar.HighBits == 0 {
				return s
			}
			w = swar.ToLowerWord(w)
			dst := make([]byte, n)
			binary.LittleEndian.PutUint32(dst, uint32(w))
			binary.LittleEndian.PutUint32(dst[n-4:], uint32(w>>32))
			return unsafeconv.UnsafeString(dst)
		}
		// Up to 3 bytes are the first, the middle and the last one, looked up: a word costs more
		// than they do. One byte alone, as the path "/" is, takes one lookup.
		c := s[0]
		if ToLowerTable[c] == c {
			if n == 1 {
				return s
			}
			if m, l := s[n>>1], s[n-1]; ToLowerTable[m] == m && ToLowerTable[l] == l {
				return s
			}
		}
		c, m, l := ToLowerTable[c], ToLowerTable[s[n>>1]], ToLowerTable[s[n-1]]
		dst := make([]byte, n)
		dst[0], dst[n>>1], dst[n-1] = c, m, l
		return unsafeconv.UnsafeString(dst)
	case n > 8*WordLen:
		// Above 64 bytes the scan is a loop, and gives the index itself.
		src := unsafeconv.UnsafeBytes(s)
		first := firstUpperLong(src)
		if first < 0 {
			return s
		}
		return unsafeconv.UnsafeString(ToLowerFrom(src, first))
	case n < 2*WordLen:
		// 8 to 15 bytes are two words that overlap, read again to be converted.
		if (upperBits(swar.Load8(s, 0))|upperBits(swar.Load8(s, n-WordLen)))&swar.HighBits == 0 {
			return s
		}
		first, last := swar.ToLowerWord(swar.Load8(s, 0)), swar.ToLowerWord(swar.Load8(s, n-WordLen))
		dst := make([]byte, n)
		binary.LittleEndian.PutUint64(dst, first)
		binary.LittleEndian.PutUint64(dst[n-WordLen:], last)
		return unsafeconv.UnsafeString(dst)
	default:
		// 16 to 64 bytes: the first word alone, as an input in mixed case mostly starts with a
		// letter to convert, and then the others in one branch, the last ones overlapping the
		// first.
		a, b := s[:2*WordLen], s[n-2*WordLen:]
		if n <= 4*WordLen {
			// 16 to 32 bytes are four words, read again to be converted.
			if upperBits(swar.Load8(a, 0))&swar.HighBits == 0 && (upperBits(swar.Load8(a, 8))|upperBits(swar.Load8(b, 0))|upperBits(swar.Load8(b, 8)))&swar.HighBits == 0 {
				return s
			}
			dst := make([]byte, n)
			binary.LittleEndian.PutUint64(dst, swar.ToLowerWord(swar.Load8(a, 0)))
			binary.LittleEndian.PutUint64(dst[WordLen:], swar.ToLowerWord(swar.Load8(a, 8)))
			binary.LittleEndian.PutUint64(dst[n-2*WordLen:], swar.ToLowerWord(swar.Load8(b, 0)))
			binary.LittleEndian.PutUint64(dst[n-WordLen:], swar.ToLowerWord(swar.Load8(b, 8)))
			return unsafeconv.UnsafeString(dst)
		}
		// 33 to 64 bytes: three more words from the front, and two more from the back from 49
		// on. With a letter to convert, the copy starts to convert at the first word that may
		// hold one.
		if upperBits(swar.Load8(a, 0))&swar.HighBits != 0 {
			return unsafeconv.UnsafeString(ToLowerFrom(unsafeconv.UnsafeBytes(s), 0))
		}
		a = s[:4*WordLen]
		front := (upperBits(swar.Load8(a, 8)) | upperBits(swar.Load8(a, 16)) | upperBits(swar.Load8(a, 24))) & swar.HighBits
		back := upperBits(swar.Load8(b, 0)) & swar.HighBits
		last := upperBits(swar.Load8(b, 8)) & swar.HighBits
		if n > 6*WordLen {
			b = s[n-4*WordLen:]
			back |= (upperBits(swar.Load8(b, 0)) | upperBits(swar.Load8(b, 8))) & swar.HighBits
		}
		if front|back|last == 0 {
			return s
		}
		from := WordLen
		if front == 0 {
			from = n - len(b)
			if back == 0 {
				from = n - WordLen + swar.FirstLane(last) // the first letter itself
			}
		}
		return unsafeconv.UnsafeString(ToLowerFrom(unsafeconv.UnsafeBytes(s), from))
	}
}

// ToLowerBytes is bytes.ToLower.
func ToLowerBytes(s []byte) []byte {
	n := len(s)
	switch {
	case n < WordLen:
		if n == 0 {
			return s
		}
		if n >= 4 {
			// 4 to 7 bytes are one word of two 4-byte windows that overlap, and are converted
			// as that word.
			w := uint64(load4(s, 0)) | uint64(load4(s, n-4))<<32
			if upperBits(w)&swar.HighBits == 0 {
				return s
			}
			w = swar.ToLowerWord(w)
			dst := make([]byte, n)
			binary.LittleEndian.PutUint32(dst, uint32(w))
			binary.LittleEndian.PutUint32(dst[n-4:], uint32(w>>32))
			return dst
		}
		// Up to 3 bytes are the first, the middle and the last one, looked up: a word costs more
		// than they do. One byte alone, as the path "/" is, takes one lookup.
		c := s[0]
		if ToLowerTable[c] == c {
			if n == 1 {
				return s
			}
			if m, l := s[n>>1], s[n-1]; ToLowerTable[m] == m && ToLowerTable[l] == l {
				return s
			}
		}
		c, m, l := ToLowerTable[c], ToLowerTable[s[n>>1]], ToLowerTable[s[n-1]]
		dst := make([]byte, n)
		dst[0], dst[n>>1], dst[n-1] = c, m, l
		return dst
	case n > 8*WordLen:
		// Above 64 bytes the scan is a loop, and gives the index itself.
		src := s
		first := firstUpperLong(src)
		if first < 0 {
			return s
		}
		return ToLowerFrom(src, first)
	case n < 2*WordLen:
		// 8 to 15 bytes are two words that overlap, read again to be converted.
		if (upperBits(swar.Load8(s, 0))|upperBits(swar.Load8(s, n-WordLen)))&swar.HighBits == 0 {
			return s
		}
		first, last := swar.ToLowerWord(swar.Load8(s, 0)), swar.ToLowerWord(swar.Load8(s, n-WordLen))
		dst := make([]byte, n)
		binary.LittleEndian.PutUint64(dst, first)
		binary.LittleEndian.PutUint64(dst[n-WordLen:], last)
		return dst
	default:
		// 16 to 64 bytes: the first word alone, as an input in mixed case mostly starts with a
		// letter to convert, and then the others in one branch, the last ones overlapping the
		// first.
		a, b := s[:2*WordLen], s[n-2*WordLen:]
		if n <= 4*WordLen {
			// 16 to 32 bytes are four words, read again to be converted.
			if upperBits(swar.Load8(a, 0))&swar.HighBits == 0 && (upperBits(swar.Load8(a, 8))|upperBits(swar.Load8(b, 0))|upperBits(swar.Load8(b, 8)))&swar.HighBits == 0 {
				return s
			}
			dst := make([]byte, n)
			binary.LittleEndian.PutUint64(dst, swar.ToLowerWord(swar.Load8(a, 0)))
			binary.LittleEndian.PutUint64(dst[WordLen:], swar.ToLowerWord(swar.Load8(a, 8)))
			binary.LittleEndian.PutUint64(dst[n-2*WordLen:], swar.ToLowerWord(swar.Load8(b, 0)))
			binary.LittleEndian.PutUint64(dst[n-WordLen:], swar.ToLowerWord(swar.Load8(b, 8)))
			return dst
		}
		// 33 to 64 bytes: three more words from the front, and two more from the back from 49
		// on. With a letter to convert, the copy starts to convert at the first word that may
		// hold one.
		if upperBits(swar.Load8(a, 0))&swar.HighBits != 0 {
			return ToLowerFrom(s, 0)
		}
		a = s[:4*WordLen]
		front := (upperBits(swar.Load8(a, 8)) | upperBits(swar.Load8(a, 16)) | upperBits(swar.Load8(a, 24))) & swar.HighBits
		back := upperBits(swar.Load8(b, 0)) & swar.HighBits
		last := upperBits(swar.Load8(b, 8)) & swar.HighBits
		if n > 6*WordLen {
			b = s[n-4*WordLen:]
			back |= (upperBits(swar.Load8(b, 0)) | upperBits(swar.Load8(b, 8))) & swar.HighBits
		}
		if front|back|last == 0 {
			return s
		}
		from := WordLen
		if front == 0 {
			from = n - len(b)
			if back == 0 {
				from = n - WordLen + swar.FirstLane(last) // the first letter itself
			}
		}
		return ToLowerFrom(s, from)
	}
}

// ToUpperString is strings.ToUpper.
func ToUpperString(s string) string {
	n := len(s)
	switch {
	case n < WordLen:
		if n == 0 {
			return s
		}
		if n >= 4 {
			// 4 to 7 bytes are one word of two 4-byte windows that overlap, and are converted
			// as that word.
			w := uint64(load4(s, 0)) | uint64(load4(s, n-4))<<32
			if lowerBits(w)&swar.HighBits == 0 {
				return s
			}
			w = swar.ToUpperWord(w)
			dst := make([]byte, n)
			binary.LittleEndian.PutUint32(dst, uint32(w))
			binary.LittleEndian.PutUint32(dst[n-4:], uint32(w>>32))
			return unsafeconv.UnsafeString(dst)
		}
		// Up to 3 bytes are the first, the middle and the last one, looked up: a word costs more
		// than they do. One byte alone, as the path "/" is, takes one lookup.
		c := s[0]
		if ToUpperTable[c] == c {
			if n == 1 {
				return s
			}
			if m, l := s[n>>1], s[n-1]; ToUpperTable[m] == m && ToUpperTable[l] == l {
				return s
			}
		}
		c, m, l := ToUpperTable[c], ToUpperTable[s[n>>1]], ToUpperTable[s[n-1]]
		dst := make([]byte, n)
		dst[0], dst[n>>1], dst[n-1] = c, m, l
		return unsafeconv.UnsafeString(dst)
	case n > 8*WordLen:
		// Above 64 bytes the scan is a loop, and gives the index itself.
		src := unsafeconv.UnsafeBytes(s)
		first := firstLowerLong(src)
		if first < 0 {
			return s
		}
		return unsafeconv.UnsafeString(ToUpperFrom(src, first))
	case n < 2*WordLen:
		// 8 to 15 bytes are two words that overlap, read again to be converted.
		if (lowerBits(swar.Load8(s, 0))|lowerBits(swar.Load8(s, n-WordLen)))&swar.HighBits == 0 {
			return s
		}
		first, last := swar.ToUpperWord(swar.Load8(s, 0)), swar.ToUpperWord(swar.Load8(s, n-WordLen))
		dst := make([]byte, n)
		binary.LittleEndian.PutUint64(dst, first)
		binary.LittleEndian.PutUint64(dst[n-WordLen:], last)
		return unsafeconv.UnsafeString(dst)
	default:
		// 16 to 64 bytes: the first word alone, as an input in mixed case mostly starts with a
		// letter to convert, and then the others in one branch, the last ones overlapping the
		// first.
		a, b := s[:2*WordLen], s[n-2*WordLen:]
		if n <= 4*WordLen {
			// 16 to 32 bytes are four words, read again to be converted.
			if lowerBits(swar.Load8(a, 0))&swar.HighBits == 0 && (lowerBits(swar.Load8(a, 8))|lowerBits(swar.Load8(b, 0))|lowerBits(swar.Load8(b, 8)))&swar.HighBits == 0 {
				return s
			}
			dst := make([]byte, n)
			binary.LittleEndian.PutUint64(dst, swar.ToUpperWord(swar.Load8(a, 0)))
			binary.LittleEndian.PutUint64(dst[WordLen:], swar.ToUpperWord(swar.Load8(a, 8)))
			binary.LittleEndian.PutUint64(dst[n-2*WordLen:], swar.ToUpperWord(swar.Load8(b, 0)))
			binary.LittleEndian.PutUint64(dst[n-WordLen:], swar.ToUpperWord(swar.Load8(b, 8)))
			return unsafeconv.UnsafeString(dst)
		}
		// 33 to 64 bytes: three more words from the front, and two more from the back from 49
		// on. With a letter to convert, the copy starts to convert at the first word that may
		// hold one.
		if lowerBits(swar.Load8(a, 0))&swar.HighBits != 0 {
			return unsafeconv.UnsafeString(ToUpperFrom(unsafeconv.UnsafeBytes(s), 0))
		}
		a = s[:4*WordLen]
		front := (lowerBits(swar.Load8(a, 8)) | lowerBits(swar.Load8(a, 16)) | lowerBits(swar.Load8(a, 24))) & swar.HighBits
		back := lowerBits(swar.Load8(b, 0)) & swar.HighBits
		last := lowerBits(swar.Load8(b, 8)) & swar.HighBits
		if n > 6*WordLen {
			b = s[n-4*WordLen:]
			back |= (lowerBits(swar.Load8(b, 0)) | lowerBits(swar.Load8(b, 8))) & swar.HighBits
		}
		if front|back|last == 0 {
			return s
		}
		from := WordLen
		if front == 0 {
			from = n - len(b)
			if back == 0 {
				from = n - WordLen + swar.FirstLane(last) // the first letter itself
			}
		}
		return unsafeconv.UnsafeString(ToUpperFrom(unsafeconv.UnsafeBytes(s), from))
	}
}

// ToUpperBytes is bytes.ToUpper.
func ToUpperBytes(s []byte) []byte {
	n := len(s)
	switch {
	case n < WordLen:
		if n == 0 {
			return s
		}
		if n >= 4 {
			// 4 to 7 bytes are one word of two 4-byte windows that overlap, and are converted
			// as that word.
			w := uint64(load4(s, 0)) | uint64(load4(s, n-4))<<32
			if lowerBits(w)&swar.HighBits == 0 {
				return s
			}
			w = swar.ToUpperWord(w)
			dst := make([]byte, n)
			binary.LittleEndian.PutUint32(dst, uint32(w))
			binary.LittleEndian.PutUint32(dst[n-4:], uint32(w>>32))
			return dst
		}
		// Up to 3 bytes are the first, the middle and the last one, looked up: a word costs more
		// than they do. One byte alone, as the path "/" is, takes one lookup.
		c := s[0]
		if ToUpperTable[c] == c {
			if n == 1 {
				return s
			}
			if m, l := s[n>>1], s[n-1]; ToUpperTable[m] == m && ToUpperTable[l] == l {
				return s
			}
		}
		c, m, l := ToUpperTable[c], ToUpperTable[s[n>>1]], ToUpperTable[s[n-1]]
		dst := make([]byte, n)
		dst[0], dst[n>>1], dst[n-1] = c, m, l
		return dst
	case n > 8*WordLen:
		// Above 64 bytes the scan is a loop, and gives the index itself.
		src := s
		first := firstLowerLong(src)
		if first < 0 {
			return s
		}
		return ToUpperFrom(src, first)
	case n < 2*WordLen:
		// 8 to 15 bytes are two words that overlap, read again to be converted.
		if (lowerBits(swar.Load8(s, 0))|lowerBits(swar.Load8(s, n-WordLen)))&swar.HighBits == 0 {
			return s
		}
		first, last := swar.ToUpperWord(swar.Load8(s, 0)), swar.ToUpperWord(swar.Load8(s, n-WordLen))
		dst := make([]byte, n)
		binary.LittleEndian.PutUint64(dst, first)
		binary.LittleEndian.PutUint64(dst[n-WordLen:], last)
		return dst
	default:
		// 16 to 64 bytes: the first word alone, as an input in mixed case mostly starts with a
		// letter to convert, and then the others in one branch, the last ones overlapping the
		// first.
		a, b := s[:2*WordLen], s[n-2*WordLen:]
		if n <= 4*WordLen {
			// 16 to 32 bytes are four words, read again to be converted.
			if lowerBits(swar.Load8(a, 0))&swar.HighBits == 0 && (lowerBits(swar.Load8(a, 8))|lowerBits(swar.Load8(b, 0))|lowerBits(swar.Load8(b, 8)))&swar.HighBits == 0 {
				return s
			}
			dst := make([]byte, n)
			binary.LittleEndian.PutUint64(dst, swar.ToUpperWord(swar.Load8(a, 0)))
			binary.LittleEndian.PutUint64(dst[WordLen:], swar.ToUpperWord(swar.Load8(a, 8)))
			binary.LittleEndian.PutUint64(dst[n-2*WordLen:], swar.ToUpperWord(swar.Load8(b, 0)))
			binary.LittleEndian.PutUint64(dst[n-WordLen:], swar.ToUpperWord(swar.Load8(b, 8)))
			return dst
		}
		// 33 to 64 bytes: three more words from the front, and two more from the back from 49
		// on. With a letter to convert, the copy starts to convert at the first word that may
		// hold one.
		if lowerBits(swar.Load8(a, 0))&swar.HighBits != 0 {
			return ToUpperFrom(s, 0)
		}
		a = s[:4*WordLen]
		front := (lowerBits(swar.Load8(a, 8)) | lowerBits(swar.Load8(a, 16)) | lowerBits(swar.Load8(a, 24))) & swar.HighBits
		back := lowerBits(swar.Load8(b, 0)) & swar.HighBits
		last := lowerBits(swar.Load8(b, 8)) & swar.HighBits
		if n > 6*WordLen {
			b = s[n-4*WordLen:]
			back |= (lowerBits(swar.Load8(b, 0)) | lowerBits(swar.Load8(b, 8))) & swar.HighBits
		}
		if front|back|last == 0 {
			return s
		}
		from := WordLen
		if front == 0 {
			from = n - len(b)
			if back == 0 {
				from = n - WordLen + swar.FirstLane(last) // the first letter itself
			}
		}
		return ToUpperFrom(s, from)
	}
}

// upperBits has the high bit of each lane of w set that holds an ASCII upper-case letter, and
// leaves the other bits of the lanes as they come out: its callers mask the result with
// swar.HighBits, once for all the words that they test together. It is swar.MatchRangeMask
// written out for 'A' to 'Z'. A helper that only passes its argument on to another inlined
// call leaves a one-byte no-op where it was called, as the mark of the inner call, and so does
// a line in a converter that is a call of a helper and nothing else: every line above that
// calls one tests, combines or masks its result on that same line.
func upperBits(w uint64) uint64 {
	b := w & swar.LowSeven
	return (b + (0x80-'A')*swar.Ones) &^ (b + (0x80-'Z'-1)*swar.Ones) &^ w
}

// lowerBits is upperBits for an ASCII lower-case letter.
func lowerBits(w uint64) uint64 {
	b := w & swar.LowSeven
	return (b + (0x80-'a')*swar.Ones) &^ (b + (0x80-'z'-1)*swar.Ones) &^ w
}

// load4 assembles s[i:i+4] little-endian; the caller guarantees i+4 <= len(s).
func load4[S ~string | ~[]byte](s S, i int) uint32 {
	w := s[i : i+4]
	return uint32(w[0]) | uint32(w[1])<<8 | uint32(w[2])<<16 | uint32(w[3])<<24
}
