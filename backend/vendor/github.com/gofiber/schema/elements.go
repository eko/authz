package schema

import (
	"encoding/binary"
	"reflect"
	"strconv"
	"sync"
	"unsafe"
)

// The required groups of a struct stop at a slice of structs, because the keys
// choose which elements it has. Each element that a key names must satisfy the
// required groups of its own struct instead. The keys below the element settle
// those as they are decoded, by the fields parsePathInfo resolved them to, so
// every spelling the decoder accepts counts, as it does for the destination.
// The groups no key provided are reported at the end under the element's name.
//
// An element that no key names, such as one a higher index leaves in between,
// is not checked.

// elementPlan is what a struct must satisfy as a slice element: its required
// groups, less those that no finite input could provide.
type elementPlan struct {
	info   *structInfo
	checks []elementCheck
}

// elementCheck is one required group of an elementPlan.
type elementCheck struct {
	chain []int  // the field's index chain from the element's struct
	key   string // the group's key, which errors name below the element's
	whole bool   // the field is decoded as a whole, see fieldReachable
	// ends and below are how a key that ends at the field, or one below it,
	// counts as empty: by its last value, by having no file, or only by having
	// no value at all (see isEmpty). A key below a map field gives one entry,
	// judged as the map's value type is.
	ends, below emptiness
	// assigns is set if a key can end at the field, as it can for all but a map
	// field.
	assigns bool
}

// emptiness is how isEmpty tells that a value of a type is empty.
type emptiness uint8

const (
	emptyWithoutValues emptiness = iota // only when there is no value
	emptyLastValue                      // when the last value is empty: a scalar
	emptyWithoutFile                    // unless the value is a file
)

// emptinessOf returns how isEmpty tells that a value of t is empty.
func emptinessOf(t reflect.Type) emptiness {
	switch {
	case isMultipartField(t):
		return emptyWithoutFile
	case isEmpty(t, []string{""}):
		return emptyLastValue
	}
	return emptyWithoutValues
}

// empty reports what isEmpty would for values of a type that m describes.
func (m emptiness) empty(values []string) bool {
	switch {
	case len(values) == 0:
		return true
	case m == emptyLastValue:
		return values[len(values)-1] == ""
	case m == emptyWithoutFile:
		return !isFileValue(values)
	}
	return false
}

// elementPlan returns the plan of info's struct as a slice element. The plan
// looks at the structs of the slices that the required fields hold, and one of
// those can be info's own, so it is worked out when first asked for and not
// when the metadata is built.
func (c *cache) elementPlan(info *structInfo) *elementPlan {
	if p := info.asElement.Load(); p != nil {
		return p
	}
	p := &elementPlan{info: info}
	for gi := range info.requiredGroups {
		g := &info.requiredGroups[gi]
		f := g.fields[0].fieldInfo
		// A required slice of structs that leads back to the element's own
		// struct would require an element of it in turn, without end.
		if f.elemStruct != nil && c.requiresBack(f.elemStruct, info.typ, map[reflect.Type]bool{}) {
			continue
		}
		check := elementCheck{chain: g.index, key: g.key, whole: f.whole, ends: emptinessOf(f.typ), below: emptyWithoutValues, assigns: f.mapValue == nil}
		if !check.assigns {
			check.below = emptinessOf(f.typ.Elem())
		}
		p.checks = append(p.checks, check)
	}
	info.asElement.Store(p)
	return p
}

// requiresBack reports whether t is to, or requires, through required slices of
// structs, an element of a struct that is.
func (c *cache) requiresBack(t, to reflect.Type, seen map[reflect.Type]bool) bool {
	if t == to {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	info := c.get(t)
	for gi := range info.requiredGroups {
		if elem := info.requiredGroups[gi].fields[0].elemStruct; elem != nil && c.requiresBack(elem, to, seen) {
			return true
		}
	}
	return false
}

// The bits of pathPart.checks.
const (
	checksHere  = 1 << iota // the element's plan holds a check
	checksBelow             // a key below the element can name one whose plan does
)

// elementChecksAt returns the pathPart.checks of a part through the slice field
// f. It has none where no key goes below an element.
func (c *cache) elementChecksAt(f *fieldInfo) uint8 {
	if f.elemStruct == nil {
		return 0
	}
	info := c.get(f.elemStruct)
	var checks uint8
	if len(c.elementPlan(info).checks) > 0 {
		checks |= checksHere
	}
	if c.checksElements(info) {
		checks |= checksBelow
	}
	return checks
}

// checksElements reports whether a key can name, from info, an element whose
// plan holds a check. It is worked out when first asked.
func (c *cache) checksElements(info *structInfo) bool {
	switch info.elementsChecked.Load() {
	case 1:
		return false
	case 2:
		return true
	}
	found := c.reachesCheckedElements(info, map[reflect.Type]bool{})
	if found {
		info.elementsChecked.Store(2)
	} else {
		info.elementsChecked.Store(1)
	}
	return found
}

// reachesCheckedElements is checksElements for the structs not yet in seen. It
// follows the fields a path continues through, as parsePathInfo does.
func (c *cache) reachesCheckedElements(info *structInfo, seen map[reflect.Type]bool) bool {
	if seen[info.typ] {
		return false
	}
	seen[info.typ] = true
	for _, f := range info.fields {
		if f.whole || f.mapValue != nil {
			continue
		}
		t := indirectType(f.typ)
		if f.takesIndex() {
			if t = f.elemStruct; t == nil {
				continue
			}
			if len(c.elementPlan(c.get(t)).checks) > 0 {
				return true
			}
		}
		if t.Kind() == reflect.Struct && c.reachesCheckedElements(c.get(t), seen) {
			return true
		}
	}
	return false
}

// elementChecks holds the required state of the slice elements that the keys of
// one call name. It is taken from the pool for the first such key. The keys
// choose how many elements there are, so it and each element it records count
// toward the call's budget.
type elementChecks struct {
	elems []elementState
	ids   []byte           // the elements' identities, see appendElementID
	words []uint64         // the checks past the first 64 of the elements that have more
	plans []*elementPlan   // the elements' plans
	index map[string]int32 // elems by identity, once there are many
	last  int              // the element found last, which a key names again most often
	// plan is the plan of the elements of the slice field in planField, the one
	// a key named last.
	planField *fieldInfo
	plan      *elementPlan

	inlineElems [8]elementState
	inlineIDs   [64]byte
	inlinePlans [2]*elementPlan
}

// elementState is the required state of one element.
type elementState struct {
	// The element's identity is ids[id : id+idLen], and its plan plans[plan].
	// The words of its checks past the first 64 start at words[more].
	id, idLen, plan, more int32
	// provided holds which of the plan's first 64 checks the keys provided,
	// with bit i for plan.checks[i].
	provided uint64
}

// indexedElements is the number of elements up to which they are found one by
// one. Past it they are found through an index.
const indexedElements = 16

// What elementChecks counts toward maxAllocBytes beyond the size of what it
// holds, for each entry of its index and for each reported error, whose key
// counts on top.
const (
	elementIndexBytes = 64
	elementErrorBytes = 128
)

// markElements settles the required checks of the elements that a key names by
// the key's values. parts is what parsePathInfo resolved the key to, and *elems
// is made for the first such key. A key that cannot be recorded because the
// budget is spent is refused. An index past maxSize, which decode refuses,
// names no element, so the elements from there on are not recorded.
//
// The state is kept beside grow because the compiler would take anything kept
// in grow to go to the heap with the records, and grow with it.
func markElements(c *cache, elems **elementChecks, grow *growTracker, parts []pathPart, values []string, zeroEmpty bool, maxSize int) error {
	var buf [32]byte
	id := buf[:0]
	for i := 0; i < len(parts)-1; i++ {
		p := &parts[i]
		if p.index > maxSize {
			return nil
		}
		if p.checks == 0 {
			return nil // no element from here on holds a check, as in a sibling slice
		}
		id = appendElementID(id, p)
		if p.checks&checksHere == 0 {
			continue
		}
		e := *elems
		var plan *elementPlan
		if e != nil && e.planField == p.field {
			plan = e.plan // the slice the key before named, as is common
		} else if plan = c.elementPlan(c.get(p.field.elemStruct)); e != nil {
			e.planField, e.plan = p.field, plan
		}
		if len(plan.checks) == 0 {
			continue // a decoder reconfigured while the call runs
		}
		if e == nil {
			if err := grow.charge(1, unsafe.Sizeof(elementChecks{})); err != nil {
				return err
			}
			e = acquireElementChecks()
			*elems = e
		}
		st, err := e.element(id, plan, grow)
		if err != nil {
			return err
		}
		// By the plan the element was recorded with, which sized its words: a
		// decoder reconfigured while the call runs can hand out another.
		e.settle(st, e.plans[st.plan], &parts[i+1], i+2 == len(parts), values, zeroEmpty)
	}
	return nil
}

// newElementChecks returns an empty elementChecks.
func newElementChecks() *elementChecks {
	e := new(elementChecks)
	e.elems, e.ids, e.plans = e.inlineElems[:0], e.inlineIDs[:0], e.inlinePlans[:0]
	return e
}

// elementChecksPool keeps the elementChecks of finished calls for later ones.
// Each is a few hundred bytes, which a call naming a checked element would
// otherwise allocate.
var elementChecksPool = sync.Pool{New: func() any { return newElementChecks() }}

// acquireElementChecks returns an empty elementChecks.
func acquireElementChecks() *elementChecks {
	e, _ := elementChecksPool.Get().(*elementChecks)
	return e
}

// release empties e, which nothing reads any more, and returns it to the pool.
// An e that outgrew its inline arrays is left to the collector with what it
// allocated, so the pool keeps no more than an ordinary call needs.
func (e *elementChecks) release() {
	if cap(e.elems) > len(e.inlineElems) || cap(e.ids) > len(e.inlineIDs) || cap(e.plans) > len(e.inlinePlans) ||
		e.words != nil || e.index != nil {
		return
	}
	clear(e.plans)
	e.elems, e.ids, e.plans = e.elems[:0], e.ids[:0], e.plans[:0]
	e.last, e.planField, e.plan = 0, nil, nil
	elementChecksPool.Put(e)
}

// appendElementID appends to id what tells the element p names apart from the
// others. That is the field index chain p's hops walk from the struct p starts
// in, each index plus one, then a zero and p's index.
//
// An element has this one identity whatever spelling reaches it: in another
// case, through a promoted field or its embedded struct, or with a padded
// index. The struct fields and indexes it names from the destination can be
// read back from it.
func appendElementID(id []byte, p *pathPart) []byte {
	if len(p.hops) == 1 && len(p.hops[0].index) == 1 && p.hops[0].index[0] < 0x7f && p.index < 0x80 {
		return append(id, byte(p.hops[0].index[0]+1), 0, byte(p.index)) // a field of the struct, a small index
	}
	for _, h := range p.hops {
		for _, x := range h.index {
			if x < 0x7f {
				id = append(id, byte(x+1))
			} else {
				id = binary.AppendUvarint(id, uint64(x)+1) // holds no zero byte
			}
		}
	}
	if p.index < 0x80 {
		return append(id, 0, byte(p.index))
	}
	return binary.AppendUvarint(append(id, 0), uint64(p.index))
}

// element returns the state of the element whose identity is id. If no key
// named the element before, it is recorded with plan first and counted toward
// grow.
func (e *elementChecks) element(id []byte, plan *elementPlan, grow *growTracker) (*elementState, error) {
	if e.last < len(e.elems) && e.idOf(e.last) == string(id) {
		return &e.elems[e.last], nil
	}
	if e.index != nil {
		if i, ok := e.index[string(id)]; ok {
			e.last = int(i)
			return &e.elems[i], nil
		}
	} else {
		for i := range e.elems {
			if e.idOf(i) == string(id) {
				e.last = i
				return &e.elems[i], nil
			}
		}
	}
	// The record and its identity, twice over as the slices holding them
	// grow by doubling, an entry of the index and the words past 64 checks.
	words := (len(plan.checks) - 1) >> 6
	cost := 2*(unsafe.Sizeof(elementState{})+uintptr(len(id))+uintptr(words)*8) + elementIndexBytes
	planIndex := -1
	for i, p := range e.plans {
		if p == plan {
			planIndex = i
			break
		}
	}
	if planIndex < 0 {
		cost += 2 * unsafe.Sizeof(plan)
	}
	if err := grow.charge(1, cost); err != nil {
		return nil, err
	}
	if planIndex < 0 {
		planIndex = len(e.plans)
		e.plans = append(e.plans, plan)
	}
	e.elems = append(e.elems, elementState{
		id: int32(len(e.ids)), idLen: int32(len(id)), plan: int32(planIndex), more: int32(len(e.words)),
	})
	e.ids = append(e.ids, id...)
	for range words {
		e.words = append(e.words, 0)
	}
	e.last = len(e.elems) - 1
	if e.index != nil {
		e.index[e.idOf(e.last)] = int32(e.last)
	} else if len(e.elems) > indexedElements {
		e.index = make(map[string]int32, 2*len(e.elems))
		for i := range e.elems {
			e.index[e.idOf(i)] = int32(i)
		}
	}
	return &e.elems[e.last], nil
}

// idOf returns the identity of element i. It aliases ids, which only grow, so a
// key of the index made from it stays valid.
func (e *elementChecks) idOf(i int) string {
	st := &e.elems[i]
	return unsafe.String(unsafe.SliceData(e.ids[st.id:]), int(st.idLen))
}

// word returns the word of st that holds check bit, and the bit's mask in it.
func (e *elementChecks) word(st *elementState, bit int) (*uint64, uint64) {
	mask := uint64(1) << uint(bit&63)
	if bit < 64 {
		return &st.provided, mask
	}
	return &e.words[int(st.more)+(bit-64)>>6], mask
}

// settle applies values to the checks of the element st that the key reaches
// through part, the part that starts in the element. plan is the element's
// plan, and final tells whether part is the key's last.
//
// The rules are the destination's. A key that ends at a check's field provides
// it unless its value is empty. With ZeroEmpty an empty value can zero the
// field, so the last such key decides (see markAssigned). A key below the field
// provides it unless empty.
func (e *elementChecks) settle(st *elementState, plan *elementPlan, part *pathPart, final bool, values []string, zeroEmpty bool) {
	for bit := range plan.checks {
		check := &plan.checks[bit]
		starts, whole := hopsStartWith(part.hops, check.chain)
		if !starts {
			continue
		}
		ends := whole && final && check.assigns
		var empty bool
		if ends {
			if check.ends == emptyWithoutFile && !isFileValue(values) {
				continue // a text key assigns nothing to a file field
			}
			empty = check.ends.empty(values)
		} else {
			empty = check.below.empty(values)
		}
		if !empty {
			word, mask := e.word(st, bit)
			*word |= mask
		} else if ends && zeroEmpty {
			word, mask := e.word(st, bit)
			*word &^= mask
		}
	}
}

// hopsStartWith reports whether the field index chain that hops walk starts
// with chain, and whether chain is all of it.
func hopsStartWith(hops []pathHop, chain []int) (starts, whole bool) {
	i := 0
	for _, h := range hops {
		for _, x := range h.index {
			if i == len(chain) {
				return true, false
			}
			if x != chain[i] {
				return false, false
			}
			i++
		}
	}
	return i == len(chain), i == len(chain)
}

// missing adds to errs the checks that no key provided of each element of dst,
// the destination. It names them by the element and the check's key, as in
// "lines.0.sku". An element can miss every check its struct has, so these
// errors count toward the budget too. Past the budget the rest are left out,
// but never the first one, so the call still returns an error.
//
// An element that was never made is passed over, as nothing is required of one
// that is not there. The key that named it did not get to it. That key was
// either refused as one past the budget, which is an error of its own, or
// dropped as one below a field that cannot be set.
func (e *elementChecks) missing(c *cache, root *structInfo, dst reflect.Value, errs MultiError, grow *growTracker) MultiError {
	for i := range e.elems {
		st := &e.elems[i]
		plan := e.plans[st.plan]
		name := ""
		loaded := false
		var elem reflect.Value
		made := func() bool {
			if !loaded {
				elem, loaded = elementMadeValue(dst, e.idOf(i)), true
			}
			return elem.IsValid()
		}
		for bit := range plan.checks {
			if word, mask := e.word(st, bit); *word&mask != 0 {
				// A key the decoder dropped, as its field cannot be set,
				// provides nothing: the check is missing as for any key the
				// decoder could not apply (issue #127).
				if !plan.info.requiredUnexported || !made() || fieldReachable(elem, plan.checks[bit].chain, plan.checks[bit].whole) {
					continue
				}
			} else if !made() {
				break
			}
			if name == "" {
				name = elementName(c, root, e.idOf(i))
			}
			key := name + "." + plan.checks[bit].key
			if len(errs) > 0 && grow.charge(1, uintptr(len(key))+elementErrorBytes) != nil {
				return errs
			}
			errs = appendError(errs, key, EmptyFieldError{Key: key})
		}
	}
	return errs
}

// elementMade reports whether the element whose identity is id lies in dst, the
// destination. It says no only on finding a nil pointer or a slice too short on
// the way to the element. In any other case, even one an identity should never
// lead to, it says yes and the element is reported, because the required keys
// of an element passed over go unchecked.
func elementMade(dst reflect.Value, id string) bool {
	return elementMadeValue(dst, id).IsValid()
}

// elementMadeValue returns the value of the element whose identity is id in
// dst, or an invalid Value if the element was not made. It dereferences
// pointers at the element, so that its fields can be asked whether the decoder
// can reach them.
func elementMadeValue(dst reflect.Value, id string) reflect.Value {
	v := dst
	for i := 0; i < len(id); {
		if v.Kind() == reflect.Pointer { // to a slice, to an element, or a struct's
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		if id[i] == 0 { // an index, into the slice the field named last holds
			index, n := uvarint(id[i+1:])
			i += 1 + n
			if v.Kind() != reflect.Slice {
				return v
			}
			if uint64(v.Len()) <= index {
				return reflect.Value{}
			}
			v = v.Index(int(index))
			continue
		}
		x, n := uvarint(id[i:])
		i += n
		if v.Kind() != reflect.Struct || x == 0 || x > uint64(v.NumField()) {
			return v
		}
		v = v.Field(int(x - 1))
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// elementName returns the name errors give the element whose identity, built
// from info's struct, is id. It is the alias of each field on the way, through
// its embedded structs, and each index unpadded. Every spelling of a key thus
// names an element alike, as the destination's required keys name promoted
// fields through their embedded structs.
//
// The way is read from the types, which an identity always fits. A field the
// metadata does not hold, as after a reconfiguration of the decoder while the
// call ran, is named as Go names it.
func elementName(c *cache, info *structInfo, id string) string {
	b := make([]byte, 0, 2*len(id)+8)
	t := info.typ
	for i := 0; i < len(id); {
		if id[i] == 0 { // an index, into the slice the field named last holds
			index, n := uvarint(id[i+1:])
			b = strconv.AppendUint(append(b, '.'), index, 10)
			i += 1 + n
			t = indirectType(t).Elem() // the element, or the pointer to it
			continue
		}
		x, n := uvarint(id[i:])
		i += n
		t = indirectType(t) // through a pointer element, a named pointer or an embedded one
		field := t.Field(int(x - 1))
		name := field.Name
		if f := ownField(c.get(t), int(x-1)); f != nil {
			name = f.alias
		}
		if len(b) > 0 {
			b = append(b, '.')
		}
		b = append(b, name...)
		t = field.Type
	}
	return string(b)
}

// ownField returns the field of info's own struct at index x, or nil if the
// metadata holds none. A field promoted from an embedded struct is not one of
// its own.
func ownField(info *structInfo, x int) *fieldInfo {
	for _, f := range info.fields {
		if len(f.index) == 1 && f.index[0] == x {
			return f
		}
	}
	return nil
}

// uvarint is binary.Uvarint for a string that starts with a varint. It returns
// the value and the number of bytes read.
func uvarint(s string) (uint64, int) {
	var x uint64
	i := 0
	for ; i < len(s) && s[i] >= 0x80; i++ {
		x |= uint64(s[i]&0x7f) << (7 * i)
	}
	if i < len(s) { // the last byte, which has no high bit
		x |= uint64(s[i]) << (7 * i)
		i++
	}
	return x, i
}
