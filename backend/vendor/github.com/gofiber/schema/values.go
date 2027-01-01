package schema

import (
	"errors"
	"hash/maphash"
	"mime/multipart"
	"slices"
)

// errValuesLength is returned by DecodeValues for keys and values of
// different lengths.
var errValuesLength = errors.New("schema: keys and values differ in length")

const (
	// maxInlinePairs is how many pairs DecodeValues groups in arrays on its own
	// stack. More pairs are grouped in an array of indexPool or, past
	// maxPooledPairs, in one allocated for the call.
	maxInlinePairs = 32
	// maxScanPairs is how many pairs are grouped by comparing each key with the
	// keys before it. For so few, hashing the keys for a table costs more than
	// comparing them.
	maxScanPairs = 8
)

// source is what a decode reads the values of a key from. It holds the map
// Decode was given, or the pairs DecodeValues was given, grouped by key, and
// the files whose keys come first among the pairs. It is a struct because the
// compiler cannot see into a method call on an interface, and a DecodeValues
// call's index, held on its stack, would escape through one.
type source struct {
	m     map[string][]string
	pairs *pairIndex
	files map[string][]*multipart.FileHeader
}

// lookup returns the values of key as far as the required-key checks read them,
// which is whether there are any and what the last one is. From a map it
// returns all of them, and from pairs only the last, which saves gathering
// them. It reports whether src has the key.
func (src *source) lookup(key string) ([]string, bool) {
	if src.pairs != nil {
		if i := src.pairs.find(key); i >= src.pairs.files {
			l := src.pairs.last[i]
			return src.pairs.values[l : l+1 : l+1], true
		} else if i >= 0 {
			return valuesOfFileKey(src.files[key]), true
		}
		return nil, false
	}
	v, ok := src.m[key]
	return v, ok
}

// pairIndex groups key/value pairs by key without building a map. It hashes the
// keys into an open-addressing table that holds the first pair of each key, or
// for a few pairs compares each key with the keys before it. Each pair links to
// the next with the same key. A key's values are the values of its pairs. For a
// single pair or a run of adjacent ones they are a subslice of values, and for
// any other pattern they are gathered into a buffer of the caller's.
//
// The keys come from the request, so the table hashes them as a Go map would,
// with a seed drawn per process (see pairSeed). It hashes them exactly, as they
// are grouped. No choice of keys can then pile them onto one slot.
//
// DecodeValues sets the slices on the pairIndex where it lies, and the methods
// store only integers, into those slices and mask. If a method stored a slice
// through its pointer, the compiler would count that as a store to the heap and
// move the arrays DecodeValues keeps on its stack there too.
type pairIndex struct {
	keys, values []string
	// table holds, for each key, its first pair plus one, so that 0 marks a
	// free slot. It is a power of two long and at most half full, and nil for
	// maxScanPairs pairs or fewer.
	table []int32
	// next holds, for each pair, the next pair with the same key plus one, or 0
	// for its key's last pair.
	next []int32
	// last holds, for a key's first pair, the key's last pair, and -1 for every
	// other pair.
	last []int32
	mask uint64
	// files is how many pairs, from the first, are the keys of multipart files.
	// Their values are those valuesOfFileKey gives; see withFileKeys.
	files int
}

// pairSeed seeds the hash of pairIndex. Without it, an attacker could predict
// the hash and send enough colliding keys to make every insert probe past all
// the keys before it, which is quadratic in their number. The same would happen
// under a hash that makes distinct keys collide by construction, as a
// case-folding one does for keys that differ only in case.
var pairSeed = maphash.MakeSeed()

// pairHash is the hash pairIndex keeps key under, and pairHashBytes is the same
// hash of a key held in a byte slice.
func pairHash(key string) uint64 { return maphash.String(pairSeed, key) }

func pairHashBytes(key []byte) uint64 { return maphash.Bytes(pairSeed, key) }

// indexSize returns the table length that indexes n pairs.
func indexSize(n int) int {
	size := 2
	for size < 2*n {
		size *= 2
	}
	return size
}

// index fills in the index of the pairs p.keys[i]=p.values[i], kept in p.table,
// p.next and p.last. All three must be zeroed. p.table must be
// indexSize(len(p.keys)) long, or nil for maxScanPairs pairs or fewer, and the
// other two len(p.keys) long.
func (p *pairIndex) index() {
	if p.table == nil {
		p.scan()
		return
	}
	p.mask = uint64(len(p.table) - 1)
	p.build()
}

// scan fills in the index of p's pairs by comparing each key with the first
// pairs before it, which suits only a few pairs.
func (p *pairIndex) scan() {
	keys := p.keys
	for i, key := range keys {
		p.last[i] = int32(i) //nolint:gosec // G115 - bounded by the number of pairs
		for first := range i {
			if p.last[first] >= 0 && keys[first] == key {
				p.next[p.last[first]] = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
				p.last[first] = int32(i)             //nolint:gosec // G115 - bounded by the number of pairs
				p.last[i] = -1
				break
			}
		}
	}
}

// build fills in the index of p's pairs through the hash table.
func (p *pairIndex) build() {
	keys := p.keys
	for i, key := range keys {
		for j := pairHash(key) & p.mask; ; j = (j + 1) & p.mask {
			e := p.table[j]
			if e == 0 {
				p.table[j] = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
				p.last[i] = int32(i)      //nolint:gosec // G115 - bounded by the number of pairs
				break
			}
			if first := e - 1; keys[first] == key {
				p.next[p.last[first]] = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
				p.last[first] = int32(i)             //nolint:gosec // G115 - bounded by the number of pairs
				p.last[i] = -1
				break
			}
		}
	}
}

// first reports whether pair i is the first pair of its key.
func (p *pairIndex) first(i int) bool {
	return p.last[i] >= 0
}

// find returns the first pair of key, or -1 when no pair has it.
func (p *pairIndex) find(key string) int {
	if p.table == nil {
		for first, k := range p.keys {
			if p.last[first] >= 0 && k == key {
				return first
			}
		}
		return -1
	}
	for j := pairHash(key) & p.mask; ; j = (j + 1) & p.mask {
		e := p.table[j]
		if e == 0 {
			return -1
		}
		if first := int(e - 1); p.keys[first] == key {
			return first
		}
	}
}

// findBytes is find for a key held in a byte slice.
func (p *pairIndex) findBytes(key []byte) int {
	if p.table == nil {
		for first, k := range p.keys {
			if p.last[first] >= 0 && k == string(key) {
				return first
			}
		}
		return -1
	}
	for j := pairHashBytes(key) & p.mask; ; j = (j + 1) & p.mask {
		e := p.table[j]
		if e == 0 {
			return -1
		}
		if first := int(e - 1); p.keys[first] == string(key) {
			return first
		}
	}
}

// group returns the values of the key whose first pair is i, capped at their
// length. They are a subslice of values when the key's pairs are adjacent, and
// otherwise appended to scratch.
func (p *pairIndex) group(i int, scratch []string) []string {
	end := i
	for n := p.next[end]; n != 0; n = p.next[end] {
		if int(n-1) != end+1 {
			for {
				scratch = append(scratch, p.values[i])
				n := p.next[i]
				if n == 0 {
					return slices.Clip(scratch)
				}
				i = int(n - 1)
			}
		}
		end++
	}
	return p.values[i : end+1 : end+1]
}
