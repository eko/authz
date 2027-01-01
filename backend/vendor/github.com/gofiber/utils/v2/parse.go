package utils

import (
	"math"
	"math/bits"
	"strconv"

	"github.com/gofiber/utils/v2/internal/unsafeconv"
	"github.com/gofiber/utils/v2/swar"
)

const (
	maxUint64Cutoff = math.MaxUint64 / 10
	maxUint64Cutlim = math.MaxUint64 % 10
)

type Signed interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}
type Unsigned interface {
	~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// ParseUint parses a decimal ASCII string or byte slice into a uint64, or returns 0 and an error.
func ParseUint[S byteSeq](s S) (uint64, error) {
	return parseInteger(s, kindUint64, math.MaxUint64)
}

// ParseNativeUint is ParseUint for a uint.
func ParseNativeUint[S byteSeq](s S) (uint, error) {
	n, err := parseInteger(s, kindUint, math.MaxUint)
	return uint(n), err
}

// ParseInt is ParseUint for an int64, with an optional sign.
func ParseInt[S byteSeq](s S) (int64, error) {
	n, err := parseInteger(s, kindInt64, math.MaxInt64)
	return int64(n), err
}

// ParseNativeInt is ParseInt for an int.
func ParseNativeInt[S byteSeq](s S) (int, error) {
	n, err := parseInteger(s, kindInt, math.MaxInt)
	return int(n), err
}

// ParseInt32 is ParseInt for an int32.
func ParseInt32[S byteSeq](s S) (int32, error) {
	n, err := parseInteger(s, kindInt32, math.MaxInt32)
	return int32(n), err
}

// ParseInt16 is ParseInt for an int16.
func ParseInt16[S byteSeq](s S) (int16, error) {
	n, err := parseInteger(s, kindInt16, math.MaxInt16)
	return int16(n), err
}

// ParseInt8 is ParseInt for an int8.
func ParseInt8[S byteSeq](s S) (int8, error) {
	if len(s) == 0 {
		return 0, &strconv.NumError{Func: "ParseInt8", Num: "", Err: strconv.ErrSyntax}
	}

	neg := false
	i := 0
	switch s[0] {
	case '-':
		neg = true
		i++
	case '+':
		i++
	}
	if i == len(s) {
		return 0, &strconv.NumError{Func: "ParseInt8", Num: string(s), Err: strconv.ErrSyntax}
	}

	if len(s)-i <= 3 {
		var n uint16
		for ; i < len(s); i++ {
			c := s[i] - '0'
			if c > 9 {
				return 0, &strconv.NumError{Func: "ParseInt8", Num: string(s), Err: strconv.ErrSyntax}
			}
			n = n*10 + uint16(c)
		}
		if neg {
			if n > 128 {
				return 0, &strconv.NumError{Func: "ParseInt8", Num: string(s), Err: strconv.ErrRange}
			}
			if n == 128 {
				return math.MinInt8, nil
			}
			return -int8(n), nil
		}
		if n > math.MaxInt8 {
			return 0, &strconv.NumError{Func: "ParseInt8", Num: string(s), Err: strconv.ErrRange}
		}
		return int8(n), nil
	}

	n, err := parseInteger(s, kindInt8, math.MaxInt8)
	return int8(n), err
}

// ParseUint32 is ParseUint for a uint32.
func ParseUint32[S byteSeq](s S) (uint32, error) {
	n, err := parseInteger(s, kindUint32, math.MaxUint32)
	return uint32(n), err
}

// ParseUint16 is ParseUint for a uint16.
func ParseUint16[S byteSeq](s S) (uint16, error) {
	n, err := parseInteger(s, kindUint16, math.MaxUint16)
	return uint16(n), err
}

// ParseUint8 is ParseUint for a uint8.
func ParseUint8[S byteSeq](s S) (uint8, error) {
	if len(s) == 0 {
		return 0, &strconv.NumError{Func: "ParseUint8", Num: "", Err: strconv.ErrSyntax}
	}

	if len(s) <= 3 {
		var n uint16
		for i := range len(s) {
			c := s[i] - '0'
			if c > 9 {
				return 0, &strconv.NumError{Func: "ParseUint8", Num: string(s), Err: strconv.ErrSyntax}
			}
			n = n*10 + uint16(c)
		}
		if n > math.MaxUint8 {
			return 0, &strconv.NumError{Func: "ParseUint8", Num: string(s), Err: strconv.ErrRange}
		}
		return uint8(n), nil
	}

	n, err := parseInteger(s, kindUint8, math.MaxUint8)
	return uint8(n), err
}

// isEightDigits is exact: a lane >= 0xFA can carry into its neighbor but fails its own high-nibble test.
func isEightDigits(w uint64) bool {
	const (
		highNibbles = 0xF0F0F0F0F0F0F0F0
		sixes       = 0x0606060606060606
		threes      = 0x3333333333333333
	)
	return (w&highNibbles)|((w+sixes)&highNibbles)>>4 == threes
}

// isFourDigits is isEightDigits for four bytes.
func isFourDigits(w uint32) bool {
	const (
		highNibbles = 0xF0F0F0F0
		sixes       = 0x06060606
		threes      = 0x33333333
	)
	return (w&highNibbles)|((w+sixes)&highNibbles)>>4 == threes
}

// parse8Digits converts 8 digit bytes to a value; every lane must be a digit.
func parse8Digits(w uint64) uint64 {
	const (
		pairMask = 0x000000FF000000FF
		mul1     = 100 + (1000000 << 32)
		mul2     = 1 + (10000 << 32)
	)
	w -= digitZeros
	w = w*10 + w>>8
	return ((w&pairMask)*mul1 + (w>>16&pairMask)*mul2) >> 32
}

// parse8Lanes is parse8Digits for lanes that hold the values of the digits and not their bytes.
func parse8Lanes(w uint64) uint64 {
	const (
		pairMask = 0x000000FF000000FF
		mul1     = 100 + (1000000 << 32)
		mul2     = 1 + (10000 << 32)
	)
	w = w*10 + w>>8
	return ((w&pairMask)*mul1 + (w>>16&pairMask)*mul2) >> 32
}

// fourZeros is '0' in each lane of a 4-byte window.
const fourZeros = 0x30303030

// tailLanes[n] keeps the last n lanes of a word, which are its n last digits, and clears the
// ones before them: a word that ends an input starts with digits that the word before it had.
var tailLanes = [16]uint64{
	1: 0xFF << 56, 2: 0xFFFF << 48, 3: 0xFFFFFF << 40, 4: 0xFFFFFFFF << 32,
	5: 0xFFFFFFFFFF << 24, 6: 0xFFFFFFFFFFFF << 16, 7: 0xFFFFFFFFFFFFFF << 8, 8: 0xFFFFFFFFFFFFFFFF,
}

// lanes4to7 has the values of k digits, 4 to 7 of them, in the top k lanes of a word, behind
// zeros: lo is the window of their first four and hi that of their last four, which hold the
// same digits where they overlap. hi takes the top four lanes, and lo is shifted to end where
// hi does, so that the lanes they share get the same value twice. This is one shift by a count
// that depends on k, where putting the windows side by side first and '0's below them took
// three.
func lanes4to7(lo, hi uint32, k int) uint64 {
	return uint64(lo-fourZeros)<<(8*uint(8-k)) | uint64(hi-fourZeros)<<32
}

// intKind is the parser that parseInteger reads for. Its lowest bit is set for a signed one.
type intKind uint8

const (
	kindUint64 intKind = iota << 1
	kindUint
	kindUint32
	kindUint16
	kindUint8

	kindSigned intKind = 1
	kindInt64          = kindUint64 | kindSigned
	kindInt            = kindUint | kindSigned
	kindInt32          = kindUint32 | kindSigned
	kindInt16          = kindUint16 | kindSigned
	kindInt8           = kindUint8 | kindSigned
)

// parseInteger parses s into an integer of at most maxRange and, for a signed kind, of at least
// -maxRange-1, as strconv.ParseUint and strconv.ParseInt do in base 10 but for the zero result of
// an error. It returns the two's-complement bits, which each parser above converts to its own
// type: they are plain forwarding calls to this one body.
//
// The body holds what nearly every input is, 1 to 20 digits or a sign and up to 8, and the
// errors of such an input, which it makes where it ends. It calls nothing before that, so that
// it keeps none of its arguments for after a call.
func parseInteger[S byteSeq](s S, kind intKind, maxRange uint64) (uint64, error) {
	if kind&kindSigned != 0 && len(s) > 0 {
		// One test of the first byte tells the input that most are, which starts with a digit,
		// from one with a sign and from one that is no number.
		if c := s[0]; c-'0' > 9 {
			if len(s) == 1 || c != '-' && c != '+' {
				goto syntax
			}
			// The digits after a sign are read here and not below, from s[1:], where the words of an
			// input without a sign would wait for this test: up to 19, which a uint64 holds. More
			// of them are parseIntegerRest's.
			t := s[1:]
			k := len(t)
			if k > 19 {
				return parseIntegerRest(s, kind, maxRange, 1)
			}
			var n uint64
			var ok bool
			switch {
			case k < 4:
				n, ok = addDigits(t, 0, 0)
			case k < 8:
				lo, hi := load4(t, 0), load4(t, k-4)
				n, ok = parse8Lanes(lanes4to7(lo, hi, k)), isEightDigits(uint64(lo)|uint64(hi)<<32)
			case k == 8:
				w := swar.Load8(t, 0)
				n, ok = parse8Digits(w), isEightDigits(w)
			default:
				// 9 to 19 digits: one or two words, and a last one that starts with digits that
				// were read before it.
				w := swar.Load8(t, 0)
				n, ok = parse8Digits(w), isEightDigits(w)
				left := k - 8
				if left > 8 {
					w = swar.Load8(t, 8)
					n, ok = n*100000000+parse8Digits(w), ok && isEightDigits(w)
					left -= 8
				}
				w = swar.Load8(t, k-8)
				n, ok = n*pow10[left&15]+parse8Lanes((w-digitZeros)&tailLanes[left&15]), ok && isEightDigits(w)
			}
			if !ok {
				// A byte that is no digit, behind too few digits to be out of range first: see below.
				if pow10[k-1] > maxRange {
					return parseIntegerRest(s, kind, maxRange, 1)
				}
				goto syntax
			}
			if c == '-' {
				if n > maxRange+1 {
					goto tooBig
				}
				return -n, nil
			}
			if n > maxRange {
				goto tooBig
			}
			return n, nil
		}
	}

	// A uint64 holds 19 digits and the 20 of its largest values, so the range is checked once,
	// at the end.
	//
	// The helpers below are called in the condition of an if or inside an expression: a line
	// that is a call of an inlined helper and nothing else leaves a one-byte no-op behind, the
	// mark of where the call was.
	switch k := len(s); {
	case k < 4:
		// One to three digits in a straight line. A byte loop for them ends on a branch that
		// depends on their number, which a caller with inputs of mixed lengths has mispredicted
		// for it; here one and more than one are told apart, and the third digit is added
		// without a branch.
		if k == 0 {
			goto empty
		}
		d := uint64(s[0] - '0')
		if d > 9 {
			goto syntax
		}
		if k == 1 {
			return d, nil // 0 to 9 are in range of every type
		}
		// The last digit is s[k-1] for two and for three: of two it is the second one again.
		second, last := uint64(s[1]-'0'), uint64(s[k-1]-'0')
		if second > 9 || last > 9 {
			goto syntax // at most two digits stand before the byte, which are in range of every type
		}
		n := d*10 + second
		if k == 3 {
			n = n*10 + last
		}
		if n > maxRange {
			goto tooBig
		}
		return n, nil
	case k < 8:
		// 4 to 7 digits: two 4-byte windows that overlap, tested one after the other, as a byte
		// that is no digit mostly stands at the front, and then put into the top lanes of one
		// word.
		var lo, hi uint32
		var n uint64
		if lo = load4(s, 0); !isFourDigits(lo) {
			goto strayIn7
		}
		if hi = load4(s, k-4); !isFourDigits(hi) {
			goto strayIn7
		}
		if n = parse8Lanes(lanes4to7(lo, hi, k)); n > maxRange {
			goto tooBig
		}
		return n, nil
	case k == 8:
		// One word and nothing behind it, as a date without separators is.
		var w, n uint64
		if w = swar.Load8(s, 0); !isEightDigits(w) {
			goto stray
		}
		if n = parse8Digits(w); n > maxRange {
			goto tooBig
		}
		return n, nil
	case k < 16:
		// 9 to 15 digits: a word, and what stands behind it.
		var w, n uint64
		if w = swar.Load8(s, 0); !isEightDigits(w) {
			goto stray
		}
		if n = parse8Digits(w); k < 11 {
			// One or two more digits, as a time in seconds has, cost less a byte at a time.
			d := uint64(s[k-1] - '0')
			if d > 9 {
				goto stray
			}
			if k == 10 {
				c := uint64(s[8] - '0')
				if c > 9 {
					goto stray
				}
				n = n*10 + c
			}
			n = n*10 + d
		} else {
			// Three to seven are the last word, which starts with digits already read.
			if w = swar.Load8(s, k-8); !isEightDigits(w) {
				goto stray
			}
			n = n*pow10[(k-8)&7] + parse8Lanes((w-digitZeros)&tailLanes[(k-8)&7])
		}
		if n > maxRange {
			goto tooBig
		}
		return n, nil
	case k <= 20:
		// 16 to 20 digits: two words, and up to four digits behind them.
		var w, n uint64
		if w = swar.Load8(s, 0); !isEightDigits(w) {
			goto stray
		}
		if n, w = parse8Digits(w), swar.Load8(s, 8); !isEightDigits(w) {
			goto stray
		}
		n = n*100000000 + parse8Digits(w)
		if k >= 19 {
			if w = swar.Load8(s, k-8); !isEightDigits(w) {
				goto stray
			}
			if w = parse8Lanes((w - digitZeros) & tailLanes[(k-16)&7]); k == 20 {
				// The one length at which digits can leave a uint64.
				hi, lo := bits.Mul64(n, pow10[4])
				sum, carry := bits.Add64(lo, w, 0)
				if hi|carry != 0 {
					goto tooBig
				}
				n = sum
			} else {
				n = n*pow10[3] + w
			}
		} else if k > 16 {
			d := uint64(s[k-1] - '0')
			if d > 9 {
				goto stray
			}
			if k == 18 {
				c := uint64(s[16] - '0')
				if c > 9 {
					goto stray
				}
				n = n*10 + c
			}
			n = n*10 + d
		}
		if n > maxRange {
			goto tooBig
		}
		return n, nil
	}
	// Over 20 bytes, which are a number with zeros in front.
	return parseIntegerRest(s, kind, maxRange, 0)

strayIn7:
	// A byte that is no digit, in 4 to 7 bytes: behind at most six digits, which are in range of
	// every type of 32 bits and more.
	if maxRange >= 999999 {
		goto syntax
	}
stray:
	// A byte that is no digit, in 4 to 20 bytes. strconv reads the digits as the unsigned type of
	// the same width, and reports those above it before the byte behind them: this is a syntax
	// error for sure only where the digits before that byte are too few to be out of range.
	if d := uint(len(s) - 1); d >= uint(len(pow10)) || pow10[d] > maxRange {
		return parseIntegerRest(s, kind, maxRange, 0)
	}
	// ParseInt's errors are made here, with its name as the constant it is. Those of the other
	// parsers are made behind a call, which takes what it needs as its arguments: made here,
	// they would have the kind kept for after the allocation, by a store at the top of every
	// call of this function.
syntax:
	if kind == kindInt64 {
		return 0, &strconv.NumError{Func: "ParseInt", Num: string(s), Err: strconv.ErrSyntax}
	}
	return 0, numError(kind, s, strconv.ErrSyntax)
empty:
	if kind == kindInt64 {
		return 0, &strconv.NumError{Func: "ParseInt", Err: strconv.ErrSyntax}
	}
	return 0, emptyError(kind)
tooBig:
	if kind == kindInt64 {
		return 0, &strconv.NumError{Func: "ParseInt", Num: string(s), Err: strconv.ErrRange}
	}
	return 0, numError(kind, s, strconv.ErrRange)
}

// intError is the error of kind's parser for the input num. The name is stored in the arm of
// a switch, as the constant that it is there: the garbage collector, which while it marks has
// every store of a pointer reported to it, does not have to hear of one that points into the
// program's read-only data, and a name that was looked up in a table is a pointer like any
// other to the compiler. That is 0.4 ns of an error on average, and what a lone sign took the
// 16-bit, 32-bit and native parsers longer than the loops they replaced.
func intError(kind intKind, num string, err error) *strconv.NumError {
	e := &strconv.NumError{Num: num, Err: err}
	switch kind {
	case kindInt64:
		e.Func = "ParseInt"
	case kindUint64:
		e.Func = "ParseUint"
	case kindInt:
		e.Func = "ParseNativeInt"
	case kindUint:
		e.Func = "ParseNativeUint"
	case kindInt32:
		e.Func = "ParseInt32"
	case kindUint32:
		e.Func = "ParseUint32"
	case kindInt16:
		e.Func = "ParseInt16"
	case kindUint16:
		e.Func = "ParseUint16"
	case kindInt8:
		e.Func = "ParseInt8"
	default:
		e.Func = "ParseUint8"
	}
	return e
}

// emptyError is intError for an empty input, with the constant "" for it and not the input,
// which is as empty but keeps the bytes that it is cut from alive: the garbage collector hears
// neither of the name nor of the input. It is a call, as numError is, and not for ParseInt,
// whose error for an empty input parseInteger makes itself.
//
//go:noinline
func emptyError(kind intKind) *strconv.NumError {
	e := &strconv.NumError{Err: strconv.ErrSyntax}
	switch kind {
	case kindUint64:
		e.Func = "ParseUint"
	case kindInt:
		e.Func = "ParseNativeInt"
	case kindUint:
		e.Func = "ParseNativeUint"
	case kindInt32:
		e.Func = "ParseInt32"
	case kindUint32:
		e.Func = "ParseUint32"
	case kindInt16:
		e.Func = "ParseInt16"
	case kindUint16:
		e.Func = "ParseUint16"
	case kindInt8:
		e.Func = "ParseInt8"
	default:
		e.Func = "ParseUint8"
	}
	return e
}

// addDigits appends the digits s[i:] to n, and reports false at a byte that is not one. Its
// callers leave it too few of them to overflow.
func addDigits[S byteSeq](s S, i int, n uint64) (uint64, bool) {
	for ; i < len(s); i++ {
		c := s[i] - '0'
		if c > 9 {
			return n, false
		}
		n = n*10 + uint64(c)
	}
	return n, true
}

// numError is intError behind a call, so that parseInteger and parseIntegerRest do not have to
// keep its arguments for it.
//
//go:noinline
func numError[S byteSeq](kind intKind, s S, err error) error {
	return intError(kind, string(s), err)
}

// parseIntegerRest is strconv's reading of what parseInteger does not settle: an input of over 20
// bytes, or of over 19 behind a sign, which is a number with zeros in front, and one with a byte
// that is no digit behind enough digits to be out of range before it. i is 1 if s[0] is a sign,
// which parseInteger has found out, and else 0.
func parseIntegerRest[S byteSeq](s S, kind intKind, maxRange uint64, i int) (uint64, error) {
	neg, limit, digitsMax := false, maxRange, maxRange
	if kind&kindSigned != 0 {
		digitsMax = maxRange<<1 | 1 // the unsigned type of the same width
		if i != 0 && s[0] == '-' {
			neg = true
			limit++
		}
	}
	// 8 digits a word while they cannot overflow: 16 behind any number of zeros, which are not
	// counted. digits is never less than the digits that n has.
	var n uint64
	digits := 0
	for ; digits < 16 && len(s)-i >= 8; i += 8 {
		w := swar.Load8(s, i)
		if !isEightDigits(w) {
			break
		}
		if n = n*100000000 + parse8Digits(w); n != 0 {
			digits += 8
		}
	}
	// Then 3 to 7 last ones as a word that overlaps what was read, if that many fit as well.
	if left := len(s) - i; left >= 3 && left < 8 && len(s) >= 8 && digits+left <= 19 {
		seen := uint64(1)<<(8*uint(8-left)) - 1
		if w := swar.Load8(s, len(s)-8)&^seen | digitZeros&seen; isEightDigits(w) {
			n = n*pow10[left&7] + parse8Digits(w)
			i = len(s)
		}
	}
	// And one at a time, with a test of each from the nineteenth on.
	for ; i < len(s); i++ {
		c := s[i] - '0'
		if c > 9 {
			if n > digitsMax {
				return 0, numError(kind, s, strconv.ErrRange)
			}
			return 0, numError(kind, s, strconv.ErrSyntax)
		}
		d := uint64(c)
		if digits >= 19 && (n > maxUint64Cutoff || (n == maxUint64Cutoff && d > maxUint64Cutlim)) {
			return 0, numError(kind, s, strconv.ErrRange)
		}
		n = n*10 + d
		digits++
	}
	if n > limit {
		return 0, numError(kind, s, strconv.ErrRange)
	}
	if neg {
		n = -n
	}
	return n, nil
}

// Exact powers of ten per type (5^22 < 2^53, 5^10 < 2^24), for Clinger's fast path.
var (
	float64pow10 = [...]float64{1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22}
	float32pow10 = [...]float32{1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10}
)

const (
	maxExactMantissa64 = 1 << 53
	maxExactMantissa32 = 1 << 24
	maxParsedExp       = 1 << 50

	// A 64-bit mantissa times 10^exp is 0 below minDecimalExp and infinite above maxDecimalExp.
	minDecimalExp = -342
	maxDecimalExp = 308

	// strconv reads up to maxRawLen bytes right (it keeps 800 digits).
	maxRawLen = 700
)

// parseExp reads the exponent in s[i:], clamped to ±maxParsedExp, which no digit count can offset.
func parseExp[S byteSeq](s S, i int) (int64, bool) {
	sign := int64(1)
	if i < len(s) {
		switch s[i] {
		case '-':
			sign = -1
			i++
		case '+':
			i++
		}
	}
	if i == len(s) {
		return 0, false
	}
	var exp int64
	for ; i < len(s); i++ {
		c := s[i] - '0'
		if c > 9 {
			return 0, false
		}
		exp = min(exp*10+int64(c), maxParsedExp)
	}
	return sign * exp, true
}

func parseFloat[S byteSeq](fn string, bitSize int, s S) (float64, error) {
	if len(s) == 0 {
		return 0, &strconv.NumError{Func: fn, Num: "", Err: strconv.ErrSyntax}
	}
	i := 0
	neg := false
	switch s[0] {
	case '-':
		neg = true
		i++
	case '+':
		i++
	}
	if i == len(s) {
		return 0, &strconv.NumError{Func: fn, Num: string(s), Err: strconv.ErrSyntax}
	}
	start := i

	// Once the mantissa reaches maxUint64Cutoff it is a prefix: later integer digits shift the
	// exponent, fractional ones are ignored.
	var mantissa uint64
	var exp10 int
	digits := 0
	truncated := false
	for i < len(s) {
		c := s[i] - '0'
		if c > 9 {
			break
		}
		if mantissa < maxUint64Cutoff {
			mantissa = mantissa*10 + uint64(c)
		} else {
			exp10++
			truncated = truncated || c != 0
		}
		digits++
		i++
	}

	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) {
			c := s[i] - '0'
			if c > 9 {
				break
			}
			if mantissa < maxUint64Cutoff {
				mantissa = mantissa*10 + uint64(c)
				exp10--
			} else {
				truncated = truncated || c != 0
			}
			digits++
			i++
		}
	}

	if digits == 0 {
		return 0, &strconv.NumError{Func: fn, Num: string(s), Err: strconv.ErrSyntax}
	}

	var exp int64
	if i < len(s) {
		var ok bool
		if s[i] == 'e' || s[i] == 'E' {
			exp, ok = parseExp(s, i+1)
		}
		if !ok {
			return 0, &strconv.NumError{Func: fn, Num: string(s), Err: strconv.ErrSyntax}
		}
	}
	exp += int64(exp10)

	if mantissa == 0 {
		if neg {
			return math.Copysign(0, -1), nil
		}
		return 0, nil
	}

	var f float64
	switch {
	case bitSize == 64 && exactFloat64(mantissa, exp):
		f = scale64(mantissa, exp)
	case exp < minDecimalExp:
		f = 0
	case exp > maxDecimalExp:
		f = math.Inf(1)
	case truncated:
		f = parseSlow(bitSize, s, start)
	default:
		var ok bool
		if f, ok = roundExact(mantissa, exp, bitSize); !ok {
			f = parseSlow(bitSize, s, start)
		}
	}
	if f > math.MaxFloat64 {
		return 0, &strconv.NumError{Func: fn, Num: string(s), Err: strconv.ErrRange}
	}
	if neg {
		f = -f
	}
	return f, nil
}

func roundExact(mantissa uint64, exp int64, bitSize int) (float64, bool) {
	if bitSize == 32 {
		if f, ok := scale32(mantissa, exp); ok {
			return f, true
		}
	}
	return exactDyadic(mantissa, exp, bitSize)
}

func parseSlow[S byteSeq](bitSize int, s S, start int) float64 {
	if len(s) <= maxRawLen {
		return parseNormalized(bitSize, unsafeconv.Bytes(s[start:]))
	}
	return parseLong(bitSize, s)
}

// A halfway point between floats has at most 767 digits, so 768 plus a sticky one settle the rounding.
const maxSlowDigits = 768

func parseLong[S byteSeq](bitSize int, s S) float64 {
	var buf [maxSlowDigits + 32]byte
	k, sticky, exp := longDigits(s, buf[:maxSlowDigits])
	text := buf[:k]
	if sticky {
		text, exp = append(text, '1'), exp-1
	}
	text = strconv.AppendInt(append(text, 'e'), exp, 10)
	return parseNormalized(bitSize, text)
}

// parseNormalized parses text strconv reads right; strconv keeps no reference to it,
// and a range error gives +Inf.
func parseNormalized(bitSize int, text []byte) float64 {
	f, err := strconv.ParseFloat(unsafeconv.UnsafeString(text), bitSize)
	if err != nil {
		return math.Inf(1)
	}
	return f
}

// longDigits copies the first len(buf) significant digits of the valid number s into buf,
// returning their count, whether a nonzero digit followed, and the exponent.
func longDigits[S byteSeq](s S, buf []byte) (int, bool, int64) {
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i++
	}
	n, seen, frac := 0, 0, 0
	sticky, point := false, false
	for ; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			point = true
			continue
		}
		if c-'0' > 9 {
			break
		}
		if point {
			frac++
		}
		if seen == 0 && c == '0' {
			continue
		}
		seen++
		if n < len(buf) {
			buf[n] = c
			n++
		} else if c != '0' {
			sticky = true
		}
	}
	var exp int64
	if i < len(s) {
		exp, _ = parseExp(s, i+1)
	}
	return n, sticky, exp - int64(frac) + int64(seen-n)
}

func exactFloat64(mantissa uint64, exp int64) bool {
	return mantissa <= maxExactMantissa64 && exp > -int64(len(float64pow10)) && exp < int64(len(float64pow10))
}

func scale64(mantissa uint64, exp int64) float64 {
	f := float64(mantissa)
	switch {
	case exp > 0:
		f *= float64pow10[exp]
	case exp < 0:
		f /= float64pow10[-exp]
	}
	return f
}

func scale32(mantissa uint64, exp int64) (float64, bool) {
	if mantissa <= maxExactMantissa32 && exp > -int64(len(float32pow10)) && exp < int64(len(float32pow10)) {
		f := float32(mantissa)
		switch {
		case exp > 0:
			f *= float32pow10[exp]
		case exp < 0:
			f /= float32pow10[-exp]
		}
		return float64(f), true
	}
	if exactFloat64(mantissa, exp) {
		// A second rounding is exact, except at a float32 halfway point: the decimal may lie either side.
		f := scale64(mantissa, exp)
		const halfway = 1 << 28 // the 29 mantissa bits a float32 drops, half set
		if math.Float64bits(f)&(1<<29-1) != halfway {
			return float64(float32(f)), true
		}
	}
	return 0, false
}

// exactDyadic rounds mantissa * 10^exp when it is an integer times 2^exp: float halfway points,
// integers past 2^53, zero-padded decimals.
func exactDyadic(mantissa uint64, exp int64, bitSize int) (float64, bool) {
	var u uint64
	switch {
	case exp >= 0 && exp < int64(len(pow10)):
		hi, lo := bits.Mul64(mantissa, pow10[exp]>>exp)
		if hi != 0 {
			return 0, false
		}
		u = lo
	case exp < 0 && -exp < int64(len(pow10)):
		p5 := pow10[-exp] >> -exp
		if mantissa%5 != 0 || mantissa%p5 != 0 {
			return 0, false
		}
		u = mantissa / p5
	default:
		return 0, false
	}
	f := float64(u)
	if bitSize == 32 {
		f = roundBits(u, 24) // float32(u) rounds twice on 32-bit targets
	}
	if exp >= 0 {
		return f * float64(uint64(1)<<exp), true
	}
	return f / float64(uint64(1)<<-exp), true
}

func roundBits(u uint64, n int) float64 {
	extra := bits.Len64(u) - n
	if extra <= 0 {
		return float64(u)
	}
	m := u >> extra
	rest := u & (1<<extra - 1)
	if half := uint64(1) << (extra - 1); rest > half || (rest == half && m&1 != 0) {
		m++
	}
	return float64(m) * float64(uint64(1)<<extra)
}

// ParseFloat64 is strconv.ParseFloat for decimal input only; on overflow it returns 0 and an error,
// not ±Inf. With over 800 digits before the point it rounds correctly where strconv does not.
func ParseFloat64[S byteSeq](s S) (float64, error) {
	return parseFloat[S]("ParseFloat64", 64, s)
}

// ParseFloat32 is ParseFloat64 for float32, rounded once from the decimal.
func ParseFloat32[S byteSeq](s S) (float32, error) {
	f, err := parseFloat[S]("ParseFloat32", 32, s)
	return float32(f), err
}
