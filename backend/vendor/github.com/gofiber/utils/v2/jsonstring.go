package utils

import (
	"encoding/binary"
	"slices"
	"unicode/utf8"

	"github.com/gofiber/utils/v2/internal/unsafeconv"
	"github.com/gofiber/utils/v2/swar"
)

const (
	ampLanes = uint64('&') * swar.Ones
	gtLanes  = uint64('>') * swar.Ones
)

const jsonHexDigits = "0123456789abcdef"

// DEL passes, as in encoding/json; bytes >= 0x80 are false and take the UTF-8 path.
var jsonSafeTable = buildJSONSafeTable()

func buildJSONSafeTable() [256]bool {
	var t [256]bool
	for c := byte(0x20); c < utf8.RuneSelf; c++ {
		t[c] = c != '"' && c != '\\' && c != '<' && c != '>' && c != '&'
	}
	return t
}

// AppendJSONString appends s to dst as a double-quoted JSON string. '<', '>' and '&' become
// \u00XX, U+2028 and U+2029 are escaped, and each invalid UTF-8 byte becomes the six characters
// \ufffd. That is byte-identical to json.Marshal of s through Go 1.26; from Go 1.27 Marshal writes
// a raw U+FFFD for an invalid byte instead, and both decode to the same string. dst must not alias
// s. One too small for an s of 7 bytes or more and its quotes grows once, to hold them, and with
// the escapes as append does. Where dst has room for the result, nothing is written behind it.
func AppendJSONString[S byteSeq](dst []byte, s S) []byte {
	bs := unsafeconv.Bytes(s)
	n := len(bs)
	// i is the first byte that needs anything, n if there is none, as in most inputs.
	i := 0
	if n < 16 {
		// Under 16 bytes, as a key and many a value have, the input is one or two words, read as
		// windows that overlap. With nothing to escape they are stored behind the opening quote
		// as they were read, and the closing one behind them: no append and no call to copy
		// them. With something to escape in under 8 bytes of ASCII, or with anything else in
		// under 4, the bytes are appended one at a time, by appendJSONShort.
		if n > 6 {
			// An append takes 8 bytes at the least, which hold up to 6 and their quotes: only
			// above that is there an allocation for Grow to save.
			dst = slices.Grow(dst, n+2)
		}
		dst = append(dst, '"')
		l := len(dst)
		switch {
		case n == 0:
			return append(dst, '"')
		case n < 4:
			// The first, the middle and the last byte are all there are.
			b0, b1, b2 := bs[0], bs[n>>1], bs[n-1]
			if jsonSafeTable[b0] && jsonSafeTable[b1] && jsonSafeTable[b2] {
				if i = n; cap(dst)-l > n {
					d := dst[l : l+n+1]
					d[0], d[n>>1], d[n-1], d[n] = b0, b1, b2, '"'
					return dst[:l+n+1]
				}
				break
			}
			return appendJSONShort(dst, bs)
		case n < 8:
			// The upper lanes are the last four bytes.
			w := uint64(load4(bs, 0)) | uint64(load4(bs, n-4))<<32
			if m := jsonUnsafeMask(w); m != 0 {
				if w&swar.HighBits == 0 {
					return appendJSONShort(dst, bs)
				}
				// Text outside ASCII is the loop's below, which reads runes without a call.
				if i = swar.FirstLane(m); i >= 4 {
					i += n - 8
				}
				break
			}
			if i = n; cap(dst)-l > n {
				d := dst[l : l+n+1]
				binary.LittleEndian.PutUint32(d, uint32(w))
				binary.LittleEndian.PutUint32(d[n-4:], uint32(w>>32))
				d[n] = '"'
				return dst[:l+n+1]
			}
		case !jsonSafeTable[bs[0]]:
			// 8 to 15 bytes with a first one that needs something, as text outside ASCII starts
			// with: i is 0, with no more read than that byte.
		default:
			w0, w1 := swar.Load8(bs, 0), swar.Load8(bs, n-8)
			if i = swar.FirstLane(jsonUnsafeMask(w0)); i == 8 {
				i = n - 8 + swar.FirstLane(jsonUnsafeMask(w1))
			}
			if i == n && cap(dst)-l > n {
				d := dst[l : l+n+1]
				swar.Store8(d, 0, w0)
				swar.Store8(d, n-8, w1)
				d[n] = '"'
				return dst[:l+n+1]
			}
		}
	} else {
		dst = slices.Grow(dst, n+2)
		dst = append(dst, '"')
		// Two words per branch, and then the last two as they come: they may overlap each other
		// and bytes seen before, which were clean.
		found := false
		for ; i <= n-16; i += 16 {
			w := bs[i : i+16]
			m0, m1 := jsonUnsafeMask(swar.Load8(w, 0)), jsonUnsafeMask(swar.Load8(w, 8))
			if m0|m1 != 0 {
				if m0 == 0 {
					i, m0 = i+8, m1
				}
				i += swar.FirstLane(m0)
				found = true
				break
			}
		}
		if !found && i < n {
			at := min(i, n-8)
			m0, m1 := jsonUnsafeMask(swar.Load8(bs, at)), jsonUnsafeMask(swar.Load8(bs, n-8))
			switch {
			case m0 != 0:
				i = at + swar.FirstLane(m0)
			case m1 != 0:
				i = n - 8 + swar.FirstLane(m1)
			default:
				i = n
			}
		}
	}
	start := 0
escape:
	for i < n {
		c := bs[i]
		if c < utf8.RuneSelf {
			dst = append(dst, bs[start:i]...)
			switch c {
			case '"', '\\':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[c>>4], jsonHexDigits[c&0x0F])
			}
			i++
			start = i
			if i == n {
				return append(dst, '"')
			}
		} else {
			// A run of bytes of 0x80 or more is read here, rune by rune, without a scan for each
			// and without a call: a well-formed rune is told from its bytes, and so are the two
			// that are escaped. What is left is no rune, and its first byte becomes \ufffd, as
			// each byte does that utf8.DecodeRune finds no rune at.
			for {
				switch {
				case c >= 0xC2 && c <= 0xDF && i+1 < n && bs[i+1]&0xC0 == 0x80:
					i += 2
				case c >= 0xE0 && c <= 0xEF && i+2 < n && plainRune3(c, bs[i+1], bs[i+2]):
					i += 3
				case c >= 0xF0 && c <= 0xF4 && i+3 < n && plainRune4(c, bs[i+1], bs[i+2], bs[i+3]):
					i += 4
				case c == 0xE2 && i+2 < n && bs[i+1] == 0x80 && bs[i+2]|1 == 0xA9:
					// U+2028 and U+2029, which plainRune3 leaves to this case.
					if start < i {
						dst = append(dst, bs[start:i]...)
					}
					dst = append(dst, '\\', 'u', '2', '0', '2', '8'+bs[i+2]&1)
					i += 3
					start = i
				default:
					if start < i {
						dst = append(dst, bs[start:i]...)
					}
					dst = append(dst, '\\', 'u', 'f', 'f', 'f', 'd')
					i++
					start = i
				}
				if i >= n {
					if start == i {
						return append(dst, '"') // an escape ends the input: nothing is left to copy
					}
					break escape
				}
				if c = bs[i]; c < utf8.RuneSelf {
					break
				}
			}
		}
		// On to the next byte that needs anything.
		for ; i <= n-8; i += 8 {
			if m := jsonUnsafeMask(swar.Load8(bs, i)); m != 0 {
				i += swar.FirstLane(m)
				continue escape
			}
		}
		if start <= n-8 {
			// The last word of an input with nothing escaped in its last 8 bytes so far. It
			// overlaps bytes already scanned: they are shifted out, and the zero lanes that come
			// in above the rest are flagged, so that the first of them is n.
			i += swar.FirstLane(jsonUnsafeMask(swar.Load8(bs, n-8) >> (8 * uint(8-n+i))))
			continue
		}
		// A byte at a time: an input of under 8 bytes, or what follows an escape in the last 8,
		// where another one is likely and a table lookup finds it for less than a word.
		for i < n && jsonSafeTable[bs[i]] {
			i++
		}
	}
	if l := len(dst); start == 0 && uint(n-4) < 4 && cap(dst)-l > n {
		// 4 to 7 bytes of text with a rune in them and nothing to escape, stored as two windows
		// as they are above, whether the rune stands at the end or not.
		d := dst[l : l+n+1]
		binary.LittleEndian.PutUint32(d, load4(bs, 0))
		binary.LittleEndian.PutUint32(d[n-4:], load4(bs, n-4))
		d[n] = '"'
		return dst[:l+n+1]
	}
	dst = append(dst, bs[start:]...)
	return append(dst, '"')
}

// appendJSONShort appends an s of under 8 bytes that is not ASCII with nothing to escape, and
// the closing quote, to a dst that ends with the opening one. It appends a byte or a rune at a
// time: so few cost less that way than the calls that copy what stands between two escapes, and
// dst grows as it does with them. AppendJSONString sends it what has something to escape in
// ASCII, and everything of under 4 bytes.
func appendJSONShort(dst, s []byte) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if jsonSafeTable[c] {
			dst = append(dst, c)
			continue
		}
		if c < utf8.RuneSelf {
			switch c {
			case '"', '\\':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[c>>4], jsonHexDigits[c&0x0F])
			}
			continue
		}
		// A rune, one of the two that are escaped, or no rune, as in AppendJSONString's loop.
		switch left := len(s) - i; {
		case c >= 0xC2 && c <= 0xDF && left > 1 && s[i+1]&0xC0 == 0x80:
			dst = append(dst, c, s[i+1])
			i++
		case c >= 0xE0 && c <= 0xEF && left > 2 && plainRune3(c, s[i+1], s[i+2]):
			dst = append(dst, c, s[i+1], s[i+2])
			i += 2
		case c >= 0xF0 && c <= 0xF4 && left > 3 && plainRune4(c, s[i+1], s[i+2], s[i+3]):
			dst = append(dst, c, s[i+1], s[i+2], s[i+3])
			i += 3
		case c == 0xE2 && left > 2 && s[i+1] == 0x80 && s[i+2]|1 == 0xA9:
			dst = append(dst, '\\', 'u', '2', '0', '2', '8'+s[i+2]&1)
			i += 2
		default:
			dst = append(dst, '\\', 'u', 'f', 'f', 'f', 'd')
		}
	}
	return append(dst, '"')
}

// plainRune3 reports whether c, c1 and c2, with c in 0xE0..0xEF, are a well-formed rune other
// than U+2028 and U+2029.
func plainRune3(c, c1, c2 byte) bool {
	if c1&0xC0 != 0x80 || c2&0xC0 != 0x80 {
		return false
	}
	switch c {
	case 0xE0:
		return c1 >= 0xA0 // below it, an overlong form
	case 0xED:
		return c1 < 0xA0 // from it on, the surrogates
	case 0xE2:
		return c1 != 0x80 || c2|1 != 0xA9 // U+2028 and U+2029
	}
	return true
}

// plainRune4 reports whether c, c1, c2 and c3, with c in 0xF0..0xF4, are a well-formed rune.
func plainRune4(c, c1, c2, c3 byte) bool {
	if c1&0xC0 != 0x80 || c2&0xC0 != 0x80 || c3&0xC0 != 0x80 {
		return false
	}
	switch c {
	case 0xF0:
		return c1 >= 0x90 // below it, an overlong form
	case 0xF4:
		return c1 < 0x90 // from it on, past U+10FFFF
	}
	return true
}

// jsonUnsafeMask flags lanes of w needing escaping or UTF-8 handling; exact only in and
// below the first set lane, which is all the first-match scan uses.
func jsonUnsafeMask(w uint64) uint64 {
	// '"' and '&' differ in one bit, as '<' and '>' do: with that bit set, one test takes both.
	quoteAmp := (w | 0x04*swar.Ones) ^ ampLanes
	angle := (w | 0x02*swar.Ones) ^ gtLanes
	backslash := w ^ backslashLanes
	// swar.ZeroLanes for each of the three, and its borrow for a lane below 0x20; a lane of 0x80
	// or more has its top bit in w itself.
	return ((quoteAmp-swar.Ones)&^quoteAmp | (angle-swar.Ones)&^angle | (backslash-swar.Ones)&^backslash |
		(w - 0x20*swar.Ones) | w) & swar.HighBits
}
