package ksmux

import (
	"fmt"
	"html/template"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"
)

type emptyIface struct {
	typ  unsafe.Pointer
	word unsafe.Pointer
}

type fastSliceHeader struct {
	data unsafe.Pointer
	len  int
	cap  int
}

type fastField struct {
	offset uintptr
	ft     *fastType
	// chain tracks offsets when traversing anonymous embedded pointer structs
	// (nil for direct fields and value-embedded structs).
	embeddedPtr bool
}

type fastType struct {
	rtype  uintptr
	typ    reflect.Type
	kind   reflect.Kind
	size   uintptr
	direct bool
	elem   *fastType
	fields map[string]fastField
	// isTemplateHTML marks html/template.HTML (string alias that bypasses escaping).
	isTemplateHTML bool
	// isStringer marks types implementing fmt.Stringer without custom fast handling.
	isStringer bool
	// isMapStrAny marks map[string]any for zero-reflect key lookups.
	isMapStrAny bool
}

type fieldCacheEntry struct {
	owner      *fastType
	offset     uintptr
	ft         *fastType
	globalSlot int       // 0 = normal field on dot/root, i+1 = vm.globals[i]
	missOwner  *fastType // root fastType that missed when globalSlot > 0
}

// fastVal holds either direct memory access (ft + ptr, zero alloc), an inline
// scalar (isInt/intVal), or a boxed Go value (raw) for maps, interfaces, or
// direct-iface single-pointer structs.
type fastVal struct {
	ft     *fastType
	ptr    unsafe.Pointer
	raw    any
	intVal int64
	isInt  bool
	wasPtr bool
}

func fastIntVal(n int64) fastVal {
	return fastVal{intVal: n, isInt: true}
}

var (
	fastTypeMu    sync.Mutex
	fastTypeCache atomic.Pointer[map[uintptr]*fastType]
	typeHTML      = reflect.TypeOf(template.HTML(""))
	typeStringer  = reflect.TypeOf((*fmt.Stringer)(nil)).Elem()
	typeMapStrAny = reflect.TypeOf(map[string]any(nil))
)

func init() {
	m := make(map[uintptr]*fastType, 32)
	fastTypeCache.Store(&m)
}

func isDirectIface(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Ptr, reflect.UnsafePointer, reflect.Map, reflect.Chan, reflect.Func:
		return true
	case reflect.Array:
		return t.Len() == 1 && isDirectIface(t.Elem())
	case reflect.Struct:
		return t.NumField() == 1 && isDirectIface(t.Field(0).Type)
	default:
		return false
	}
}

func getFastTypeFromAny(v any) *fastType {
	ei := (*emptyIface)(unsafe.Pointer(&v))
	if ei.typ == nil {
		return nil
	}
	rtype := uintptr(ei.typ)
	if m := fastTypeCache.Load(); m != nil {
		if ft, ok := (*m)[rtype]; ok {
			return ft
		}
	}
	return registerFastType(rtype, reflect.TypeOf(v))
}

func registerFastType(rtype uintptr, t reflect.Type) *fastType {
	fastTypeMu.Lock()
	defer fastTypeMu.Unlock()

	cur := *fastTypeCache.Load()
	if ft, ok := cur[rtype]; ok {
		return ft
	}

	ft := buildFastType(rtype, t, make(map[reflect.Type]*fastType))
	next := make(map[uintptr]*fastType, len(cur)+1)
	for k, v := range cur {
		next[k] = v
	}
	next[rtype] = ft
	fastTypeCache.Store(&next)
	return ft
}

func buildFastType(rtype uintptr, t reflect.Type, seen map[reflect.Type]*fastType) *fastType {
	if existing, ok := seen[t]; ok {
		return existing
	}

	ft := &fastType{
		rtype:          rtype,
		typ:            t,
		kind:           t.Kind(),
		size:           t.Size(),
		direct:         isDirectIface(t),
		isTemplateHTML: t == typeHTML,
		isStringer:     t.Implements(typeStringer),
		isMapStrAny:    t == typeMapStrAny,
	}
	seen[t] = ft

	switch t.Kind() {
	case reflect.Ptr:
		ft.elem = buildFastType(0, t.Elem(), seen)
	case reflect.Slice, reflect.Array:
		ft.elem = buildFastType(0, t.Elem(), seen)
	case reflect.Struct:
		ft.fields = make(map[string]fastField, t.NumField())
		collectStructFields(ft.fields, t, 0, false, seen)
	}
	return ft
}

func collectStructFields(dst map[string]fastField, t reflect.Type, baseOffset uintptr, hasEmbedPtr bool, seen map[reflect.Type]*fastType) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			// Still descend into unexported anonymous structs with exported fields.
			if f.Anonymous && f.Type.Kind() == reflect.Struct {
				collectStructFields(dst, f.Type, baseOffset+f.Offset, hasEmbedPtr, seen)
			}
			continue
		}
		fieldOffset := baseOffset + f.Offset
		if _, exists := dst[f.Name]; !exists {
			dst[f.Name] = fastField{
				offset:      fieldOffset,
				ft:          buildFastType(0, f.Type, seen),
				embeddedPtr: hasEmbedPtr,
			}
		}
		if f.Anonymous {
			if f.Type.Kind() == reflect.Struct {
				collectStructFields(dst, f.Type, fieldOffset, hasEmbedPtr, seen)
			} else if f.Type.Kind() == reflect.Ptr && f.Type.Elem().Kind() == reflect.Struct {
				// Mark embedded pointer struct fields so lookup uses the safe reflect path.
				collectStructFields(dst, f.Type.Elem(), 0, true, seen)
			}
		}
	}
}

func unpackFastVal(v any) fastVal {
	if v == nil {
		return fastVal{}
	}
	ei := (*emptyIface)(unsafe.Pointer(&v))
	if ei.typ == nil {
		return fastVal{}
	}
	ft := getFastTypeFromAny(v)
	if ft == nil {
		return fastVal{raw: v}
	}
	switch ft.kind {
	case reflect.Map, reflect.Interface, reflect.Func, reflect.Chan:
		return fastVal{ft: ft, raw: v}
	case reflect.Ptr:
		if ei.word == nil {
			return fastVal{}
		}
		// Unwrap single pointer directly; multi-level pointers fall back via raw.
		if ft.elem != nil && ft.elem.kind != reflect.Ptr && ft.elem.kind != reflect.Map && ft.elem.kind != reflect.Interface {
			return fastVal{ft: ft.elem, ptr: ei.word, wasPtr: true}
		}
		return fastVal{ft: ft, raw: v}
	case reflect.Struct, reflect.Array:
		if ft.direct {
			// Single-pointer-field struct/array: avoid pointing to a stack copy of ei.word.
			return fastVal{ft: ft, raw: v}
		}
		return fastVal{ft: ft, ptr: ei.word}
	case reflect.Slice, reflect.String,
		reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		if ft.direct {
			return fastVal{ft: ft, raw: v}
		}
		return fastVal{ft: ft, ptr: ei.word}
	default:
		return fastVal{ft: ft, raw: v}
	}
}

func (fv fastVal) toAny() any {
	if fv.isInt {
		return int(fv.intVal)
	}
	if fv.raw != nil {
		return fv.raw
	}
	if fv.ft == nil || fv.ptr == nil {
		return nil
	}
	switch fv.ft.kind {
	case reflect.String:
		s := *(*string)(fv.ptr)
		if fv.ft.isTemplateHTML {
			return template.HTML(s)
		}
		return s
	case reflect.Int:
		return *(*int)(fv.ptr)
	case reflect.Int8:
		return *(*int8)(fv.ptr)
	case reflect.Int16:
		return *(*int16)(fv.ptr)
	case reflect.Int32:
		return *(*int32)(fv.ptr)
	case reflect.Int64:
		return *(*int64)(fv.ptr)
	case reflect.Uint:
		return *(*uint)(fv.ptr)
	case reflect.Uint8:
		return *(*uint8)(fv.ptr)
	case reflect.Uint16:
		return *(*uint16)(fv.ptr)
	case reflect.Uint32:
		return *(*uint32)(fv.ptr)
	case reflect.Uint64:
		return *(*uint64)(fv.ptr)
	case reflect.Uintptr:
		return *(*uintptr)(fv.ptr)
	case reflect.Float32:
		return *(*float32)(fv.ptr)
	case reflect.Float64:
		return *(*float64)(fv.ptr)
	case reflect.Bool:
		return *(*bool)(fv.ptr)
	default:
		if fv.wasPtr {
			return reflect.NewAt(fv.ft.typ, fv.ptr).Interface()
		}
		return reflect.NewAt(fv.ft.typ, fv.ptr).Elem().Interface()
	}
}

// lookupField resolves a field or map key on fv using an optional inline cache.
func (fv fastVal) lookupField(name string, ic *atomic.Pointer[fieldCacheEntry]) (fastVal, bool) {
	if fv.ft == nil {
		return fastVal{}, false
	}

	// Fast path 1: map[string]any (most common root data container in ksmux).
	if fv.ft.isMapStrAny {
		var m map[string]any
		if fv.raw != nil {
			m = fv.raw.(map[string]any)
		} else if fv.ptr != nil {
			m = *(*map[string]any)(fv.ptr)
		}
		val, ok := m[name]
		if !ok {
			return fastVal{}, false
		}
		return unpackFastVal(val), true
	}

	// Fast path 2: direct struct memory access with optional inline cache.
	if fv.ft.kind == reflect.Struct && fv.ptr != nil && !fv.ft.direct {
		if ic != nil {
			if c := ic.Load(); c != nil && c.globalSlot == 0 && c.owner == fv.ft {
				return derefFieldPtr(unsafe.Add(fv.ptr, c.offset), c.ft), true
			}
		}
		if f, ok := fv.ft.fields[name]; ok && !f.embeddedPtr {
			if ic != nil {
				ic.Store(&fieldCacheEntry{
					owner:  fv.ft,
					offset: f.offset,
					ft:     f.ft,
				})
			}
			return derefFieldPtr(unsafe.Add(fv.ptr, f.offset), f.ft), true
		}
	}

	// Cold path: other maps, direct-iface structs, embedded pointer structs, or methods.
	return fv.lookupFieldReflect(name)
}

// lookupRootField resolves a top-level field on root first, falling back to
// global hook structs with an inline cache keyed by (missOwner, owner).
func lookupRootField(root fastVal, globals []fastVal, name string, ic *atomic.Pointer[fieldCacheEntry]) (fastVal, bool) {
	var cached *fieldCacheEntry
	if ic != nil {
		cached = ic.Load()
	}

	// Single-load inline cache fast path for struct roots and nil roots.
	if cached != nil {
		if cached.globalSlot == 0 {
			if root.ft != nil && root.ft.kind == reflect.Struct && root.ptr != nil && !root.ft.direct && cached.owner == root.ft {
				return derefFieldPtr(unsafe.Add(root.ptr, cached.offset), cached.ft), true
			}
		} else if root.ft == nil || (root.ft.kind == reflect.Struct && !root.ft.direct) {
			if cached.missOwner == root.ft {
				gi := cached.globalSlot - 1
				if gi < len(globals) && globals[gi].ft == cached.owner && globals[gi].ptr != nil {
					return derefFieldPtr(unsafe.Add(globals[gi].ptr, cached.offset), cached.ft), true
				}
			}
		}
	}

	// 1. Check root (page data) first so page fields always override globals.
	if root.ft != nil {
		if root.ft.kind == reflect.Struct && root.ptr != nil && !root.ft.direct {
			if f, ok := root.ft.fields[name]; ok && !f.embeddedPtr {
				if ic != nil {
					ic.Store(&fieldCacheEntry{
						owner:  root.ft,
						offset: f.offset,
						ft:     f.ft,
					})
				}
				return derefFieldPtr(unsafe.Add(root.ptr, f.offset), f.ft), true
			}
		} else if val, ok := root.lookupField(name, nil); ok {
			return val, true
		}
	}

	// 2. Miss on root: scan registered global hook structs.
	for i := range globals {
		g := globals[i]
		if g.ft == nil {
			continue
		}
		if g.ft.kind == reflect.Struct && g.ptr != nil && !g.ft.direct {
			if f, ok := g.ft.fields[name]; ok && !f.embeddedPtr {
				if ic != nil && (root.ft == nil || (root.ft.kind == reflect.Struct && !root.ft.direct)) {
					ic.Store(&fieldCacheEntry{
						owner:      g.ft,
						offset:     f.offset,
						ft:         f.ft,
						globalSlot: i + 1,
						missOwner:  root.ft,
					})
				}
				return derefFieldPtr(unsafe.Add(g.ptr, f.offset), f.ft), true
			}
		} else if val, ok := g.lookupField(name, nil); ok {
			return val, true
		}
	}
	return fastVal{}, false
}

func derefFieldPtr(fp unsafe.Pointer, ft *fastType) fastVal {
	switch ft.kind {
	case reflect.Ptr:
		p := *(*unsafe.Pointer)(fp)
		if p == nil {
			return fastVal{}
		}
		if ft.elem != nil && ft.elem.kind != reflect.Ptr && ft.elem.kind != reflect.Map && ft.elem.kind != reflect.Interface {
			return fastVal{ft: ft.elem, ptr: p, wasPtr: true}
		}
		return fastVal{ft: ft, raw: reflect.NewAt(ft.typ, fp).Elem().Interface()}
	case reflect.Interface:
		v := *(*any)(fp)
		return unpackFastVal(v)
	case reflect.Map:
		return fastVal{ft: ft, ptr: fp}
	default:
		return fastVal{ft: ft, ptr: fp}
	}
}

func (fv fastVal) lookupFieldReflect(name string) (fastVal, bool) {
	v := fv.toAny()
	if v == nil {
		return fastVal{}, false
	}
	rv := reflect.ValueOf(v)

	// Method check (0-arg, returning 1 value or (value, error)).
	if m := rv.MethodByName(name); m.IsValid() {
		mt := m.Type()
		if mt.NumIn() == 0 && (mt.NumOut() == 1 || (mt.NumOut() == 2 && mt.Out(1).Implements(reflect.TypeOf((*error)(nil)).Elem()))) {
			out := m.Call(nil)
			if len(out) == 2 && !out[1].IsNil() {
				return fastVal{}, false
			}
			return unpackFastVal(out[0].Interface()), true
		}
	}

	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return fastVal{}, false
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Struct:
		f := rv.FieldByName(name)
		if !f.IsValid() || !f.CanInterface() {
			return fastVal{}, false
		}
		return unpackFastVal(f.Interface()), true
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return fastVal{}, false
		}
		mv := rv.MapIndex(reflect.ValueOf(name))
		if !mv.IsValid() {
			return fastVal{}, false
		}
		return unpackFastVal(mv.Interface()), true
	default:
		return fastVal{}, false
	}
}

func (fv fastVal) isTruthy() bool {
	if fv.isInt {
		return fv.intVal != 0
	}
	if fv.ft == nil {
		return false
	}
	if fv.ptr != nil && !fv.ft.direct {
		switch fv.ft.kind {
		case reflect.Bool:
			return *(*bool)(fv.ptr)
		case reflect.String:
			return len(*(*string)(fv.ptr)) > 0
		case reflect.Int:
			return *(*int)(fv.ptr) != 0
		case reflect.Int8:
			return *(*int8)(fv.ptr) != 0
		case reflect.Int16:
			return *(*int16)(fv.ptr) != 0
		case reflect.Int32:
			return *(*int32)(fv.ptr) != 0
		case reflect.Int64:
			return *(*int64)(fv.ptr) != 0
		case reflect.Uint:
			return *(*uint)(fv.ptr) != 0
		case reflect.Uint8:
			return *(*uint8)(fv.ptr) != 0
		case reflect.Uint16:
			return *(*uint16)(fv.ptr) != 0
		case reflect.Uint32:
			return *(*uint32)(fv.ptr) != 0
		case reflect.Uint64:
			return *(*uint64)(fv.ptr) != 0
		case reflect.Uintptr:
			return *(*uintptr)(fv.ptr) != 0
		case reflect.Float32:
			return *(*float32)(fv.ptr) != 0
		case reflect.Float64:
			return *(*float64)(fv.ptr) != 0
		case reflect.Slice:
			return (*fastSliceHeader)(fv.ptr).len > 0
		case reflect.Array:
			return fv.ft.typ.Len() > 0
		case reflect.Map:
			if fv.ft.isMapStrAny {
				return len(*(*map[string]any)(fv.ptr)) > 0
			}
			return reflect.NewAt(fv.ft.typ, fv.ptr).Elem().Len() > 0
		case reflect.Struct:
			return true
		}
	}
	v := fv.toAny()
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return len(x) > 0
	case template.HTML:
		return len(x) > 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case uint:
		return x != 0
	case uint64:
		return x != 0
	case float64:
		return x != 0
	case map[string]any:
		return len(x) > 0
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
			return rv.Len() > 0
		case reflect.Bool:
			return rv.Bool()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return rv.Int() != 0
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return rv.Uint() != 0
		case reflect.Float32, reflect.Float64:
			return rv.Float() != 0
		case reflect.Complex64, reflect.Complex128:
			return rv.Complex() != 0
		case reflect.Ptr, reflect.Interface, reflect.Func:
			return !rv.IsNil()
		default:
			return true
		}
	}
}

func (fv fastVal) fastLen() (int, bool) {
	if fv.ft == nil {
		return 0, false
	}
	if fv.ptr != nil && !fv.ft.direct {
		switch fv.ft.kind {
		case reflect.Slice:
			return (*fastSliceHeader)(fv.ptr).len, true
		case reflect.String:
			return len(*(*string)(fv.ptr)), true
		case reflect.Array:
			return fv.ft.typ.Len(), true
		case reflect.Map:
			if fv.ft.isMapStrAny {
				return len(*(*map[string]any)(fv.ptr)), true
			}
			return reflect.NewAt(fv.ft.typ, fv.ptr).Elem().Len(), true
		}
	}
	v := fv.toAny()
	if v == nil {
		return 0, true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Array, reflect.Slice, reflect.Map, reflect.String, reflect.Chan:
		return rv.Len(), true
	default:
		return 0, false
	}
}

// appendFastVal formats fv into dst with optional HTML escaping. Zero allocations
// for strings, ints, uints, floats, bools, and template.HTML.
func appendFastVal(dst []byte, fv fastVal, escapeHTML bool) []byte {
	if fv.isInt {
		return strconv.AppendInt(dst, fv.intVal, 10)
	}
	if fv.ft == nil {
		return dst
	}
	if fv.ptr != nil && !fv.ft.direct && !fv.ft.isStringer {
		switch fv.ft.kind {
		case reflect.String:
			s := *(*string)(fv.ptr)
			if escapeHTML && !fv.ft.isTemplateHTML {
				return appendEscapedHTML(dst, s)
			}
			return append(dst, s...)
		case reflect.Int:
			return strconv.AppendInt(dst, int64(*(*int)(fv.ptr)), 10)
		case reflect.Int8:
			return strconv.AppendInt(dst, int64(*(*int8)(fv.ptr)), 10)
		case reflect.Int16:
			return strconv.AppendInt(dst, int64(*(*int16)(fv.ptr)), 10)
		case reflect.Int32:
			return strconv.AppendInt(dst, int64(*(*int32)(fv.ptr)), 10)
		case reflect.Int64:
			return strconv.AppendInt(dst, *(*int64)(fv.ptr), 10)
		case reflect.Uint:
			return strconv.AppendUint(dst, uint64(*(*uint)(fv.ptr)), 10)
		case reflect.Uint8:
			return strconv.AppendUint(dst, uint64(*(*uint8)(fv.ptr)), 10)
		case reflect.Uint16:
			return strconv.AppendUint(dst, uint64(*(*uint16)(fv.ptr)), 10)
		case reflect.Uint32:
			return strconv.AppendUint(dst, uint64(*(*uint32)(fv.ptr)), 10)
		case reflect.Uint64:
			return strconv.AppendUint(dst, *(*uint64)(fv.ptr), 10)
		case reflect.Uintptr:
			return strconv.AppendUint(dst, uint64(*(*uintptr)(fv.ptr)), 10)
		case reflect.Float32:
			return strconv.AppendFloat(dst, float64(*(*float32)(fv.ptr)), 'g', -1, 32)
		case reflect.Float64:
			return strconv.AppendFloat(dst, *(*float64)(fv.ptr), 'g', -1, 64)
		case reflect.Bool:
			if *(*bool)(fv.ptr) {
				return append(dst, "true"...)
			}
			return append(dst, "false"...)
		}
	}

	v := fv.toAny()
	if v == nil {
		return dst
	}
	switch x := v.(type) {
	case template.HTML:
		return append(dst, x...)
	case string:
		if escapeHTML {
			return appendEscapedHTML(dst, x)
		}
		return append(dst, x...)
	case int:
		return strconv.AppendInt(dst, int64(x), 10)
	case int64:
		return strconv.AppendInt(dst, x, 10)
	case int32:
		return strconv.AppendInt(dst, int64(x), 10)
	case uint:
		return strconv.AppendUint(dst, uint64(x), 10)
	case uint64:
		return strconv.AppendUint(dst, x, 10)
	case float64:
		return strconv.AppendFloat(dst, x, 'g', -1, 64)
	case float32:
		return strconv.AppendFloat(dst, float64(x), 'g', -1, 32)
	case bool:
		if x {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case fmt.Stringer:
		s := x.String()
		if escapeHTML {
			return appendEscapedHTML(dst, s)
		}
		return append(dst, s...)
	default:
		s := fmt.Sprint(v)
		if escapeHTML {
			return appendEscapedHTML(dst, s)
		}
		return append(dst, s...)
	}
}

// appendEscapedHTML escapes <, >, &, ", and ' matching html/template text/attr
// entities (&#34; for double quote, &#39; for single quote). Fast-path copies
// directly with a single append when no escapable byte is present.
func appendEscapedHTML(dst []byte, s string) []byte {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '&':
			esc = "&amp;"
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		default:
			continue
		}
		dst = append(dst, s[last:i]...)
		dst = append(dst, esc...)
		last = i + 1
	}
	if last == 0 {
		return append(dst, s...)
	}
	return append(dst, s[last:]...)
}

// appendEscapedURLAttr filters unsafe URL schemes (matching html/template's
// #ZgotmplZ sentinel for non-safe schemes like javascript:, vbscript:, data:)
// and HTML-escapes the value.
func appendEscapedURLAttr(dst []byte, s string, checkScheme bool) []byte {
	if checkScheme && !isSafeURLValue(s) {
		return append(dst, "#ZgotmplZ"...)
	}
	return appendEscapedHTML(dst, s)
}

func isSafeURLValue(s string) bool {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	rest := s[i:]
	colon := -1
	for j := 0; j < len(rest); j++ {
		c := rest[j]
		if c == ':' {
			colon = j
			break
		}
		if c == '/' || c == '?' || c == '#' {
			return true
		}
	}
	if colon < 0 {
		return true
	}
	scheme := rest[:colon]
	switch len(scheme) {
	case 3:
		return (scheme[0]|0x20) == 't' && (scheme[1]|0x20) == 'e' && (scheme[2]|0x20) == 'l'
	case 4:
		return (scheme[0]|0x20) == 'h' && (scheme[1]|0x20) == 't' && (scheme[2]|0x20) == 't' && (scheme[3]|0x20) == 'p'
	case 5:
		return (scheme[0]|0x20) == 'h' && (scheme[1]|0x20) == 't' && (scheme[2]|0x20) == 't' && (scheme[3]|0x20) == 'p' && (scheme[4]|0x20) == 's'
	case 6:
		return (scheme[0]|0x20) == 'm' && (scheme[1]|0x20) == 'a' && (scheme[2]|0x20) == 'i' && (scheme[3]|0x20) == 'l' && (scheme[4]|0x20) == 't' && (scheme[5]|0x20) == 'o'
	default:
		return false
	}
}

// appendEscapedJSString escapes a string for safe embedding inside a quoted
// JavaScript string literal within a <script> block.
func appendEscapedJSString(dst []byte, s string) []byte {
	return appendEscapedJS(dst, s, false)
}

// appendEscapedJSAttrString escapes a string for safe embedding inside a quoted
// JavaScript string literal within an HTML event handler attribute (e.g.
// onerror="this.src='{{.URL}}'"). Quotes are unicode-escaped (\u0022, \u0027)
// so neither the JS parser nor the outer HTML attribute parser can break out.
func appendEscapedJSAttrString(dst []byte, s string) []byte {
	return appendEscapedJS(dst, s, true)
}

func appendEscapedJS(dst []byte, s string, unicodeQuotes bool) []byte {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '\\':
			esc = `\\`
		case '"':
			if unicodeQuotes {
				esc = `\u0022`
			} else {
				esc = `\"`
			}
		case '\'':
			if unicodeQuotes {
				esc = `\u0027`
			} else {
				esc = `\'`
			}
		case '\n':
			esc = `\n`
		case '\r':
			esc = `\r`
		case '\t':
			esc = `\t`
		case '<':
			esc = `\u003c`
		case '>':
			esc = `\u003e`
		case '&':
			esc = `\u0026`
		case '/':
			esc = `\/`
		case 0:
			esc = `\x00`
		case 0xe2:
			// UTF-8 encoding of U+2028 (E2 80 A8) and U+2029 (E2 80 A9).
			if i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
				if s[i+2] == 0xa8 {
					esc = `\u2028`
				} else {
					esc = `\u2029`
				}
				dst = append(dst, s[last:i]...)
				dst = append(dst, esc...)
				i += 2
				last = i + 1
				continue
			}
			continue
		default:
			continue
		}
		dst = append(dst, s[last:i]...)
		dst = append(dst, esc...)
		last = i + 1
	}
	if last == 0 {
		return append(dst, s...)
	}
	return append(dst, s[last:]...)
}
