package caseconv

import (
	"encoding/binary"

	"github.com/gofiber/utils/v2/swar"
)

// Words move through encoding/binary, which measures ~9% faster than swar.Load8/Store8 in the
// in-place loops (benchstat -count=10, Go 1.25, Apple M2 Pro); the lane order is identical.

// WordLen is the SWAR word width in bytes, and the minimum length worth a call.
const WordLen = swar.WordLen

// ToLowerFrom returns a lower-cased copy of src. first must not be above the
// index of the first byte to convert, as FirstUpperIndex gives it: 0 <= first <
// len(src), and a larger one silently mis-converts. A smaller one only converts
// more of what a plain copy would do. len(src) >= WordLen. src is only read, so
// it may alias a string.
//
// The words are assembled from their bytes and swar.ToLowerWord is written out, so that every
// line of the loop computes what it stores. A line that only calls inlined helpers, as
// PutUint64(d, ToLowerWord(Uint64(s))) is, leaves a one-byte no-op for each of the three calls:
// twelve a round of four words, close enough together for the speed of the loop to depend on
// the address that the function was linked at.
func ToLowerFrom(src []byte, first int) []byte {
	const (
		ge = (0x80 - 'A') * swar.Ones
		gt = (0x80 - 'Z' - 1) * swar.Ones
	)
	n := len(src)
	dst := make([]byte, n)

	i := first &^ (WordLen - 1)
	copy(dst, src[:i])

	for ; i <= n-4*WordLen; i += 4 * WordLen {
		w := (*[4 * WordLen]byte)(src[i : i+4*WordLen])
		d := (*[4 * WordLen]byte)(dst[i : i+4*WordLen])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		w1 := uint64(w[8]) | uint64(w[9])<<8 | uint64(w[10])<<16 | uint64(w[11])<<24 | uint64(w[12])<<32 | uint64(w[13])<<40 | uint64(w[14])<<48 | uint64(w[15])<<56
		w2 := uint64(w[16]) | uint64(w[17])<<8 | uint64(w[18])<<16 | uint64(w[19])<<24 | uint64(w[20])<<32 | uint64(w[21])<<40 | uint64(w[22])<<48 | uint64(w[23])<<56
		w3 := uint64(w[24]) | uint64(w[25])<<8 | uint64(w[26])<<16 | uint64(w[27])<<24 | uint64(w[28])<<32 | uint64(w[29])<<40 | uint64(w[30])<<48 | uint64(w[31])<<56
		l0, l1, l2, l3 := w0&swar.LowSeven, w1&swar.LowSeven, w2&swar.LowSeven, w3&swar.LowSeven
		binary.LittleEndian.PutUint64(d[0:8], w0|((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2)
		binary.LittleEndian.PutUint64(d[8:16], w1|((l1+ge)&^(l1+gt)&^w1&swar.HighBits)>>2)
		binary.LittleEndian.PutUint64(d[16:24], w2|((l2+ge)&^(l2+gt)&^w2&swar.HighBits)>>2)
		binary.LittleEndian.PutUint64(d[24:32], w3|((l3+ge)&^(l3+gt)&^w3&swar.HighBits)>>2)
	}
	for ; i <= n-WordLen; i += WordLen {
		w := (*[WordLen]byte)(src[i : i+WordLen])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		l0 := w0 & swar.LowSeven
		binary.LittleEndian.PutUint64(dst[i:i+WordLen:i+WordLen], w0|((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2)
	}
	if i == n {
		return dst
	}
	// The overlapping tail word may re-cover bytes below first; harmless only
	// because the fold leaves every byte under first unchanged.
	w := (*[WordLen]byte)(src[n-WordLen:])
	w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
	l0 := w0 & swar.LowSeven
	binary.LittleEndian.PutUint64(dst[n-WordLen:n:n], w0|((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2)
	return dst
}

// ToUpperFrom mirrors ToLowerFrom, with first at or below FirstLowerIndex's result.
func ToUpperFrom(src []byte, first int) []byte {
	const (
		ge = (0x80 - 'a') * swar.Ones
		gt = (0x80 - 'z' - 1) * swar.Ones
	)
	n := len(src)
	dst := make([]byte, n)

	i := first &^ (WordLen - 1)
	copy(dst, src[:i])

	for ; i <= n-4*WordLen; i += 4 * WordLen {
		w := (*[4 * WordLen]byte)(src[i : i+4*WordLen])
		d := (*[4 * WordLen]byte)(dst[i : i+4*WordLen])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		w1 := uint64(w[8]) | uint64(w[9])<<8 | uint64(w[10])<<16 | uint64(w[11])<<24 | uint64(w[12])<<32 | uint64(w[13])<<40 | uint64(w[14])<<48 | uint64(w[15])<<56
		w2 := uint64(w[16]) | uint64(w[17])<<8 | uint64(w[18])<<16 | uint64(w[19])<<24 | uint64(w[20])<<32 | uint64(w[21])<<40 | uint64(w[22])<<48 | uint64(w[23])<<56
		w3 := uint64(w[24]) | uint64(w[25])<<8 | uint64(w[26])<<16 | uint64(w[27])<<24 | uint64(w[28])<<32 | uint64(w[29])<<40 | uint64(w[30])<<48 | uint64(w[31])<<56
		l0, l1, l2, l3 := w0&swar.LowSeven, w1&swar.LowSeven, w2&swar.LowSeven, w3&swar.LowSeven
		binary.LittleEndian.PutUint64(d[0:8], w0&^(((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2))
		binary.LittleEndian.PutUint64(d[8:16], w1&^(((l1+ge)&^(l1+gt)&^w1&swar.HighBits)>>2))
		binary.LittleEndian.PutUint64(d[16:24], w2&^(((l2+ge)&^(l2+gt)&^w2&swar.HighBits)>>2))
		binary.LittleEndian.PutUint64(d[24:32], w3&^(((l3+ge)&^(l3+gt)&^w3&swar.HighBits)>>2))
	}
	for ; i <= n-WordLen; i += WordLen {
		w := (*[WordLen]byte)(src[i : i+WordLen])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		l0 := w0 & swar.LowSeven
		binary.LittleEndian.PutUint64(dst[i:i+WordLen:i+WordLen], w0&^(((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2))
	}
	if i == n {
		return dst
	}
	// See ToLowerFrom for why the overlapping store is harmless.
	w := (*[WordLen]byte)(src[n-WordLen:])
	w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
	l0 := w0 & swar.LowSeven
	binary.LittleEndian.PutUint64(dst[n-WordLen:n:n], w0&^(((l0+ge)&^(l0+gt)&^w0&swar.HighBits)>>2))
	return dst
}

// FirstUpperIndex returns b's first ASCII uppercase index, or -1; b is only read.
func FirstUpperIndex(b []byte) int {
	n := len(b)
	if n >= 32 {
		return firstUpperLong(b)
	}
	i := 0
	for ; i <= n-8; i += 8 {
		if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[i:i+8]), 'A', 'Z'); m != 0 {
			return i + swar.FirstLane(m)
		}
	}
	if i == n {
		return -1
	}
	if n >= 8 {
		if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[n-8:n]), 'A', 'Z'); m != 0 {
			return n - 8 + swar.FirstLane(m)
		}
		return -1
	}
	for ; i < n; i++ {
		if c := b[i]; c >= 'A' && c <= 'Z' {
			return i
		}
	}
	return -1
}

// firstUpperLong is FirstUpperIndex for 32 bytes and more, which the converters call themselves
// for what they know to be longer.
func firstUpperLong(b []byte) int {
	// swar.MatchRangeMask(w, 'A', 'Z') and the loads of the words, written out: as calls they are
	// inlined, but each leaves a no-op in the loop, nine in all for the four words.
	const (
		ge = (0x80 - 'A') * swar.Ones
		gt = (0x80 - 'Z' - 1) * swar.Ones
	)
	n := len(b)
	// First word alone: mixed-case names (Content-Type) hit at the start.
	if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[0:8]), 'A', 'Z'); m != 0 {
		return swar.FirstLane(m)
	}
	// Four words per branch, and one test of the top bits of the four.
	i := 8
	for ; i <= n-32; i += 32 {
		w := (*[32]byte)(b[i : i+32])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		w1 := uint64(w[8]) | uint64(w[9])<<8 | uint64(w[10])<<16 | uint64(w[11])<<24 | uint64(w[12])<<32 | uint64(w[13])<<40 | uint64(w[14])<<48 | uint64(w[15])<<56
		w2 := uint64(w[16]) | uint64(w[17])<<8 | uint64(w[18])<<16 | uint64(w[19])<<24 | uint64(w[20])<<32 | uint64(w[21])<<40 | uint64(w[22])<<48 | uint64(w[23])<<56
		w3 := uint64(w[24]) | uint64(w[25])<<8 | uint64(w[26])<<16 | uint64(w[27])<<24 | uint64(w[28])<<32 | uint64(w[29])<<40 | uint64(w[30])<<48 | uint64(w[31])<<56
		l0, l1, l2, l3 := w0&swar.LowSeven, w1&swar.LowSeven, w2&swar.LowSeven, w3&swar.LowSeven
		m0 := (l0 + ge) &^ (l0 + gt) &^ w0
		m1 := (l1 + ge) &^ (l1 + gt) &^ w1
		m2 := (l2 + ge) &^ (l2 + gt) &^ w2
		m3 := (l3 + ge) &^ (l3 + gt) &^ w3
		if (m0|m1|m2|m3)&swar.HighBits != 0 {
			return firstSetLane32(i, m0&swar.HighBits, m1&swar.HighBits, m2&swar.HighBits, m3&swar.HighBits)
		}
	}
	if i == n {
		return -1
	}
	// Overlapping tail: MatchRangeMask is exact, so scanned lanes stay zero.
	i = n - 32
	w := b[i : i+32 : i+32]
	m0 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[0:8]), 'A', 'Z')
	m1 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[8:16]), 'A', 'Z')
	m2 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[16:24]), 'A', 'Z')
	m3 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[24:32]), 'A', 'Z')
	if m0|m1|m2|m3 != 0 {
		return firstSetLane32(i, m0, m1, m2, m3)
	}
	return -1
}

// firstSetLane32 returns the index of the first marked byte in the 32-byte block
// starting at base, given its four word masks, at least one of them non-zero.
func firstSetLane32(base int, m0, m1, m2, m3 uint64) int {
	if m0 != 0 {
		return base + swar.FirstLane(m0)
	}
	if m1 != 0 {
		return base + 8 + swar.FirstLane(m1)
	}
	if m2 != 0 {
		return base + 16 + swar.FirstLane(m2)
	}
	return base + 24 + swar.FirstLane(m3)
}

// FirstLowerIndex is FirstUpperIndex for ASCII lowercase bytes.
func FirstLowerIndex(b []byte) int {
	n := len(b)
	if n >= 32 {
		return firstLowerLong(b)
	}
	i := 0
	for ; i <= n-8; i += 8 {
		if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[i:i+8]), 'a', 'z'); m != 0 {
			return i + swar.FirstLane(m)
		}
	}
	if i == n {
		return -1
	}
	if n >= 8 {
		if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[n-8:n]), 'a', 'z'); m != 0 {
			return n - 8 + swar.FirstLane(m)
		}
		return -1
	}
	for ; i < n; i++ {
		if c := b[i]; c >= 'a' && c <= 'z' {
			return i
		}
	}
	return -1
}

// ToLowerInPlace lower-cases every ASCII uppercase byte of b in place.
func ToLowerInPlace(b []byte) {
	n := len(b)
	i := 0
	for ; i <= n-32; i += 32 {
		w := b[i : i+32 : i+32]
		binary.LittleEndian.PutUint64(w[0:8], swar.ToLowerWord(binary.LittleEndian.Uint64(w[0:8])))
		binary.LittleEndian.PutUint64(w[8:16], swar.ToLowerWord(binary.LittleEndian.Uint64(w[8:16])))
		binary.LittleEndian.PutUint64(w[16:24], swar.ToLowerWord(binary.LittleEndian.Uint64(w[16:24])))
		binary.LittleEndian.PutUint64(w[24:32], swar.ToLowerWord(binary.LittleEndian.Uint64(w[24:32])))
	}
	for ; i <= n-8; i += 8 {
		w := b[i : i+8 : i+8]
		binary.LittleEndian.PutUint64(w, swar.ToLowerWord(binary.LittleEndian.Uint64(w)))
	}
	// Finish byte-wise: an overlapping word stalls on store-to-load forwarding.
	for ; i < n; i++ {
		b[i] = ToLowerTable[b[i]]
	}
}

// ToUpperInPlace upper-cases every ASCII lowercase byte of b in place.
func ToUpperInPlace(b []byte) {
	n := len(b)
	i := 0
	for ; i <= n-32; i += 32 {
		w := b[i : i+32 : i+32]
		binary.LittleEndian.PutUint64(w[0:8], swar.ToUpperWord(binary.LittleEndian.Uint64(w[0:8])))
		binary.LittleEndian.PutUint64(w[8:16], swar.ToUpperWord(binary.LittleEndian.Uint64(w[8:16])))
		binary.LittleEndian.PutUint64(w[16:24], swar.ToUpperWord(binary.LittleEndian.Uint64(w[16:24])))
		binary.LittleEndian.PutUint64(w[24:32], swar.ToUpperWord(binary.LittleEndian.Uint64(w[24:32])))
	}
	for ; i <= n-8; i += 8 {
		w := b[i : i+8 : i+8]
		binary.LittleEndian.PutUint64(w, swar.ToUpperWord(binary.LittleEndian.Uint64(w)))
	}
	for ; i < n; i++ {
		b[i] = ToUpperTable[b[i]]
	}
}

// firstLowerLong mirrors firstUpperLong.
func firstLowerLong(b []byte) int {
	// swar.MatchRangeMask(w, 'a', 'z') and the loads of the words, written out: as calls they are
	// inlined, but each leaves a no-op in the loop, nine in all for the four words.
	const (
		ge = (0x80 - 'a') * swar.Ones
		gt = (0x80 - 'z' - 1) * swar.Ones
	)
	n := len(b)
	// First word alone: mixed-case names (Content-Type) hit at the start.
	if m := swar.MatchRangeMask(binary.LittleEndian.Uint64(b[0:8]), 'a', 'z'); m != 0 {
		return swar.FirstLane(m)
	}
	// Four words per branch, and one test of the top bits of the four.
	i := 8
	for ; i <= n-32; i += 32 {
		w := (*[32]byte)(b[i : i+32])
		w0 := uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24 | uint64(w[4])<<32 | uint64(w[5])<<40 | uint64(w[6])<<48 | uint64(w[7])<<56
		w1 := uint64(w[8]) | uint64(w[9])<<8 | uint64(w[10])<<16 | uint64(w[11])<<24 | uint64(w[12])<<32 | uint64(w[13])<<40 | uint64(w[14])<<48 | uint64(w[15])<<56
		w2 := uint64(w[16]) | uint64(w[17])<<8 | uint64(w[18])<<16 | uint64(w[19])<<24 | uint64(w[20])<<32 | uint64(w[21])<<40 | uint64(w[22])<<48 | uint64(w[23])<<56
		w3 := uint64(w[24]) | uint64(w[25])<<8 | uint64(w[26])<<16 | uint64(w[27])<<24 | uint64(w[28])<<32 | uint64(w[29])<<40 | uint64(w[30])<<48 | uint64(w[31])<<56
		l0, l1, l2, l3 := w0&swar.LowSeven, w1&swar.LowSeven, w2&swar.LowSeven, w3&swar.LowSeven
		m0 := (l0 + ge) &^ (l0 + gt) &^ w0
		m1 := (l1 + ge) &^ (l1 + gt) &^ w1
		m2 := (l2 + ge) &^ (l2 + gt) &^ w2
		m3 := (l3 + ge) &^ (l3 + gt) &^ w3
		if (m0|m1|m2|m3)&swar.HighBits != 0 {
			return firstSetLane32(i, m0&swar.HighBits, m1&swar.HighBits, m2&swar.HighBits, m3&swar.HighBits)
		}
	}
	if i == n {
		return -1
	}
	// Overlapping tail: MatchRangeMask is exact, so scanned lanes stay zero.
	i = n - 32
	w := b[i : i+32 : i+32]
	m0 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[0:8]), 'a', 'z')
	m1 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[8:16]), 'a', 'z')
	m2 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[16:24]), 'a', 'z')
	m3 := swar.MatchRangeMask(binary.LittleEndian.Uint64(w[24:32]), 'a', 'z')
	if m0|m1|m2|m3 != 0 {
		return firstSetLane32(i, m0, m1, m2, m3)
	}
	return -1
}
