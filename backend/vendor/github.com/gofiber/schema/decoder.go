// Copyright 2012 The Gorilla Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package schema

import (
	"encoding"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"mime/multipart"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	utilstrings "github.com/gofiber/utils/v2/strings"
)

const (
	defaultMaxSize = 16000
	// maxAllocBytes bounds the slices and pointer targets one call allocates.
	// No per-field limit bounds them: keys reach new ones per parent element or
	// pointer path, and a key's values size the slice they decode to. The index
	// limit bounds how many elements a slice grows to, but not their size.
	maxAllocBytes = 8 << 20
)

// errNotPointerToStruct is returned by Decode for invalid destinations. It is a
// package variable so that the check does not allocate on every call.
var errNotPointerToStruct = errors.New("schema: interface must be a pointer to struct")

var errAllocLimit = errors.New("schema: keys allocate past the per-call limit")

// errValuesChanged reports values that yield more items than the commas they
// held when their decode began allow for. That can happen when a converter
// rewrites the values while it runs.
var errValuesChanged = errors.New("schema: values changed while being decoded")

// fileKeyValues stands in for the value of a multipart file's key in the decode
// view. Nothing writes through a source map's values, and the map it goes into
// is this package's own copy, so one slice serves every file key.
var fileKeyValues = []string{""}

// valuesOfFileKey returns the values a key of the files map decodes with:
// fileKeyValues, or none for an empty list. An empty list holds no file, just
// as a key with no values holds no value, so a required field it names is
// missing.
func valuesOfFileKey(files []*multipart.FileHeader) []string {
	if len(files) == 0 {
		return nil
	}
	return fileKeyValues
}

// NewDecoder returns a new Decoder.
func NewDecoder() *Decoder {
	return &Decoder{cache: newCache(), maxSize: defaultMaxSize}
}

// Decoder decodes values from a map[string][]string to a struct.
type Decoder struct {
	cache             *cache
	zeroEmpty         bool
	ignoreUnknownKeys bool
	maxSize           int
}

// SetAliasTag changes the tag used to locate custom field aliases.
// The default tag is "schema".
func (d *Decoder) SetAliasTag(tag string) {
	d.cache.l.Lock()
	d.cache.tag = tag
	d.cache.reset()
	d.cache.l.Unlock()
}

// ZeroEmpty controls the behaviour when the decoder encounters empty values in
// a map. If z is true and a key in the map has the empty string as a value then
// the corresponding struct field is set to the zero value. A field that no
// value could set is left alone, such as a struct without a converter or
// TextUnmarshaler. If z is false then empty strings are ignored.
//
// The default value is false, that is empty values do not change the value of
// the struct field.
func (d *Decoder) ZeroEmpty(z bool) {
	d.zeroEmpty = z
}

// IgnoreUnknownKeys controls the behaviour when the decoder encounters unknown
// keys in the map.
// If i is true and an unknown field is encountered, it is ignored. This is
// similar to how unknown keys are handled by encoding/json.
// If i is false then Decode will return an error. Note that any valid keys
// will still be decoded in to the target struct.
//
// To preserve backwards compatibility, the default value is false.
func (d *Decoder) IgnoreUnknownKeys(i bool) {
	d.ignoreUnknownKeys = i
}

// ExactNames controls how strictly a key has to name a field. If e is true:
//
//   - A field with a name in its tag matches only that name as written.
//   - A field without a name in its tag still matches its Go name in any case.
//   - A promoted field matches only its own name, and is not reached through the
//     name of the struct it is embedded in.
//   - A slice index matches only in plain digits ("items.0", not "items.00").
//   - A field shadows an embedded struct of its name, so a key through that name
//     reaches only the field's own fields.
//
// A key in another spelling is an unknown key and fills no required field.
//
// The default value is false. Keys then match case-insensitively, and reach
// promoted fields also through the embedded struct's name. If the names of two
// fields at the same embedding depth differ only in case, a key spelled exactly
// like one of them goes to that field. A struct's own field shadows promoted
// ones in any case.
func (d *Decoder) ExactNames(e bool) {
	d.cache.l.Lock()
	d.cache.exact = e
	d.cache.reset()
	d.cache.l.Unlock()
}

// MaxSize limits the index a key may name in a slice of structs. A higher index
// is refused. Indexes above 1000 are refused whatever the size set here, so a
// larger size, such as the default, has no effect of its own.
//
// Choose MaxSize carefully, as a slice grows to hold the index named. The key
// "items.1000.name" alone creates 1,001 elements, all but one of them zero.
func (d *Decoder) MaxSize(size int) {
	d.maxSize = size
}

// RegisterConverter registers a converter function for a custom type. It
// replaces any converter registered for the type before, including one
// registered with RegisterConverterE.
func (d *Decoder) RegisterConverter(value any, converterFunc Converter) {
	d.cache.registerConverter(value, converterFunc)
}

// RegisterConverterE registers a converter function for a custom type that
// reports why a value does not convert. A non-nil error fails the conversion
// and is kept as the Err of the returned ConversionError. RegisterConverterE
// replaces any converter registered for the type before, including one
// registered with RegisterConverter.
func (d *Decoder) RegisterConverterE(value any, converterFunc ConverterE) {
	d.cache.registerConverterE(value, converterFunc)
}

// Decode decodes a map[string][]string to a struct.
//
// The first parameter must be a pointer to a struct.
//
// The second parameter is a map, typically url.Values from an HTTP request.
// Keys are "paths" in dotted notation to the struct fields and nested structs.
//
// See the package documentation for a full explanation of the mechanics.
func (d *Decoder) Decode(dst any, src map[string][]string, files ...map[string][]*multipart.FileHeader) error {
	var multipartFiles map[string][]*multipart.FileHeader

	if len(files) > 0 {
		multipartFiles = files[0]
	}

	// Add files as empty string values to the decode view so path parsing
	// works uniformly. Work on a copy: the caller's src map must not be
	// mutated (and a caller-provided value under a file's key must not be
	// overwritten in it).
	if len(multipartFiles) > 0 {
		merged := make(map[string][]string, len(src)+len(multipartFiles))
		maps.Copy(merged, src)
		for path, fhs := range multipartFiles {
			merged[path] = valuesOfFileKey(fhs)
		}
		src = merged
	}

	return d.decodeSource(dst, src, nil, multipartFiles)
}

// DecodeValues decodes key/value pairs to a struct, as Decode decodes the map
// they make. values[i] is a value of the key keys[i], and a key given more than
// once has all of its values, in the order given. A caller that has the pairs
// one at a time, as from a parsed query string, does not have to build that
// map, and the decode does not have to iterate it.
//
// Several keys can name the same field, such as keys that differ only in case.
// DecodeValues decodes the keys in the order of their first pairs, so the key
// whose first pair comes last wins. With Decode, the key that the map yields
// last wins.
//
// Files are decoded in the same pass, as Decode decodes them. A map has no
// order, so the files' keys are decoded first, in sorted order. If several of
// them name one file field, the last in that order wins, and in a slice field
// it replaces the files of an earlier key. A file's key replaces the values a
// pair gives it, as in Decode.
//
// The first parameter must be a pointer to a struct, and keys and values must
// be the same length. The slices are only read, and only during the call.
func (d *Decoder) DecodeValues(dst any, keys, values []string, files ...map[string][]*multipart.FileHeader) error {
	if len(keys) != len(values) {
		return errValuesLength
	}
	var fileMap map[string][]*multipart.FileHeader
	if len(files) > 0 && len(files[0]) > 0 {
		fileMap = files[0]
		// Declared here, so that a call without files does not zero them.
		var keyBuf, valueBuf [maxInlineFilePairs]string
		keys, values = withFileKeys(fileMap, keys, values, keyBuf[:0], valueBuf[:0])
	}
	// The index is set up field by field where it lies. Go puts a literal for
	// a variable whose address is taken, or a call's result, together
	// elsewhere and copies it over, and the copy reads back in wide loads the
	// words just stored in narrow ones, which stalls each load.
	var p pairIndex
	var pooled *[4 * maxPooledPairs]int32
	p.keys, p.values, p.files = keys, values, len(fileMap)
	if n := len(keys); n <= maxScanPairs {
		var next, last [maxScanPairs]int32
		p.next, p.last = next[:n], last[:n]
	} else if n <= maxInlinePairs {
		var table [2 * maxInlinePairs]int32
		var next, last [maxInlinePairs]int32
		p.table, p.next, p.last = table[:indexSize(n)], next[:n], last[:n]
	} else {
		// One array holds all three, a pooled one for up to maxPooledPairs:
		// the request chooses how many pairs there are.
		size := indexSize(n)
		var index []int32
		if n <= maxPooledPairs {
			pooled = acquireIndex()
			index = pooled[:size+2*n]
			clear(index)
		} else {
			index = make([]int32, size+2*n)
		}
		p.table, p.next, p.last = index[:size:size], index[size:size+n:size+n], index[size+n:]
	}
	p.index()
	err := d.decodeSource(dst, nil, &p, fileMap)
	if pooled != nil {
		// decodeSource recovers from a panic itself, so it always gets here.
		indexPool.Put(pooled)
	}
	return err
}

// maxPooledPairs is the most pairs DecodeValues indexes in an array of
// indexPool. For more it allocates one.
const maxPooledPairs = 256

// indexPool holds arrays that index up to maxPooledPairs pairs. Calls with more
// than maxInlinePairs pairs use them, and would otherwise allocate one each.
var indexPool = sync.Pool{New: func() any { return new([4 * maxPooledPairs]int32) }}

// acquireIndex returns an array of indexPool.
func acquireIndex() *[4 * maxPooledPairs]int32 {
	a, _ := indexPool.Get().(*[4 * maxPooledPairs]int32)
	return a
}

// maxInlineFilePairs is how many pairs, files' keys included, DecodeValues lays
// out for files in arrays on its own stack. More go in slices allocated for the
// call.
const maxInlineFilePairs = 16

// withFileKeys returns the pairs that DecodeValues decodes when it is given
// files, appended to keyBuf and valueBuf. The files' keys come first, sorted,
// and then the pairs whose key no file has.
func withFileKeys(files map[string][]*multipart.FileHeader, keys, values, keyBuf, valueBuf []string) ([]string, []string) {
	if n := len(files) + len(keys); n > cap(keyBuf) {
		keyBuf, valueBuf = make([]string, 0, n), make([]string, 0, n)
	}
	allKeys := slices.AppendSeq(keyBuf, maps.Keys(files))
	slices.Sort(allKeys)
	allValues := append(valueBuf, make([]string, len(allKeys))...)
	for i, key := range keys {
		if _, ok := files[key]; !ok {
			allKeys, allValues = append(allKeys, key), append(allValues, values[i])
		}
	}
	return allKeys, allValues
}

// decodeSource decodes the map Decode was given, or the pairs DecodeValues was
// given, into dst, with the files. The two come as separate parameters so that
// copying the map's entries cannot take the pairs' index, held on DecodeValues'
// stack, to the heap.
func (d *Decoder) decodeSource(dst any, m map[string][]string, pairs *pairIndex, multipartFiles map[string][]*multipart.FileHeader) (err error) {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return errNotPointerToStruct
	}

	// Catch panics from the decoder and return them as an error.
	// This is needed because the decoder calls reflect and reflect panics.
	// Installed before any other work so nothing can crash the caller.
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("schema: panic while decoding: %v", r)
			}
		}
	}()

	v = v.Elem()
	t := v.Type()
	rootInfo := d.cache.get(t)
	var errs MultiError
	src := &source{m: m, pairs: pairs, files: multipartFiles}
	// Required-key bookkeeping rides along with the loop below so src is
	// walked once: the direct lookups settle almost every group here, and
	// the rest are answered by the nested keys the loop visits anyway.
	var satisfied, decided []uint64
	pending := 0
	if len(rootInfo.requiredGroups) > 0 {
		// Declared here so a struct with no required keys never pays to
		// zero it.
		var requiredBits [requiredBitWords]uint64
		satisfied, pending = markProvidedDirectly(rootInfo.requiredGroups, src, requiredBits[:])
		if d.zeroEmpty {
			// The groups an empty value has zeroed, which the decode order
			// settles from then on (see markAssigned).
			var decidedBits [requiredBitWords]uint64
			if len(satisfied) <= len(decidedBits) {
				decided = decidedBits[:len(satisfied)]
			} else {
				decided = make([]uint64, len(satisfied))
			}
		}
	}
	var grow growTracker
	if rootInfo.needsDefaultsWalk {
		// Declared here so a struct with no defaults never pays to zero it.
		var provided providedFields
		grow.provided = &provided
	}
	// The required state of the slice elements keys name, see markElements.
	var elems *elementChecks
	// The state decodeKey carries from key to key is kept in variables of
	// its own rather than a struct: the compiler would let the stack values
	// above escape along with the errors a struct holding both returns.
	// A key known to name no field is passed over unless it is reported:
	// most of a request's headers are, for a struct that binds a few. A key
	// without a dot of a length that unknownLengths gives is one, which its
	// length alone rules out for every other key.
	var unknown uint64
	if d.ignoreUnknownKeys {
		unknown = rootInfo.directIndex.unknownLengths()
	}
	if p := src.pairs; p != nil {
		for _, path := range p.keys[:p.files] {
			errs, pending = d.decodeKey(v, rootInfo, multipartFiles, &grow, &elems, satisfied, decided, path, valuesOfFileKey(multipartFiles[path]), errs, pending)
		}
		// A key whose pairs are not adjacent gathers its values here.
		var scratch [8]string
		keys, values, last, next := p.keys, p.values, p.last, p.next
		for i := p.files; i < len(keys); i++ {
			key := keys[i]
			if last[i] < 0 || unknown&lenBit(len(key)) != 0 && strings.IndexByte(key, '.') < 0 {
				continue // a pair after its key's first, or a key that names no field
			}
			// Most keys have one pair, whose value needs no gathering.
			vals := values[i : i+1 : i+1]
			if next[i] != 0 {
				vals = p.group(i, scratch[:0])
			}
			errs, pending = d.decodeKey(v, rootInfo, multipartFiles, &grow, &elems, satisfied, decided, key, vals, errs, pending)
		}
	} else {
		for path, values := range src.m {
			if unknown&lenBit(len(path)) != 0 && strings.IndexByte(path, '.') < 0 {
				continue
			}
			errs, pending = d.decodeKey(v, rootInfo, multipartFiles, &grow, &elems, satisfied, decided, path, values, errs, pending)
		}
	}
	if pending > 0 {
		if anyBit(decided) {
			pending = markProvidedFoldedUndecided(d.cache, rootInfo, src, satisfied, decided, pending)
		} else {
			pending = markProvidedFolded(d.cache, rootInfo, src, satisfied, pending)
		}
	}
	if rootInfo.needsDefaultsWalk {
		// The walk starts in the destination, which a pointer can lead back
		// to. It counts on from what the keys allocated, in a tracker of its
		// own (see defaultsWalk).
		w := defaultsWalk{root: rootInfo, n: 1, grow: growTracker{used: grow.used}}
		w.walked[0] = structAt(reflect.ValueOf(dst).UnsafePointer(), t)
		grow.provided.settle()
		errs = mergeErrors(errs, d.setDefaults(rootInfo, v, &w, grow.provided))
		// What the walk allocated counts toward what the element errors
		// below may take.
		grow.used = w.grow.used
	}
	if rootInfo.requiredUnexported && pending < len(rootInfo.requiredGroups) {
		pending = dropUnreachable(rootInfo.requiredGroups, satisfied, pending, v)
	}
	errs = mergeErrors(errs, missingRequired(rootInfo.requiredGroups, satisfied, pending))
	if elems != nil {
		errs = elems.missing(d.cache, rootInfo, v, errs, &grow)
		elems.release()
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// decodeKey decodes the values of one source key into v, the struct whose
// metadata is rootInfo. It returns errs with any error it met added, and
// pending less the required groups the key settles in satisfied. The required
// checks of the slice elements the key names it settles in *elems.
func (d *Decoder) decodeKey(
	v reflect.Value, rootInfo *structInfo, files map[string][]*multipart.FileHeader, grow *growTracker,
	elems **elementChecks, satisfied, decided []uint64, path string, values []string, errs MultiError, pending int,
) (MultiError, int) {
	parts, err := d.cache.parsePathInfo(path, rootInfo)
	if err == nil && rootInfo.exact && d.cache.spelledOther(path, parts, rootInfo) {
		err = errInvalidPath // a spelling ExactNames refuses names no field
	}
	if err == nil {
		// Only an empty value can zero a required field, and only a key
		// after one did can provide it again.
		if decided != nil && (len(values) == 0 || values[len(values)-1] == "" || anyBit(decided)) {
			pending = markAssigned(d.cache, rootInfo, path, values, satisfied, decided, pending)
		}
		if pending > 0 {
			if i := strings.IndexByte(path, '.'); i >= 0 && len(values) > 0 {
				pending = markProvidedByNestedKey(d.cache, true, rootInfo, path, i+1, values, satisfied, pending)
			}
		}
		// Only a path through an index, which names an element, has more than one part.
		if len(parts) > 1 && parts[0].checks != 0 {
			err = markElements(d.cache, elems, grow, parts, values, d.zeroEmpty, d.maxSize)
		}
		if err == nil {
			var filesSlice []*multipart.FileHeader
			if files != nil {
				filesSlice = files[path]
			}
			err = d.decode(v, path, parts, values, filesSlice, grow, false)
		}
		if err != nil {
			errs = appendError(errs, path, err)
		}
		// A key that names no field is by far the most common failure, and
		// parsePathInfo returns its sentinels unwrapped; the others are limits.
	} else if err != errInvalidPath { //nolint:errorlint // see above
		errs = appendError(errs, path, err)
	} else if !d.ignoreUnknownKeys {
		errs = appendError(errs, path, UnknownKeyError{Key: path})
	}
	return errs, pending
}

// The errors setDefaults reports for a field whose default option cannot be
// used.
var (
	errUnsupportedDefault = errors.New("default option is supported only on: bool, float variants, string, unit variants types or their corresponding pointers or slices")
	errRequiredDefault    = errors.New("required fields cannot have a default value")
)

// resolveDefault converts the field's default option once, when the struct
// metadata is built, so that setDefaults assigns a resolved value on every call
// without converting the string again. The option is supported on basic types,
// and on pointers to and slices of them. Slice and pointer defaults are still
// created per call, so no two decoded values share one.
func (f *fieldInfo) resolveDefault() {
	if f.defaultValue == "" {
		return
	}
	def := &fieldDefault{}
	f.def = def
	switch f.typ.Kind() {
	case reflect.Slice:
		elemT := f.typ.Elem()
		conv := getBuiltinConverter(elemT.Kind())
		if conv == nil {
			def.unsupported = true
			return
		}
		tmpl := reflect.MakeSlice(f.typ, 0, strings.Count(f.defaultValue, "|")+1)
		for val := range strings.SplitSeq(f.defaultValue, "|") {
			v := conv(val)
			if !v.IsValid() {
				def.err = fmt.Errorf("failed setting default: %s is not compatible with field %s type", val, f.name)
				break
			}
			// Builtin converters return the underlying kind; convert to the
			// (possibly named) element type, else Append panics for []MyInt.
			tmpl = reflect.Append(tmpl, v.Convert(elemT))
		}
		def.slice = tmpl
	case reflect.Pointer:
		t1 := f.typ.Elem()
		def.unsupported = t1.Kind() == reflect.Struct || t1.Kind() == reflect.Slice
		if conv := getBuiltinConverter(t1.Kind()); conv != nil {
			if v := conv(f.defaultValue); v.IsValid() {
				def.val = v.Convert(t1)
			}
		}
	default:
		conv := getBuiltinConverter(f.typ.Kind())
		def.unsupported = conv == nil
		if conv != nil {
			if v := conv(f.defaultValue); v.IsValid() {
				def.val = v.Convert(f.typ)
			}
		}
	}
}

// setDefault sets the default of the field f in v, a zero field that can be
// set, if it has one. A slice or pointer is made fresh, so that no two decoded
// values share one, and counts toward grow as at least floor bytes. When grow
// refuses that, setDefault sets nothing and reports false.
func setDefault(f *fieldInfo, v reflect.Value, grow *growTracker, floor uintptr) bool {
	def := f.def
	switch {
	case def.slice.IsValid():
		// The capacity is the number of values in the tag, so the product is small.
		if grow.charge(1, max(uintptr(def.slice.Cap())*f.typ.Elem().Size(), floor)) != nil {
			return false
		}
		// v is zero, so nil: Grow gives it an array of its own in place,
		// where MakeSlice would allocate a slice header besides. The
		// capacity is the tag's, as MakeSlice's would be, not the one the
		// allocator rounded it to.
		v.Grow(def.slice.Cap())
		v.SetLen(def.slice.Len())
		v.SetCap(def.slice.Cap())
		reflect.Copy(v, def.slice)
	case !def.val.IsValid():
		// A value that does not convert sets nothing.
	case f.typ.Kind() == reflect.Pointer:
		t1 := f.typ.Elem()
		if grow.charge(1, max(t1.Size(), floor)) != nil {
			return false
		}
		// *elem is assignable to the field even when the field's type is
		// itself a named pointer type (type MyIntPtr *MyInt), where
		// converting a *int directly would panic.
		p := reflect.New(t1)
		p.Elem().Set(def.val)
		v.Set(p)
	default:
		// The kind's own setter skips the checks Set makes; def.val is of
		// v's type already.
		switch v.Kind() {
		case reflect.String:
			v.SetString(def.val.String())
		case reflect.Bool:
			v.SetBool(def.val.Bool())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			v.SetInt(def.val.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			v.SetUint(def.val.Uint())
		default: // a float, the last of the kinds that take a default
			v.SetFloat(def.val.Float())
		}
	}
	return true
}

// defaultsWalk is the state of one setDefaults walk: the structs walked so far.
//
// A destination the caller filled can hold a struct in several places, under
// two pointers, or under a pointer and by value in another struct. It can also
// hold a pointer back to a struct the walk is inside. Each struct is walked
// once, by the walk that reaches it first. A second walk would find nothing
// left to do, and around a cycle it would recurse until the stack ran out, a
// fatal error no recover catches.
//
// The walk reaches a struct through a pointer it follows, or from the struct
// that holds it by value or behind an embedded pointer. In the second case it
// claims the struct when the walk of the holder starts, so that no pointer
// followed from there takes it first.
//
// The record of the fields that keys named is not part of defaultsWalk. The
// structs recorded go to the heap when there are many, and the compiler takes
// what is kept beside them to go there as well. That would move the record off
// the stack Decode keeps it on.
type defaultsWalk struct {
	// root describes the destination, for pointed.
	root *structInfo
	// tracking is set once a struct can be reached a second time. That is from
	// the first pointer the walk follows, or from the start for a plan in which
	// two structs can be one (see defaultsPlan.aliases). Until then only the
	// destination is recorded, which is what nearly every walk does.
	tracking bool
	// pointed holds the types of the structs a pointer can lead to, once the
	// walk has asked for them (see cache.pointedTypes).
	pointed *pointedSet
	// walked holds the first structs walked. When there are more than fit, all
	// of them move to more. Every set pointer to a struct with something to
	// default takes a place, so there is room for those of a wide destination.
	walked [16]walkedStruct
	n      int
	more   walkedSet
	// grow counts what the walk allocates in the structs it reaches through a
	// pointer toward maxAllocBytes, on top of what the keys allocated. The keys
	// choose how many such structs there are, and the walk allocates in each.
	//
	// It counts in every such struct, even one that was in the destination
	// before the call. The walk cannot tell who made a struct, and one that the
	// caller filled from the same request, with another decoder, is the
	// client's choice as much as one a key made. What the walk allocates in the
	// destination itself is bounded by the type and not counted.
	//
	// The tracker is held here by value, so that neither it nor the walk moves
	// to the heap.
	grow growTracker
	// depth is the number of pointers the walk followed to the struct it is in.
	depth int
	// refused is set once the budget refused the walk an allocation.
	refused bool
}

// tracker returns what the walk's allocations in its current struct count
// toward. For the destination that is nothing.
func (w *defaultsWalk) tracker() *growTracker {
	if w.depth == 0 {
		return nil
	}
	return &w.grow
}

// refuse reports, the first time only, that the budget leaves no room for what
// the default of the field name allocates. From then on the walk follows no
// pointer and allocates nothing in the structs it reached through one. It still
// sets the defaults that allocate nothing there, and all those of the
// destination itself.
func (w *defaultsWalk) refuse(errs MultiError, name string) MultiError {
	if w.refused {
		return errs
	}
	w.refused = true
	w.grow.used = maxAllocBytes
	return appendError(errs, "default-"+name, errAllocLimit)
}

// walkedStruct is a struct by address and type, since a struct and its first
// field share an address. Structs of size zero can share one too, but hold
// nothing a default can be set in. The address stays a pointer, which the
// runtime keeps right if the struct lies on a stack that moves. The type is
// kept in one word, as typeAddr gives it, because type descriptors stay where
// they are.
type walkedStruct struct {
	p unsafe.Pointer
	t uintptr
}

// structAt returns the walkedStruct of the struct of type t at p.
func structAt(p unsafe.Pointer, t reflect.Type) walkedStruct {
	return walkedStruct{p: p, t: typeAddr(t)}
}

// walkedSet is a set of structs for a walk that has many. A destination that
// another decoder filled can be thousands of structs deep, and each is one
// insertion. The slots are probed from the one the address hashes to, and the
// set doubles when three quarters of them are taken.
type walkedSet struct {
	slots []walkedStruct // a power of two long; the zero value is a free slot
	n     int
}

// add puts s in the set and reports whether it was not in it.
func (set *walkedSet) add(s walkedStruct) bool {
	if 4*(set.n+1) > 3*len(set.slots) {
		old := set.slots
		set.slots, set.n = make([]walkedStruct, max(2*len(old), 64)), 0
		for _, moved := range old {
			if moved != (walkedStruct{}) {
				set.put(moved)
			}
		}
	}
	return set.put(s)
}

// put is add for a set with a free slot.
func (set *walkedSet) put(s walkedStruct) bool {
	i := set.slot(s)
	if set.slots[i] == s {
		return false
	}
	set.slots[i] = s
	set.n++
	return true
}

// has reports whether s is in the set.
func (set *walkedSet) has(s walkedStruct) bool {
	return set.slots != nil && set.slots[set.slot(s)] == s
}

// slot returns the slot that holds s, or the free one it goes to, in a set
// with a free slot.
func (set *walkedSet) slot(s walkedStruct) int {
	mask := len(set.slots) - 1
	// Structs lie words apart, so the low bits of an address say little
	// about it; the product spreads them over the high ones.
	for i := int(uint64(uintptr(s.p))*0x9E3779B97F4A7C15>>32) & mask; ; i = (i + 1) & mask {
		if set.slots[i] == s || set.slots[i] == (walkedStruct{}) {
			return i
		}
	}
}

// enter marks s walked, and reports whether it had not been.
func (w *defaultsWalk) enter(s walkedStruct) bool {
	if w.more.slots != nil {
		return w.more.add(s)
	}
	if slices.Contains(w.walked[:w.n], s) {
		return false
	}
	if w.n < len(w.walked) {
		w.walked[w.n] = s
		w.n++
		return true
	}
	for _, moved := range w.walked {
		w.more.add(moved)
	}
	return w.more.add(s)
}

// providedFields records the fields with a default option that a key of the
// call named and left zero. The setDefaults walk finds them zero and has to
// leave them so.
//
// The decoder resolves the key, so the record follows every spelling the
// decoder accepts, whichever embedded structs the key names on the way and
// through any pointer. It holds no key the decoder refused. A field is recorded
// by address and type, as a walkedStruct is, because a struct and its first
// field share an address but not a type.
//
// Few keys send a zero to a field that has a default, so the first ones are
// kept inline and an ordinary call allocates nothing for them.
type providedFields struct {
	// named is the field the last such key named. It is named before its key is
	// decoded, so whether the key left it zero shows only later, when the next
	// field is named or the walk starts.
	named reflect.Value
	zero  [16]walkedStruct
	n     int
	more  walkedSet
}

// name notes that a key names the field v, before the key is decoded.
func (p *providedFields) name(v reflect.Value) {
	p.settle()
	p.named = v
}

// settle records the field named last if its key left it zero.
func (p *providedFields) settle() {
	v := p.named
	if !v.IsValid() || !v.IsZero() {
		return
	}
	s := structAt(unsafe.Pointer(v.UnsafeAddr()), v.Type())
	switch {
	case p.more.slots != nil:
		p.more.add(s)
	case slices.Contains(p.zero[:p.n], s):
		// Recorded for another key of the field.
	case p.n < len(p.zero):
		p.zero[p.n] = s
		p.n++
	default:
		for _, moved := range p.zero {
			p.more.add(moved)
		}
		p.more.add(s)
	}
}

// has reports whether a key named v, a field the walk found zero.
func (p *providedFields) has(v reflect.Value) bool {
	if p.n == 0 {
		return false // nothing recorded, as in nearly every call
	}
	s := structAt(unsafe.Pointer(v.UnsafeAddr()), v.Type())
	if p.more.slots != nil {
		return p.more.has(s)
	}
	return slices.Contains(p.zero[:p.n], s)
}

// claims reports whether the plan holds a struct that the walk has to claim,
// which is one of a type that a pointer leads to somewhere in the destination.
// Most structs are of other types, and no other walk can reach those.
func (w *defaultsWalk) claims(c *cache, plan *defaultsPlan) bool {
	if w.pointed == nil {
		w.pointed = c.pointedTypes(w.root)
	}
	return plan.types&w.pointed.bits != 0
}

// claim marks the structs the plan reaches in v without a pointer step as
// walked. It returns the ones that were walked already as a set of bits, bit
// i&63 of word i>>6 for plan.structs[i], or nil when there are none. Their
// steps are left to the walk that reached them first. So are the steps of the
// structs they hold, which that walk reached with them.
func (w *defaultsWalk) claim(plan *defaultsPlan, v reflect.Value) []uint64 {
	var taken []uint64
	for i := range plan.structs {
		s := &plan.structs[i]
		if s.parent < 0 || taken == nil || taken[s.parent>>6]&(1<<(s.parent&63)) == 0 {
			if !slices.Contains(w.pointed.types, s.typ) {
				continue
			}
			held, err := walkIndexChain(v, s.index, w.tracker())
			if err != nil || !held.IsValid() || s.ptr && held.IsNil() {
				// Behind a nil pointer that cannot be set, or that the budget
				// refuses, where no step finds anything either.
				continue
			}
			p := held
			if !s.ptr {
				p = held.Addr()
			}
			if w.enter(walkedStruct{p: p.UnsafePointer(), t: s.typ}) {
				continue
			}
		}
		if taken == nil {
			taken = make([]uint64, (len(plan.structs)+63)>>6)
		}
		taken[i>>6] |= 1 << (i & 63)
	}
	return taken
}

// setDefaults runs the planned walk of v, the struct struc describes. A zero
// field in provided keeps its zero, because a key of the call named it. The
// caller has checked that the walk can have an effect. It skips the walk where
// struc.needsDefaultsWalk is unset, which means no default tags and no
// anonymous embedded pointers to allocate anywhere in the tree. That is by far
// the most common case.
func (d *Decoder) setDefaults(struc *structInfo, v reflect.Value, w *defaultsWalk, provided *providedFields) MultiError {
	var errs MultiError
	plan := &struc.defaults
	grow := w.tracker()

	// Allocate nil anonymous embedded pointer fields so their promoted
	// fields stay reachable. One that cannot be set, as in a struct held by
	// an unexported named field, stays nil: Set would panic.
	for _, chain := range plan.allocs {
		field, err := walkIndexChain(v, chain, grow)
		if err == nil && field.IsValid() && field.IsNil() && field.CanSet() {
			err = grow.alloc(field, field.Type().Elem())
		}
		if err != nil {
			errs = w.refuse(errs, v.Type().FieldByIndex(chain).Name)
		}
	}

	// The structs of the plan that another walk reached first. A plan that
	// holds no struct has none, which is asked here to spare most walks a
	// call.
	var taken []uint64
	if plan.types != 0 && (w.tracking || plan.aliases) {
		if w.tracking = true; w.claims(d.cache, plan) {
			taken = w.claim(plan, v)
		}
	}

	for i := range plan.steps {
		s := &plan.steps[i]
		if taken != nil && s.in >= 0 && taken[s.in>>6]&(1<<(s.in&63)) != 0 {
			continue
		}
		f := s.field
		vCurrent, err := walkIndexChain(v, s.index, grow)
		if err != nil {
			errs = w.refuse(errs, f.name)
			continue
		}
		if !vCurrent.IsValid() {
			// Unreachable behind an unsettable nil embedded pointer.
			continue
		}

		def := f.def
		if def == nil {
			if vCurrent.IsNil() || w.refused {
				continue
			}
			// A struct the walk can do nothing in is neither walked nor
			// recorded: only a struct that is walked can be walked twice.
			elem := f.typ.Elem()
			next := d.cache.get(elem)
			if !next.needsDefaultsWalk {
				continue
			}
			if !w.tracking {
				// The first pointer followed: what this walk holds is its
				// own from here on. A walk that starts later claims what it
				// holds as it starts.
				if w.tracking = true; plan.types != 0 && w.claims(d.cache, plan) {
					taken = w.claim(plan, v)
				}
			}
			if w.enter(structAt(vCurrent.UnsafePointer(), elem)) {
				w.depth++
				errs = mergeErrors(errs, d.setDefaults(next, vCurrent.Elem(), w, provided))
				w.depth--
			}
			continue
		}
		if f.isRequired {
			errs = appendError(errs, "default-"+f.name, errRequiredDefault)
			continue
		}
		if !vCurrent.IsZero() || provided.has(vCurrent) {
			continue
		}
		// The default itself was resolved when the metadata was built; see
		// resolveDefault. Only the per-call parts remain: the errors of a
		// default its kind does not take or whose value does not convert,
		// and a fresh pointer or slice so no two decoded values share one.
		if def.unsupported {
			errs = appendError(errs, "default-"+f.name, errUnsupportedDefault)
		}
		if def.err != nil {
			errs = appendError(errs, "default-"+f.name, def.err)
		}
		// A field that cannot be set, as an unexported one, or one of a
		// struct held by an unexported named field, keeps its zero value, as
		// it does when a key names it: Set would panic. Only the errors of
		// its default are reported.
		if vCurrent.CanSet() && !setDefault(f, vCurrent, grow, 0) {
			errs = w.refuse(errs, f.name)
		}
	}

	return errs
}

// defaultElement sets the defaults of the element idx of v, the slice field f
// holds, when a key first names an element the call made. It does so before the
// keys below the element are decoded, so they win. An element no key names
// stays zero, as one key can add a thousand of them.
func (d *Decoder) defaultElement(v reflect.Value, idx int, f *fieldInfo, grow *growTracker) error {
	e := v.Index(idx)
	if f.elemDefaults == elemDefaultsByPointer {
		if !e.IsNil() || !e.CanSet() {
			return nil
		}
		if err := grow.alloc(e, f.elemStruct); err != nil {
			return err
		}
		e = e.Elem()
	} else if !grow.defaulted.take(v.UnsafePointer(), idx) {
		return nil
	}
	def := d.cache.elementDefaults(d.cache.get(f.elemStruct))
	if def.filled.IsValid() {
		e.Set(def.filled)
	}
	return def.allocate(e, grow)
}

// defaultedElements records, for each array of a slice the call grew, the
// elements that took their defaults. Holding the arrays keeps their addresses
// unique.
type defaultedElements struct {
	inline [2]defaultedArray
	n      int
	more   map[unsafe.Pointer]*defaultedArray
}

// defaultedArray is the record of one array, with bit i for element i. The bits
// past the first 64 are made only once an index goes there.
type defaultedArray struct {
	array unsafe.Pointer
	low   uint64
	high  *[maxParserIndex / 64]uint64
}

// defaultedBytes is what each array recorded counts toward maxAllocBytes. It is
// the same whether or not the record is kept inline, so that the count does not
// depend on the order of the keys.
const defaultedBytes = unsafe.Sizeof(defaultedArray{}) + unsafe.Sizeof([maxParserIndex / 64]uint64{}) + elementIndexBytes

// word returns the word that holds the bit of element i.
func (a *defaultedArray) word(i int) *uint64 {
	if i < 64 {
		return &a.low
	}
	if a.high == nil {
		a.high = new([maxParserIndex / 64]uint64)
	}
	return &a.high[i/64-1]
}

// find returns the record of the array, or nil if it has none.
func (r *defaultedElements) find(array unsafe.Pointer) *defaultedArray {
	for i := range r.n {
		if r.inline[i].array == array {
			return &r.inline[i]
		}
	}
	return r.more[array]
}

// grew follows a slice that grew from the array was to now. On the slice's
// first growth, its first fresh elements are the caller's and count as done.
func (r *defaultedElements) grew(was, now unsafe.Pointer, fresh int) {
	for i := range r.n {
		if r.inline[i].array == was {
			r.inline[i].array = now
			return
		}
	}
	if a, ok := r.more[was]; ok {
		delete(r.more, was)
		r.more[now] = a
		return
	}
	if r.n < len(r.inline) {
		r.inline[r.n].array = now
		r.inline[r.n].markFirst(fresh)
		r.n++
		return
	}
	if r.more == nil {
		r.more = make(map[unsafe.Pointer]*defaultedArray)
	}
	// Kept apart from the inline records, which would otherwise be taken to
	// go to the heap with it; its words past 64 come in the same allocation.
	m := new(struct {
		defaultedArray
		words [maxParserIndex / 64]uint64
	})
	m.high = &m.words
	m.markFirst(fresh)
	r.more[now] = &m.defaultedArray
}

// markFirst sets the bits of the first n elements.
func (a *defaultedArray) markFirst(n int) {
	for i := 0; i < n; i += 64 {
		*a.word(i) = ^uint64(0) >> max(64-(n-i), 0)
	}
}

// take reports whether the element idx of the array is one the call added
// that has not taken its defaults yet, and records that it has.
func (r *defaultedElements) take(array unsafe.Pointer, idx int) bool {
	a := r.find(array)
	if a == nil {
		return false // a slice the call did not grow
	}
	w, bit := a.word(idx), uint64(1)<<(idx%64)
	if *w&bit != 0 {
		return false
	}
	*w |= bit
	return true
}

// elemAllocFloor is the least that an allocation made in a new slice element
// counts toward maxAllocBytes, whether it is the value behind an embedded
// pointer or the slice or pointer a default sets. An allocation of a few bytes
// costs far more than its bytes do.
const elemAllocFloor = 64

// elementDefaults is what a struct takes as a slice element the decoder makes:
// the defaults setDefaults would set in a zero struct of its type, and the
// embedded pointers it would allocate. A named struct pointer in a new element
// is nil, so no struct is reached through one. A default that setDefaults
// reports an error for is left unset, as there is no key to report it under.
type elementDefaults struct {
	info *structInfo
	// filled is an element holding the defaults that allocate nothing and lie
	// behind no pointer, which every element shares. It is invalid if there are
	// none.
	filled reflect.Value
	// allocs lists the embedded pointers an element allocates, each before
	// those behind it. steps lists the defaults that are made fresh in each
	// element, slices and pointers, as indexes into the plan's steps. Both hold
	// only what an element can take, so an element they are run for makes, and
	// counts, every allocation listed.
	allocs []elementAlloc
	steps  []int
}

// elementAlloc is an embedded pointer that a new element allocates.
type elementAlloc struct {
	chain []int        // to the pointer, from the element
	typ   reflect.Type // what it points to
	// filled is what the new value starts as. It holds the defaults in the
	// value that allocate nothing and lie behind no further pointer, set once
	// and copied in with the value. It is invalid if there are none.
	filled reflect.Value
}

// elementDefaults returns what info's struct takes as a slice element. It is
// worked out when first asked.
func (c *cache) elementDefaults(info *structInfo) *elementDefaults {
	if d := info.asElementDefaults.Load(); d != nil {
		return d
	}
	plan := &info.defaults
	d := &elementDefaults{info: info}
	// Worked out on two elements of its own: one given what every element
	// shares, which becomes filled, and one that allocates as an element
	// would, which tells the pointers and fields that can be set at all.
	shared, probe := reflect.New(info.typ).Elem(), reflect.New(info.typ).Elem()

	// The pointers an element allocates are the plan's, and any other on the
	// way to one of its steps, which the walk allocates as it comes to it
	// (see setDefaults): each is listed, so that none is left to be allocated
	// on the way, and a pointer comes before those behind it.
	chains := slices.Clone(plan.allocs)
	for i := range plan.steps {
		for _, prefix := range pointerPrefixes(info.typ, plan.steps[i].index) {
			if !slices.ContainsFunc(chains, func(chain []int) bool { return slices.Equal(chain, prefix) }) {
				chains = append(chains, prefix)
			}
		}
	}
	slices.SortStableFunc(chains, func(a, b []int) int { return len(a) - len(b) })
	for _, chain := range chains {
		if field, _ := walkIndexChain(probe, chain, nil); field.IsValid() && field.IsNil() && field.CanSet() { //nolint:errcheck // nothing refuses without a tracker
			t := field.Type().Elem()
			field.Set(reflect.New(t))
			d.allocs = append(d.allocs, elementAlloc{chain: chain, typ: t})
		}
	}

	fills, fill := false, make([]bool, len(d.allocs))
	for i := range plan.steps {
		s := &plan.steps[i]
		f := s.field
		if f.def == nil || f.isRequired || f.def.unsupported || f.def.err != nil ||
			!f.def.slice.IsValid() && !f.def.val.IsValid() { // a value that does not convert sets nothing
			continue
		}
		// The field lies in the element, or in the value behind the last
		// pointer on the way to it, which is one of those the element
		// allocates if the field can be reached at all.
		rest, behind := s.index, -1
		if prefixes := pointerPrefixes(info.typ, s.index); len(prefixes) > 0 {
			last := prefixes[len(prefixes)-1]
			rest = s.index[len(last):]
			behind = slices.IndexFunc(d.allocs, func(a elementAlloc) bool { return slices.Equal(a.chain, last) })
		}
		field, _ := walkIndexChain(probe, s.index, nil) //nolint:errcheck // nothing refuses without a tracker
		if !field.IsValid() || !field.CanSet() || len(rest) < len(s.index) && behind < 0 {
			continue // no element can take it
		}
		if f.def.slice.IsValid() || f.typ.Kind() == reflect.Pointer {
			d.steps = append(d.steps, i) // fresh in each element
			continue
		}
		// A default that allocates nothing is set once, in what its field
		// lies in. No pointer lies on what is left of the way to it.
		into := shared
		if behind >= 0 {
			if !d.allocs[behind].filled.IsValid() {
				d.allocs[behind].filled = reflect.New(d.allocs[behind].typ).Elem()
			}
			into = d.allocs[behind].filled
		}
		own, _ := walkIndexChain(into, rest, nil) //nolint:errcheck // no pointer lies on the way
		setDefault(f, own, nil, 0)
		if behind >= 0 {
			fill[behind] = fill[behind] || !own.IsZero()
		} else {
			fills = fills || !own.IsZero()
		}
	}
	for j := range d.allocs {
		if !fill[j] {
			d.allocs[j].filled = reflect.Value{} // nothing but zeros to copy
		}
	}
	if fills {
		d.filled = shared
	}
	info.asElementDefaults.Store(d)
	return d
}

// pointerPrefixes returns the prefixes, shortest first, of the field index
// chain from the struct t that end at a pointer the chain passes through.
func pointerPrefixes(t reflect.Type, chain []int) [][]int {
	var prefixes [][]int
	for j, fi := range chain[:len(chain)-1] {
		if t = t.Field(fi).Type; t.Kind() == reflect.Pointer {
			prefixes = append(prefixes, chain[:j+1])
			t = t.Elem()
		}
	}
	return prefixes
}

// allocate allocates the embedded pointers of v, a new element, each with the
// defaults its value shares with every other. It then sets the defaults that
// are made fresh in each element. Everything counts toward grow, an allocation
// as at least elemAllocFloor. Every pointer on the way to one of them is among
// those the element allocates, and comes before it, so the walks themselves
// allocate nothing.
func (d *elementDefaults) allocate(v reflect.Value, grow *growTracker) error {
	for i := range d.allocs {
		a := &d.allocs[i]
		field, err := walkIndexChain(v, a.chain, grow)
		if err == nil && field.IsValid() && field.IsNil() && field.CanSet() {
			if err = grow.charge(1, max(a.typ.Size(), elemAllocFloor)); err == nil {
				p := reflect.New(a.typ)
				if a.filled.IsValid() {
					p.Elem().Set(a.filled)
				}
				field.Set(p)
			}
		}
		if err != nil {
			return err
		}
	}
	for _, i := range d.steps {
		s := &d.info.defaults.steps[i]
		field, err := walkIndexChain(v, s.index, grow)
		if err == nil && field.IsValid() && field.CanSet() && field.IsZero() && !setDefault(s.field, field, grow, elemAllocFloor) {
			err = errAllocLimit
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// growCap is the capacity to give a slice being grown to n elements. When the
// slice reserves ahead, that has room for another doubling, so later indices
// mostly land inside it. When it does not, the capacity is exactly n, since the
// extra could go unused.
func (d *Decoder) growCap(n int, ahead bool) int {
	if !ahead {
		return n
	}
	// maxSize admits maxSize+1 elements, a sum that wraps when maxSize is
	// math.MaxInt. The doubling is therefore held against it as c-1 > maxSize,
	// and max keeps n where the sum wrapped.
	c := 2 * n
	if c < n || c-1 > d.maxSize { // overflow, or past what maxSize admits
		c = max(n, d.maxSize+1)
	}
	return c
}

// The set of required fields (including those of nested structs) is
// precomputed once per struct type in structInfo.requiredGroups, so the code
// below only checks, per request, which of them src leaves empty.
//
// A group is satisfied by a value under one of its own paths, or by any
// nested key below one of them ("d.e" satisfies required "d"). Direct paths
// are looked up first, since they settle almost every group. The rest are
// answered by walking the dotted prefixes of each source key, and then by the
// keys in another case. Decode runs those steps around its own loop over src,
// and checkRequired puts them together for a standalone check.

// requiredBitWords sizes the inline satisfied-group bitset for 256 required
// keys. Past that, the bitset is allocated.
const requiredBitWords = 4

// markProvidedDirectly marks every required group that src answers through one
// of the group's own paths. It returns the bitset, which is backed by inline
// when the groups fit, and how many groups are still pending.
func markProvidedDirectly(groups []requiredGroup, src *source, inline []uint64) ([]uint64, int) {
	if len(groups) == 0 {
		return nil, 0
	}
	var satisfied []uint64
	if w := (len(groups) + 63) >> 6; w <= len(inline) {
		satisfied = inline[:w]
	} else {
		satisfied = make([]uint64, w)
	}
	pending := len(groups)
	for gi := range groups {
		if directlyProvided(groups[gi].fields, src) {
			satisfied[gi>>6] |= 1 << uint(gi&63)
			pending--
		}
	}
	return satisfied, pending
}

// markProvidedByNestedKey walks the dotted prefixes of key from off. It marks
// every required group they name that val is non-empty for, and returns the new
// pending count. Callers check that the key is dotted and non-empty, so that
// keys that can answer nothing do not pay for a call. Only a key the decoder
// can parse counts. Unless parsed is set, c parses it on the first prefix that
// names a group.
func markProvidedByNestedKey(c *cache, parsed bool, info *structInfo, key string, off int, val []string, satisfied []uint64, pending int) int {
	// Each lookup hashes the whole prefix, so stopping at the longest one keeps a long key linear.
	for off <= info.maxRequiredPrefixLen {
		if owners := info.requiredPrefixes[key[:off]]; len(owners) > 0 {
			if !parsed {
				if _, err := c.parsePathInfo(key, info); err != nil {
					return pending
				}
				parsed = true
			}
			pending = markProvided(owners, val, satisfied, pending)
		}
		i := strings.IndexByte(key[off:], '.')
		if i < 0 {
			return pending
		}
		off += i + 1
	}
	return pending
}

// markAssigned settles the required groups that key names through one of their
// own paths, by the value the decoder assigns from it. With ZeroEmpty an empty
// value zeroes the field, so a field is provided only if the last key to reach
// it was non-empty. The groups an empty value zeroed are recorded in decided.
func markAssigned(c *cache, info *structInfo, key string, val []string, satisfied, decided []uint64, pending int) int {
	var buf [maxDirectKeyLen]byte
	lower := key
	if len(key) <= maxDirectKeyLen {
		if foldASCIILower(buf[:len(key)], key) {
			lower = utils.UnsafeString(buf[:len(key)])
		}
	} else {
		lower = utilstrings.ToLower(key)
	}
	for _, p := range info.foldedRequiredPaths[lower] {
		if !isFileValue(val) && isMultipartField(p.typ) || (info.exact || info.caseTwins) && !c.keyReaches(info, key, p.path) {
			continue // a text key assigns nothing to a file field, nor a key to a twin's
		}
		word, bit := p.group>>6, uint64(1)<<uint(p.group&63)
		if isEmpty(p.typ, val) {
			decided[word] |= bit
			if satisfied[word]&bit != 0 {
				satisfied[word] &^= bit
				pending++
			}
		} else if satisfied[word]&bit == 0 {
			satisfied[word] |= bit
			pending--
		}
	}
	return pending
}

// markProvidedFoldedUndecided is markProvidedFolded for a decode in which
// markAssigned zeroed some groups. It leaves alone the ones the decode left
// zeroed, since a key in another case seen before the empty value no longer
// counts for them. decided is reused to hold those groups, so it is not
// meaningful afterwards.
func markProvidedFoldedUndecided(c *cache, info *structInfo, src *source, satisfied, decided []uint64, pending int) int {
	for w := range satisfied {
		decided[w] &^= satisfied[w]
	}
	pending = markProvidedFolded(c, info, src, satisfied, pending)
	for w := range satisfied {
		if again := satisfied[w] & decided[w]; again != 0 {
			satisfied[w] &^= again
			pending += bits.OnesCount64(again)
		}
	}
	return pending
}

// anyBit reports whether any bit of set is set.
func anyBit(set []uint64) bool {
	for _, w := range set {
		if w != 0 {
			return true
		}
	}
	return false
}

// markProvidedFolded matches src's keys case-insensitively against the groups still pending.
func markProvidedFolded(c *cache, info *structInfo, src *source, satisfied []uint64, pending int) int {
	if p := src.pairs; p != nil {
		var scratch [8]string
		for i, key := range p.keys {
			if !p.first(i) {
				continue
			}
			var val []string
			if i >= p.files {
				val = p.group(i, scratch[:0])
			} else if val = valuesOfFileKey(src.files[key]); val == nil {
				continue // an empty list of files, which provides nothing
			}
			if pending = markProvidedByFoldedKey(c, info, key, val, satisfied, pending); pending == 0 {
				break
			}
		}
		return pending
	}
	for key, val := range src.m {
		if len(val) == 0 {
			continue
		}
		if pending = markProvidedByFoldedKey(c, info, key, val, satisfied, pending); pending == 0 {
			break
		}
	}
	return pending
}

// markProvidedByFoldedKey marks the groups that key names in lower case. A
// lowercase key has been looked up exactly already, so it is skipped unless
// some required path is not lowercase.
func markProvidedByFoldedKey(c *cache, info *structInfo, key string, val []string, satisfied []uint64, pending int) int {
	var buf [maxDirectKeyLen]byte
	var lower string
	if len(key) <= maxDirectKeyLen {
		if !foldASCIILower(buf[:len(key)], key) && !info.requiredMixedCase {
			return pending
		}
		lower = utils.UnsafeString(buf[:len(key)])
	} else if lower = utilstrings.ToLower(key); lower == key && !info.requiredMixedCase {
		return pending
	}
	if info.exact && c.otherSpelling(key, info) {
		return pending // refused, so it provides nothing
	}
	pending = markProvidedReached(c, info, key, info.foldedRequiredPaths[lower], val, satisfied, pending)
	parsed := false
	for off := 0; pending > 0; {
		i := strings.IndexByte(lower[off:], '.')
		if i < 0 {
			break
		}
		// Lowercasing is ASCII-only, so the folded prefixes are no longer than maxRequiredPrefixLen either.
		if off += i + 1; off > info.maxRequiredPrefixLen {
			break
		}
		if owners := info.foldedRequiredPrefixes[lower[:off]]; len(owners) > 0 {
			if !parsed {
				if _, err := c.parsePathInfo(key, info); err != nil {
					return pending
				}
				parsed = true
			}
			pending = markProvidedReached(c, info, key, owners, val, satisfied, pending)
		}
	}
	return pending
}

// markProvidedReached is markProvided for owners found by folding key. Under
// ExactNames, and where names differ only in case, it leaves out the ones key
// does not reach (see keyReaches).
func markProvidedReached(c *cache, info *structInfo, key string, owners []requiredPrefix, val []string, satisfied []uint64, pending int) int {
	if !info.exact && !info.caseTwins {
		return markProvided(owners, val, satisfied, pending)
	}
	for i := range owners {
		if c.keyReaches(info, key, owners[i].path) {
			pending = markProvided(owners[i:i+1], val, satisfied, pending)
		}
	}
	return pending
}

// markProvided marks the owners' groups that val is non-empty for. Group g is
// bit g&63 of satisfied[g>>6].
func markProvided(owners []requiredPrefix, val []string, satisfied []uint64, pending int) int {
	for _, p := range owners {
		if satisfied[p.group>>6]&(1<<uint(p.group&63)) != 0 {
			continue
		}
		if !isEmpty(p.typ, val) {
			satisfied[p.group>>6] |= 1 << uint(p.group&63)
			pending--
		}
	}
	return pending
}

// dropUnreachable clears the satisfied bit of every group whose field the
// decoder cannot set in v, the destination, and counts the group as pending
// again. The decoder passes over a key that names such a field (see walkHops),
// so the field is missing whether or not src named it. Only keys the decoder
// can apply count for required.
func dropUnreachable(groups []requiredGroup, satisfied []uint64, pending int, v reflect.Value) int {
	for gi := range groups {
		bit := uint64(1) << uint(gi&63)
		if satisfied[gi>>6]&bit == 0 || fieldReachable(v, groups[gi].index, groups[gi].fields[0].whole) {
			continue
		}
		satisfied[gi>>6] &^= bit
		pending++
	}
	return pending
}

// fieldReachable reports whether the decoder can apply a key to the field whose
// index chain from the struct v is chain.
//
// Every nil pointer on the way must be settable, as walkHops allocates those.
// No field on the way may be unexported unless it is an embedded struct, as
// nothing below such a field can be set.
//
// The field itself must be settable, with one exception. An embedded struct
// that keys fill through its fields may be of an unexported type, held by value
// or behind a pointer the caller set, because its fields can still be set.
// whole tells that the field is not filled that way.
//
// A value or index that is no struct field is left to the normal decode path
// and reported reachable.
func fieldReachable(v reflect.Value, chain []int, whole bool) bool {
	throughFields := false
	for _, i := range chain {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return false
				}
				v = reflect.New(v.Type().Elem()).Elem()
			} else {
				v = v.Elem()
			}
		}
		if v.Kind() != reflect.Struct || i < 0 || i >= v.NumField() {
			return true
		}
		f := v.Type().Field(i)
		if !f.IsExported() && !f.Anonymous {
			return false
		}
		throughFields = !whole && f.Anonymous && indirectType(f.Type).Kind() == reflect.Struct
		v = v.Field(i)
	}
	return v.CanSet() || throughFields && (v.Kind() != reflect.Pointer || !v.IsNil())
}

// mayBeUnreachable reports whether fieldReachable can find the field index
// chain from the struct t unreachable in some destination. It can if a field on
// the chain is unexported. An embedded struct held by value does not count when
// the chain goes on through its fields or, unless whole is set, when keys fill
// it through them.
func mayBeUnreachable(t reflect.Type, chain []int, whole bool) bool {
	for n, fi := range chain {
		f := t.Field(fi)
		if !f.IsExported() && (!f.Anonymous || f.Type.Kind() != reflect.Struct || whole && n == len(chain)-1) {
			return true
		}
		t = indirectType(f.Type)
	}
	return false
}

// missingRequired reports the required keys nothing in src answered.
func missingRequired(groups []requiredGroup, satisfied []uint64, pending int) MultiError {
	if pending == 0 {
		return nil
	}
	var errs MultiError
	for gi := range groups {
		if satisfied[gi>>6]&(1<<uint(gi&63)) == 0 {
			errs = appendError(errs, groups[gi].key, EmptyFieldError{Key: groups[gi].key})
		}
	}
	return errs
}

// checkRequired reports which of info's required keys src leaves empty. It is
// the standalone form of what Decode does within its own loop.
func (d *Decoder) checkRequired(info *structInfo, src map[string][]string) MultiError {
	var inline [requiredBitWords]uint64
	s := source{m: src}
	satisfied, pending := markProvidedDirectly(info.requiredGroups, &s, inline[:])
	if pending > 0 {
		for key, val := range src {
			i := strings.IndexByte(key, '.')
			if i < 0 || len(val) == 0 {
				continue
			}
			if pending = markProvidedByNestedKey(d.cache, false, info, key, i+1, val, satisfied, pending); pending == 0 {
				break
			}
		}
	}
	if pending > 0 {
		pending = markProvidedFolded(d.cache, info, &s, satisfied, pending)
	}
	return missingRequired(info.requiredGroups, satisfied, pending)
}

// requiredGroup is one required field together with the ways to reach it. Its
// position in structInfo.requiredGroups is its bitset index.
type requiredGroup struct {
	key    string // names the field in the error; two fields can share one
	index  []int  // the field's index chain from the struct the groups belong to
	fields []fieldWithPrefix
}

// requiredPrefix names a group a nested source key can satisfy, with the field
// type that decides whether the key's value counts as non-empty.
type requiredPrefix struct {
	typ   reflect.Type
	path  string // as written
	group int
}

type fieldWithPrefix struct {
	*fieldInfo
	prefix string
	// searchPaths lists the src keys this required field answers to, and
	// searchPathDots the corresponding nested-key prefixes. Both are computed
	// when the metadata is built, so per-request checks allocate nothing. A
	// field no path may end at has no searchPaths.
	searchPaths    []string
	searchPathDots []string
}

func newFieldWithPaths(f *fieldInfo, prefix string, paths []string) fieldWithPrefix {
	dots := make([]string, len(paths))
	for i, p := range paths {
		dots[i] = p + "."
	}
	if !f.endsPath() {
		paths = nil
	}
	return fieldWithPrefix{
		fieldInfo:      f,
		prefix:         prefix,
		searchPaths:    paths,
		searchPathDots: dots,
	}
}

// below returns f as the struct that holds f's struct under prefix sees it.
func (f fieldWithPrefix) below(prefix string) fieldWithPrefix {
	paths := make([]string, len(f.searchPathDots))
	for i, dot := range f.searchPathDots {
		paths[i] = prefix + dot[:len(dot)-1]
	}
	return newFieldWithPaths(f.fieldInfo, prefix+f.prefix, paths)
}

// directlyProvided reports whether any of the group's own paths carries a
// non-empty value in src.
func directlyProvided(fields []fieldWithPrefix, src *source) bool {
	for _, f := range fields {
		for _, path := range f.searchPaths {
			if v, ok := src.lookup(path); ok && !isEmpty(f.typ, v) {
				return true
			}
		}
	}
	return false
}

// isEmpty returns true if value is empty for a specific type. It judges the
// last value, as that is the one a scalar decodes.
func isEmpty(t reflect.Type, value []string) bool {
	if len(value) == 0 {
		return true
	}
	switch t.Kind() {
	case boolType, float32Type, float64Type,
		intType, int8Type, int16Type, int32Type, int64Type,
		stringType,
		uintType, uint8Type, uint16Type, uint32Type, uint64Type:
		return len(value[len(value)-1]) == 0
	}
	if isMultipartField(t) {
		return !isFileValue(value) // only a file fills a file field
	}
	return false
}

// isFileValue reports whether value is the fileKeyValues a file's key decodes with.
func isFileValue(value []string) bool {
	return len(value) > 0 && &value[0] == &fileKeyValues[0]
}

var (
	multipartFileHeaderPointerType      = reflect.TypeFor[*multipart.FileHeader]()
	sliceMultipartFileHeaderPointerType = reflect.TypeFor[[]*multipart.FileHeader]()
)

// handleMultipartField sets field from files if it has one of the types
// isMultipartField accepts, and reports whether it does. An empty files sets
// nothing. A *multipart.FileHeader takes the first file.
func handleMultipartField(field reflect.Value, files []*multipart.FileHeader) bool {
	fieldType := field.Type()
	if !isMultipartField(fieldType) {
		return false
	}

	// Skip if files are empty and field is multipart
	if len(files) == 0 {
		return true
	}

	// Check for *multipart.FileHeader
	if fieldType == multipartFileHeaderPointerType {
		field.Set(reflect.ValueOf(files[0]))
		return true
	}

	// Check for []*multipart.FileHeader
	if fieldType == sliceMultipartFileHeaderPointerType {
		field.Set(reflect.ValueOf(files))
		return true
	}

	// Check for *[]*multipart.FileHeader
	if fieldType.Kind() == reflect.Pointer {
		fieldType = fieldType.Elem()

		if field.IsNil() {
			field.Set(reflect.New(fieldType))
		}

		if fieldType == sliceMultipartFileHeaderPointerType {
			field.Elem().Set(reflect.ValueOf(files))
			return true
		}
	}

	return false
}

// isMultipartField reports whether typ is one of the multipart file header
// types a field can have: *multipart.FileHeader, []*multipart.FileHeader or
// *[]*multipart.FileHeader.
func isMultipartField(typ reflect.Type) bool {
	// Check for *multipart.FileHeader
	if typ == multipartFileHeaderPointerType {
		return true
	}

	// Check for []*multipart.FileHeader
	if typ == sliceMultipartFileHeaderPointerType {
		return true
	}

	// Check for *[]*multipart.FileHeader
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()

		if typ == sliceMultipartFileHeaderPointerType {
			return true
		}
	}

	return false
}

// walkHops follows a path to the target field, dereferencing pointers and
// allocating the embedded pointers that promoted fields need on the way. It
// returns the zero Value when a nil pointer that cannot be set, named or
// embedded, blocks the walk. It returns an error once the call's allocation
// budget is spent.
func walkHops(v reflect.Value, hops []pathHop, grow *growTracker) (reflect.Value, error) {
	var err error
	for _, hop := range hops {
		// A previous hop may have been blocked by an unsettable nil
		// embedded pointer; the field is unreachable then.
		if !v.IsValid() {
			return v, nil
		}
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				// An unexported struct pointer cannot be allocated: Set would
				// panic, so what a key names below it is unreachable.
				if !v.CanSet() {
					return reflect.Value{}, nil
				}
				if err = grow.alloc(v, v.Type().Elem()); err != nil {
					return v, err
				}
			}
			v = v.Elem()
		}

		// Allocate embedded anonymous pointers required for promoted fields.
		for _, idx := range hop.ensure {
			if f := v.Field(idx); f.IsNil() {
				// Below an unexported named pointer the caller set, nothing is settable.
				if !f.CanSet() {
					return reflect.Value{}, nil
				}
				if err = grow.alloc(f, f.Type().Elem()); err != nil {
					return v, err
				}
			}
		}

		// A field of v itself needs none of the chain's pointer handling.
		if len(hop.index) == 1 {
			v = v.Field(hop.index[0])
		} else if v, err = walkIndexChain(v, hop.index, grow); err != nil {
			return v, err
		}
	}
	return v, nil
}

// walkIndexChain walks v along a struct field index chain. Chains longer than
// one element go through embedded structs, and nil pointers on the way are
// allocated so promoted fields stay reachable. It returns the zero Value when a
// nil pointer that cannot be set (an unexported embedded pointer) blocks the
// chain, which callers treat as an unreachable field. It returns an error once
// the call's allocation budget is spent.
func walkIndexChain(v reflect.Value, chain []int, grow *growTracker) (reflect.Value, error) {
	for j, fi := range chain {
		if j > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, nil
				}
				if err := grow.alloc(v, v.Type().Elem()); err != nil {
					return v, err
				}
			}
			v = v.Elem()
		}
		v = v.Field(fi)
	}
	return v, nil
}

// growTracker counts what a Decode call allocates toward maxAllocBytes. It also
// records the arrays the call grows slices into by index. Those then grow
// geometrically, because the room past the length of one is the call's own.
type growTracker struct {
	arrays [8]unsafe.Pointer
	n      int
	// more holds the arrays past the first eight, as a slice below an index
	// grows in each element that keys name.
	more map[unsafe.Pointer]struct{}
	used int
	// provided takes the fields with a default option that keys name, for the
	// setDefaults walk. It is nil for a destination that has no walk.
	provided *providedFields
	// defaulted takes the slice elements that took their defaults.
	defaulted defaultedElements
}

// charge counts n values of size sz toward maxAllocBytes. A nil g, as the
// setDefaults walk has in the destination itself, counts nothing. The check
// comes before adding, so the count cannot wrap and what is refused costs
// nothing. The product is taken in full, and a high word means it cannot fit. A
// division would cost more than the rest of the check, and a slice of pointers
// charges once per element.
func (g *growTracker) charge(n int, sz uintptr) error {
	if g == nil {
		return nil
	}
	hi, lo := bits.Mul(uint(n), uint(sz))
	if hi != 0 || lo > uint(maxAllocBytes-g.used) {
		return errAllocLimit
	}
	g.used += int(lo)
	return nil
}

// room returns how many more values of size sz the budget takes. sz must not be
// 0.
func (g *growTracker) room(sz uintptr) int {
	return (maxAllocBytes - g.used) / int(sz)
}

// alloc points the nil pointer v at a new t, counted toward maxAllocBytes. A
// nil g, as the setDefaults walk has in the destination itself, counts nothing.
func (g *growTracker) alloc(v reflect.Value, t reflect.Type) error {
	if err := g.charge(1, t.Size()); err != nil {
		return err
	}
	v.Set(reflect.New(t))
	return nil
}

// owns reports whether this call grew a slice into the array p.
func (g *growTracker) owns(p unsafe.Pointer) bool {
	for i := range g.n {
		if g.arrays[i] == p {
			return true
		}
	}
	_, ok := g.more[p]
	return ok
}

// grew records that a slice grew from the array was into now, which this
// call allocated.
func (g *growTracker) grew(was, now unsafe.Pointer) {
	for i := range g.n {
		if g.arrays[i] == was {
			g.arrays[i] = now
			return
		}
	}
	if _, ok := g.more[was]; ok {
		delete(g.more, was)
		g.more[now] = struct{}{}
		return
	}
	if g.n < len(g.arrays) {
		g.arrays[g.n] = now
		g.n++
		return
	}
	if g.more == nil {
		g.more = make(map[unsafe.Pointer]struct{})
	}
	g.more[now] = struct{}{}
}

// decode fills a struct field using a parsed path. nested is set below a key's
// first index, where a slice is no field of the destination.
func (d *Decoder) decode(v reflect.Value, path string, parts []pathPart, values []string, files []*multipart.FileHeader, grow *growTracker, nested bool) error {
	// Get the field walking the struct fields by index. Almost every path is
	// one hop into a field of v, which needs none of the loop's bookkeeping.
	if idx := parts[0].soleIndex; idx >= 0 && v.Kind() == reflect.Struct {
		// A plain scalar field that the value sets is set in place, at its
		// offset in v, without a reflect.Value of the field and its setter;
		// see setScalar. An empty value takes the way below, which zeroes,
		// and so does a field whose default a key may leave zero, which is
		// recorded there.
		if f := parts[0].field; f.fastKind != reflect.Invalid && len(parts) == 1 &&
			len(values) > 0 && values[len(values)-1] != "" && v.CanSet() &&
			(grow.provided == nil || nested || f.def == nil) {
			if !setScalar(unsafe.Add(unsafe.Pointer(v.UnsafeAddr()), f.offset), f.fastKind, values[len(values)-1]) {
				return ConversionError{
					Key:   path,
					Type:  f.typ,
					Index: -1,
				}
			}
			return nil
		}
		v = v.Field(idx)
	} else {
		var err error
		if v, err = walkHops(v, parts[0].hops, grow); err != nil || !v.IsValid() {
			// Past the budget, or unreachable behind a nil pointer that cannot be set.
			return err
		}
	}

	// Don't even bother for unexported fields.
	if !v.CanSet() {
		return nil
	}

	// The setDefaults walk leaves a zero in a field with a default option
	// that a key names. Not below an index: the walk enters no slice element.
	if grow.provided != nil && !nested && len(parts) == 1 && parts[0].field.def != nil {
		grow.provided.name(v)
	}

	// Fast path: plain builtin scalar fields skip the converter/unmarshaler
	// dispatch below; fastKind was validated at cache-build time.
	if k := parts[0].field.fastKind; k != reflect.Invalid && len(parts) == 1 && !parts[0].elem {
		val := ""
		if len(values) > 0 {
			val = values[len(values)-1]
		}
		if val == "" {
			if d.zeroEmpty {
				v.SetZero()
			}
			return nil
		}
		if _, ok := setBuiltinKind(v, k, val); !ok {
			return ConversionError{
				Key:   path,
				Type:  parts[0].field.typ,
				Index: -1,
			}
		}
		return nil
	}

	// Check multipart files
	if parts[0].field.isMultipart && handleMultipartField(v, files) {
		return nil
	}

	if parts[0].field.mapValue != nil {
		return d.decodeMapEntry(v, path, &parts[0], values, grow)
	}

	// Dereference if needed.
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		if v.IsNil() {
			if err := grow.alloc(v, t); err != nil {
				return err
			}
		}
		v = v.Elem()
	}

	// A slice of a builtin kind that nothing else converts decodes straight
	// into a slice of its own, as the field's metadata says it does.
	if parts[0].field.nativeSlice && len(parts) == 1 {
		return d.decodeBuiltinSlice(v, t, path, values, grow)
	}

	// Slice of structs. Let's go recursive.
	if len(parts) > 1 {
		idx := parts[0].index
		// a defensive check to avoid creating a large slice based on user input index
		if idx > d.maxSize {
			return fmt.Errorf("%v index %d is larger than the configured maxSize %d", v.Kind(), idx, d.maxSize)
		}
		f := parts[0].field
		if n := idx + 1; v.IsNil() || v.Len() < n {
			fresh, was := v.Len(), v.UnsafePointer() // the elements from fresh on are new
			if f.elemDefaults == elemDefaultsByValue && grow.defaulted.find(was) == nil {
				// The slice's first growth makes its record, charged first so
				// that a refusal leaves the slice as it was.
				if err := grow.charge(1, defaultedBytes); err != nil {
					return err
				}
			}
			// Indices arrive in map order, so a slice is typically grown
			// several times per call. Extending one this call allocated is
			// free: the room past its length is ours and freshly zeroed.
			ours := grow.owns(was)
			if ours && n <= v.Cap() {
				v.SetLen(n)
			} else {
				// Otherwise grow into a fresh array, as the caller may still alias the old one;
				// a root field reserves room from its first growth, other slices from their second.
				// Every array counts, the room it reserves too. An array this call
				// allocated was charged already, so its successor counts only the room
				// it adds, and reserves no more than the budget still takes.
				c := d.growCap(n, ours || !nested && parts[0].soleIndex >= 0)
				have := 0
				if ours {
					have = v.Cap()
				}
				if size := t.Elem().Size(); grow.charge(c-have, size) != nil {
					if c = have + grow.room(size); c < n || grow.charge(c-have, size) != nil {
						return errAllocLimit
					}
				}
				if v.Len() == 0 {
					// Nothing to carry over: v grows in place from nil, into an
					// array of its own, where MakeSlice would allocate a slice
					// header besides. A caller's empty slice may have room, so
					// it is dropped first.
					v.SetZero()
					v.Grow(c)
					v.SetLen(n)
					v.SetCap(c) // the room charged, as MakeSlice would leave it
				} else {
					value := reflect.MakeSlice(t, n, c)
					reflect.Copy(value, v)
					v.Set(value)
				}
				grow.grew(was, v.UnsafePointer())
			}
			if f.elemDefaults == elemDefaultsByValue {
				grow.defaulted.grew(was, v.UnsafePointer(), fresh)
			}
		}
		if f.elemDefaults != elemDefaultsNone {
			if err := d.defaultElement(v, idx, f, grow); err != nil {
				return err
			}
		}
		return d.decode(v.Index(idx), path, parts[1:], values, files, grow, true)
	}

	// Get the converter early in case there is one for a slice type.
	conv := d.cache.converter(t)
	// The encoding.TextUnmarshaler facts for v's type are precomputed per
	// field; instances are bound to live values where needed below. For an
	// elem part (path terminated at a slice index) v is an element of the
	// slice field, so the element type's facts apply.
	m := parts[0].field.derefUnmarshaler
	if parts[0].elem {
		m = parts[0].field.elemUnmarshaler
	}
	if conv == nil && t.Kind() == reflect.Slice && m.IsSliceElement {
		elemT := t.Elem()
		isPtrElem := elemT.Kind() == reflect.Pointer
		if isPtrElem {
			elemT = elemT.Elem()
		}

		// Try to get a converter for the element type.
		customConv := d.cache.converter(elemT)
		var conv valueConverter
		if customConv != nil {
			conv = *customConv
			// A registered converter takes priority over the element's
			// encoding.TextUnmarshaler, as it does for a single value below.
			m.IsValid = false
		} else if builtin := getBuiltinConverter(elemT.Kind()); builtin != nil {
			conv.plain = builtin
		} else if !m.IsValid {
			// An element that unmarshals itself, such as an array type, needs
			// no converter: the unmarshaler paths below never consult conv.
			return converterNotFoundError{Type: elemT}
		}

		// A slice of a builtin kind with no unmarshaler or converter went to
		// decodeBuiltinSlice above, as its field's metadata says. One gets
		// here only in a call that runs while the decoder is reconfigured:
		// its metadata was built with a converter for the slice or its
		// elements that has been dropped since. decodeBoxedSlice decodes it
		// as well.
		if m.IsValid && !isPtrElem {
			return d.decodeUnmarshalerSlice(v, t, path, values, grow)
		}

		return d.decodeBoxedSlice(v, t, elemT, path, values, conv, m, isPtrElem, grow)
	} else {
		val := ""
		// Use the last value provided if any values were provided
		if len(values) > 0 {
			val = values[len(values)-1]
		}

		if conv != nil {
			value, err := conv.convert(val)
			if err != nil || !value.IsValid() {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: -1,
					Err:   err,
				}
			}
			v.Set(value.Convert(t))
		} else if m.IsValid {
			if m.IsPtr {
				// A zero v is what reflect.New would hand UnmarshalText, so
				// decode into it in place and save the allocation; a failed
				// call leaves it zero again, as it found it.
				inPlace := v.IsZero()
				u := v.Addr()
				if !inPlace {
					u = reflect.New(v.Type())
				}
				um, _ := reflect.TypeAssert[encoding.TextUnmarshaler](u)
				if err := um.UnmarshalText([]byte(val)); err != nil {
					if inPlace {
						v.SetZero()
					}
					return ConversionError{
						Key:   path,
						Type:  t,
						Index: -1,
						Err:   err,
					}
				}
				if !inPlace {
					v.Set(reflect.Indirect(u))
				}
			} else {
				// If the value implements the encoding.TextUnmarshaler interface
				// apply UnmarshalText as the converter, binding it to the
				// live value. As above, a failed call leaves a zero v zero.
				wasZero := v.IsZero()
				if err := allocPromoting(v, grow); err != nil {
					return err
				}
				um, _ := reflect.TypeAssert[encoding.TextUnmarshaler](v)
				if err := um.UnmarshalText([]byte(val)); err != nil {
					if wasZero {
						v.SetZero()
					}
					return ConversionError{
						Key:   path,
						Type:  t,
						Index: -1,
						Err:   err,
					}
				}
			}
		} else if val == "" {
			// Clear only what a value could set: a struct's own key must not
			// reach the fields no key names.
			if d.zeroEmpty && getBuiltinConverter(t.Kind()) != nil {
				v.Set(reflect.Zero(t))
			}
		} else if handled, ok := setBuiltinKind(v, t.Kind(), val); handled {
			if !ok {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: -1,
				}
			}
		} else {
			return converterNotFoundError{Type: t}
		}
	}
	return nil
}

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// allocPromoting allocates the nil embedded pointers that a struct v can have
// its UnmarshalText from, which would be called on nil otherwise. outer are the
// types v is embedded in: one met again promotes nothing more.
func allocPromoting(v reflect.Value, grow *growTracker, outer ...reflect.Type) error {
	t := v.Type()
	if t.Kind() != reflect.Struct || slices.Contains(outer, t) {
		return nil
	}
	for i := range t.NumField() {
		field, embedded := t.Field(i), v.Field(i)
		if !field.Anonymous || !field.Type.Implements(textUnmarshalerType) {
			continue
		}
		if embedded.Kind() == reflect.Pointer {
			if embedded.IsNil() {
				if !embedded.CanSet() {
					continue
				}
				if err := grow.alloc(embedded, field.Type.Elem()); err != nil {
					return err
				}
			}
			embedded = embedded.Elem()
		}
		if err := allocPromoting(embedded, grow, append(outer, t)...); err != nil {
			return err
		}
	}
	return nil
}

type mapEntry struct {
	key, val reflect.Value
}

func newMapEntryPool(t reflect.Type) *sync.Pool {
	return &sync.Pool{New: func() any {
		return &mapEntry{key: reflect.New(t.Key()).Elem(), val: reflect.New(t.Elem()).Elem()}
	}}
}

// decodeMapEntry decodes values into the entry of the map field v that the rest
// of path from part.keyStart names, allocating the map on first use. The value
// is decoded as a field of the map's value type, so it converts, reports errors
// and takes the last of several values the way such a field does. The key is
// stored exactly as sent. What decoding the value allocates counts toward grow,
// as it does for a field, but the map itself does not.
func (d *Decoder) decodeMapEntry(v reflect.Value, path string, part *pathPart, values []string, grow *growTracker) error {
	f := part.field
	// A plain scalar field ignores an empty value unless ZeroEmpty is set, so
	// such a value leaves the map as it is rather than storing a zero value.
	if k := f.mapValue[0].field.fastKind; k != reflect.Invalid && !d.zeroEmpty &&
		(len(values) == 0 || values[len(values)-1] == "") {
		return nil
	}
	keyStart := int(part.keyStart)
	if keyStart == 0 {
		keyStart = strings.IndexByte(path, '.') + 1
	}
	e, _ := f.entries.Get().(*mapEntry)
	val := e.val
	var err error
	if k := f.mapValue[0].field.fastKind; k != reflect.Invalid {
		// decode's fast path for a plain scalar, without the call that reaches
		// it: an empty value, kept only under ZeroEmpty, leaves e.val zero.
		if n := len(values); n > 0 && values[n-1] != "" {
			if _, ok := setBuiltinKind(e.val, k, values[n-1]); !ok {
				err = ConversionError{
					Key:   path,
					Type:  f.mapValue[0].field.typ,
					Index: -1,
				}
			}
		}
	} else {
		if f.mapValue[0].field.unmarshalerInfo.IsPtr {
			// decode hands UnmarshalText the address of the zero value it
			// fills, and a type may keep it, as one that points into its own
			// storage does. The map's copy then still points there, so such a
			// value is the entry's own: the pooled one is the next entry's,
			// and another call's.
			val = reflect.New(val.Type()).Elem()
		}
		err = d.decode(val, path, f.mapValue, values, nil, grow, false)
	}
	if err == nil {
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		// The key may alias the caller's buffer.
		e.key.SetString(strings.Clone(path[keyStart:]))
		v.SetMapIndex(e.key, val)
	}
	// The map holds copies; zero the pair so the pool keeps none of the request's data.
	e.val.SetZero()
	e.key.SetZero()
	f.entries.Put(e)
	return err
}

// decodeBoxedSlice decodes values into the slice field v whose elements have to
// round-trip through a reflect.Value, because of a custom converter or pointer
// elements. Each item goes straight into a slot of a detached slice, which is
// set on v only if all convert. Each growth of the slice counts toward grow
// before it is allocated, and so does the value behind each pointer element.
func (d *Decoder) decodeBoxedSlice(v reflect.Value, t, elemT reflect.Type, path string, values []string, conv valueConverter, m unmarshaler, isPtrElem bool, grow *growTracker) error {
	limit := len(values) // a value yields at most one item more than it has commas
	if !m.IsValid {      // an unmarshaler takes each value whole
		for _, value := range values {
			limit += strings.Count(value, ",")
		}
	}
	var sl reflect.Value
	var base unsafe.Pointer // sl's first element, where pointer elements are stored
	room, n := 0, 0
	// slot returns the index of the next slot, growing sl when it is full, once
	// extra bytes, the value a pointer element is about to point to, count
	// toward grow too.
	slot := func(extra uintptr) (int, error) {
		if n == room {
			if n == limit {
				// Full, and growSlice would add no room: the values changed
				// under the loop, and the index would be past the end, where
				// storePointer would write unchecked.
				return 0, errValuesChanged
			}
			var err error
			if sl, err = growSlice(sl, t, limit, grow); err != nil {
				return 0, err
			}
			room = sl.Len()
			if isPtrElem {
				base = sl.UnsafePointer()
			}
		}
		if extra != 0 {
			if err := grow.charge(1, extra); err != nil {
				return 0, err
			}
		}
		n++
		return n - 1, nil
	}
	var pointee uintptr // the size of what a pointer element points to
	if isPtrElem {
		pointee = elemT.Size()
	}

	for key, value := range values {
		if value == "" {
			if d.zeroEmpty {
				if _, err := slot(0); err != nil { // stays zero
					return err
				}
			}
			continue
		}
		if m.IsValid {
			// Only pointer elements get here, so u itself is the element.
			i, err := slot(pointee)
			if err != nil {
				return err
			}
			u := reflect.New(elemT)
			um, _ := reflect.TypeAssert[encoding.TextUnmarshaler](u)
			if err := um.UnmarshalText([]byte(value)); err != nil {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: key,
					Err:   err,
				}
			}
			storePointer(base, i, u)
			continue
		}
		// conv.convert, spelled out: it is too big to inline, and this
		// runs once per element.
		var item reflect.Value
		var err error
		if conv.withErr == nil {
			item = conv.plain(value)
		} else {
			item, err = conv.withErr(value)
		}
		if err == nil && item.IsValid() {
			i, err := slot(pointee)
			if err != nil {
				return err
			}
			setConvertedItem(sl, base, i, item, elemT, isPtrElem)
			continue
		}
		if strings.IndexByte(value, ',') == -1 {
			return ConversionError{
				Key:   path,
				Type:  elemT,
				Index: key,
				Err:   err,
			}
		}
		// The value did not convert as a whole, so it is retried as a
		// comma-separated list; the whole value's error is dropped, and an
		// item that fails reports its own.
		for value := range strings.SplitSeq(value, ",") {
			if value == "" {
				if d.zeroEmpty {
					if _, err := slot(0); err != nil {
						return err
					}
				}
			} else if item, err := conv.convert(value); err == nil && item.IsValid() {
				i, err := slot(pointee)
				if err != nil {
					return err
				}
				setConvertedItem(sl, base, i, item, elemT, isPtrElem)
			} else {
				return ConversionError{
					Key:   path,
					Type:  elemT,
					Index: key,
					Err:   err,
				}
			}
		}
	}
	if room == 0 {
		sl = reflect.MakeSlice(t, 0, 0)
	} else if n < room {
		sl = sl.Slice(0, n)
	}
	v.Set(sl)
	return nil
}

// setConvertedItem converts the result of a builtin or custom converter to the
// slice element type and stores it as element i of sl, whose first element is
// at base. For a pointer-element slice it wraps the item in a freshly allocated
// pointer. The conversion must happen before the wrap. Builtin converters
// return the underlying kind (e.g. int for a named `type MyInt int`), which is
// not assignable to the named element type, so setting it into a *MyInt
// unconverted panics.
func setConvertedItem(sl reflect.Value, base unsafe.Pointer, i int, item reflect.Value, elemT reflect.Type, isPtrElem bool) {
	if item.Type() != elemT {
		item = item.Convert(elemT)
	}
	if !isPtrElem {
		setValue(sl.Index(i), item)
		return
	}
	ptr := reflect.New(elemT)
	setValue(ptr.Elem(), item)
	storePointer(base, i, ptr)
}

// setValue stores item in dst, a settable value of the same type. A scalar goes
// through its kind's setter, which skips the assignability checks that Set
// repeats for every element. Everything else goes through Set.
//
// So does a value read through an unexported field, which Set refuses, as it
// does for a field. A float32 does too, because SetFloat would take it through
// float64 and back, which quiets a signaling NaN, where Set copies its bits.
func setValue(dst, item reflect.Value) {
	if !item.CanInterface() {
		dst.Set(item)
		return
	}
	switch item.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		dst.SetInt(item.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		dst.SetUint(item.Uint())
	case reflect.Float64:
		dst.SetFloat(item.Float())
	case reflect.String:
		dst.SetString(item.String())
	case reflect.Bool:
		dst.SetBool(item.Bool())
	default:
		dst.Set(item)
	}
}

// storePointer stores p, a pointer to a slice's element type, as element i of
// the slice of pointers whose first element is at base. Index and Set would
// only check again what the caller knows, that a word-sized pointer fits the
// slot. The store through *unsafe.Pointer keeps the write barrier the garbage
// collector needs.
func storePointer(base unsafe.Pointer, i int, p reflect.Value) {
	*(*unsafe.Pointer)(unsafe.Add(base, uintptr(i)*unsafe.Sizeof(base))) = p.UnsafePointer()
}

// sliceBudget bounds the first allocation, as the client chooses how many
// values arrive.
const sliceBudget = 4 << 10

// decodeUnmarshalerSlice unmarshals each value into an element of a detached
// slice, which is set on v only if all succeed. Empty values are skipped unless
// ZeroEmpty is set.
func (d *Decoder) decodeUnmarshalerSlice(v reflect.Value, t reflect.Type, path string, values []string, grow *growTracker) error {
	var sl reflect.Value
	var base unsafe.Pointer // sl's first element
	elemT := t.Elem()
	size := elemT.Size()
	room, i := 0, 0
	for key, value := range values {
		if value == "" && !d.zeroEmpty {
			continue
		}
		if i == room {
			var err error
			if sl, err = growSlice(sl, t, len(values), grow); err != nil {
				return err
			}
			room, base = sl.Len(), sl.UnsafePointer()
		}
		if value != "" { // an empty value kept for ZeroEmpty leaves its slot zero
			um, _ := reflect.TypeAssert[encoding.TextUnmarshaler](reflect.NewAt(elemT, unsafe.Add(base, uintptr(i)*size)))
			if err := um.UnmarshalText([]byte(value)); err != nil {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: key,
					Err:   err,
				}
			}
		}
		i++
	}
	if room == 0 {
		sl = reflect.MakeSlice(t, 0, 0)
	} else if i < room {
		sl = sl.Slice(0, i)
	}
	v.Set(sl)
	return nil
}

// growSlice returns sl with more room, the budget at first and then doubled, up
// to limit. Each growth counts toward grow before it is allocated, as the
// client chooses how far it goes.
func growSlice(sl reflect.Value, t reflect.Type, limit int, grow *growTracker) (reflect.Value, error) {
	size := t.Elem().Size()
	var n int
	if sl.IsValid() {
		n = 2 * sl.Len()
	} else if size == 0 {
		n = limit
	} else {
		n = max(1, sliceBudget/int(size))
	}
	n = min(n, limit)
	if err := grow.charge(n, size); err != nil {
		return sl, err
	}
	grown := reflect.MakeSlice(t, n, n)
	if sl.IsValid() {
		reflect.Copy(grown, sl)
	}
	return grown, nil
}

// decodeBuiltinSlice decodes values into the slice field v of type t whose
// elements are of a builtin-convertible kind. It parses directly into a slice
// of the unnamed type of that kind, which has t's layout whatever t and its
// elements are named, and so avoids boxing every element in a reflect.Value.
// The slice is built detached and assigned to v only when every value parsed,
// matching the all-or-nothing behavior of the generic path.
//
// A value that fails to parse as a whole is retried as a comma-separated list.
// For non-string kinds a value containing a comma can never parse as a whole,
// because no builtin syntax admits commas (a test pins this), and string values
// always parse. So the item boundaries are known upfront. The slice is sized by
// a cheap comma count, an upper bound since empty items may be skipped, and
// truncated to the filled length at the end. When at least half of it, and more
// than sliceBudget, is left unfilled, it is copied to a slice of the filled
// length, so that the result does not pin the rest.
//
// The client chooses that count, so what it reserves counts toward grow before
// it is allocated, and so does such a copy.
func (d *Decoder) decodeBuiltinSlice(v reflect.Value, t reflect.Type, path string, values []string, grow *growTracker) error {
	elemT := t.Elem()
	k := elemT.Kind()
	split := k != reflect.String

	n := len(values)
	if split {
		for _, value := range values {
			n += strings.Count(value, ",")
		}
		// The counts already say whether any value holds a separator, so
		// when none does the per-value scans below have nothing to find.
		split = n > len(values)
	}
	if err := grow.charge(n, builtinKindSize[k]); err != nil {
		return err
	}

	// The budget and the field stay out of the loops, which measured slower
	// for every parameter they carried.
	z := d.zeroEmpty
	switch k {
	case reflect.String:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeString)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Int:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeInt)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Int8:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeInt8)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Int16:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeInt16)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Int32:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeInt32)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Int64:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeInt64)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Uint:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeUint)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Uint8:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeUint8)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Uint16:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeUint16)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Uint32:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeUint32)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Uint64:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeUint64)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Float32:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeFloat32)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Float64:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeFloat64)
		return storeNativeSlice(v, out, err, n, grow)
	case reflect.Bool:
		out, err := decodeNativeSlice(z, path, values, elemT, n, split, parseNativeBool)
		return storeNativeSlice(v, out, err, n, grow)
	}
	// No kind without a builtin converter is dispatched here.
	return converterNotFoundError{Type: elemT}
}

// builtinKindSize is the size of an element of each kind a builtin converter
// decodes. decodeBuiltinSlice charges it without asking the element type, as a
// named type has the size of its kind.
var builtinKindSize = [...]uintptr{
	reflect.Bool:    unsafe.Sizeof(false),
	reflect.Int:     unsafe.Sizeof(int(0)),
	reflect.Int8:    unsafe.Sizeof(int8(0)),
	reflect.Int16:   unsafe.Sizeof(int16(0)),
	reflect.Int32:   unsafe.Sizeof(int32(0)),
	reflect.Int64:   unsafe.Sizeof(int64(0)),
	reflect.Uint:    unsafe.Sizeof(uint(0)),
	reflect.Uint8:   unsafe.Sizeof(uint8(0)),
	reflect.Uint16:  unsafe.Sizeof(uint16(0)),
	reflect.Uint32:  unsafe.Sizeof(uint32(0)),
	reflect.Uint64:  unsafe.Sizeof(uint64(0)),
	reflect.Float32: unsafe.Sizeof(float32(0)),
	reflect.Float64: unsafe.Sizeof(float64(0)),
	reflect.String:  unsafe.Sizeof(""),
}

// isNativeSlice reports whether t is a slice whose elements are of a kind with
// a builtin converter, named or not. decodeBuiltinSlice decodes such a slice
// into one of the unnamed type of that kind, as the two share a layout.
func isNativeSlice(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && getBuiltinConverter(t.Elem().Kind()) != nil
}

// decodeNativeSlice decodes values for a slice field whose elements are of T's
// kind. It parses into a native slice and returns it only if every value parsed
// (all-or-nothing), for storeNativeSlice to set. n is the precomputed upper
// bound on the elements, and elemT the field's element type, which an error
// names.
func decodeNativeSlice[T any](zeroEmpty bool, path string, values []string, elemT reflect.Type, n int, split bool, parse func(string) (T, bool)) ([]T, error) {
	out := make([]T, 0, n)
	var zero T
	for key, value := range values {
		switch {
		case value == "":
			if zeroEmpty {
				out = append(out, zero)
			}
		case split && strings.IndexByte(value, ',') != -1:
			for rest, more := value, true; more; {
				var item string
				item, rest, more = utils.CutByte(rest, ',')
				if item == "" {
					if zeroEmpty {
						out = append(out, zero)
					}
					continue
				}
				ev, ok := parse(item)
				if !ok {
					return nil, ConversionError{
						Key:   path,
						Type:  elemT,
						Index: key,
					}
				}
				out = append(out, ev)
			}
		default:
			ev, ok := parse(value)
			if !ok {
				return nil, ConversionError{
					Key:   path,
					Type:  elemT,
					Index: key,
				}
			}
			out = append(out, ev)
		}
	}
	return out, nil
}

// storeNativeSlice sets out on the field v, a slice of T's kind, unless err
// says the values did not parse. out is what decodeNativeSlice kept of the n
// elements the counts reserved. As in decodeBuiltinSlice, a list that leaves at
// least half of the reservation, and more than sliceBudget, unfilled is set as
// a copy counted toward grow, because a truncation would pin the whole array.
// An empty one is copied too, and stays non-nil while holding no array.
func storeNativeSlice[T any](v reflect.Value, out []T, err error, n int, grow *growTracker) error {
	if err != nil {
		return err
	}
	if size := unsafe.Sizeof(*new(T)); len(out) == 0 || len(out) <= n/2 && uintptr(n-len(out))*size > sliceBudget {
		if err := grow.charge(len(out), size); err != nil {
			return err
		}
		kept := make([]T, len(out))
		copy(kept, out)
		out = kept
	}
	// v's type is []T, or a slice type of the same layout: a named slice
	// type, or one of a named type of T's kind (the dispatch switch
	// guarantees it). v is settable (decode returns before reaching here for
	// a field it cannot set), so assign through a typed pointer to it: no
	// reflect.ValueOf escape and no Set assignability checks. The pointer
	// comes from UnsafeAddr rather than Addr().Interface(), which resolved the
	// pointer type on every call and measured a fifth of the whole
	// assignment's cost.
	*(*[]T)(unsafe.Pointer(v.UnsafeAddr())) = out
	return nil
}

func isTextUnmarshaler(v reflect.Value) unmarshaler {
	// Create a new unmarshaller instance
	m := unmarshaler{}
	if _, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](v); m.IsValid {
		return m
	}
	// As the UnmarshalText function should be applied to the pointer of the
	// type, we check that type to see if it implements the necessary
	// method.
	if _, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.New(v.Type())); m.IsValid {
		m.IsPtr = true
		return m
	}

	// if v is []T or *[]T create new T
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice {
		// The slice type itself cannot implement encoding.TextUnmarshaler
		// here: the value-level assert above already covered it. Check
		// whether the elements do.
		m.IsSliceElement = true
		if t = t.Elem(); t.Kind() == reflect.Pointer {
			t = reflect.PointerTo(t.Elem())
			m.IsSliceElementPtr = true
			_, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.Zero(t))
			return m
		}
	}

	_, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.New(t))
	return m
}

// TextUnmarshaler helpers ----------------------------------------------------

// unmarshaler describes how a type relates to encoding.TextUnmarshaler. It
// carries type-level facts only, as the decoder binds instances to live values
// at the point of use.
type unmarshaler struct {
	// IsValid indicates whether the resolved type indicated by the other
	// flags implements the encoding.TextUnmarshaler interface.
	IsValid bool
	// IsPtr indicates that the resolved type is the pointer of the original
	// type.
	IsPtr bool
	// IsSliceElement indicates that the resolved type is a slice element of
	// the original type.
	IsSliceElement bool
	// IsSliceElementPtr indicates that the resolved type is a pointer to a
	// slice element of the original type.
	IsSliceElementPtr bool
}

// Errors ---------------------------------------------------------------------

// ConversionError stores information about a failed conversion.
type ConversionError struct {
	Key   string       // key from the source map.
	Type  reflect.Type // expected type of elem
	Index int          // index for multi-value fields; -1 for single-value fields.
	Err   error        // low-level error (when it exists)
}

// Error assembles the message by concatenation, as the other errors below do.
// %q is strconv.Quote and %d is utils.FormatInt, so the message is
// byte-identical to that of fmt.Sprintf without the reflection-based formatter.
func (e ConversionError) Error() string {
	var output string

	if e.Index < 0 {
		output = "schema: error converting value for " + strconv.Quote(e.Key)
	} else {
		output = "schema: error converting value for index " +
			utils.FormatInt(int64(e.Index)) + " of " + strconv.Quote(e.Key)
	}

	if e.Err != nil {
		output += ". Details: " + e.Err.Error()
	}

	return output
}

// Unwrap returns Err, so errors.Is and errors.As reach the converter's error.
func (e ConversionError) Unwrap() error {
	return e.Err
}

// converterNotFoundError reports a value of a type that nothing converts. Like
// ConversionError it keeps the type and not its text, which spells out every
// field and tag of an anonymous struct. A client can raise one of these errors
// per key, and each would otherwise hold its own copy of the text.
type converterNotFoundError struct {
	Type reflect.Type // type no converter, unmarshaler or builtin kind sets.
}

func (e converterNotFoundError) Error() string {
	return "schema: converter not found for " + e.Type.String()
}

// UnknownKeyError stores information about an unknown key in the source map.
type UnknownKeyError struct {
	Key string // key from the source map.
}

func (e UnknownKeyError) Error() string {
	return "schema: invalid path " + strconv.Quote(e.Key)
}

// EmptyFieldError stores information about an empty required field.
type EmptyFieldError struct {
	Key string // required key in the source map.
}

func (e EmptyFieldError) Error() string {
	return e.Key + " is empty"
}

// MultiError stores multiple decoding errors.
//
// Borrowed from the App Engine SDK.
type MultiError map[string]error

func (e MultiError) Error() string {
	s := ""
	for _, err := range e {
		s = err.Error()
		break
	}
	switch len(e) {
	case 0:
		return "(0 errors)"
	case 1:
		return s
	case 2:
		return s + " (and 1 other error)"
	}
	return s + " (and " + utils.FormatInt(int64(len(e)-1)) + " other errors)"
}

func appendError(m MultiError, key string, err error) MultiError {
	if err == nil {
		return m
	}
	if m == nil {
		m = make(MultiError)
	}
	if m[key] == nil {
		m[key] = err
	}
	return m
}

func mergeErrors(dst, src MultiError) MultiError {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(MultiError, len(src))
	}
	for key, err := range src {
		if dst[key] == nil {
			dst[key] = err
		}
	}
	return dst
}
