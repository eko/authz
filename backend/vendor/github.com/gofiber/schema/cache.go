// Copyright 2012 The Gorilla Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package schema

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	utilstrings "github.com/gofiber/utils/v2/strings"
	"github.com/gofiber/utils/v2/swar"
)

const maxParserIndex = 1000

// maxDirectKeyLen is the size of the stack buffers that keys are case-folded or
// assembled in for a map probe. Longer keys take a path that allocates.
const maxDirectKeyLen = 64

// maxDirectPaths caps the nested entries precomputed per struct type. Structs
// that hold many others at several levels multiply the dotted chains, and
// without a cap build time and retained memory grow exponentially. Excess keys
// use the generic parser.
const maxDirectPaths = 512

// maxPathReserve caps the hop and part slices the parser reserves from a path's
// separator count. That count comes from a key nothing has validated yet, so
// without a cap a key of mostly separators could claim megabytes before its
// first segment is rejected. Appending past the reservation still works, and
// real paths are a few segments deep.
const maxPathReserve = 16

// maxPathDepth caps the fields one path names. Decoding recurses per level, and
// nothing else limits the depth for a type that contains itself.
const maxPathDepth = 64

var (
	errInvalidPath   = errors.New("schema: invalid path")
	errIndexTooLarge = errors.New("schema: index exceeds parser limit")
	errPathTooDeep   = errors.New("schema: path exceeds depth limit")
)

// newCache returns a new cache.
func newCache() *cache {
	c := cache{
		tag: "schema",
	}
	return &c
}

// cache caches meta-data about a struct.
type cache struct {
	l sync.RWMutex // serializes configuration writes (tag, regconv)
	m sync.Map     // map[reflect.Type]cacheEntry
	// regconv holds the registered converters as an immutable map published
	// atomically. registerConverter replaces the whole map (copy-on-write under
	// l), so readers never touch a map that is being written.
	regconv atomic.Pointer[converterRegistry]
	tag     string
	exact   bool // ExactNames, written under l like tag
	// gen is incremented (under l) before a configuration change clears m.
	// Cached entries are tagged with the generation they were built under and
	// ignored on a mismatch. Any call that starts after a reconfiguration
	// returns therefore sees the new configuration, even if a racing build
	// stored a stale entry after the clear.
	gen atomic.Uint64
	// slots is a cache in front of m in which a type takes one of two slots,
	// both indexed by the address of its type's descriptor (addrSlot and
	// addrSlot2). A hit costs a few loads and compares. Hashing m's interface
	// keys was the largest part of what Decode paid to find a type's metadata.
	// Entries are m's own, generation included, so a stale entry only falls
	// through to m, and so does a type whose two slots other types hold.
	slots [typeCacheSlots]atomic.Pointer[cacheEntry]
}

// typeCacheSlots is the size of cache.slots, a power of two so that a mask
// finds a slot without a division.
const typeCacheSlots = 32

// typeSlot returns the first cache.slots index t may take. The converter
// registry's filter uses it too.
func typeSlot(t reflect.Type) uintptr {
	return addrSlot(typeAddr(t))
}

// addrSlot returns the first index of the type at addr. It is bits of the
// address, as cheap to find as an index can be.
func addrSlot(addr uintptr) uintptr {
	return addr >> 4 & (typeCacheSlots - 1)
}

// addrSlot2 returns the second index of the type at addr. A type takes it when
// another type's live entry holds its first, so that neither of two types
// sharing a first slot looks itself up in the map on every call. A lookup tries
// it only after a miss in the first. Where the two indexes match, the type has
// one slot.
//
// The index is bits of the address, past the four that alignment leaves zero,
// mixed by two multiplications by 2^64 divided by the golden ratio. Types can
// lie at a regular stride, as the linker lays them out and as reflect allocates
// the ones it makes at run time. The address's own bits then give only some of
// the first indices: half at a stride of 96 bytes, and a single one at strides
// of 512 bytes and more. The second index spreads them over the slots as types
// at random addresses would be.
func addrSlot2(addr uintptr) uintptr {
	h := uint64(addr>>4) * 0x9e3779b97f4a7c15
	h ^= h >> 32
	h *= 0x9e3779b97f4a7c15
	return uintptr(h >> 59)
}

// typeAddr returns the address of t's type descriptor. Each type has one
// descriptor, so its address tells types apart as t itself does, in one word.
// It is the data word of the reflect.Type interface, read directly because
// reflect.ValueOf(t).Pointer() costs several times as much.
func typeAddr(t reflect.Type) uintptr {
	return (*[2]uintptr)(unsafe.Pointer(&t))[1]
}

// typeBit returns one of 64 bits for the type at addr. A set of types uses it
// to tell which types it may hold before it is searched.
func typeBit(addr uintptr) uint64 {
	return 1 << (addr >> 4 & 63)
}

// cacheEntry tags a structInfo with its type and the configuration generation
// it was built under. Entries are stored by pointer in c.m, as the encoder does
// with encPlan, and in c.slots.
type cacheEntry struct {
	info *structInfo
	typ  reflect.Type
	// addr is typeAddr(typ). A lookup compares it in one word, where comparing
	// typ, an interface, would go through the runtime.
	addr uintptr
	gen  uint64
}

type converterRegistry struct {
	m map[reflect.Type]*valueConverter
	// slots has bit typeSlot(t) set for every registered t. A clear bit skips
	// the lookup in m.
	slots uint64
}

// slots must hold a bit for each of typeCacheSlots.
const _ = uint8(64 - typeCacheSlots)

// registerConverter registers a converter function for a custom type.
func (c *cache) registerConverter(value any, converterFunc Converter) {
	var vc *valueConverter
	if converterFunc != nil {
		vc = &valueConverter{plain: converterFunc}
	}
	c.storeConverter(value, vc)
}

// registerConverterE registers an error-returning converter function for a
// custom type.
func (c *cache) registerConverterE(value any, converterFunc ConverterE) {
	var vc *valueConverter
	if converterFunc != nil {
		vc = &valueConverter{withErr: converterFunc}
	}
	c.storeConverter(value, vc)
}

// storeConverter publishes vc as the converter of value's type, replacing any
// converter of either kind registered for it before. A nil vc is stored as is,
// so a nil function reads back as no converter, as it always has.
func (c *cache) storeConverter(value any, vc *valueConverter) {
	c.l.Lock()
	t := reflect.TypeOf(value)
	next := &converterRegistry{m: make(map[reflect.Type]*valueConverter)}
	if prev := c.regconv.Load(); prev != nil {
		maps.Copy(next.m, prev.m)
		next.slots = prev.slots
	}
	next.m[t] = vc
	next.slots |= 1 << typeSlot(t)
	c.regconv.Store(next)
	c.reset()
	c.l.Unlock()
}

// parsePath parses a path in dotted notation verifying that it is a valid
// path to a struct field.
//
// It returns "path parts" which contain indices to fields to be used by
// reflect.Value.FieldByString(). Multiple parts are required for slices of
// structs.
func (c *cache) parsePath(p string, t reflect.Type) ([]pathPart, error) {
	if t.Kind() != reflect.Struct {
		return nil, errInvalidPath
	}
	return c.parsePathInfo(p, c.get(t))
}

// parsePathInfo is parsePath with the root struct's info already resolved, so
// that Decode looks it up once per call and not for each key. The parsed-path
// cache lives on that structInfo, keyed by the plain path string, which hashes
// much cheaper than a composite key.
func (c *cache) parsePathInfo(p string, rootInfo *structInfo) ([]pathPart, error) {
	// Fast path: probe the precomputed direct paths, whose index matches the
	// key case-insensitively in one probe, as the fields do.
	if rootInfo.directIndex.len > 0 {
		if parts, ok := rootInfo.directIndex.lookup(p); ok {
			return parts, nil
		}
		// Every field a bare alias can reach is in the direct paths
		// (buildDirectPaths adds the flat aliases before the cap can
		// truncate anything), and the probe matched the key folded, so a
		// dotless miss names no field.
		if strings.IndexByte(p, '.') < 0 {
			return nil, errInvalidPath
		}
	}

	if cached, ok := rootInfo.paths.load(p); ok {
		return cached, nil
	}

	if rootInfo.hasMapFields {
		if i := strings.IndexByte(p, '.'); i > 0 && i+1 < len(p) {
			if f := rootInfo.get(p[:i]); f != nil && f.mapRoot != nil {
				return f.mapRoot, nil
			}
		}
	}

	struc := rootInfo
	var t reflect.Type
	var field *fieldInfo
	var index64 int64
	// A path yields at most one hop and one part per segment. The hops of
	// every part share one backing array, cut into capped slices as the
	// parts are emitted.
	var parts []pathPart
	var hopBuf []pathHop
	hopStart := 0
	// Only paths spelled as declared (alias or its lower case, plain indexes) are cached.
	canonical := true
	for keyStart, depth := 0, 0; ; depth++ {
		if depth == maxPathDepth {
			return nil, errPathTooDeep
		}
		keyEnd, segment, err := nextPathSegment(p, keyStart)
		if err != nil {
			return nil, errInvalidPath
		}
		if field = struc.get(segment); field == nil {
			return nil, errInvalidPath
		}
		if segment != field.alias && segment != field.aliasLower {
			canonical = false
		}
		if parts == nil {
			segments := min(strings.Count(p, ".")+1, maxPathReserve)
			parts = make([]pathPart, 0, segments)
			hopBuf = make([]pathHop, 0, segments)
		}
		// Valid field. Append the hop; the field's index chain was resolved
		// when the structInfo was built, so the decoder walks plain indices
		// instead of repeating FieldByName lookups on every Decode call.
		hopBuf = append(hopBuf, pathHop{index: field.index, ensure: struc.anonymousPtrFields})
		if field.mapValue != nil {
			// The rest of the path is a key of this map field, kept exactly
			// as sent. Keys are chosen by the client, so this path is not
			// cached: caching it would keep every key ever sent for the life
			// of the process.
			keyStart = keyEnd + 1
			if keyStart >= len(p) {
				return nil, errInvalidPath
			}
			hops := hopBuf[hopStart:len(hopBuf):len(hopBuf)]
			return append(parts, pathPart{
				hops:      hops,
				field:     field,
				index:     -1,
				soleIndex: soleHopIndex(hops),
				keyStart:  int32(keyStart),
			}), nil
		}
		if field.takesIndex() {
			// Parse a special case: slices of structs.
			// i+1 must be the slice index.
			//
			// Now that struct can implements TextUnmarshaler interface,
			// we don't need to force the struct's fields to appear in the path.
			// So checking i+2 is not necessary anymore.
			// We can skip this part if the type is multipart.FileHeader. It is another special case too.
			keyStart = keyEnd + 1
			if keyStart >= len(p) {
				return nil, errInvalidPath
			}
			keyEnd, segment, err = nextPathSegment(p, keyStart)
			if err != nil {
				return nil, errInvalidPath
			}
			// A negative index would wrap to a large one where int is 32 bits.
			if index64, err = utils.ParseInt(segment); err != nil || index64 < 0 {
				return nil, errInvalidPath
			}
			if index64 > maxParserIndex {
				return nil, errIndexTooLarge
			}
			if c := segment[0]; c == '+' || c == '-' || (c == '0' && len(segment) > 1) {
				canonical = false
			}
			hops := hopBuf[hopStart:len(hopBuf):len(hopBuf)]
			hopStart = len(hopBuf)
			parts = append(parts, pathPart{
				hops:      hops,
				field:     field,
				index:     int(index64),
				soleIndex: soleHopIndex(hops),
				checks:    c.elementChecksAt(field),
			})

			// Get the next struct type, dropping ptrs.
			if field.typ.Kind() == reflect.Pointer {
				t = field.typ.Elem()
			} else {
				t = field.typ
			}
			if t.Kind() == reflect.Slice {
				t = t.Elem()
				if t.Kind() == reflect.Pointer {
					t = t.Elem()
				}
			}
		} else if field.typ.Kind() == reflect.Pointer {
			t = field.typ.Elem()
		} else {
			t = field.typ
		}

		if keyEnd == len(p) {
			break
		}
		keyStart = keyEnd + 1
		if keyStart >= len(p) {
			return nil, errInvalidPath
		}
		if t.Kind() != reflect.Struct || field.whole {
			return nil, errInvalidPath
		}
		struc = c.get(t)
	}
	// Add the remaining. A part without hops means the path terminated at a
	// slice index ("a.0"), so the decoder receives a slice element there.
	hops := hopBuf[hopStart:len(hopBuf):len(hopBuf)]
	parts = append(parts, pathPart{
		hops:      hops,
		field:     field,
		index:     -1,
		soleIndex: soleHopIndex(hops),
		elem:      len(hops) == 0,
	})

	if !canonical || len(p) > maxCachedPathLen || rootInfo.paths.full() {
		return parts, nil
	}
	// Detach the key: callers may pass strings aliasing reused request buffers.
	cost := len(p) + cap(parts)*int(unsafe.Sizeof(pathPart{})) + cap(hopBuf)*int(unsafe.Sizeof(pathHop{}))
	cached, _ := rootInfo.paths.loadOrStore(strings.Clone(p), parts, cost)
	return cached, nil
}

// otherSpelling reports whether key names a field in a spelling that ExactNames
// refuses.
func (c *cache) otherSpelling(key string, info *structInfo) bool {
	parts, err := c.parsePathInfo(key, info)
	return err == nil && c.spelledOther(key, parts, info)
}

// spelledOther is otherSpelling for a key parsePathInfo resolved to parts.
func (c *cache) spelledOther(key string, parts []pathPart, info *structInfo) bool {
	if strings.IndexByte(key, '.') < 0 { // the field parsePathInfo found is the only segment
		f := parts[len(parts)-1].field
		return f.promotes() || f.tagged && key != f.alias
	}
	return !c.spelledExactly(key, info)
}

// spelledExactly reports whether p, a path parsePathInfo resolves, names each
// field as ExactNames wants. That is by its tag as written, never by the name
// of an embedded struct, and with each index in plain digits.
func (c *cache) spelledExactly(p string, info *structInfo) bool {
	for keyStart := 0; ; {
		keyEnd, segment, _ := nextPathSegment(p, keyStart) //nolint:errcheck // p parsed already
		f := info.get(segment)
		if f == nil || f.promotes() || f.tagged && segment != f.alias {
			return false
		}
		if f.mapValue != nil {
			return true // the rest is a map key, kept as sent
		}
		t := indirectType(f.typ)
		if f.takesIndex() {
			keyEnd, segment, _ = nextPathSegment(p, keyEnd+1) //nolint:errcheck // p parsed already
			if c := segment[0]; c == '+' || c == '-' || (c == '0' && len(segment) > 1) {
				return false
			}
			t = indirectType(t.Elem())
		}
		if keyEnd == len(p) {
			return true
		}
		keyStart, info = keyEnd+1, c.get(t)
	}
}

// maxFastPaths bounds the copy-on-write map of pathCache. Each publish copies
// the whole map, so past this many paths further entries spill instead. Real
// structs stay well inside it.
const maxFastPaths = 512

// Bounds on the path cache. Past any of them, a path is parsed each time and
// not kept.
const (
	maxSpillPaths     = 16384
	maxCachedPathLen  = 256
	maxPathCacheBytes = 8 << 20
)

// stagedShare is the share of the published paths, one in stagedShare, that new
// paths may reach while they wait in spill for the copy that publishes them
// together. The request chooses how many new paths a call brings, and a copy of
// the map for each would be quadratic in them. Published by shares, each path
// is copied a few times while the map fills. A map of fewer than 2*stagedShare
// paths still takes every new path with a copy of its own.
const stagedShare = 8

// pathCache caches the parsed paths of one struct type, keyed by the raw source
// key. parsePathInfo probes it once per source key, so lookups run against a
// plain string-keyed map published atomically. A sync.Map would cost a type
// hash and a trie walk for its interface keys. Writes copy the map under the
// lock, so a reader only ever sees a complete one. Between two copies, new
// paths are staged in spill (see stagedShare).
type pathCache struct {
	fast atomic.Pointer[map[string][]pathPart]
	// spill holds paths seen after fast was sealed, so a key space larger than
	// maxFastPaths keeps its cache. Until then it holds the staged paths, which
	// the next copy moves into fast.
	spill    sync.Map // map[string][]pathPart
	spillLen atomic.Int64
	// bytes is the size of the kept paths.
	bytes  atomic.Int64
	mu     sync.Mutex
	sealed atomic.Bool
	// staged is the number of staged paths, guarded by mu.
	staged int
	// spilled reports that spill may hold a path, staged or spilled.
	spilled atomic.Bool
	// stagedHits counts the lookups that staged paths have answered since
	// fast was published.
	stagedHits atomic.Int64
}

// full reports whether a bound is reached. Racing writers may overshoot it.
func (c *pathCache) full() bool {
	return c.bytes.Load() >= maxPathCacheBytes || (c.sealed.Load() && c.spillLen.Load() >= maxSpillPaths)
}

func (c *pathCache) load(key string) ([]pathPart, bool) {
	if m := c.fast.Load(); m != nil {
		if parts, ok := (*m)[key]; ok {
			return parts, true
		}
	}
	// spill only ever holds entries while paths are staged or fast is sealed.
	if c.spilled.Load() {
		if v, ok := c.spill.Load(key); ok {
			if !c.sealed.Load() {
				c.stagedHit()
			}
			return v.([]pathPart), true
		}
	}
	return nil, false
}

// stagedHit counts a lookup that a staged path answered. If no new path
// followed, the staged ones would be served from spill for good. So they are
// also published once they have answered as many lookups as fast holds paths
// for the copy to move, which keeps the copies linear in the lookups.
func (c *pathCache) stagedHit() {
	if m := c.fast.Load(); m == nil || c.stagedHits.Add(1) < int64(len(*m)) {
		return
	}
	c.mu.Lock()
	if c.staged > 0 {
		c.publish("", nil)
	}
	c.mu.Unlock()
}

// loadOrStore caches parts under key, or returns what a concurrent call
// cached there first.
func (c *pathCache) loadOrStore(key string, parts []pathPart, cost int) ([]pathPart, bool) {
	if !c.sealed.Load() {
		c.mu.Lock()
		n := 0
		if old := c.fast.Load(); old != nil {
			if existing, ok := (*old)[key]; ok {
				c.mu.Unlock()
				return existing, true
			}
			n = len(*old)
		}
		if c.staged > 0 {
			if v, ok := c.spill.Load(key); ok {
				c.mu.Unlock()
				return v.([]pathPart), true
			}
		}
		if kept := n + c.staged + 1; kept <= maxFastPaths {
			// The path that fills fast is published as well, so that the
			// seal finds none staged.
			if c.staged+1 >= n/stagedShare || kept == maxFastPaths {
				c.publish(key, parts)
			} else {
				c.spilled.Store(true)
				c.spill.Store(key, parts)
				c.staged++
			}
			c.bytes.Add(int64(cost))
			c.mu.Unlock()
			return parts, false
		}
		c.spilled.Store(true)
		c.sealed.Store(true)
		c.mu.Unlock()
	} else if m := c.fast.Load(); m != nil {
		// The caller may have looked key up before fast took its last
		// paths, key among them, and was sealed.
		if existing, ok := (*m)[key]; ok {
			return existing, true
		}
	}
	v, loaded := c.spill.LoadOrStore(key, parts)
	if !loaded {
		c.spillLen.Add(1)
		c.bytes.Add(int64(cost))
	}
	return v.([]pathPart), loaded
}

// publish replaces the map fast holds by a copy that also holds the staged
// paths and, unless key is empty, which no path is, parts under key. The caller
// holds mu and fast is not sealed, so spill holds the staged paths and nothing
// else.
//
// A reader can miss a path in the map it loaded earlier, and then in spill,
// emptied meanwhile. It parses the path again, and loadOrStore hands it the
// published parts.
func (c *pathCache) publish(key string, parts []pathPart) {
	old := c.fast.Load()
	n := c.staged + 1
	if old != nil {
		n += len(*old)
	}
	next := make(map[string][]pathPart, n)
	if old != nil {
		maps.Copy(next, *old)
	}
	if c.staged > 0 {
		c.spill.Range(func(k, v any) bool {
			next[k.(string)] = v.([]pathPart)
			return true
		})
	}
	if key != "" {
		next[key] = parts
	}
	c.fast.Store(&next)
	if c.staged > 0 {
		c.spill.Clear()
		c.staged = 0
		c.spilled.Store(false)
		c.stagedHits.Store(0)
	}
}

func (c *pathCache) clear() {
	c.mu.Lock()
	c.fast.Store(nil)
	// Nothing reaches spill unless spilled says so.
	if c.spilled.Load() {
		c.spill.Clear()
		c.spillLen.Store(0)
		c.sealed.Store(false)
		c.staged = 0
		c.spilled.Store(false)
		c.stagedHits.Store(0)
	}
	c.bytes.Store(0)
	c.mu.Unlock()
}

// foldASCIILower writes the ASCII-lowercased form of s into buf and reports
// whether any byte changed. For a mixed-case key, folding into a stack buffer
// of the caller's saves the case-insensitive map probes below the allocation
// that utilstrings.ToLower makes. The caller guarantees len(buf) >= len(s).
func foldASCIILower(buf []byte, s string) bool {
	n := len(s)
	changed := false
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		w := swar.Load8(s, i)
		lw := swar.ToLowerWord(w)
		changed = changed || lw != w
		swar.Store8(buf, i, lw)
	}
	for ; i < n; i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
			changed = true
		}
		buf[i] = ch
	}
	return changed
}

// dotBroadcast is the SWAR needle for '.'. It is computed once here, so the
// word loop in nextPathSegment does not pay for it on every call.
var dotBroadcast = swar.Broadcast('.')

func nextPathSegment(path string, start int) (int, string, error) {
	end := start
	for end+swar.WordLen <= len(path) {
		if m := swar.ZeroLanes(swar.Load8(path, end) ^ dotBroadcast); m != 0 {
			end += swar.FirstLane(m)
			if start == end {
				return 0, "", errInvalidPath
			}
			return end, path[start:end], nil
		}
		end += swar.WordLen
	}
	for end < len(path) && path[end] != '.' {
		end++
	}
	if start == end {
		return 0, "", errInvalidPath
	}
	return end, path[start:end], nil
}

// get returns a cached structInfo, creating it if necessary.
func (c *cache) get(t reflect.Type) *structInfo {
	gen := c.gen.Load()
	addr := typeAddr(t)
	slot := &c.slots[addrSlot(addr)]
	// Ignore entries built under an older configuration: a build racing a
	// reconfiguration may store one after the clear. Hit-validation
	// guarantees that any call starting after the reconfiguration returned
	// observes the new configuration (a call already in flight during the
	// reconfiguration may still briefly use old metadata, which is inherent
	// to concurrent reconfiguration).
	cur := slot.Load()
	if cur != nil && cur.addr == addr && cur.gen == gen {
		return cur.info
	}
	slot2 := &c.slots[addrSlot2(addr)]
	cur2 := slot2.Load()
	if cur2 != nil && cur2.addr == addr && cur2.gen == gen {
		return cur2.info
	}
	if v, ok := c.m.Load(t); ok {
		if e := v.(*cacheEntry); e.gen == gen {
			claimSlot(slot, cur, slot2, cur2, e)
			return e.info
		}
	}
	info := c.create(t, "")
	if c.gen.Load() == gen {
		e := c.publish(&cacheEntry{info: info, typ: t, addr: addr, gen: gen})
		claimSlot(slot, cur, slot2, cur2, e)
		info = e.info // the build that won, if another call stored its own first
	}
	// If the configuration changed while building, serve the result once
	// without caching it (or with a stale tag that hit-validation ignores);
	// the next call rebuilds fresh.
	return info
}

// publish stores e in c.m and returns it. If a call that built the same type at
// the same time stored its entry first, publish returns that one and drops e,
// so that every call of a generation gets the same structInfo for a type, and
// cached paths hold the fieldInfos that later parses find. An entry of an older
// generation, which a build racing a reconfiguration stored after the clear, is
// replaced.
func (c *cache) publish(e *cacheEntry) *cacheEntry {
	for {
		v, loaded := c.m.LoadOrStore(e.typ, e)
		if !loaded {
			return e
		}
		if won := v.(*cacheEntry); won.gen >= e.gen {
			return won
		}
		if c.m.CompareAndSwap(e.typ, v, e) {
			return e
		}
	}
}

// claimSlot stores e in slot, which held cur when get read it, unless cur is
// the live entry of another type. In that case it stores e in slot2, its type's
// second slot, which held cur2, unless that is another type's too. If types
// took slots from each other, two sharing one would do so on every call, and
// each store would invalidate the slots' cache line on every core reading it.
//
// A store that loses a race leaves what the other call stored, so a type racing
// itself takes only one slot. A type that finds both slots taken finds its
// metadata in c.m, as every type did before the slots.
func claimSlot(slot *atomic.Pointer[cacheEntry], cur *cacheEntry, slot2 *atomic.Pointer[cacheEntry], cur2, e *cacheEntry) {
	if cur == nil || cur.gen < e.gen {
		slot.CompareAndSwap(cur, e)
	} else if cur2 == nil || cur2.gen < e.gen {
		slot2.CompareAndSwap(cur2, e)
	}
}

// reset clears cached metadata. It must be called with c.l held. Parsed path
// caches live on the structInfos, so dropping them drops those too.
func (c *cache) reset() {
	c.gen.Add(1)
	c.m.Clear()
	// The generation already turns the slots' entries away; dropping them
	// lets their metadata go.
	for i := range c.slots {
		c.slots[i].Store(nil)
	}
}

// config returns the configured tag name and ExactNames under the
// configuration lock, so metadata builds racing a reconfiguration read
// consistent values.
func (c *cache) config() (string, bool) {
	c.l.RLock()
	tag, exact := c.tag, c.exact
	c.l.RUnlock()
	return tag, exact
}

// create creates a structInfo with meta-data about a struct.
func (c *cache) create(t reflect.Type, parentAlias string) *structInfo {
	// Snapshot the alias tag once so every field of this type is analyzed
	// under a consistent configuration and we don't churn the config lock
	// per field.
	tag, exact := c.config()
	info := &structInfo{typ: t, tag: tag, exact: exact}
	// The setDefaults walk also allocates nil anonymous embedded pointers,
	// so it can only be skipped when neither defaults nor such pointers
	// exist anywhere in the tree. Settled first: what the defaults plan
	// descends into decides which embedded pointers lead back (see leadsBack).
	info.needsDefaultsWalk = c.needsDefaultsWalk(t, tag, map[reflect.Type]bool{})
	var anonymousInfos []*structInfo
	var anonymousIdx [][]int
	for i := 0; i < t.NumField(); i++ {
		structField := t.Field(i)
		f := c.createField(structField, parentAlias, tag)
		if f != nil && f.isAnonymous && c.leadsBack(f, t, tag, info.needsDefaultsWalk) {
			// Expanding it would build t again inside itself, without end.
			// It is a named struct pointer instead: nothing is promoted
			// through it, and keys name its fields under its alias.
			f.isAnonymous = false
		}
		// Only exported anonymous pointers can be allocated; unexported ones
		// are not settable and Set would panic. One leading back to t is not
		// allocated either, as a named pointer is not: a fresh one would
		// hold another such pointer for the walk to allocate, and so on. Nor
		// is one the tag skips, which is never set, or one to a file or a
		// struct decoded as a whole, whose fields no key reaches: its own key
		// allocates it.
		if f != nil && f.promotes() && allocatesEmbedded(structField) {
			info.anonymousPtrFields = append(info.anonymousPtrFields, i)
		}
		if f != nil {
			f.index = structField.Index
			info.fields = append(info.fields, f)
			if f.promotes() {
				anonymousInfos = append(anonymousInfos, c.create(indirectType(f.typ), f.canonicalAlias))
				anonymousIdx = append(anonymousIdx, structField.Index)
			}
		}
	}
	// The shadow check below reads the struct's own fields from fieldsByName.
	info.fieldsByName = make(map[string]*fieldInfo, len(info.fields))
	// ExactNames reaches no field through an embedded struct's name, so a field
	// of that name, also a promoted one, comes first and the struct last.
	info.addByName(info.fields, exact)
	info.addNamesakes()
	own := len(info.fields)
	for i, a := range anonymousInfos {
		others := []*structInfo{info}
		others = append(others, anonymousInfos[:i]...)
		others = append(others, anonymousInfos[i+1:]...)
		for _, f := range a.fields {
			if containsAlias(others[:1], f) {
				continue // t's own field takes the name in any case
			}
			shadowed := f.spelledOnly || containsAlias(others, f)
			if !shadowed || a.get(f.alias) == f && !containsSpelling(others, f) {
				// Copy the promoted field so its index chain can be prefixed
				// with the embedded field's index; the original stays valid
				// for the embedded type's own structInfo.
				pf := *f
				pf.spelledOnly = shadowed
				pf.index = append(append(make([]int, 0, len(anonymousIdx[i])+len(f.index)), anonymousIdx[i]...), f.index...)
				info.fields = append(info.fields, &pf)
			}
		}
	}
	info.addByName(info.fields[own:], exact)
	if exact {
		info.addByName(info.fields, false)
		info.foldedByName = make(map[string]*fieldInfo, len(info.fields))
		for _, f := range info.fields {
			if _, exists := info.foldedByName[f.aliasLower]; !exists && !f.spelledOnly {
				info.foldedByName[f.aliasLower] = f
			}
		}
	}
	// Work the namesakes out again with the promoted fields indexed: the tag
	// of one can take the name of a field that was a namesake before.
	info.namesakes = nil
	info.addNamesakes()
	for _, f := range info.fields {
		if f.mapValue != nil {
			// Per field, not per type: a promoted copy's path is its own.
			hops := []pathHop{{index: f.index, ensure: info.anonymousPtrFields}}
			f.mapRoot = []pathPart{{hops: hops, field: f, index: -1, soleIndex: soleHopIndex(hops)}}
			info.hasMapFields = true
		}
	}
	info.requiredGroups = c.buildRequiredFields(info)
	info.requiredUnexported = slices.ContainsFunc(info.requiredGroups, func(g requiredGroup) bool {
		return mayBeUnreachable(t, g.index, g.fields[0].whole)
	})
	buildRequiredIndex(info)
	info.direct = c.buildDirectPaths(info)
	// Only the segment walk tells which of two such twins a key reaches.
	if info.caseTwins = c.hasCaseTwins(info); !info.caseTwins {
		info.directIndex = newFoldIndex(info.direct)
	}
	if info.needsDefaultsWalk && parentAlias == "" { // promotion-only builds never walk
		info.defaults = c.buildDefaults(info, t)
	}
	return info
}

// buildDefaults plans every defaulted field of t, the struct info describes,
// through the structs it holds by value and behind embedded pointers, so that
// the walk starts anew only at named pointers. It plans no key: the decoder
// tells which fields the keys of a call name, see providedFields.
func (c *cache) buildDefaults(info *structInfo, t reflect.Type) defaultsPlan {
	var p defaultsPlan
	at := map[string]bool{} // index chains planned, merging the paths to one field
	add := func(f *fieldInfo, index []int) {
		if chain := fmt.Sprint(index); !at[chain] {
			at[chain] = true
			p.steps = append(p.steps, defaultStep{field: f, index: index})
		}
	}
	for _, idx := range info.anonymousPtrFields {
		p.allocs = append(p.allocs, []int{idx})
	}
	for _, f := range info.fields {
		if len(f.index) > 1 && info.fieldsByName[info.key(f)] != f {
			continue // shadowed promoted copy, reached through its embedded struct
		}
		if f.def != nil {
			add(f, f.index)
		}
		k := f.typ.Kind()
		structPtr := k == reflect.Pointer && f.typ.Elem().Kind() == reflect.Struct
		switch {
		case f.def != nil && !f.isAnonymous: // a defaulted named struct is reported, never descended
		case k == reflect.Struct || structPtr && f.isAnonymous:
			// A struct decoded as a whole included: no key names its fields,
			// so one left zero takes its default, and the embedded pointers
			// in it are allocated, as in any other struct.
			child := c.get(indirectType(f.typ)).defaults
			if len(f.index) == 1 && f.def == nil { // a defaulted embedded struct stays zero, so its error is reported
				for _, a := range child.allocs {
					p.allocs = append(p.allocs, slices.Concat(f.index, a))
				}
			}
			for _, s := range child.steps {
				add(s.field, slices.Concat(f.index, s.index))
			}
		case structPtr:
			add(f, f.index) // walked when set
		}
	}
	p.locateSteps(t)
	return p
}

// locateSteps finds the structs the steps lie in from their index chains. All
// but the last index of a chain lead through structs held by value and through
// embedded pointers, starting at the plan's own struct, of type t.
func (p *defaultsPlan) locateSteps(t reflect.Type) {
	var types []reflect.Type // of p.structs
	for i := range p.steps {
		s := &p.steps[i]
		s.in = -1
		holder := t
		for n := 1; n < len(s.index); n++ {
			// The steps of a struct mostly follow each other, so it is
			// mostly the last one found, and few plans hold many.
			j := len(p.structs) - 1
			for j >= 0 && !slices.Equal(p.structs[j].index, s.index[:n]) {
				j--
			}
			if j < 0 {
				held := holder.Field(s.index[n-1]).Type
				ptr := held.Kind() == reflect.Pointer
				if ptr {
					held = held.Elem()
				}
				j = len(p.structs)
				p.structs = append(p.structs, planStruct{index: s.index[:n], typ: typeAddr(held), parent: s.in, ptr: ptr})
				p.types |= typeBit(typeAddr(held))
				types = append(types, held)
			}
			s.in, holder = j, types[j]
		}
	}
	if len(p.structs) < 2 {
		return
	}
	// Two structs held by value in one struct are apart. One behind a pointer
	// is wherever the caller pointed it, which can be at another.
	byPointer := make([]bool, len(p.structs))
	seen := map[uintptr]bool{} // whether one of the type seen so far is behind a pointer
	for i, s := range p.structs {
		byPointer[i] = s.ptr || s.parent >= 0 && byPointer[s.parent]
		other, ok := seen[s.typ]
		p.aliases = p.aliases || ok && (other || byPointer[i])
		seen[s.typ] = other || byPointer[i]
	}
}

// buildDirectPaths precomputes, keyed by path (see key), the parsed paths for
// every key resolvable without runtime state. Those are the flat aliases and
// the dotted chains through non-pointer nested struct fields.
func (c *cache) buildDirectPaths(info *structInfo) map[string][]pathPart {
	direct := make(map[string][]pathPart, len(info.fieldsByName))
	// Flat aliases first (linear in field count) so the cap below can never
	// crowd them out; iterate fields in declaration order, honoring
	// fieldsByName's first-wins rule.
	for _, f := range info.fields {
		if !directEligible(info, f) {
			continue
		}
		hops := []pathHop{{index: f.index, ensure: info.anonymousPtrFields}}
		direct[info.key(f)] = []pathPart{{
			hops:      hops,
			field:     f,
			index:     -1,
			soleIndex: soleHopIndex(hops),
		}}
	}
	for _, f := range info.fields {
		if len(direct) >= maxDirectPaths {
			break
		}
		if !directEligible(info, f) || f.typ.Kind() != reflect.Struct || f.whole {
			continue
		}
		// Non-pointer struct nesting cannot recurse (the type would be
		// illegal), so the child's info is always buildable here.
		hop := pathHop{index: f.index, ensure: info.anonymousPtrFields}
		for childKey, childParts := range c.get(f.typ).direct {
			if len(direct) >= maxDirectPaths {
				break
			}
			cp := childParts[0]
			hops := make([]pathHop, 0, len(cp.hops)+1)
			hops = append(hops, hop)
			hops = append(hops, cp.hops...)
			direct[info.key(f)+"."+childKey] = []pathPart{{
				hops:      hops,
				field:     cp.field,
				index:     -1,
				soleIndex: soleHopIndex(hops),
			}}
		}
	}
	return direct
}

// directEligible reports whether f can end a direct path: it is the first field
// of its name, the name has no dot, and a path may end at f.
func directEligible(info *structInfo, f *fieldInfo) bool {
	if info.fieldsByName[info.key(f)] != f || strings.IndexByte(f.aliasLower, '.') >= 0 {
		return false
	}
	return f.endsPath()
}

// endsPath reports whether a path may end at f. A slice of structs needs an
// index after it, and a map field a key.
func (f *fieldInfo) endsPath() bool {
	return !f.takesIndex() && f.mapValue == nil
}

// promotes reports whether f is an embedded struct whose fields are promoted.
func (f *fieldInfo) promotes() bool {
	return f.isAnonymous && indirectType(f.typ).Kind() == reflect.Struct && !f.whole
}

// takesIndex reports whether a path through f must carry a slice element index.
// It must if f is a slice of structs walked element by element, and need not if
// a multipart binder, a TextUnmarshaler or a converter of the slice type takes
// the slice whole.
func (f *fieldInfo) takesIndex() bool {
	return f.isSliceOfStructs && !f.isMultipart &&
		(!f.unmarshalerInfo.IsValid || f.unmarshalerInfo.IsSliceElement)
}

// allocatesEmbedded reports whether field is an embedded pointer of the kind
// the decoder allocates to keep the fields promoted through it reachable. The
// pointer must be exported, as no other can be set, and point to a struct, as
// nothing else has fields.
func allocatesEmbedded(field reflect.StructField) bool {
	return field.Anonymous && field.IsExported() && field.Type.Kind() == reflect.Pointer && field.Type.Elem().Kind() == reflect.Struct
}

// needsDefaultsWalk reports whether the setDefaults walk can have any effect on
// the struct tree rooted at t. It can if the tree declares a default tag
// option, or has an exported anonymous pointer field, which the walk allocates.
// visited guards against recursive types. tag is the alias tag snapshot for
// this build, so no per-field config lock is taken.
func (c *cache) needsDefaultsWalk(t reflect.Type, tag string, visited map[reflect.Type]bool) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || visited[t] {
		return false
	}
	visited[t] = true
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		alias, options := fieldAlias(field, tag)
		if alias == "-" {
			continue
		}
		// One that leads back to t, or that is decoded as a whole, counts as
		// well, though it is not allocated: leadsBack is settled by this
		// answer, so the answer cannot wait for it, and the walk then finds
		// nothing to do.
		if allocatesEmbedded(field) {
			return true
		}
		if options.getDefaultOptionValue() != "" {
			return true
		}
		if c.needsDefaultsWalk(field.Type, tag, visited) {
			return true
		}
	}
	return false
}

// pointedSet is the set of the types of the structs that a pointer field leads
// to anywhere in the tree of a struct. It holds the types as typeAddr gives
// them, and the typeBit of each.
type pointedSet struct {
	types []uintptr
	bits  uint64
}

// pointedTypes returns the pointedSet of the struct info describes. A walk that
// starts there can come to a struct a second time only through a pointer. That
// struct is then of one of these types, or is the destination within a struct a
// pointer leads to, and the walk need not record any other. The set is worked
// out when a walk first asks for it, as few do.
func (c *cache) pointedTypes(info *structInfo) *pointedSet {
	if p := info.pointed.Load(); p != nil {
		return p
	}
	tag := info.tag
	root := typeAddr(info.typ)
	found := &pointedSet{types: []uintptr{root}, bits: typeBit(root)}
	visited := map[reflect.Type]bool{}
	var visit func(reflect.Type)
	visit = func(t reflect.Type) {
		if visited[t] {
			return
		}
		visited[t] = true
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if alias, _ := fieldAlias(field, tag); alias == "-" {
				continue
			}
			ft := field.Type
			if ft.Kind() == reflect.Pointer {
				if ft = ft.Elem(); ft.Kind() == reflect.Struct && !slices.Contains(found.types, typeAddr(ft)) {
					found.types = append(found.types, typeAddr(ft))
					found.bits |= typeBit(typeAddr(ft))
				}
			}
			if ft.Kind() == reflect.Struct {
				visit(ft)
			}
		}
	}
	visit(info.typ)
	info.pointed.Store(found)
	return found
}

// leadsBack reports whether f, an embedded field of struct t, is a pointer to a
// struct that leads back to t. A build descends into struct values and embedded
// struct pointers. No struct holds itself through values alone, so every way
// back to a type being built passes through such a pointer, and with none of
// them expanded every build ends. The answer depends only on the types and the
// configuration, whatever order the types are built in, so the metadata can be
// cached.
//
// Go shadows everything that a pointer back to t reaches. Where a pointer leads
// back to another struct of the cycle, as when two structs embed pointers to
// each other, Go promotes what it reaches. Here, keys reach that only by naming
// the embedded fields.
//
// planned reports whether t has a defaults plan, see reaches.
func (c *cache) leadsBack(f *fieldInfo, t reflect.Type, tag string, planned bool) bool {
	// Only the plan expands a pointer to a struct decoded as a whole.
	if f.typ.Kind() != reflect.Pointer || f.whole && !planned {
		return false
	}
	et := f.typ.Elem()
	return et.Kind() == reflect.Struct && c.reaches(et, t, tag, planned, map[reflect.Type]bool{})
}

// reaches reports whether struct type from is target, or holds it through the
// fields a build descends into: struct values and embedded struct pointers,
// other than the skipped ones. It follows embedded pointers whether or not they
// lead back themselves, so that the answer does not depend on the order the
// types are built in.
//
// Only the defaults plan descends into a struct decoded as a whole, so reaches
// follows one only where there is a plan. planned reports whether target has
// one. Every struct on a way back to target then has one too, because each
// holds all the others, and with them the same defaults and pointers to
// allocate. Without a plan no build comes back through such a field, and the
// embedded pointers before it are expanded as they always were.
func (c *cache) reaches(from, target reflect.Type, tag string, planned bool, seen map[reflect.Type]bool) bool {
	if from == target {
		return true
	}
	if seen[from] {
		return false
	}
	seen[from] = true
	for i := 0; i < from.NumField(); i++ {
		sf := from.Field(i)
		ft := sf.Type
		if sf.Anonymous && ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		alias, options := fieldAlias(sf, tag)
		if alias == "-" {
			continue
		}
		// The plan leaves a defaulted named struct alone as well. Whether the
		// field is decoded whole only matters in these two cases, and is
		// costly to find out, so no other case asks.
		if !planned || !sf.Anonymous && options.getDefaultOptionValue() != "" {
			if f := c.createField(sf, "", tag); f != nil && f.whole {
				continue
			}
		}
		if c.reaches(ft, target, tag, planned, seen) {
			return true
		}
	}
	return false
}

// createField creates a fieldInfo for the given field. tag is the alias tag
// snapshot for the enclosing type's build.
func (c *cache) createField(field reflect.StructField, parentAlias, tag string) *fieldInfo {
	alias, options := fieldAlias(field, tag)
	if alias == "-" {
		// Ignore this field.
		return nil
	}
	canonicalAlias := alias
	if parentAlias != "" {
		canonicalAlias = parentAlias + "." + alias
	}
	name, _ := parseTag(field.Tag.Get(tag))
	tagged := name != ""
	if c.isKeyedMap(field.Type) {
		return c.createMapField(field, alias, canonicalAlias, options, tag, tagged)
	}
	// Check if the type is supported and don't cache it if not.
	// First let's get the basic type.
	isSlice, isStruct := false, false
	ft := field.Type
	m := isTextUnmarshaler(reflect.Zero(ft))
	if ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	if isSlice = ft.Kind() == reflect.Slice; isSlice {
		ft = ft.Elem()
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
	}
	// What the field, or an element of its slice, is as a whole.
	one := ft
	if ft.Kind() == reflect.Array {
		ft = ft.Elem()
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
	}
	if isStruct = ft.Kind() == reflect.Struct; !isStruct {
		// A type that unmarshals itself or has a converter is decoded as a
		// whole, and a slice of them element by element, whatever their kind
		// and whatever they hold: a map, a slice such as net.IP, an array, or
		// a slice of any of them.
		if c.converter(ft) == nil && getBuiltinConverter(ft.Kind()) == nil && !m.IsValid &&
			c.converter(one) == nil && c.converter(indirectType(field.Type)) == nil {
			// Type is not supported.
			return nil
		}
	}

	// Reuse the unmarshaler facts when the successive type unwrappings land
	// on the same type (the common non-pointer, non-slice case).
	derefT := indirectType(field.Type)
	derefU := m
	if derefT != field.Type {
		derefU = isTextUnmarshaler(reflect.Zero(derefT))
	}
	// An element's facts are its own: a slice's element after one pointer,
	// not what an array element of it holds, so an array type that
	// unmarshals itself is decoded as one.
	elemT := ft
	if isSlice {
		elemT = indirectType(derefT.Elem())
	}
	elemU := derefU
	if elemT != derefT {
		elemU = isTextUnmarshaler(reflect.Zero(elemT))
	}

	// Non-pointer builtin scalars without unmarshalers or custom converters
	// can skip decode's dispatch entirely; converter registration resets the
	// cache, so this build-time decision stays valid.
	fastKind := reflect.Invalid
	if k := field.Type.Kind(); k != reflect.Pointer && !m.IsValid &&
		getBuiltinConverter(k) != nil && c.converter(field.Type) == nil && field.IsExported() {
		fastKind = k
	}

	f := &fieldInfo{
		typ:              field.Type,
		fastKind:         fastKind,
		offset:           field.Offset,
		name:             field.Name,
		alias:            alias,
		aliasLower:       utilstrings.ToLower(alias),
		canonicalAlias:   canonicalAlias,
		tagged:           tagged,
		unmarshalerInfo:  m,
		derefUnmarshaler: derefU,
		elemUnmarshaler:  elemU,
		isMultipart:      isMultipartField(field.Type),
		nativeSlice:      c.decodesNatively(derefT, derefU),
		// A slice type with a converter of its own is decoded as a whole from
		// the field's own key, as one that unmarshals itself is, so no key
		// names an index below it.
		isSliceOfStructs: isSlice && isStruct && c.converter(derefT) == nil,
		isAnonymous:      field.Anonymous,
		isRequired:       options.Contains("required"),
		defaultValue:     options.getDefaultOptionValue(),
	}
	f.whole = f.isMultipart || isStruct && (elemU.IsValid || c.converter(ft) != nil)
	if f.takesIndex() && !f.whole && elemT.Kind() == reflect.Struct {
		f.elemStruct = elemT
		if c.needsDefaultsWalk(elemT, tag, map[reflect.Type]bool{}) {
			f.elemDefaults = elemDefaultsByValue
			if derefT.Elem().Kind() == reflect.Pointer {
				f.elemDefaults = elemDefaultsByPointer
			}
		}
	}
	f.resolveDefault()
	return f
}

// isKeyedMap reports whether t is a map type that neither a converter nor
// encoding.TextUnmarshaler decodes as a whole, so that only keys below a field
// of it could fill it.
func (c *cache) isKeyedMap(t reflect.Type) bool {
	return t.Kind() == reflect.Map && c.converter(t) == nil && !isTextUnmarshaler(reflect.Zero(t)).IsValid
}

// createMapField creates the fieldInfo for a map field, which is decoded from
// keys of the form "<alias>.<key>", one map entry per key. Only maps with
// string keys are supported. Their values must be ones the decoder fills from
// text: scalars, types with a converter or encoding.TextUnmarshaler, and
// pointers to or slices of those. Any other map field without a converter of
// its own cannot be decoded and is ignored, as before.
func (c *cache) createMapField(field reflect.StructField, alias, canonicalAlias string, options tagOptions, tag string, tagged bool) *fieldInfo {
	t := field.Type
	if t.Key().Kind() != reflect.String || c.isKeyedMap(t.Elem()) {
		return nil
	}
	// The value is described as a field of the value type, so decode handles
	// it the way it handles any field of that type.
	value := c.createField(reflect.StructField{Name: field.Name, Type: t.Elem()}, "", tag)
	if value == nil || value.isMultipart || !c.decodesFromText(value) {
		return nil
	}
	f := &fieldInfo{
		typ:            t,
		fastKind:       reflect.Invalid,
		name:           field.Name,
		alias:          alias,
		aliasLower:     utilstrings.ToLower(alias),
		canonicalAlias: canonicalAlias,
		tagged:         tagged,
		isAnonymous:    field.Anonymous,
		isRequired:     options.Contains("required"),
		defaultValue:   options.getDefaultOptionValue(),
		mapValue:       []pathPart{{field: value, index: -1, soleIndex: -1}},
		entries:        newMapEntryPool(t),
	}
	f.resolveDefault()
	return f
}

// decodesFromText reports whether a map value described by f is filled from
// text. A struct, or a slice of them, needs a converter or
// encoding.TextUnmarshaler for that, since its fields have no keys of their own
// here.
func (c *cache) decodesFromText(f *fieldInfo) bool {
	t := indirectType(f.typ)
	// A type with a converter of its own, or that unmarshals itself, such as
	// a slice type implementing encoding.TextUnmarshaler, is decoded as a
	// whole.
	if c.converter(t) != nil || f.derefUnmarshaler.IsValid && !f.derefUnmarshaler.IsSliceElement {
		return true
	}
	if f.isSliceOfStructs {
		return f.elemUnmarshaler.IsValid || c.converter(indirectType(t.Elem())) != nil
	}
	if t.Kind() == reflect.Struct {
		return f.derefUnmarshaler.IsValid || c.converter(t) != nil
	}
	return true
}

// decodesNatively reports whether decode hands a value of t, whose
// encoding.TextUnmarshaler facts are u, to decodeBuiltinSlice. It does for a
// slice whose elements are of a builtin kind, if neither the slice nor its
// elements unmarshal themselves or have a converter. Registering a converter
// resets the cache, so the answer for a field holds for as long as its
// metadata.
func (c *cache) decodesNatively(t reflect.Type, u unmarshaler) bool {
	return isNativeSlice(t) && u.IsSliceElement && !u.IsValid &&
		c.converter(t) == nil && c.converter(t.Elem()) == nil
}

// converter returns the converter registered for a type, or nil.
func (c *cache) converter(t reflect.Type) *valueConverter {
	reg := c.regconv.Load()
	if reg == nil || reg.slots&(1<<typeSlot(t)) == 0 {
		return nil
	}
	return reg.m[t]
}

// ----------------------------------------------------------------------------

type structInfo struct {
	typ          reflect.Type // the struct described
	tag          string       // the alias tag it was built with
	fields       []*fieldInfo
	fieldsByName map[string]*fieldInfo
	// foldedByName holds, under ExactNames, the fields by lowercase alias. It
	// finds a tag in another case, for otherSpelling to refuse.
	foldedByName map[string]*fieldInfo
	// namesakes holds, by alias as written, the fields that a key names only if
	// it is spelled exactly so. In any other case the key names another field
	// or none. It is nil if there are no such fields, see addNamesakes.
	namesakes          map[string]*fieldInfo
	anonymousPtrFields []int
	// requiredGroups lists the required keys in a stable order, so that each
	// has an index the satisfied-group bitset can address. requiredPrefixes
	// maps a nested-key prefix to the groups a key under it can satisfy.
	requiredGroups       []requiredGroup
	requiredPrefixes     map[string][]requiredPrefix
	maxRequiredPrefixLen int
	// requiredUnexported is set if dropUnreachable can drop a required group,
	// see mayBeUnreachable.
	requiredUnexported bool
	// foldedRequiredPaths and foldedRequiredPrefixes hold the required paths
	// and prefixes lowercased, for keys in another case.
	foldedRequiredPaths    map[string][]requiredPrefix
	foldedRequiredPrefixes map[string][]requiredPrefix
	// direct maps the lowercase keys that resolve statically to their
	// precomputed parsed paths. It is built once and immutable, see
	// buildDirectPaths.
	direct map[string][]pathPart
	// directIndex is direct, indexed for the case-insensitive lookups of
	// parsePathInfo.
	directIndex foldIndex
	// paths caches the parsed paths rooted at this struct type. Its keys are
	// cloned, so they never alias reused request buffers.
	paths        pathCache
	hasMapFields bool
	// defaults is the setDefaults walk of this struct tree, see buildDefaults.
	defaults defaultsPlan
	// pointed caches pointedTypes for a walk that starts at this struct.
	pointed atomic.Pointer[pointedSet]
	// asElement caches elementPlan, the struct as a slice element.
	asElement atomic.Pointer[elementPlan]
	// asElementDefaults caches elementDefaults, what the struct takes as a
	// slice element the decoder makes.
	asElementDefaults atomic.Pointer[elementDefaults]
	// elementsChecked caches checksElements: 0 until asked, then 1 for no
	// and 2 for yes.
	elementsChecked atomic.Int32
	// needsDefaultsWalk reports whether the setDefaults walk can have any
	// effect on this struct tree. It is set when a default tag option, or an
	// anonymous embedded pointer field for the walk to allocate, exists
	// anywhere in the tree. The decoder skips the walk otherwise.
	needsDefaultsWalk bool
	// requiredMixedCase is set if a required path or prefix is not lowercase.
	requiredMixedCase bool
	// exact is set when the info was built for ExactNames.
	exact bool
	// caseTwins is what hasCaseTwins reports. If it is set, the fold index is
	// left empty.
	caseTwins bool
}

// addByName indexes fields by name (see key), and the first field of a name
// wins. It leaves out the embedded structs if skipEmbedded is set.
func (i *structInfo) addByName(fields []*fieldInfo, skipEmbedded bool) {
	for _, field := range fields {
		if field.spelledOnly || skipEmbedded && field.promotes() {
			continue
		}
		if _, exists := i.fieldsByName[i.key(field)]; !exists {
			i.fieldsByName[i.key(field)] = field
		}
	}
}

// addNamesakes indexes the fields whose names differ only in case from one in
// fieldsByName, so that a key spelled exactly like one of them names it. Any
// other spelling names the same field as without them. An embedded struct
// neither is nor has such a namesake, because its name leads to its fields in
// any case.
func (i *structInfo) addNamesakes() {
	for _, f := range i.fields {
		first := i.fieldsByName[i.key(f)]
		if f.promotes() || !f.spelledOnly && (first.alias == f.alias || first.promotes()) {
			continue
		}
		if g := i.fieldsByName[f.alias]; g != nil && g.alias == f.alias && !g.promotes() {
			continue // a tag, which under ExactNames comes before a Go name
		}
		if _, exists := i.namesakes[f.alias]; exists {
			continue
		}
		if i.namesakes == nil {
			i.namesakes = make(map[string]*fieldInfo)
		}
		i.namesakes[f.alias] = f
	}
}

// key is the name f is indexed by. That is its alias in lower case or, for a
// tagged field under ExactNames, its tag as written.
func (i *structInfo) key(f *fieldInfo) string {
	if i.exact && f.tagged {
		return f.alias
	}
	return f.aliasLower
}

// names returns the names by which a key reaches f in i. That is its alias,
// unless another field takes it. Under ExactNames it is the one name that
// reaches f, and there is none for an embedded struct. A name with a dot
// reaches nothing, as keys split there. A path through an embedded struct is
// joined from that struct's own names.
func (i *structInfo) names(f *fieldInfo) []string {
	if strings.IndexByte(f.alias, '.') >= 0 {
		return nil
	}
	if !i.exact {
		if i.get(f.alias) == f {
			return []string{f.alias}
		}
		return nil
	}
	if name, ok := i.exactName(f); ok {
		return []string{name}
	}
	return nil
}

// exactName returns a name by which ExactNames reaches f in i. That is its
// alias or, for an untagged field whose alias a tagged twin takes, a spelling
// that no twin has.
func (i *structInfo) exactName(f *fieldInfo) (string, bool) {
	if f.promotes() {
		return "", false
	}
	if i.get(f.alias) == f {
		return f.alias, true
	}
	if f.tagged || i.fieldsByName[f.aliasLower] != f {
		return "", false
	}
	// Twins take only so many spellings: the lower case, then the first ones
	// with letters of it in upper case.
	for upper := range 1 << min(len(f.aliasLower), 8) {
		name := []byte(f.aliasLower)
		for n := range min(len(name), 8) {
			if upper>>n&1 != 0 && 'a' <= name[n] && name[n] <= 'z' {
				name[n] -= 'a' - 'A'
			}
		}
		if i.get(string(name)) == f {
			return string(name), true
		}
	}
	return "", false
}

func (i *structInfo) get(alias string) *fieldInfo {
	if i.namesakes != nil {
		if field, ok := i.namesakes[alias]; ok {
			return field
		}
	}
	// fieldsByName is keyed by lowercase alias (or a tag as written, see key),
	// so the raw probe settles an already-lowercase one without folding. A
	// mixed-case alias is folded into a stack buffer and probed from there: the
	// compiler elides the string conversion in a map index, so that allocates
	// nothing either.
	if field, ok := i.fieldsByName[alias]; ok {
		return field
	}
	if n := len(alias); n <= maxDirectKeyLen {
		var buf [maxDirectKeyLen]byte
		if !foldASCIILower(buf[:], alias) {
			if i.exact {
				return i.foldedByName[alias] // a tag in another case
			}
			return nil // already lowercase: the probe above was conclusive
		}
		if field := i.fieldsByName[string(buf[:n])]; field != nil || !i.exact {
			return field
		}
		return i.foldedByName[string(buf[:n])]
	}
	lower := utilstrings.ToLower(alias)
	if field := i.fieldsByName[lower]; field != nil || !i.exact {
		return field
	}
	return i.foldedByName[lower]
}

func (c *cache) buildRequiredFields(info *structInfo) []requiredGroup {
	var groups []requiredGroup
	// A group is one field, told by its index chain and not by its key: the
	// field of an embedded struct and that of a named struct tagged with the
	// embedded one's name share a key, and each stays required.
	var byIndex map[string]int
	add := func(key string, index []int, f fieldWithPrefix) {
		chain := fmt.Sprint(index)
		if i, ok := byIndex[chain]; ok {
			groups[i].fields = append(groups[i].fields, f)
			return
		}
		if byIndex == nil {
			byIndex = make(map[string]int)
		}
		byIndex[chain] = len(groups)
		groups = append(groups, requiredGroup{key: key, index: index, fields: []fieldWithPrefix{f}})
	}
	for _, field := range info.fields {
		// Fields promoted through an embedded pointer are required as through a value.
		if ft := indirectType(field.typ); ft.Kind() == reflect.Struct && (ft == field.typ || field.isAnonymous) && !field.whole {
			nested := c.get(ft)
			prefixes := info.names(field)
			for _, prefix := range prefixes {
				nestedPrefix := prefix + "."
				for _, group := range nested.requiredGroups {
					requiredKey := field.canonicalAlias + "." + group.key
					index := slices.Concat(field.index, group.index)
					for _, nestedField := range group.fields {
						add(requiredKey, index, nestedField.below(nestedPrefix))
					}
				}
			}
			if len(prefixes) == 0 { // no key reaches the struct, yet its fields stay required
				for _, group := range nested.requiredGroups {
					index := slices.Concat(field.index, group.index)
					for _, nestedField := range group.fields {
						add(field.canonicalAlias+"."+group.key, index, newFieldWithPaths(nestedField.fieldInfo, "", nil))
					}
				}
			}
		}
		if field.isRequired {
			add(field.canonicalAlias, field.index, newFieldWithPaths(field, "", info.names(field)))
		}
	}
	return groups
}

// buildRequiredIndex indexes info's required groups by the nested-key prefix
// that can satisfy them ("d." for required key "d"), so that a source key can
// be resolved against all of them at once. For keys in another case, it also
// indexes them by their paths and prefixes lowercased.
func buildRequiredIndex(info *structInfo) {
	groups := info.requiredGroups
	if len(groups) == 0 {
		return
	}
	info.requiredPrefixes = make(map[string][]requiredPrefix)
	info.foldedRequiredPaths = make(map[string][]requiredPrefix)
	info.foldedRequiredPrefixes = make(map[string][]requiredPrefix)
	for gi := range groups {
		for _, f := range groups[gi].fields {
			for _, path := range f.searchPaths {
				lower := utilstrings.ToLower(path)
				info.requiredMixedCase = info.requiredMixedCase || lower != path
				addRequiredOwner(info.foldedRequiredPaths, lower, path, gi, f.typ)
			}
			typ := f.typ
			if f.mapValue != nil {
				// A key under a map field gives one entry, so it is empty
				// when a value of the map's value type would be.
				typ = typ.Elem()
			}
			for _, dot := range f.searchPathDots {
				addRequiredOwner(info.requiredPrefixes, dot, dot, gi, typ)
				lower := utilstrings.ToLower(dot)
				info.requiredMixedCase = info.requiredMixedCase || lower != dot
				addRequiredOwner(info.foldedRequiredPrefixes, lower, dot, gi, typ)
				info.maxRequiredPrefixLen = max(info.maxRequiredPrefixLen, len(dot))
			}
		}
	}
}

// addRequiredOwner adds group gi, reached by path, to index[key]. It adds it
// once per field type and path, since several fields of a group can reach the
// same key.
func addRequiredOwner(index map[string][]requiredPrefix, key, path string, gi int, typ reflect.Type) {
	owner := requiredPrefix{group: gi, typ: typ, path: path}
	if owners := index[key]; !slices.Contains(owners, owner) {
		index[key] = append(owners, owner)
	}
}

// keyReaches reports whether key reaches what path leads to, where path equals
// the start of key but for case. It may not, because key can name a twin, a
// field whose name differs only in case.
func (c *cache) keyReaches(info *structInfo, key, path string) bool {
	if strings.HasPrefix(key, path) {
		return true
	}
	a, errA := c.parsePathInfo(key, info)
	b, errB := c.parsePathInfo(path+key[len(path):], info)
	return errA == nil && errB == nil && slices.EqualFunc(a, b, samePart)
}

// samePart reports whether a and b, parts at the same place of two paths from
// one struct, lead to the same field or element. It compares the index chains
// of their hops, because the fieldInfos cannot tell. A cached path keeps the
// ones it was parsed with, which can be of another build of a type's metadata
// than the one the cache now serves.
func samePart(a, b pathPart) bool {
	return a.index == b.index &&
		slices.EqualFunc(a.hops, b.hops, func(g, h pathHop) bool { return slices.Equal(g.index, h.index) })
}

// hasCaseTwins reports whether two field names differ only in case, either in
// info or in a struct that its direct paths or its required keys reach into.
func (c *cache) hasCaseTwins(info *structInfo) bool {
	if info.namesakes != nil {
		return true
	}
	if info.exact { // else fieldsByName is keyed in lower case
		folded := make(map[string]bool, len(info.fieldsByName))
		for key := range info.fieldsByName {
			lower := utilstrings.ToLower(key)
			if folded[lower] {
				return true
			}
			folded[lower] = true
		}
	}
	for _, f := range info.fields {
		ft := indirectType(f.typ)
		if ft.Kind() == reflect.Struct && (ft == f.typ || f.isAnonymous) && !f.whole && c.get(ft).caseTwins {
			return true
		}
	}
	return false
}

// containsAlias reports whether a field of infos takes the name of f (see key).
// Under ExactNames an embedded struct takes none.
func containsAlias(infos []*structInfo, f *fieldInfo) bool {
	for _, info := range infos {
		if g, ok := info.fieldsByName[info.key(f)]; ok && (!info.exact || !g.promotes()) {
			return true
		}
	}
	return false
}

// containsSpelling reports whether f cannot be a namesake (see addNamesakes) of
// the fields of infos. It cannot if one of them has its name in the same case,
// or in any case at another embedding depth, or if f or the field that takes its
// name in any case is an embedded struct.
func containsSpelling(infos []*structInfo, f *fieldInfo) bool {
	if f.promotes() {
		return true
	}
	for _, info := range infos {
		if g, ok := info.fieldsByName[info.key(f)]; ok && (g.alias == f.alias || g.promotes() || len(g.index) != len(f.index)) {
			return true
		}
		for alias, g := range info.namesakes {
			if alias == f.alias || len(g.index) != len(f.index) && utils.EqualFold(alias, f.alias) {
				return true
			}
		}
	}
	return false
}

type fieldInfo struct {
	typ reflect.Type
	// fastKind is the field's builtin scalar kind when decode can set it
	// directly, and Invalid otherwise. Decode can for an exported field that is
	// no pointer and has no unmarshaler or custom converter. Decode sets no
	// unexported field, and never asks an unexported field's kind.
	fastKind reflect.Kind
	// offset is the field's place in its struct. Decode uses it to set a field
	// with a fastKind in place, when the field is one of the struct's own and
	// not promoted from an embedded struct.
	offset uintptr
	// index is the field index chain relative to the struct type whose
	// structInfo holds this fieldInfo. Promoted fields carry the full chain
	// through the embedded structs, and a copy is made per promotion level.
	index []int
	// name is the field name in the struct.
	name  string
	alias string
	// aliasLower is the pre-computed lowercase alias for fast lookups.
	aliasLower string
	// spelledOnly is set on a promoted field if another embedded struct promotes
	// one from the same depth whose name differs from its own only in case. Only
	// a key spelled exactly like it reaches it.
	spelledOnly bool
	// canonicalAlias is almost the same as the alias, but is prefixed with
	// an embedded struct field alias in dotted notation if this field is
	// promoted from the struct.
	// For instance, if the alias is "N" and this field is an embedded field
	// in a struct "X", canonicalAlias will be "X.N".
	canonicalAlias string
	// tagged is set when the alias comes from the tag, which ExactNames then
	// matches as written.
	tagged bool
	// unmarshalerInfo contains information regarding the
	// encoding.TextUnmarshaler implementation of the field type.
	unmarshalerInfo unmarshaler
	// derefUnmarshaler caches the encoding.TextUnmarshaler information for the
	// field type after one pointer dereference, which is what the decoder sees
	// after walking to the field. Only the type-level flags are meaningful, as
	// the decoder binds instances to live values itself.
	derefUnmarshaler unmarshaler
	// elemUnmarshaler is like derefUnmarshaler but for the fully unwrapped
	// slice element type. The decoder uses it when a path ends at a slice index
	// (e.g. "a.0") and the value at hand is an element of the slice field.
	elemUnmarshaler unmarshaler
	// isMultipart indicates whether the field type is one of the supported
	// multipart file header shapes. It is precomputed so that the decoder can
	// skip the type comparisons on every other field.
	isMultipart bool
	// whole marks a file field, or a struct (or slice of them) that a converter
	// or encoding.TextUnmarshaler fills. No key continues into the struct's own
	// fields.
	whole bool
	// nativeSlice is set when the field type after one pointer dereference, as
	// for derefUnmarshaler, is a slice that decode hands decodeBuiltinSlice
	// directly (see decodesNatively). A path ending at an index never meets
	// one, because only a slice of structs takes an index, and its element is a
	// struct or an array.
	nativeSlice bool
	// isSliceOfStructs indicates if the field type is a slice of structs, other
	// than one its own converter fills as a whole.
	isSliceOfStructs bool
	// elemStruct is the struct of the elements of a slice of structs that keys
	// name by index and go on below. It is nil for any other field.
	elemStruct reflect.Type
	// elemDefaults tells whether elemStruct has defaults to set or embedded
	// pointers to allocate, and whether the slice holds its elements by value
	// or by pointer (see defaultElement).
	elemDefaults uint8
	// isAnonymous indicates whether the field is embedded in the struct and
	// expanded as such. An embedded pointer leading back to the struct is a
	// named field instead (see leadsBack).
	isAnonymous  bool
	isRequired   bool
	defaultValue string
	// def is the default option resolved at build time (see resolveDefault). It
	// is nil for the fields that have none.
	def *fieldDefault
	// mapValue is set for a map field decoded entry by entry. It is the path
	// part that decode fills a map value with, and describes the map's value
	// type as a field of its own. It is nil for every other field.
	mapValue []pathPart
	// mapRoot is the path of an entry named by the bare alias, the same for every key.
	mapRoot []pathPart
	entries *sync.Pool
}

type defaultsPlan struct {
	allocs [][]int // nil embedded pointers to allocate, parents first
	steps  []defaultStep
	// structs lists the structs the steps lie in other than the plan's own,
	// each after the one that holds it (see defaultsWalk).
	structs []planStruct
	// types has the typeBit of each of structs set.
	types uint64
	// aliases reports that two of structs could be one struct in a destination
	// the caller filled. For that they must be of one type, and at least one of
	// them reached through a pointer.
	aliases bool
}

// planStruct is a struct that a defaults plan reaches without a pointer step.
// It is held by value, or behind an embedded pointer the plan expands.
type planStruct struct {
	index  []int   // to the struct, or to the embedded pointer to it
	typ    uintptr // the struct's type, as typeAddr gives it
	parent int     // the one of defaultsPlan.structs holding it, or -1
	ptr    bool    // index ends at an embedded pointer
}

// defaultStep is a defaulted field, or a named struct pointer walked when set.
type defaultStep struct {
	field *fieldInfo
	index []int
	in    int // the one of defaultsPlan.structs holding the field, or -1
}

// The values of fieldInfo.elemDefaults.
const (
	elemDefaultsNone      = iota // nothing to default in an element
	elemDefaultsByValue          // struct elements to default
	elemDefaultsByPointer        // pointer elements to default as they are allocated
)

// fieldDefault is what setDefaults assigns for a field's default option. val is
// for a scalar field, converted to the field type, or a pointer field,
// converted to the pointee type. slice is a template that a slice field's
// default is copied from. An element that failed to convert leaves the template
// short and sets err, which is reported each time the default applies. A kind
// that takes no default leaves val and slice unset and sets unsupported.
type fieldDefault struct {
	val   reflect.Value
	slice reflect.Value
	err   error
	// unsupported is set for a field of a kind that takes no default.
	unsupported bool
}

type pathPart struct {
	field *fieldInfo
	hops  []pathHop // path to the field: walks structs using field indices.
	index int       // struct index in slices of structs.
	// soleIndex is the single struct field index that hops walks, or -1 (see
	// soleHopIndex).
	soleIndex int
	// elem marks a terminal part whose path ended at a slice index ("a.0"). The
	// decoder's value is then an element of the slice field and not the field
	// itself.
	elem bool
	// checks tells markElements whether the element a part names holds required
	// checks, or whether one below it can (see elementChecksAt).
	checks uint8
	// keyStart is where the key of the map entry begins in the path, for a
	// terminal part through a map field. Such a part is never cached, so the
	// offset always refers to the path being decoded. An int32 fits in elem's
	// padding and leaves every other part the size it was. Zero marks a shared
	// mapRoot part, whose key follows the first '.'.
	keyStart int32
}

// soleHopIndex returns the single struct field index hops walks. It returns -1
// when the walk needs decode's general loop, which is for several hops, a
// promoted field's index chain, or embedded pointers to allocate on the way.
func soleHopIndex(hops []pathHop) int {
	if len(hops) != 1 || len(hops[0].ensure) != 0 || len(hops[0].index) != 1 {
		return -1
	}
	return hops[0].index[0]
}

// pathHop describes one named-field lookup along a path. index is the field
// index chain relative to the struct at this level, with more than one element
// when the field is promoted from embedded structs. ensure lists the anonymous
// pointer fields of that struct that must be allocated before the walk so that
// promoted fields stay reachable.
type pathHop struct {
	index  []int
	ensure []int
}

// ----------------------------------------------------------------------------

func indirectType(typ reflect.Type) reflect.Type {
	if typ.Kind() == reflect.Pointer {
		return typ.Elem()
	}
	return typ
}

// fieldAlias parses a field tag to get a field alias.
func fieldAlias(field reflect.StructField, tagName string) (alias string, options tagOptions) {
	if tag := field.Tag.Get(tagName); tag != "" {
		alias, options = parseTag(tag)
	}
	if alias == "" {
		alias = field.Name
	}
	return alias, options
}

// tagOptions is the string following a comma in a struct field's tag, or
// the empty string. It does not include the leading comma. Keeping the raw
// comma-separated string avoids the []string allocation of strings.Split on
// hot paths (the encoder parses tags on every Encode call).
type tagOptions string

// parseTag splits a struct field's url tag into its name and comma-separated
// options.
func parseTag(tag string) (string, tagOptions) {
	if before, after, ok := strings.Cut(tag, ","); ok {
		return before, tagOptions(after)
	}
	return tag, ""
}

// Contains checks whether the tagOptions contains the specified option.
func (o tagOptions) Contains(option string) bool {
	if o == "" {
		return false
	}
	for s := range strings.SplitSeq(string(o), ",") {
		if s == option {
			return true
		}
	}
	return false
}

func (o tagOptions) getDefaultOptionValue() string {
	if o == "" {
		return ""
	}
	for s := range strings.SplitSeq(string(o), ",") {
		if value, ok := strings.CutPrefix(s, "default:"); ok {
			return value
		}
	}
	return ""
}

// foldIndex is a read-only open-addressing index from lowercase keys to their
// parsed paths, probed ASCII case-insensitively. A key's slot comes from a hash
// of its case-folded bytes and is confirmed with utils.EqualFold. A mixed-case
// key, such as a header name, costs one probe, where a map needs one for the
// key as given and another for it folded. A key that names no field is turned
// away just as fast.
type foldIndex struct {
	// slots is a power of two long and at most half full, so every probe
	// reaches a free slot.
	slots []foldSlot
	mask  uint64
	len   int
	// lens has bit lenBit(len(key)) set for each key held.
	lens uint64
}

// lenBit returns the bit of foldIndex.lens for keys of length n. Lengths 64
// apart share a bit, which only lets a key through to the probe that settles
// it.
func lenBit(n int) uint64 {
	return 1 << (uint(n) & 63)
}

// unknownLengths returns the lengths no key of the index has, as the bits
// lenBit gives them, or none for an empty index. The index holds the direct
// paths, which name every field that a key without a dot can name. Such a key
// of one of these lengths therefore names no field. parsePathInfo would find
// the same, but this way the decoder does not have to hash the key.
func (x *foldIndex) unknownLengths() uint64 {
	if x.len == 0 {
		return 0
	}
	return ^x.lens
}

type foldSlot struct {
	key   string // "" marks a free slot, since no path is empty
	parts []pathPart
}

// newFoldIndex indexes paths, whose keys must be non-empty and differ in more
// than case.
func newFoldIndex(paths map[string][]pathPart) foldIndex {
	if len(paths) == 0 {
		return foldIndex{}
	}
	size := 8
	for size < 2*len(paths) {
		size *= 2
	}
	x := foldIndex{slots: make([]foldSlot, size), mask: uint64(size - 1), len: len(paths)}
	for key, parts := range paths {
		i := utils.HashFold(key) & x.mask
		for x.slots[i].key != "" {
			i = (i + 1) & x.mask
		}
		x.slots[i] = foldSlot{key: key, parts: parts}
		x.lens |= lenBit(len(key))
	}
	return x
}

// lookup returns the parts of the key that equals k ASCII case-insensitively.
func (x *foldIndex) lookup(k string) ([]pathPart, bool) {
	for i := utils.HashFold(k) & x.mask; ; i = (i + 1) & x.mask {
		s := &x.slots[i]
		if s.key == "" {
			return nil, false
		}
		if len(s.key) == len(k) && utils.EqualFold(s.key, k) {
			return s.parts, true
		}
	}
}
