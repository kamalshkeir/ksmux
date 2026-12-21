package ksmux

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/kamalshkeir/ksmux/ws"
)

const (
	maxJSONBufCap             = 64 << 10
	maxJSONDepth              = 1000
	precomputedContentLengths = 65536
)

type jsonBuffer struct {
	buf []byte
}

var jsonBufPool = sync.Pool{
	New: func() any {
		return &jsonBuffer{
			buf: make([]byte, 0, 1024),
		}
	},
}

func acquireJSONBuf() *jsonBuffer {
	jb := jsonBufPool.Get().(*jsonBuffer)
	jb.buf = jb.buf[:0]
	return jb
}

func releaseJSONBuf(jb *jsonBuffer) {
	if cap(jb.buf) <= maxJSONBufCap {
		jb.buf = jb.buf[:0]
		jsonBufPool.Put(jb)
	}
}

var contentLengthHeaders [precomputedContentLengths][]string

func setContentLengthHeader(h http.Header, n int) {
	if uint(n) < precomputedContentLengths {
		h["Content-Length"] = contentLengthHeaders[n]
		return
	}
	h["Content-Length"] = []string{strconv.Itoa(n)}
}

// Lookup table marking bytes that require JSON string escaping (< 0x20, '"', '\\').
var jsonNeedEscape = [256]bool{
	0x00: true, 0x01: true, 0x02: true, 0x03: true, 0x04: true, 0x05: true, 0x06: true, 0x07: true,
	0x08: true, 0x09: true, 0x0a: true, 0x0b: true, 0x0c: true, 0x0d: true, 0x0e: true, 0x0f: true,
	0x10: true, 0x11: true, 0x12: true, 0x13: true, 0x14: true, 0x15: true, 0x16: true, 0x17: true,
	0x18: true, 0x19: true, 0x1a: true, 0x1b: true, 0x1c: true, 0x1d: true, 0x1e: true, 0x1f: true,
	'"':  true,
	'\\': true,
}

const hexDigits = "0123456789abcdef"

// appendEscapedJSONBody appends s escaped per RFC 8259 without surrounding quotes.
// It scans 8 bytes per step using zero-copy 64-bit SWAR arithmetic.
func appendEscapedJSONBody(dst []byte, s string) []byte {
	n := len(s)
	if n == 0 {
		return dst
	}
	b := unsafe.Slice(unsafe.StringData(s), n)

	i := 0
	// Fast 64-bit SWAR scan across 8-byte words without string->[]byte copy.
	for i+8 <= n {
		w := binary.LittleEndian.Uint64(b[i:])
		hasCtrl := (w - 0x2020202020202020) & ^w & 0x8080808080808080
		vq := w ^ 0x2222222222222222
		hasQuote := (vq - 0x0101010101010101) & ^vq & 0x8080808080808080
		vb := w ^ 0x5c5c5c5c5c5c5c5c
		hasSlash := (vb - 0x0101010101010101) & ^vb & 0x8080808080808080
		if (hasCtrl | hasQuote | hasSlash) != 0 {
			return appendEscapedJSONSlow(dst, s, b, i)
		}
		i += 8
	}

	for ; i < n; i++ {
		if jsonNeedEscape[b[i]] {
			return appendEscapedJSONSlow(dst, s, b, i)
		}
	}
	return append(dst, s...)
}

func appendEscapedJSONSlow(dst []byte, s string, b []byte, start int) []byte {
	n := len(b)
	last := 0
	i := start
	for i < n {
		// Resume 8-byte SWAR scan on remaining clean spans.
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(b[i:])
			hasCtrl := (w - 0x2020202020202020) & ^w & 0x8080808080808080
			vq := w ^ 0x2222222222222222
			hasQuote := (vq - 0x0101010101010101) & ^vq & 0x8080808080808080
			vb := w ^ 0x5c5c5c5c5c5c5c5c
			hasSlash := (vb - 0x0101010101010101) & ^vb & 0x8080808080808080
			if (hasCtrl | hasQuote | hasSlash) != 0 {
				break
			}
			i += 8
		}
		if i >= n {
			break
		}
		c := b[i]
		if !jsonNeedEscape[c] {
			i++
			continue
		}
		if i > last {
			dst = append(dst, s[last:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
		}
		i++
		last = i
	}
	if last < n {
		dst = append(dst, s[last:]...)
	}
	return dst
}

func appendQuotedJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	dst = appendEscapedJSONBody(dst, s)
	return append(dst, '"')
}

func appendJSONFloat(dst []byte, f float64, bits int) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, &json.UnsupportedValueError{
			Value: reflect.ValueOf(f),
			Str:   strconv.FormatFloat(f, 'g', -1, bits),
		}
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if (bits == 64 && (abs < 1e-6 || abs >= 1e21)) ||
			(bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21)) {
			fmtByte = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

const twoDigits = "00010203040506070809" +
	"10111213141516171819" +
	"20212223242526272829" +
	"30313233343536373839" +
	"40414243444546474849" +
	"50515253545556575859" +
	"60616263646566676869" +
	"70717273747576777879" +
	"80818283848586878889" +
	"90919293949596979899"

// appendJSONTime formats t in RFC3339Nano directly without layout-string parsing.
func appendJSONTime(dst []byte, t time.Time) ([]byte, error) {
	year, month, day := t.Date()
	if year < 0 || year >= 10000 {
		return dst, errors.New("Time.MarshalJSON: year outside of range [0,9999]")
	}
	hour, min, sec := t.Clock()
	nsec := t.Nanosecond()

	var buf [35]byte
	y1 := (year / 100) * 2
	y2 := (year % 100) * 2
	mo := int(month) * 2
	d := day * 2
	h := hour * 2
	mi := min * 2
	s := sec * 2

	buf[0] = twoDigits[y1]
	buf[1] = twoDigits[y1+1]
	buf[2] = twoDigits[y2]
	buf[3] = twoDigits[y2+1]
	buf[4] = '-'
	buf[5] = twoDigits[mo]
	buf[6] = twoDigits[mo+1]
	buf[7] = '-'
	buf[8] = twoDigits[d]
	buf[9] = twoDigits[d+1]
	buf[10] = 'T'
	buf[11] = twoDigits[h]
	buf[12] = twoDigits[h+1]
	buf[13] = ':'
	buf[14] = twoDigits[mi]
	buf[15] = twoDigits[mi+1]
	buf[16] = ':'
	buf[17] = twoDigits[s]
	buf[18] = twoDigits[s+1]
	pos := 19

	if nsec > 0 {
		buf[19] = '.'
		// Write 9 digits then trim trailing zeros per RFC3339Nano.
		u := uint32(nsec)
		end := 29
		for idx := 28; idx >= 20; idx-- {
			q := u / 10
			r := u - q*10
			u = q
			buf[idx] = byte('0' + r)
		}
		for end > 21 && buf[end-1] == '0' {
			end--
		}
		pos = end
	}

	_, offset := t.Zone()
	if offset == 0 {
		buf[pos] = 'Z'
		pos++
	} else {
		sign := byte('+')
		if offset < 0 {
			sign = '-'
			offset = -offset
		}
		zoneMin := offset / 60
		zh := (zoneMin / 60) * 2
		zm := (zoneMin % 60) * 2
		if zh >= 200 {
			return t.AppendFormat(dst, time.RFC3339Nano), nil
		}
		buf[pos] = sign
		buf[pos+1] = twoDigits[zh]
		buf[pos+2] = twoDigits[zh+1]
		buf[pos+3] = ':'
		buf[pos+4] = twoDigits[zm]
		buf[pos+5] = twoDigits[zm+1]
		pos += 6
	}

	return append(dst, buf[:pos]...), nil
}

func isValidJSONNumber(s string) bool {
	if len(s) == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return false
		}
	}
	switch {
	case s[i] == '0':
		i++
	case s[i] >= '1' && s[i] <= '9':
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == len(s)
}

// appendCompactedJSON validates raw JSON and appends it with unquoted ASCII whitespace removed.
func appendCompactedJSON(dst []byte, raw []byte, typ reflect.Type, srcErr error) ([]byte, error) {
	if !json.Valid(raw) {
		if srcErr == nil {
			srcErr = errors.New("invalid character in raw JSON")
		}
		return dst, &json.MarshalerError{Type: typ, Err: srcErr}
	}
	inStr := false
	escaped := false
	last := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case ' ', '\t', '\r', '\n':
			if i > last {
				dst = append(dst, raw[last:i]...)
			}
			last = i + 1
		}
	}
	if last < len(raw) {
		dst = append(dst, raw[last:]...)
	}
	return dst, nil
}

// Lock-free open-addressing cache mapping rtype uintptr -> *jsonTypePlan.
type jsonCacheSlot struct {
	rtype uintptr
	plan  *jsonTypePlan
}

type jsonPlanTable struct {
	mask  uintptr
	count int
	slots []jsonCacheSlot
}

var (
	jsonPlanMu    sync.Mutex
	jsonPlanCache atomic.Pointer[jsonPlanTable]

	typeTime          = reflect.TypeFor[time.Time]()
	typeRawMessage    = reflect.TypeFor[json.RawMessage]()
	typeJSONNumber    = reflect.TypeFor[json.Number]()
	typeJSONMarshaler = reflect.TypeFor[json.Marshaler]()
	typeTextMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
	typeFastAppender  = reflect.TypeFor[fastJSONAppender]()
)

type fastJSONAppender interface {
	MarshalKSMUXTo(buf []byte) []byte
}

func init() {
	// Pack all decimal representations 0..precomputedContentLengths-1 into a single
	// contiguous pointer-free byte slab + one string header backing array (2 heap
	// blocks total instead of 64k separate string allocations).
	digits := make([]byte, 0, precomputedContentLengths*5)
	for i := 0; i < precomputedContentLengths; i++ {
		digits = strconv.AppendInt(digits, int64(i), 10)
	}
	blob := unsafe.String(unsafe.SliceData(digits), len(digits))
	backing := make([]string, precomputedContentLengths)
	pos := 0
	for i := 0; i < precomputedContentLengths; i++ {
		w := 1
		switch {
		case i >= 100000:
			w = 6
		case i >= 10000:
			w = 5
		case i >= 1000:
			w = 4
		case i >= 100:
			w = 3
		case i >= 10:
			w = 2
		}
		backing[i] = blob[pos : pos+w]
		contentLengthHeaders[i] = backing[i : i+1 : i+1]
		pos += w
	}

	tbl := &jsonPlanTable{
		mask:  63,
		slots: make([]jsonCacheSlot, 64),
	}
	jsonPlanCache.Store(tbl)

	ws.SetFastJSONAppender(AppendJSON)
}

func lookupJSONPlan(v any) (*jsonTypePlan, unsafe.Pointer) {
	ei := (*emptyIface)(unsafe.Pointer(&v))
	if ei.typ == nil {
		return nil, nil
	}
	rtype := uintptr(ei.typ)
	tbl := jsonPlanCache.Load()
	idx := ((rtype >> 4) ^ (rtype >> 13)) & tbl.mask
	for {
		s := tbl.slots[idx]
		if s.rtype == rtype {
			return s.plan, ei.word
		}
		if s.rtype == 0 {
			return registerJSONPlan(rtype, reflect.TypeOf(v)), ei.word
		}
		idx = (idx + 1) & tbl.mask
	}
}

func registerJSONPlan(rtype uintptr, t reflect.Type) *jsonTypePlan {
	jsonPlanMu.Lock()
	defer jsonPlanMu.Unlock()

	cur := jsonPlanCache.Load()
	idx := ((rtype >> 4) ^ (rtype >> 13)) & cur.mask
	for {
		s := cur.slots[idx]
		if s.rtype == rtype {
			return s.plan
		}
		if s.rtype == 0 {
			break
		}
		idx = (idx + 1) & cur.mask
	}

	seen := make(map[reflect.Type]*jsonTypePlan)
	plan := compileJSONTypePlan(t, seen)
	finalizePurePlans(seen)

	newCount := cur.count + 1
	newCap := len(cur.slots)
	if newCount*2 >= newCap {
		newCap *= 2
	}
	nextSlots := make([]jsonCacheSlot, newCap)
	nextMask := uintptr(newCap - 1)
	for _, s := range cur.slots {
		if s.rtype != 0 {
			h := ((s.rtype >> 4) ^ (s.rtype >> 13)) & nextMask
			for nextSlots[h].rtype != 0 {
				h = (h + 1) & nextMask
			}
			nextSlots[h] = s
		}
	}
	h := ((rtype >> 4) ^ (rtype >> 13)) & nextMask
	for nextSlots[h].rtype != 0 {
		h = (h + 1) & nextMask
	}
	nextSlots[h] = jsonCacheSlot{rtype: rtype, plan: plan}

	jsonPlanCache.Store(&jsonPlanTable{
		mask:  nextMask,
		count: newCount,
		slots: nextSlots,
	})
	return plan
}

type jsonOpKind uint8

const (
	jopString jsonOpKind = iota + 1
	jopBool
	jopInt
	jopInt8
	jopInt16
	jopInt32
	jopInt64
	jopUint
	jopUint8
	jopUint16
	jopUint32
	jopUint64
	jopUintptr
	jopFloat32
	jopFloat64
	jopTime
	jopBytes
	jopRawMessage
	jopJSONNumber
	jopStruct
	jopPtr
	jopPtrString
	jopPtrInt
	jopPtrInt64
	jopPtrBool
	jopPtrFloat64
	jopPtrTime
	jopPtrStruct
	jopSliceStrings
	jopSliceInts
	jopSliceInt64s
	jopSliceBools
	jopSliceFloat64s
	jopSliceStructs
	jopSlicePtrStructs
	jopSliceGeneric
	jopArray
	jopMapStrStr
	jopMapStrAny
	jopMapStrInt
	jopMapStrInt64
	jopMapStrBool
	jopMapStrFloat64
	jopEmptyIface
	jopAsString
	jopCustom
)

const ptrSize = unsafe.Sizeof(uintptr(0))

type jsonFieldOp struct {
	kind      jsonOpKind
	omitEmpty bool
	hasChain  bool
	offset    uintptr
	ptrChain  []uintptr

	// Pre-baked JSON prefixes:
	// keyOpen  = `{"field":`  (or `{"field":"` for string/time) when field 0 is guaranteed first
	// keyFirst = `"field":`   (or `"field":"`) when first emitted field after '{'
	// keyComma = `,"field":`  (or `,"field":"`) when subsequent field
	keyOpen  string
	keyFirst string
	keyComma string

	// Pre-baked complete tokens for non-stringified boolean fields:
	boolOpenTrue   string
	boolOpenFalse  string
	boolFirstTrue  string
	boolFirstFalse string
	boolCommaTrue  string
	boolCommaFalse string

	elemSize   uintptr
	arrayLen   int
	subStruct  *jsonStructPlan
	subPlan    *jsonTypePlan
	fieldType  reflect.Type
	asStrInner jsonOpKind
	customFn   func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error)
}

type jsonStructPlan struct {
	guaranteedFirst bool
	hasAddrVariant  bool
	ops             []jsonFieldOp
	opsAddr         []jsonFieldOp
}

type jsonTypePlan struct {
	typ        reflect.Type
	kind       reflect.Kind
	size       uintptr
	direct     bool
	pureReady  bool
	pureOp     jsonOpKind
	elemSize   uintptr
	arrayLen   int
	structPlan *jsonStructPlan
	elemPlan   *jsonTypePlan
	// encodePtr encodes a value located at ptr (addressable if addrable == true).
	encodePtr func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error)
	// encodeAny encodes directly from an interface value (used for direct-iface maps/funcs/top-level).
	encodeAny func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error)
}

// AppendJSON appends the JSON encoding of v to dst using KSMUX's zero-alloc
// offset compiler, producing output compatible with encoding/json.Marshal.
func AppendJSON(dst []byte, v any) ([]byte, error) {
	return appendJSONDepth(dst, v, 0)
}

// MarshalJSON returns the JSON encoding of v using KSMUX's fast offset compiler.
func MarshalJSON(v any) ([]byte, error) {
	jb := acquireJSONBuf()
	buf, err := appendJSONDepth(jb.buf, v, 0)
	if err != nil {
		jb.buf = buf
		releaseJSONBuf(jb)
		return nil, err
	}
	out := make([]byte, len(buf))
	copy(out, buf)
	jb.buf = buf
	releaseJSONBuf(jb)
	return out, nil
}

func appendJSONDepth(dst []byte, v any, depth int) ([]byte, error) {
	if depth > maxJSONDepth {
		return dst, errors.New("json: exceeded max depth (possible cycle)")
	}
	plan, word := lookupJSONPlan(v)
	if plan == nil {
		return append(dst, "null"...), nil
	}
	return plan.encodeAny(dst, v, word, depth)
}

func implementsCustomMarshaler(t reflect.Type) bool {
	return t.Implements(typeJSONMarshaler) || t.Implements(typeTextMarshaler) || t.Implements(typeFastAppender)
}

func compileJSONTypePlan(t reflect.Type, seen map[reflect.Type]*jsonTypePlan) *jsonTypePlan {
	if existing, ok := seen[t]; ok {
		return existing
	}

	plan := &jsonTypePlan{
		typ:    t,
		kind:   t.Kind(),
		size:   t.Size(),
		direct: isDirectIface(t),
	}
	seen[t] = plan

	// 1. Exact special types first: time.Time, json.RawMessage, json.Number.
	if t == typeTime {
		plan.pureOp = jopTime
		plan.encodePtr = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			tm := *(*time.Time)(ptr)
			dst = append(dst, '"')
			var err error
			dst, err = appendJSONTime(dst, tm)
			if err != nil {
				return dst, err
			}
			return append(dst, '"'), nil
		}
		plan.encodeAny = wrapPtrEncoder(plan)
		return plan
	}
	if t == typeRawMessage {
		plan.pureOp = jopRawMessage
		plan.encodePtr = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			raw := *(*json.RawMessage)(ptr)
			if raw == nil {
				return append(dst, "null"...), nil
			}
			return appendCompactedJSON(dst, raw, typeRawMessage, nil)
		}
		plan.encodeAny = wrapPtrEncoder(plan)
		return plan
	}
	if t == typeJSONNumber {
		plan.pureOp = jopJSONNumber
		plan.encodePtr = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			num := string(*(*json.Number)(ptr))
			if num == "" {
				return append(dst, '0'), nil
			}
			if !isValidJSONNumber(num) {
				return dst, fmt.Errorf("json: invalid number literal %q", num)
			}
			return append(dst, num...), nil
		}
		plan.encodeAny = wrapPtrEncoder(plan)
		return plan
	}

	// 2. Custom MarshalKSMUXTo / json.Marshaler / encoding.TextMarshaler on t or *t.
	valFastApp := t.Implements(typeFastAppender)
	ptrFastApp := t.Kind() != reflect.Ptr && reflect.PointerTo(t).Implements(typeFastAppender)
	valJSONM := t.Implements(typeJSONMarshaler)
	ptrJSONM := t.Kind() != reflect.Ptr && reflect.PointerTo(t).Implements(typeJSONMarshaler)
	valTextM := t.Implements(typeTextMarshaler)
	ptrTextM := t.Kind() != reflect.Ptr && reflect.PointerTo(t).Implements(typeTextMarshaler)

	if valFastApp || valJSONM || valTextM {
		plan.encodePtr = buildMarshalerPtrFn(t, valFastApp, false, valJSONM, false, valTextM, false, nil)
		plan.encodeAny = buildMarshalerAnyFn(t, plan)
		return plan
	}

	// If *t implements a marshaler (pointer receiver only), compile the underlying
	// value representation too so non-addressable values encode as values while
	// addressable values invoke (*T).MarshalJSON / MarshalText.
	var valueFallbackFn func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error)
	hasPtrOnlyMarshaler := ptrFastApp || ptrJSONM || ptrTextM

	switch t.Kind() {
	case reflect.Bool:
		plan.pureOp = jopBool
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			if *(*bool)(ptr) {
				return append(dst, "true"...), nil
			}
			return append(dst, "false"...), nil
		}
	case reflect.String:
		plan.pureOp = jopString
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendQuotedJSONString(dst, *(*string)(ptr)), nil
		}
	case reflect.Int:
		plan.pureOp = jopInt
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(*(*int)(ptr)), 10), nil
		}
	case reflect.Int8:
		plan.pureOp = jopInt8
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(*(*int8)(ptr)), 10), nil
		}
	case reflect.Int16:
		plan.pureOp = jopInt16
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(*(*int16)(ptr)), 10), nil
		}
	case reflect.Int32:
		plan.pureOp = jopInt32
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(*(*int32)(ptr)), 10), nil
		}
	case reflect.Int64:
		plan.pureOp = jopInt64
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendInt(dst, *(*int64)(ptr), 10), nil
		}
	case reflect.Uint:
		plan.pureOp = jopUint
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, uint64(*(*uint)(ptr)), 10), nil
		}
	case reflect.Uint8:
		plan.pureOp = jopUint8
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, uint64(*(*uint8)(ptr)), 10), nil
		}
	case reflect.Uint16:
		plan.pureOp = jopUint16
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, uint64(*(*uint16)(ptr)), 10), nil
		}
	case reflect.Uint32:
		plan.pureOp = jopUint32
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, uint64(*(*uint32)(ptr)), 10), nil
		}
	case reflect.Uint64:
		plan.pureOp = jopUint64
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, *(*uint64)(ptr), 10), nil
		}
	case reflect.Uintptr:
		plan.pureOp = jopUintptr
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return strconv.AppendUint(dst, uint64(*(*uintptr)(ptr)), 10), nil
		}
	case reflect.Float32:
		plan.pureOp = jopFloat32
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendJSONFloat(dst, float64(*(*float32)(ptr)), 32)
		}
	case reflect.Float64:
		plan.pureOp = jopFloat64
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendJSONFloat(dst, *(*float64)(ptr), 64)
		}
	case reflect.Ptr:
		elem := compileJSONTypePlan(t.Elem(), seen)
		plan.elemPlan = elem
		plan.pureOp = jopPtr
		plan.encodePtr = func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
			if depth > maxJSONDepth {
				return dst, errors.New("json: exceeded max depth (possible cycle)")
			}
			p := *(*unsafe.Pointer)(ptr)
			if p == nil {
				return append(dst, "null"...), nil
			}
			return elem.encodePtr(dst, p, true, depth+1)
		}
		// Top-level *T in any: word IS the pointer value (direct-iface).
		if elem.structPlan != nil && elem.kind == reflect.Struct && !implementsCustomMarshaler(t.Elem()) &&
			!reflect.PointerTo(t.Elem()).Implements(typeJSONMarshaler) &&
			!reflect.PointerTo(t.Elem()).Implements(typeTextMarshaler) &&
			!reflect.PointerTo(t.Elem()).Implements(typeFastAppender) {
			sp := elem.structPlan
			plan.encodeAny = func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
				if word == nil {
					return append(dst, "null"...), nil
				}
				return sp.encode(dst, word, true, depth+1)
			}
		} else {
			plan.encodeAny = func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
				if word == nil {
					return append(dst, "null"...), nil
				}
				return elem.encodePtr(dst, word, true, depth+1)
			}
		}
		return plan

	case reflect.Struct:
		sp := &jsonStructPlan{}
		plan.structPlan = sp
		plan.pureOp = jopStruct
		populateStructJSONPlan(sp, t, seen)
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
			return sp.encode(dst, ptr, addrable, depth)
		}

	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 && !implementsCustomMarshaler(t.Elem()) && !reflect.PointerTo(t.Elem()).Implements(typeJSONMarshaler) && !reflect.PointerTo(t.Elem()).Implements(typeTextMarshaler) {
			plan.pureOp = jopBytes
			valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
				b := *(*[]byte)(ptr)
				if b == nil {
					return append(dst, "null"...), nil
				}
				dst = append(dst, '"')
				dst = base64.StdEncoding.AppendEncode(dst, b)
				return append(dst, '"'), nil
			}
			break
		}
		elem := compileJSONTypePlan(t.Elem(), seen)
		plan.elemPlan = elem
		elemSize := t.Elem().Size()
		plan.elemSize = elemSize
		plan.pureOp = classifySlicePureOp(t.Elem(), elem)
		valueFallbackFn = buildSlicePtrEncoder(t.Elem(), elem, elemSize)

	case reflect.Array:
		elem := compileJSONTypePlan(t.Elem(), seen)
		plan.elemPlan = elem
		elemSize := t.Elem().Size()
		arrLen := t.Len()
		plan.elemSize = elemSize
		plan.arrayLen = arrLen
		plan.pureOp = jopArray
		valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
			if depth > maxJSONDepth {
				return dst, errors.New("json: exceeded max depth")
			}
			dst = append(dst, '[')
			var err error
			for i := 0; i < arrLen; i++ {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst, err = elem.encodePtr(dst, unsafe.Add(ptr, uintptr(i)*elemSize), addrable, depth+1)
				if err != nil {
					return dst, err
				}
			}
			return append(dst, ']'), nil
		}

	case reflect.Map:
		valueFallbackFn = buildMapPtrEncoder(t, seen)
		if !hasPtrOnlyMarshaler {
			switch t {
			case typeMapStrStr:
				plan.pureOp = jopMapStrStr
			case typeMapStrInt:
				plan.pureOp = jopMapStrInt
			case typeMapStrInt64:
				plan.pureOp = jopMapStrInt64
			case typeMapStrBool:
				plan.pureOp = jopMapStrBool
			case typeMapStrFloat64:
				plan.pureOp = jopMapStrFloat64
			}
			plan.encodePtr = valueFallbackFn
			plan.encodeAny = buildMapAnyEncoder(t, valueFallbackFn)
			return plan
		}

	case reflect.Interface:
		if t.NumMethod() == 0 {
			valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
				return appendJSONDepth(dst, *(*any)(ptr), depth+1)
			}
		} else {
			valueFallbackFn = func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
				rv := reflect.NewAt(t, ptr).Elem()
				if rv.IsNil() {
					return append(dst, "null"...), nil
				}
				return appendJSONDepth(dst, rv.Interface(), depth+1)
			}
		}

	default:
		// Chan, Func, Complex64, Complex128, UnsafePointer -> unsupported in JSON.
		valueFallbackFn = func(dst []byte, _ unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return dst, &json.UnsupportedTypeError{Type: t}
		}
	}

	if hasPtrOnlyMarshaler {
		plan.pureOp = 0
		plan.encodePtr = buildMarshalerPtrFn(t, false, ptrFastApp, false, ptrJSONM, false, ptrTextM, valueFallbackFn)
	} else {
		plan.encodePtr = valueFallbackFn
	}
	plan.encodeAny = wrapPtrEncoder(plan)
	return plan
}

func wrapPtrEncoder(plan *jsonTypePlan) func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error) {
	if plan.direct {
		return func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
			w := word
			return plan.encodePtr(dst, unsafe.Pointer(&w), false, depth)
		}
	}
	if plan.structPlan != nil && plan.kind == reflect.Struct &&
		!reflect.PointerTo(plan.typ).Implements(typeJSONMarshaler) &&
		!reflect.PointerTo(plan.typ).Implements(typeTextMarshaler) &&
		!reflect.PointerTo(plan.typ).Implements(typeFastAppender) {
		sp := plan.structPlan
		return func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
			return sp.encode(dst, word, false, depth)
		}
	}
	return func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
		return plan.encodePtr(dst, word, false, depth)
	}
}

func buildMarshalerPtrFn(
	t reflect.Type,
	valFast, ptrFast, valJSON, ptrJSON, valText, ptrText bool,
	fallbackVal func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error),
) func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
	isPtrType := t.Kind() == reflect.Ptr
	return func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
		if isPtrType && *(*unsafe.Pointer)(ptr) == nil {
			return append(dst, "null"...), nil
		}
		if valFast || (ptrFast && addrable) {
			var app fastJSONAppender
			if addrable || !valFast {
				app = reflect.NewAt(t, ptr).Interface().(fastJSONAppender)
			} else {
				app = reflect.NewAt(t, ptr).Elem().Interface().(fastJSONAppender)
			}
			return app.MarshalKSMUXTo(dst), nil
		}
		if valJSON || (ptrJSON && addrable) {
			var m json.Marshaler
			if addrable && ptrJSON {
				m = reflect.NewAt(t, ptr).Interface().(json.Marshaler)
			} else {
				m = reflect.NewAt(t, ptr).Elem().Interface().(json.Marshaler)
			}
			raw, err := m.MarshalJSON()
			if err != nil {
				return dst, &json.MarshalerError{Type: t, Err: err}
			}
			return appendCompactedJSON(dst, raw, t, nil)
		}
		if valText || (ptrText && addrable) {
			var m encoding.TextMarshaler
			if addrable && ptrText {
				m = reflect.NewAt(t, ptr).Interface().(encoding.TextMarshaler)
			} else {
				m = reflect.NewAt(t, ptr).Elem().Interface().(encoding.TextMarshaler)
			}
			txt, err := m.MarshalText()
			if err != nil {
				return dst, &json.MarshalerError{Type: t, Err: err}
			}
			return appendQuotedJSONString(dst, string(txt)), nil
		}
		return fallbackVal(dst, ptr, addrable, depth)
	}
}

func buildMarshalerAnyFn(t reflect.Type, plan *jsonTypePlan) func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error) {
	isPtr := t.Kind() == reflect.Ptr
	return func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error) {
		if isPtr && word == nil {
			return append(dst, "null"...), nil
		}
		if app, ok := v.(fastJSONAppender); ok {
			return app.MarshalKSMUXTo(dst), nil
		}
		if m, ok := v.(json.Marshaler); ok {
			raw, err := m.MarshalJSON()
			if err != nil {
				return dst, &json.MarshalerError{Type: t, Err: err}
			}
			return appendCompactedJSON(dst, raw, t, nil)
		}
		if m, ok := v.(encoding.TextMarshaler); ok {
			txt, err := m.MarshalText()
			if err != nil {
				return dst, &json.MarshalerError{Type: t, Err: err}
			}
			return appendQuotedJSONString(dst, string(txt)), nil
		}
		return wrapPtrEncoder(plan)(dst, v, word, depth)
	}
}

func buildSlicePtrEncoder(elemType reflect.Type, elemPlan *jsonTypePlan, elemSize uintptr) func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
	// Fast specialized loops for pure built-in slices without custom marshalers.
	if !implementsCustomMarshaler(elemType) &&
		!reflect.PointerTo(elemType).Implements(typeJSONMarshaler) &&
		!reflect.PointerTo(elemType).Implements(typeTextMarshaler) &&
		!reflect.PointerTo(elemType).Implements(typeFastAppender) {
		switch elemType.Kind() {
		case reflect.String:
			return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
				sh := (*fastSliceHeader)(ptr)
				if sh.data == nil {
					return append(dst, "null"...), nil
				}
				if sh.len == 0 {
					return append(dst, '[', ']'), nil
				}
				s := unsafe.Slice((*string)(sh.data), sh.len)
				dst = append(dst, '[')
				for i := range s {
					if i > 0 {
						dst = append(dst, ',')
					}
					dst = appendQuotedJSONString(dst, s[i])
				}
				return append(dst, ']'), nil
			}
		case reflect.Int:
			return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
				sh := (*fastSliceHeader)(ptr)
				if sh.data == nil {
					return append(dst, "null"...), nil
				}
				if sh.len == 0 {
					return append(dst, '[', ']'), nil
				}
				s := unsafe.Slice((*int)(sh.data), sh.len)
				dst = append(dst, '[')
				for i := range s {
					if i > 0 {
						dst = append(dst, ',')
					}
					dst = strconv.AppendInt(dst, int64(s[i]), 10)
				}
				return append(dst, ']'), nil
			}
		case reflect.Int64:
			return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
				sh := (*fastSliceHeader)(ptr)
				if sh.data == nil {
					return append(dst, "null"...), nil
				}
				if sh.len == 0 {
					return append(dst, '[', ']'), nil
				}
				s := unsafe.Slice((*int64)(sh.data), sh.len)
				dst = append(dst, '[')
				for i := range s {
					if i > 0 {
						dst = append(dst, ',')
					}
					dst = strconv.AppendInt(dst, s[i], 10)
				}
				return append(dst, ']'), nil
			}
		case reflect.Float64:
			return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
				sh := (*fastSliceHeader)(ptr)
				if sh.data == nil {
					return append(dst, "null"...), nil
				}
				if sh.len == 0 {
					return append(dst, '[', ']'), nil
				}
				s := unsafe.Slice((*float64)(sh.data), sh.len)
				dst = append(dst, '[')
				var err error
				for i := range s {
					if i > 0 {
						dst = append(dst, ',')
					}
					dst, err = appendJSONFloat(dst, s[i], 64)
					if err != nil {
						return dst, err
					}
				}
				return append(dst, ']'), nil
			}
		case reflect.Struct:
			if elemType != typeTime && elemPlan.structPlan != nil {
				sp := elemPlan.structPlan
				return func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
					if depth > maxJSONDepth {
						return dst, errors.New("json: exceeded max depth")
					}
					sh := (*fastSliceHeader)(ptr)
					if sh.data == nil {
						return append(dst, "null"...), nil
					}
					if sh.len == 0 {
						return append(dst, '[', ']'), nil
					}
					dst = append(dst, '[')
					var err error
					for i := 0; i < sh.len; i++ {
						if i > 0 {
							dst = append(dst, ',')
						}
						// Slice elements are always addressable in Go!
						dst, err = sp.encode(dst, unsafe.Add(sh.data, uintptr(i)*elemSize), true, depth+1)
						if err != nil {
							return dst, err
						}
					}
					return append(dst, ']'), nil
				}
			}
		}
	}

	return func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
		if depth > maxJSONDepth {
			return dst, errors.New("json: exceeded max depth")
		}
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			// Slice elements are always addressable in Go.
			dst, err = elemPlan.encodePtr(dst, unsafe.Add(sh.data, uintptr(i)*elemSize), true, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	}
}

var (
	typeMapStrStr     = reflect.TypeFor[map[string]string]()
	typeMapStrInt     = reflect.TypeFor[map[string]int]()
	typeMapStrInt64   = reflect.TypeFor[map[string]int64]()
	typeMapStrBool    = reflect.TypeFor[map[string]bool]()
	typeMapStrFloat64 = reflect.TypeFor[map[string]float64]()
)

func appendMapStrStr(dst []byte, m map[string]string) []byte {
	if m == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '{')
	first := true
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		dst = append(dst, '"', ':', '"')
		dst = appendEscapedJSONBody(dst, v)
		dst = append(dst, '"')
	}
	return append(dst, '}')
}

func appendMapStrAny(dst []byte, m map[string]any, depth int) ([]byte, error) {
	if m == nil {
		return append(dst, "null"...), nil
	}
	if depth > maxJSONDepth {
		return dst, errors.New("json: exceeded max depth")
	}
	dst = append(dst, '{')
	first := true
	var err error
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		dst = append(dst, '"', ':')
		dst, err = appendJSONDepth(dst, v, depth+1)
		if err != nil {
			return dst, err
		}
	}
	return append(dst, '}'), nil
}

func appendMapStrInt(dst []byte, m map[string]int) []byte {
	if m == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '{')
	first := true
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		dst = append(dst, '"', ':')
		dst = strconv.AppendInt(dst, int64(v), 10)
	}
	return append(dst, '}')
}

func appendMapStrInt64(dst []byte, m map[string]int64) []byte {
	if m == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '{')
	first := true
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		dst = append(dst, '"', ':')
		dst = strconv.AppendInt(dst, v, 10)
	}
	return append(dst, '}')
}

func appendMapStrBool(dst []byte, m map[string]bool) []byte {
	if m == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '{')
	first := true
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		if v {
			dst = append(dst, `":true`...)
		} else {
			dst = append(dst, `":false`...)
		}
	}
	return append(dst, '}')
}

func appendMapStrFloat64(dst []byte, m map[string]float64) ([]byte, error) {
	if m == nil {
		return append(dst, "null"...), nil
	}
	dst = append(dst, '{')
	first := true
	var err error
	for k, v := range m {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = appendEscapedJSONBody(dst, k)
		dst = append(dst, '"', ':')
		dst, err = appendJSONFloat(dst, v, 64)
		if err != nil {
			return dst, err
		}
	}
	return append(dst, '}'), nil
}

func buildMapPtrEncoder(t reflect.Type, _ map[reflect.Type]*jsonTypePlan) func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
	switch t {
	case typeMapStrStr:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendMapStrStr(dst, *(*map[string]string)(ptr)), nil
		}
	case typeMapStrAny:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
			return appendMapStrAny(dst, *(*map[string]any)(ptr), depth)
		}
	case typeMapStrInt:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendMapStrInt(dst, *(*map[string]int)(ptr)), nil
		}
	case typeMapStrInt64:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendMapStrInt64(dst, *(*map[string]int64)(ptr)), nil
		}
	case typeMapStrBool:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendMapStrBool(dst, *(*map[string]bool)(ptr)), nil
		}
	case typeMapStrFloat64:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
			return appendMapStrFloat64(dst, *(*map[string]float64)(ptr))
		}
	default:
		return func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
			if depth > maxJSONDepth {
				return dst, errors.New("json: exceeded max depth")
			}
			rv := reflect.NewAt(t, ptr).Elem()
			if rv.IsNil() {
				return append(dst, "null"...), nil
			}
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(rv.Interface()); err != nil {
				return dst, err
			}
			b := buf.Bytes()
			if len(b) > 0 && b[len(b)-1] == '\n' {
				b = b[:len(b)-1]
			}
			return append(dst, b...), nil
		}
	}
}

func buildMapAnyEncoder(t reflect.Type, ptrFn func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error)) func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error) {
	switch t {
	case typeMapStrStr:
		return func(dst []byte, v any, word unsafe.Pointer, _ int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrStr(dst, v.(map[string]string)), nil
		}
	case typeMapStrAny:
		return func(dst []byte, v any, word unsafe.Pointer, depth int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrAny(dst, v.(map[string]any), depth)
		}
	case typeMapStrInt:
		return func(dst []byte, v any, word unsafe.Pointer, _ int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrInt(dst, v.(map[string]int)), nil
		}
	case typeMapStrInt64:
		return func(dst []byte, v any, word unsafe.Pointer, _ int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrInt64(dst, v.(map[string]int64)), nil
		}
	case typeMapStrBool:
		return func(dst []byte, v any, word unsafe.Pointer, _ int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrBool(dst, v.(map[string]bool)), nil
		}
	case typeMapStrFloat64:
		return func(dst []byte, v any, word unsafe.Pointer, _ int) ([]byte, error) {
			if word == nil {
				return append(dst, "null"...), nil
			}
			return appendMapStrFloat64(dst, v.(map[string]float64))
		}
	default:
		return func(dst []byte, _ any, word unsafe.Pointer, depth int) ([]byte, error) {
			w := word
			return ptrFn(dst, unsafe.Pointer(&w), false, depth)
		}
	}
}

// Struct BFS field discovery following Go's encoding/json dominance rules.
type rawStructField struct {
	name      string
	tagged    bool
	omitEmpty bool
	asString  bool
	typ       reflect.Type
	offset    uintptr
	ptrChain  []uintptr
	index     []int
}

func parseJSONTag(tag string) (name string, omitEmpty, asString, skip bool) {
	if tag == "-" {
		return "", false, false, true
	}
	idx := strings.IndexByte(tag, ',')
	if idx == -1 {
		return tag, false, false, false
	}
	name = tag[:idx]
	rest := tag[idx+1:]
	for len(rest) > 0 {
		var opt string
		if c := strings.IndexByte(rest, ','); c >= 0 {
			opt = rest[:c]
			rest = rest[c+1:]
		} else {
			opt = rest
			rest = ""
		}
		switch opt {
		case "omitempty":
			omitEmpty = true
		case "string":
			asString = true
		}
	}
	return name, omitEmpty, asString, false
}

func isValidJSONTagName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || c >= 0x80:
		default:
			return false
		}
	}
	return true
}

func discoverJSONStructFields(root reflect.Type) []rawStructField {
	type queueItem struct {
		typ      reflect.Type
		offset   uintptr
		ptrChain []uintptr
		index    []int
	}

	current := []queueItem{}
	next := []queueItem{{typ: root}}
	var count map[reflect.Type]int
	nextCount := map[reflect.Type]int{}
	visited := map[reflect.Type]bool{}

	var fields []rawStructField

	for len(next) > 0 {
		current, next = next, current[:0]
		count, nextCount = nextCount, map[reflect.Type]int{}

		for _, item := range current {
			if visited[item.typ] {
				continue
			}
			visited[item.typ] = true

			for i := 0; i < item.typ.NumField(); i++ {
				sf := item.typ.Field(i)
				if sf.Anonymous {
					t := sf.Type
					if t.Kind() == reflect.Ptr {
						t = t.Elem()
					}
					if !sf.IsExported() && t.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}

				tag := sf.Tag.Get("json")
				name, omitEmpty, asString, skip := parseJSONTag(tag)
				if skip {
					continue
				}
				if !isValidJSONTagName(name) {
					name = ""
				}

				idx := make([]int, len(item.index)+1)
				copy(idx, item.index)
				idx[len(item.index)] = i

				ft := sf.Type
				isPtrEmbed := false
				if ft.Name() == "" && ft.Kind() == reflect.Ptr {
					ft = ft.Elem()
					isPtrEmbed = true
				}

				if name != "" || !sf.Anonymous || ft.Kind() != reflect.Struct {
					tagged := name != ""
					if name == "" {
						name = sf.Name
					}
					fields = append(fields, rawStructField{
						name:      name,
						tagged:    tagged,
						omitEmpty: omitEmpty,
						asString:  asString,
						typ:       sf.Type,
						offset:    item.offset + sf.Offset,
						ptrChain:  item.ptrChain,
						index:     idx,
					})
					if count[item.typ] > 1 {
						fields = append(fields, fields[len(fields)-1])
					}
					continue
				}

				// Anonymous untagged embedded struct: queue for next BFS depth.
				nextCount[ft]++
				if nextCount[ft] == 1 {
					var nextChain []uintptr
					var nextOffset uintptr
					if isPtrEmbed || (sf.Type.Kind() == reflect.Ptr) {
						nextChain = make([]uintptr, len(item.ptrChain)+1)
						copy(nextChain, item.ptrChain)
						nextChain[len(item.ptrChain)] = item.offset + sf.Offset
						nextOffset = 0
					} else {
						nextChain = item.ptrChain
						nextOffset = item.offset + sf.Offset
					}
					next = append(next, queueItem{
						typ:      ft,
						offset:   nextOffset,
						ptrChain: nextChain,
						index:    idx,
					})
				}
			}
		}
	}

	// Group by JSON name and apply Go's depth + tag dominance resolution.
	sort.Slice(fields, func(i, j int) bool {
		if fields[i].name != fields[j].name {
			return fields[i].name < fields[j].name
		}
		if len(fields[i].index) != len(fields[j].index) {
			return len(fields[i].index) < len(fields[j].index)
		}
		if fields[i].tagged != fields[j].tagged {
			return fields[i].tagged
		}
		for k, x := range fields[i].index {
			if x != fields[j].index[k] {
				return x < fields[j].index[k]
			}
		}
		return false
	})

	var out []rawStructField
	for adv, i := 0, 0; i < len(fields); i += adv {
		fi := fields[i]
		name := fi.name
		for adv = 1; i+adv < len(fields); adv++ {
			if fields[i+adv].name != name {
				break
			}
		}
		if adv == 1 {
			out = append(out, fi)
			continue
		}
		if dominant, ok := dominantJSONField(fields[i : i+adv]); ok {
			out = append(out, dominant)
		}
	}

	// Restore declaration order by index path.
	sort.Slice(out, func(i, j int) bool {
		for k, x := range out[i].index {
			if k >= len(out[j].index) {
				return false
			}
			if x != out[j].index[k] {
				return x < out[j].index[k]
			}
		}
		return len(out[i].index) < len(out[j].index)
	})
	return out
}

func dominantJSONField(fields []rawStructField) (rawStructField, bool) {
	length := len(fields[0].index)
	tagged := -1
	for i, f := range fields {
		if len(f.index) > length {
			fields = fields[:i]
			break
		}
		if f.tagged {
			if tagged >= 0 {
				return rawStructField{}, false
			}
			tagged = i
		}
	}
	if tagged >= 0 {
		return fields[tagged], true
	}
	if len(fields) > 1 {
		return rawStructField{}, false
	}
	return fields[0], true
}

func isStringTagSupportedScalar(k reflect.Kind) (jsonOpKind, bool) {
	switch k {
	case reflect.Bool:
		return jopBool, true
	case reflect.String:
		return jopString, true
	case reflect.Int:
		return jopInt, true
	case reflect.Int8:
		return jopInt8, true
	case reflect.Int16:
		return jopInt16, true
	case reflect.Int32:
		return jopInt32, true
	case reflect.Int64:
		return jopInt64, true
	case reflect.Uint:
		return jopUint, true
	case reflect.Uint8:
		return jopUint8, true
	case reflect.Uint16:
		return jopUint16, true
	case reflect.Uint32:
		return jopUint32, true
	case reflect.Uint64:
		return jopUint64, true
	case reflect.Uintptr:
		return jopUintptr, true
	case reflect.Float32:
		return jopFloat32, true
	case reflect.Float64:
		return jopFloat64, true
	default:
		return 0, false
	}
}

func populateStructJSONPlan(sp *jsonStructPlan, t reflect.Type, seen map[reflect.Type]*jsonTypePlan) {
	rawFields := discoverJSONStructFields(t)
	if len(rawFields) == 0 {
		return
	}

	hasAddrOnly := false
	for _, rf := range rawFields {
		if rf.typ.Kind() != reflect.Ptr {
			pt := reflect.PointerTo(rf.typ)
			if (!rf.typ.Implements(typeJSONMarshaler) && pt.Implements(typeJSONMarshaler)) ||
				(!rf.typ.Implements(typeTextMarshaler) && pt.Implements(typeTextMarshaler)) ||
				(!rf.typ.Implements(typeFastAppender) && pt.Implements(typeFastAppender)) {
				hasAddrOnly = true
				break
			}
		}
	}

	sp.ops = buildStructFieldOps(rawFields, false, seen)
	if hasAddrOnly {
		sp.hasAddrVariant = true
		sp.opsAddr = buildStructFieldOps(rawFields, true, seen)
	}
	if len(sp.ops) > 0 && !sp.ops[0].omitEmpty && !sp.ops[0].hasChain {
		sp.guaranteedFirst = true
	}
}

func buildStructFieldOps(rawFields []rawStructField, allowPtrReceiver bool, seen map[reflect.Type]*jsonTypePlan) []jsonFieldOp {
	ops := make([]jsonFieldOp, len(rawFields))
	for i, rf := range rawFields {
		op := compileFieldOp(rf, allowPtrReceiver, seen)
		escapedKey := string(appendQuotedJSONString(nil, rf.name))

		switch op.kind {
		case jopString, jopTime:
			// Pre-bake the opening quote of the value directly into the key prefix!
			op.keyOpen = "{" + escapedKey + `:"`
			op.keyFirst = escapedKey + `:"`
			op.keyComma = "," + escapedKey + `:"`
		case jopBool:
			op.boolOpenTrue = "{" + escapedKey + ":true"
			op.boolOpenFalse = "{" + escapedKey + ":false"
			op.boolFirstTrue = escapedKey + ":true"
			op.boolFirstFalse = escapedKey + ":false"
			op.boolCommaTrue = "," + escapedKey + ":true"
			op.boolCommaFalse = "," + escapedKey + ":false"
			op.keyOpen = "{" + escapedKey + ":"
			op.keyFirst = escapedKey + ":"
			op.keyComma = "," + escapedKey + ":"
		default:
			op.keyOpen = "{" + escapedKey + ":"
			op.keyFirst = escapedKey + ":"
			op.keyComma = "," + escapedKey + ":"
		}
		ops[i] = op
	}
	return ops
}

func compileFieldOp(rf rawStructField, allowPtrReceiver bool, seen map[reflect.Type]*jsonTypePlan) jsonFieldOp {
	ft := rf.typ
	op := jsonFieldOp{
		omitEmpty: rf.omitEmpty,
		hasChain:  len(rf.ptrChain) > 0,
		offset:    rf.offset,
		ptrChain:  rf.ptrChain,
		fieldType: ft,
	}

	// Exact types first.
	if ft == typeTime {
		op.kind = jopTime
		// Note: structs (including time.Time) are never omitted by encoding/json omitempty.
		op.omitEmpty = false
		return op
	}
	if ft == typeRawMessage {
		op.kind = jopRawMessage
		return op
	}
	if ft == typeJSONNumber {
		if rf.asString {
			// json.Number has underlying kind String; ,string quotes the number literal.
			op.kind = jopCustom
			sub := compileJSONTypePlan(ft, seen)
			op.customFn = func(dst []byte, ptr unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
				var tmp [64]byte
				raw, err := sub.encodePtr(tmp[:0], ptr, addrable, depth)
				if err != nil {
					return dst, err
				}
				return appendQuotedJSONString(dst, string(raw)), nil
			}
			return op
		}
		op.kind = jopJSONNumber
		return op
	}

	valCustom := implementsCustomMarshaler(ft)
	ptrCustom := allowPtrReceiver && ft.Kind() != reflect.Ptr && implementsCustomMarshaler(reflect.PointerTo(ft))
	if valCustom || ptrCustom {
		sub := compileJSONTypePlan(ft, seen)
		op.kind = jopCustom
		if ft.Kind() == reflect.Struct {
			op.omitEmpty = false
		}
		op.customFn = func(dst []byte, ptr unsafe.Pointer, _ bool, depth int) ([]byte, error) {
			return sub.encodePtr(dst, ptr, allowPtrReceiver, depth)
		}
		return op
	}

	// Handle ,string tag option on supported scalar or *scalar types.
	if rf.asString {
		if inner, ok := isStringTagSupportedScalar(ft.Kind()); ok {
			op.kind = jopAsString
			op.asStrInner = inner
			return op
		}
		if ft.Kind() == reflect.Ptr && !implementsCustomMarshaler(ft.Elem()) {
			if inner, ok := isStringTagSupportedScalar(ft.Elem().Kind()); ok {
				op.kind = jopCustom
				op.customFn = func(dst []byte, ptr unsafe.Pointer, _ bool, _ int) ([]byte, error) {
					p := *(*unsafe.Pointer)(ptr)
					if p == nil {
						return append(dst, "null"...), nil
					}
					return appendAsStringScalar(dst, p, inner)
				}
				return op
			}
		}
	}

	switch ft.Kind() {
	case reflect.String:
		op.kind = jopString
	case reflect.Bool:
		op.kind = jopBool
	case reflect.Int:
		op.kind = jopInt
	case reflect.Int8:
		op.kind = jopInt8
	case reflect.Int16:
		op.kind = jopInt16
	case reflect.Int32:
		op.kind = jopInt32
	case reflect.Int64:
		op.kind = jopInt64
	case reflect.Uint:
		op.kind = jopUint
	case reflect.Uint8:
		op.kind = jopUint8
	case reflect.Uint16:
		op.kind = jopUint16
	case reflect.Uint32:
		op.kind = jopUint32
	case reflect.Uint64:
		op.kind = jopUint64
	case reflect.Uintptr:
		op.kind = jopUintptr
	case reflect.Float32:
		op.kind = jopFloat32
	case reflect.Float64:
		op.kind = jopFloat64

	case reflect.Struct:
		// Structs are never empty under Go's encoding/json omitempty rule.
		op.omitEmpty = false
		sub := compileJSONTypePlan(ft, seen)
		op.subStruct = sub.structPlan
		op.kind = jopStruct

	case reflect.Ptr:
		elem := ft.Elem()
		elemPlan := compileJSONTypePlan(elem, seen)
		op.subPlan = elemPlan
		if !implementsCustomMarshaler(elem) && !implementsCustomMarshaler(ft) {
			if elem == typeTime {
				op.kind = jopPtrTime
				return op
			}
			switch elem.Kind() {
			case reflect.String:
				if elem != typeJSONNumber {
					op.kind = jopPtrString
					return op
				}
			case reflect.Int:
				op.kind = jopPtrInt
				return op
			case reflect.Int64:
				op.kind = jopPtrInt64
				return op
			case reflect.Bool:
				op.kind = jopPtrBool
				return op
			case reflect.Float64:
				op.kind = jopPtrFloat64
				return op
			case reflect.Struct:
				if elemPlan.structPlan != nil && !implementsCustomMarshaler(reflect.PointerTo(elem)) {
					op.subStruct = elemPlan.structPlan
					op.kind = jopPtrStruct
					return op
				}
			}
		}
		op.kind = jopPtr

	case reflect.Slice:
		elem := ft.Elem()
		if elem.Kind() == reflect.Uint8 && !implementsCustomMarshaler(elem) && !implementsCustomMarshaler(reflect.PointerTo(elem)) {
			op.kind = jopBytes
			return op
		}
		elemPlan := compileJSONTypePlan(elem, seen)
		op.subPlan = elemPlan
		op.elemSize = elem.Size()
		if !implementsCustomMarshaler(elem) && !implementsCustomMarshaler(reflect.PointerTo(elem)) {
			switch elem.Kind() {
			case reflect.String:
				if elem != typeJSONNumber {
					op.kind = jopSliceStrings
					return op
				}
			case reflect.Int:
				op.kind = jopSliceInts
				return op
			case reflect.Int64:
				op.kind = jopSliceInt64s
				return op
			case reflect.Bool:
				op.kind = jopSliceBools
				return op
			case reflect.Float64:
				op.kind = jopSliceFloat64s
				return op
			case reflect.Struct:
				if elem != typeTime && elemPlan.structPlan != nil {
					op.subStruct = elemPlan.structPlan
					op.kind = jopSliceStructs
					return op
				}
			case reflect.Ptr:
				pe := elem.Elem()
				if pe.Kind() == reflect.Struct && pe != typeTime && !implementsCustomMarshaler(pe) && !implementsCustomMarshaler(elem) && elemPlan.elemPlan != nil && elemPlan.elemPlan.structPlan != nil {
					op.subStruct = elemPlan.elemPlan.structPlan
					op.kind = jopSlicePtrStructs
					return op
				}
			}
		}
		op.kind = jopSliceGeneric

	case reflect.Array:
		op.arrayLen = ft.Len()
		if op.arrayLen > 0 {
			op.omitEmpty = false
		}
		elemPlan := compileJSONTypePlan(ft.Elem(), seen)
		op.subPlan = elemPlan
		op.elemSize = ft.Elem().Size()
		op.kind = jopArray

	case reflect.Map:
		switch ft {
		case typeMapStrStr:
			op.kind = jopMapStrStr
		case typeMapStrAny:
			op.kind = jopMapStrAny
		case typeMapStrInt:
			op.kind = jopMapStrInt
		case typeMapStrInt64:
			op.kind = jopMapStrInt64
		case typeMapStrBool:
			op.kind = jopMapStrBool
		case typeMapStrFloat64:
			op.kind = jopMapStrFloat64
		default:
			sub := compileJSONTypePlan(ft, seen)
			op.kind = jopCustom
			op.customFn = sub.encodePtr
		}

	case reflect.Interface:
		if ft.NumMethod() == 0 {
			op.kind = jopEmptyIface
		} else {
			sub := compileJSONTypePlan(ft, seen)
			op.kind = jopCustom
			op.customFn = sub.encodePtr
		}

	default:
		sub := compileJSONTypePlan(ft, seen)
		op.kind = jopCustom
		op.customFn = sub.encodePtr
	}
	return op
}

func resolveChainPtr(base unsafe.Pointer, chain []uintptr, offset uintptr) unsafe.Pointer {
	p := base
	for _, po := range chain {
		p = *(*unsafe.Pointer)(unsafe.Add(p, po))
		if p == nil {
			return nil
		}
	}
	return unsafe.Add(p, offset)
}

func isFieldEmpty(op *jsonFieldOp, p unsafe.Pointer) bool {
	switch op.kind {
	case jopString, jopJSONNumber:
		return len(*(*string)(p)) == 0
	case jopBool:
		return !*(*bool)(p)
	case jopInt:
		return *(*int)(p) == 0
	case jopInt8:
		return *(*int8)(p) == 0
	case jopInt16:
		return *(*int16)(p) == 0
	case jopInt32:
		return *(*int32)(p) == 0
	case jopInt64:
		return *(*int64)(p) == 0
	case jopUint:
		return *(*uint)(p) == 0
	case jopUint8:
		return *(*uint8)(p) == 0
	case jopUint16:
		return *(*uint16)(p) == 0
	case jopUint32:
		return *(*uint32)(p) == 0
	case jopUint64:
		return *(*uint64)(p) == 0
	case jopUintptr:
		return *(*uintptr)(p) == 0
	case jopFloat32:
		return *(*float32)(p) == 0
	case jopFloat64:
		return *(*float64)(p) == 0
	case jopPtr, jopPtrString, jopPtrInt, jopPtrInt64, jopPtrBool, jopPtrFloat64, jopPtrTime, jopPtrStruct:
		return *(*unsafe.Pointer)(p) == nil
	case jopBytes, jopRawMessage, jopSliceStrings, jopSliceInts, jopSliceInt64s, jopSliceBools, jopSliceFloat64s, jopSliceStructs, jopSlicePtrStructs, jopSliceGeneric:
		return (*fastSliceHeader)(p).len == 0
	case jopArray:
		return op.arrayLen == 0
	case jopMapStrStr:
		return len(*(*map[string]string)(p)) == 0
	case jopMapStrAny:
		return len(*(*map[string]any)(p)) == 0
	case jopMapStrInt:
		return len(*(*map[string]int)(p)) == 0
	case jopMapStrInt64:
		return len(*(*map[string]int64)(p)) == 0
	case jopMapStrBool:
		return len(*(*map[string]bool)(p)) == 0
	case jopMapStrFloat64:
		return len(*(*map[string]float64)(p)) == 0
	case jopEmptyIface:
		return (*emptyIface)(p).typ == nil
	case jopAsString:
		return isScalarKindZero(op.asStrInner, p)
	case jopCustom:
		switch op.fieldType.Kind() {
		case reflect.Ptr:
			return *(*unsafe.Pointer)(p) == nil
		case reflect.Slice:
			return (*fastSliceHeader)(p).len == 0
		case reflect.String:
			return len(*(*string)(p)) == 0
		case reflect.Map:
			return reflect.NewAt(op.fieldType, p).Elem().Len() == 0
		case reflect.Interface:
			return reflect.NewAt(op.fieldType, p).Elem().IsNil()
		case reflect.Bool:
			return !*(*bool)(p)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64:
			return reflect.NewAt(op.fieldType, p).Elem().IsZero()
		}
		return false
	default:
		return false
	}
}

func isScalarKindZero(k jsonOpKind, p unsafe.Pointer) bool {
	switch k {
	case jopString:
		return len(*(*string)(p)) == 0
	case jopBool:
		return !*(*bool)(p)
	case jopInt:
		return *(*int)(p) == 0
	case jopInt8:
		return *(*int8)(p) == 0
	case jopInt16:
		return *(*int16)(p) == 0
	case jopInt32:
		return *(*int32)(p) == 0
	case jopInt64:
		return *(*int64)(p) == 0
	case jopUint:
		return *(*uint)(p) == 0
	case jopUint8:
		return *(*uint8)(p) == 0
	case jopUint16:
		return *(*uint16)(p) == 0
	case jopUint32:
		return *(*uint32)(p) == 0
	case jopUint64:
		return *(*uint64)(p) == 0
	case jopUintptr:
		return *(*uintptr)(p) == 0
	case jopFloat32:
		return *(*float32)(p) == 0
	case jopFloat64:
		return *(*float64)(p) == 0
	default:
		return false
	}
}

func appendAsStringScalar(dst []byte, p unsafe.Pointer, k jsonOpKind) ([]byte, error) {
	switch k {
	case jopString:
		// JSON ,string on a string double-encodes: "hi" -> "\"hi\""
		s := *(*string)(p)
		dst = append(dst, '"', '\\', '"')
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch c {
			case '"':
				dst = append(dst, '\\', '\\', '\\', '"')
			case '\\':
				dst = append(dst, '\\', '\\', '\\', '\\')
			case '\n':
				dst = append(dst, '\\', '\\', 'n')
			case '\r':
				dst = append(dst, '\\', '\\', 'r')
			case '\t':
				dst = append(dst, '\\', '\\', 't')
			default:
				if c < 0x20 {
					dst = append(dst, '\\', '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
				} else {
					dst = append(dst, c)
				}
			}
		}
		return append(dst, '\\', '"', '"'), nil
	case jopBool:
		if *(*bool)(p) {
			return append(dst, `"true"`...), nil
		}
		return append(dst, `"false"`...), nil
	case jopInt:
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(*(*int)(p)), 10)
		return append(dst, '"'), nil
	case jopInt8:
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(*(*int8)(p)), 10)
		return append(dst, '"'), nil
	case jopInt16:
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(*(*int16)(p)), 10)
		return append(dst, '"'), nil
	case jopInt32:
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(*(*int32)(p)), 10)
		return append(dst, '"'), nil
	case jopInt64:
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, *(*int64)(p), 10)
		return append(dst, '"'), nil
	case jopUint:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, uint64(*(*uint)(p)), 10)
		return append(dst, '"'), nil
	case jopUint8:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, uint64(*(*uint8)(p)), 10)
		return append(dst, '"'), nil
	case jopUint16:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, uint64(*(*uint16)(p)), 10)
		return append(dst, '"'), nil
	case jopUint32:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, uint64(*(*uint32)(p)), 10)
		return append(dst, '"'), nil
	case jopUint64:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, *(*uint64)(p), 10)
		return append(dst, '"'), nil
	case jopUintptr:
		dst = append(dst, '"')
		dst = strconv.AppendUint(dst, uint64(*(*uintptr)(p)), 10)
		return append(dst, '"'), nil
	case jopFloat32:
		dst = append(dst, '"')
		var err error
		dst, err = appendJSONFloat(dst, float64(*(*float32)(p)), 32)
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopFloat64:
		dst = append(dst, '"')
		var err error
		dst, err = appendJSONFloat(dst, *(*float64)(p), 64)
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	default:
		return dst, nil
	}
}

func (sp *jsonStructPlan) encode(dst []byte, base unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
	if depth > maxJSONDepth {
		return dst, errors.New("json: exceeded max depth")
	}
	ops := sp.ops
	if addrable && sp.hasAddrVariant {
		ops = sp.opsAddr
	}
	if len(ops) == 0 {
		return append(dst, '{', '}'), nil
	}

	var err error
	if sp.guaranteedFirst {
		// Fast path: field 0 is guaranteed emitted and carries the opening '{'!
		op0 := &ops[0]
		p0 := unsafe.Add(base, op0.offset)
		switch op0.kind {
		case jopBool:
			if *(*bool)(p0) {
				dst = append(dst, op0.boolOpenTrue...)
			} else {
				dst = append(dst, op0.boolOpenFalse...)
			}
		case jopInt64:
			dst = append(dst, op0.keyOpen...)
			dst = strconv.AppendInt(dst, *(*int64)(p0), 10)
		case jopInt:
			dst = append(dst, op0.keyOpen...)
			dst = strconv.AppendInt(dst, int64(*(*int)(p0)), 10)
		case jopString:
			dst = append(dst, op0.keyOpen...)
			dst = appendEscapedJSONBody(dst, *(*string)(p0))
			dst = append(dst, '"')
		default:
			dst = append(dst, op0.keyOpen...)
			dst, err = appendFieldVal(dst, op0, p0, addrable, depth)
			if err != nil {
				return dst, err
			}
		}

		// Every subsequent emitted field unconditionally uses keyComma.
		for i := 1; i < len(ops); i++ {
			op := &ops[i]
			var p unsafe.Pointer
			if !op.hasChain {
				p = unsafe.Add(base, op.offset)
			} else {
				p = resolveChainPtr(base, op.ptrChain, op.offset)
				if p == nil {
					continue
				}
			}
			if op.omitEmpty {
				if op.kind == jopCustom && op.fieldType.Kind() == reflect.Interface {
					if reflect.NewAt(op.fieldType, p).Elem().IsNil() {
						continue
					}
				} else if isFieldEmpty(op, p) {
					continue
				}
			}
			switch op.kind {
			case jopBool:
				if *(*bool)(p) {
					dst = append(dst, op.boolCommaTrue...)
				} else {
					dst = append(dst, op.boolCommaFalse...)
				}
			case jopString:
				dst = append(dst, op.keyComma...)
				dst = appendEscapedJSONBody(dst, *(*string)(p))
				dst = append(dst, '"')
			case jopInt:
				dst = append(dst, op.keyComma...)
				dst = strconv.AppendInt(dst, int64(*(*int)(p)), 10)
			case jopInt64:
				dst = append(dst, op.keyComma...)
				dst = strconv.AppendInt(dst, *(*int64)(p), 10)
			case jopTime:
				dst = append(dst, op.keyComma...)
				dst, err = appendJSONTime(dst, *(*time.Time)(p))
				if err != nil {
					return dst, err
				}
				dst = append(dst, '"')
			default:
				dst = append(dst, op.keyComma...)
				dst, err = appendFieldVal(dst, op, p, addrable, depth)
				if err != nil {
					return dst, err
				}
			}
		}
		return append(dst, '}'), nil
	}

	// General path when field 0 can be omitted or behind an embedded pointer.
	dst = append(dst, '{')
	wrote := false
	for i := 0; i < len(ops); i++ {
		op := &ops[i]
		var p unsafe.Pointer
		if !op.hasChain {
			p = unsafe.Add(base, op.offset)
		} else {
			p = resolveChainPtr(base, op.ptrChain, op.offset)
			if p == nil {
				continue
			}
		}
		if op.omitEmpty {
			if op.kind == jopCustom && op.fieldType.Kind() == reflect.Interface {
				if reflect.NewAt(op.fieldType, p).Elem().IsNil() {
					continue
				}
			} else if isFieldEmpty(op, p) {
				continue
			}
		}
		if op.kind == jopBool {
			if wrote {
				if *(*bool)(p) {
					dst = append(dst, op.boolCommaTrue...)
				} else {
					dst = append(dst, op.boolCommaFalse...)
				}
			} else {
				wrote = true
				if *(*bool)(p) {
					dst = append(dst, op.boolFirstTrue...)
				} else {
					dst = append(dst, op.boolFirstFalse...)
				}
			}
			continue
		}
		if wrote {
			dst = append(dst, op.keyComma...)
		} else {
			wrote = true
			dst = append(dst, op.keyFirst...)
		}
		dst, err = appendFieldVal(dst, op, p, addrable, depth)
		if err != nil {
			return dst, err
		}
	}
	return append(dst, '}'), nil
}

func appendFieldVal(dst []byte, op *jsonFieldOp, p unsafe.Pointer, addrable bool, depth int) ([]byte, error) {
	switch op.kind {
	case jopString:
		// Opening quote was already pre-baked into keyOpen/keyFirst/keyComma.
		dst = appendEscapedJSONBody(dst, *(*string)(p))
		return append(dst, '"'), nil
	case jopInt:
		return strconv.AppendInt(dst, int64(*(*int)(p)), 10), nil
	case jopInt8:
		return strconv.AppendInt(dst, int64(*(*int8)(p)), 10), nil
	case jopInt16:
		return strconv.AppendInt(dst, int64(*(*int16)(p)), 10), nil
	case jopInt32:
		return strconv.AppendInt(dst, int64(*(*int32)(p)), 10), nil
	case jopInt64:
		return strconv.AppendInt(dst, *(*int64)(p), 10), nil
	case jopUint:
		return strconv.AppendUint(dst, uint64(*(*uint)(p)), 10), nil
	case jopUint8:
		return strconv.AppendUint(dst, uint64(*(*uint8)(p)), 10), nil
	case jopUint16:
		return strconv.AppendUint(dst, uint64(*(*uint16)(p)), 10), nil
	case jopUint32:
		return strconv.AppendUint(dst, uint64(*(*uint32)(p)), 10), nil
	case jopUint64:
		return strconv.AppendUint(dst, *(*uint64)(p), 10), nil
	case jopUintptr:
		return strconv.AppendUint(dst, uint64(*(*uintptr)(p)), 10), nil
	case jopFloat32:
		return appendJSONFloat(dst, float64(*(*float32)(p)), 32)
	case jopFloat64:
		return appendJSONFloat(dst, *(*float64)(p), 64)
	case jopTime:
		// Opening quote was pre-baked into the key prefix.
		var err error
		dst, err = appendJSONTime(dst, *(*time.Time)(p))
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopBytes:
		b := *(*[]byte)(p)
		if b == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '"')
		dst = base64.StdEncoding.AppendEncode(dst, b)
		return append(dst, '"'), nil
	case jopRawMessage:
		raw := *(*json.RawMessage)(p)
		if raw == nil {
			return append(dst, "null"...), nil
		}
		return appendCompactedJSON(dst, raw, typeRawMessage, nil)
	case jopJSONNumber:
		num := string(*(*json.Number)(p))
		if num == "" {
			return append(dst, '0'), nil
		}
		if !isValidJSONNumber(num) {
			return dst, fmt.Errorf("json: invalid number literal %q", num)
		}
		return append(dst, num...), nil
	case jopStruct:
		return op.subStruct.encode(dst, p, addrable, depth+1)

	case jopPtrString:
		sp := (*string)(*(*unsafe.Pointer)(p))
		if sp == nil {
			return append(dst, "null"...), nil
		}
		return appendQuotedJSONString(dst, *sp), nil
	case jopPtrInt:
		ip := (*int)(*(*unsafe.Pointer)(p))
		if ip == nil {
			return append(dst, "null"...), nil
		}
		return strconv.AppendInt(dst, int64(*ip), 10), nil
	case jopPtrInt64:
		ip := (*int64)(*(*unsafe.Pointer)(p))
		if ip == nil {
			return append(dst, "null"...), nil
		}
		return strconv.AppendInt(dst, *ip, 10), nil
	case jopPtrBool:
		bp := (*bool)(*(*unsafe.Pointer)(p))
		if bp == nil {
			return append(dst, "null"...), nil
		}
		if *bp {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case jopPtrFloat64:
		fp := (*float64)(*(*unsafe.Pointer)(p))
		if fp == nil {
			return append(dst, "null"...), nil
		}
		return appendJSONFloat(dst, *fp, 64)
	case jopPtrTime:
		tp := (*time.Time)(*(*unsafe.Pointer)(p))
		if tp == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '"')
		var err error
		dst, err = appendJSONTime(dst, *tp)
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopPtrStruct:
		sub := *(*unsafe.Pointer)(p)
		if sub == nil {
			return append(dst, "null"...), nil
		}
		return op.subStruct.encode(dst, sub, true, depth+1)
	case jopPtr:
		sub := *(*unsafe.Pointer)(p)
		if sub == nil {
			return append(dst, "null"...), nil
		}
		return op.subPlan.encodePtr(dst, sub, true, depth+1)

	case jopSliceStrings:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*string)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendQuotedJSONString(dst, s[i])
		}
		return append(dst, ']'), nil
	case jopSliceInts:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, int64(s[i]), 10)
		}
		return append(dst, ']'), nil
	case jopSliceInt64s:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int64)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, s[i], 10)
		}
		return append(dst, ']'), nil
	case jopSliceBools:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*bool)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			if s[i] {
				dst = append(dst, "true"...)
			} else {
				dst = append(dst, "false"...)
			}
		}
		return append(dst, ']'), nil
	case jopSliceFloat64s:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*float64)(sh.data), sh.len)
		dst = append(dst, '[')
		var err error
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendJSONFloat(dst, s[i], 64)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceStructs:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = op.subStruct.encode(dst, unsafe.Add(sh.data, uintptr(i)*es), true, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSlicePtrStructs:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			ep := *(*unsafe.Pointer)(unsafe.Add(sh.data, uintptr(i)*ptrSize))
			if ep == nil {
				dst = append(dst, "null"...)
				continue
			}
			dst, err = op.subStruct.encode(dst, ep, true, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceGeneric:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = op.subPlan.encodePtr(dst, unsafe.Add(sh.data, uintptr(i)*es), true, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil

	case jopArray:
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < op.arrayLen; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = op.subPlan.encodePtr(dst, unsafe.Add(p, uintptr(i)*es), addrable, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil

	case jopMapStrStr:
		return appendMapStrStr(dst, *(*map[string]string)(p)), nil
	case jopMapStrAny:
		return appendMapStrAny(dst, *(*map[string]any)(p), depth+1)
	case jopMapStrInt:
		return appendMapStrInt(dst, *(*map[string]int)(p)), nil
	case jopMapStrInt64:
		return appendMapStrInt64(dst, *(*map[string]int64)(p)), nil
	case jopMapStrBool:
		return appendMapStrBool(dst, *(*map[string]bool)(p)), nil
	case jopMapStrFloat64:
		return appendMapStrFloat64(dst, *(*map[string]float64)(p))
	case jopEmptyIface:
		return appendJSONDepth(dst, *(*any)(p), depth+1)
	case jopAsString:
		return appendAsStringScalar(dst, p, op.asStrInner)
	case jopCustom:
		return op.customFn(dst, p, addrable, depth+1)
	default:
		return dst, nil
	}
}

func classifySlicePureOp(elem reflect.Type, elemPlan *jsonTypePlan) jsonOpKind {
	if !implementsCustomMarshaler(elem) && !implementsCustomMarshaler(reflect.PointerTo(elem)) {
		switch elem.Kind() {
		case reflect.String:
			if elem != typeJSONNumber {
				return jopSliceStrings
			}
		case reflect.Int:
			return jopSliceInts
		case reflect.Int64:
			return jopSliceInt64s
		case reflect.Bool:
			return jopSliceBools
		case reflect.Float64:
			return jopSliceFloat64s
		case reflect.Struct:
			if elem != typeTime && elemPlan.structPlan != nil {
				return jopSliceStructs
			}
		}
	}
	return jopSliceGeneric
}

func finalizePurePlans(seen map[reflect.Type]*jsonTypePlan) {
	// Greatest fixed-point propagation over the type graph: pure self-referential
	// cycles stay pureReady=true, while any mutually recursive cycle reaching an
	// impure field (any, map[string]any, custom Marshaler) monotonically flips
	// every dependent plan to pureReady=false regardless of map iteration order.
	structPure := make(map[*jsonStructPlan]bool, len(seen))
	for _, p := range seen {
		if !p.pureReady {
			p.pureReady = p.pureOp != 0
		}
		if sp := p.structPlan; sp != nil {
			pure := !sp.hasAddrVariant
			if pure {
				for i := range sp.ops {
					switch sp.ops[i].kind {
					case jopCustom, jopEmptyIface, jopMapStrAny:
						pure = false
					}
					if !pure {
						break
					}
				}
			}
			structPure[sp] = pure
		}
	}

	isStructPure := func(sp *jsonStructPlan) bool {
		if sp == nil {
			return false
		}
		if v, exists := structPure[sp]; exists {
			return v
		}
		// Already finalized in an earlier registration: verify all ops are pure.
		if sp.hasAddrVariant {
			return false
		}
		for i := range sp.ops {
			op := &sp.ops[i]
			switch op.kind {
			case jopCustom, jopEmptyIface, jopMapStrAny:
				return false
			case jopPtr, jopSliceGeneric, jopArray:
				if op.subPlan == nil || !op.subPlan.pureReady {
					return false
				}
			}
		}
		return true
	}

	changed := true
	for changed {
		changed = false
		for sp, ok := range structPure {
			if !ok {
				continue
			}
			for i := range sp.ops {
				op := &sp.ops[i]
				switch op.kind {
				case jopStruct, jopPtrStruct, jopSliceStructs, jopSlicePtrStructs:
					if !isStructPure(op.subStruct) {
						structPure[sp] = false
						changed = true
					}
				case jopPtr, jopSliceGeneric, jopArray:
					if op.subPlan == nil || !op.subPlan.pureReady {
						structPure[sp] = false
						changed = true
					}
				}
				if !structPure[sp] {
					break
				}
			}
		}
		for _, p := range seen {
			if !p.pureReady {
				continue
			}
			ok := p.pureOp != 0
			switch p.pureOp {
			case jopStruct:
				ok = isStructPure(p.structPlan)
			case jopPtr, jopSliceGeneric, jopArray:
				ok = p.elemPlan != nil && p.elemPlan.pureReady
			case jopSliceStructs:
				ok = p.elemPlan != nil && isStructPure(p.elemPlan.structPlan)
			}
			if !ok {
				p.pureReady = false
				changed = true
			}
		}
	}
}

// encodePurePlan serializes ptr using zero indirect closures, zero reflect calls,
// and zero interface boxing so Go's escape analyzer proves ptr does not escape.
func encodePurePlan(dst []byte, plan *jsonTypePlan, ptr unsafe.Pointer, depth int) ([]byte, error) {
	if depth > maxJSONDepth {
		return dst, errors.New("json: exceeded max depth (possible cycle)")
	}
	switch plan.pureOp {
	case jopStruct:
		return plan.structPlan.encodePure(dst, ptr, depth)
	case jopPtr:
		sub := *(*unsafe.Pointer)(ptr)
		if sub == nil {
			return append(dst, "null"...), nil
		}
		return encodePurePlan(dst, plan.elemPlan, sub, depth+1)
	case jopSliceStructs:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		sp := plan.elemPlan.structPlan
		es := plan.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = sp.encodePure(dst, unsafe.Add(sh.data, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceStrings:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*string)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendQuotedJSONString(dst, s[i])
		}
		return append(dst, ']'), nil
	case jopSliceInts:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, int64(s[i]), 10)
		}
		return append(dst, ']'), nil
	case jopSliceInt64s:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int64)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, s[i], 10)
		}
		return append(dst, ']'), nil
	case jopSliceBools:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*bool)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			if s[i] {
				dst = append(dst, "true"...)
			} else {
				dst = append(dst, "false"...)
			}
		}
		return append(dst, ']'), nil
	case jopSliceFloat64s:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*float64)(sh.data), sh.len)
		dst = append(dst, '[')
		var err error
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendJSONFloat(dst, s[i], 64)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceGeneric:
		sh := (*fastSliceHeader)(ptr)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		es := plan.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = encodePurePlan(dst, plan.elemPlan, unsafe.Add(sh.data, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopArray:
		dst = append(dst, '[')
		es := plan.elemSize
		var err error
		for i := 0; i < plan.arrayLen; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = encodePurePlan(dst, plan.elemPlan, unsafe.Add(ptr, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopString:
		return appendQuotedJSONString(dst, *(*string)(ptr)), nil
	case jopBool:
		if *(*bool)(ptr) {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case jopInt:
		return strconv.AppendInt(dst, int64(*(*int)(ptr)), 10), nil
	case jopInt8:
		return strconv.AppendInt(dst, int64(*(*int8)(ptr)), 10), nil
	case jopInt16:
		return strconv.AppendInt(dst, int64(*(*int16)(ptr)), 10), nil
	case jopInt32:
		return strconv.AppendInt(dst, int64(*(*int32)(ptr)), 10), nil
	case jopInt64:
		return strconv.AppendInt(dst, *(*int64)(ptr), 10), nil
	case jopUint:
		return strconv.AppendUint(dst, uint64(*(*uint)(ptr)), 10), nil
	case jopUint8:
		return strconv.AppendUint(dst, uint64(*(*uint8)(ptr)), 10), nil
	case jopUint16:
		return strconv.AppendUint(dst, uint64(*(*uint16)(ptr)), 10), nil
	case jopUint32:
		return strconv.AppendUint(dst, uint64(*(*uint32)(ptr)), 10), nil
	case jopUint64:
		return strconv.AppendUint(dst, *(*uint64)(ptr), 10), nil
	case jopUintptr:
		return strconv.AppendUint(dst, uint64(*(*uintptr)(ptr)), 10), nil
	case jopFloat32:
		return appendJSONFloat(dst, float64(*(*float32)(ptr)), 32)
	case jopFloat64:
		return appendJSONFloat(dst, *(*float64)(ptr), 64)
	case jopTime:
		dst = append(dst, '"')
		var err error
		dst, err = appendJSONTime(dst, *(*time.Time)(ptr))
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopBytes:
		b := *(*[]byte)(ptr)
		if b == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '"')
		dst = base64.StdEncoding.AppendEncode(dst, b)
		return append(dst, '"'), nil
	case jopRawMessage:
		raw := *(*json.RawMessage)(ptr)
		if raw == nil {
			return append(dst, "null"...), nil
		}
		return appendCompactedJSON(dst, raw, typeRawMessage, nil)
	case jopJSONNumber:
		num := string(*(*json.Number)(ptr))
		if num == "" {
			return append(dst, '0'), nil
		}
		if !isValidJSONNumber(num) {
			return dst, fmt.Errorf("json: invalid number literal %q", num)
		}
		return append(dst, num...), nil
	case jopMapStrStr:
		return appendMapStrStr(dst, *(*map[string]string)(ptr)), nil
	case jopMapStrInt:
		return appendMapStrInt(dst, *(*map[string]int)(ptr)), nil
	case jopMapStrInt64:
		return appendMapStrInt64(dst, *(*map[string]int64)(ptr)), nil
	case jopMapStrBool:
		return appendMapStrBool(dst, *(*map[string]bool)(ptr)), nil
	case jopMapStrFloat64:
		return appendMapStrFloat64(dst, *(*map[string]float64)(ptr))
	default:
		return dst, nil
	}
}

func isPureFieldEmpty(op *jsonFieldOp, p unsafe.Pointer) bool {
	switch op.kind {
	case jopString, jopJSONNumber:
		return len(*(*string)(p)) == 0
	case jopBool:
		return !*(*bool)(p)
	case jopInt:
		return *(*int)(p) == 0
	case jopInt8:
		return *(*int8)(p) == 0
	case jopInt16:
		return *(*int16)(p) == 0
	case jopInt32:
		return *(*int32)(p) == 0
	case jopInt64:
		return *(*int64)(p) == 0
	case jopUint:
		return *(*uint)(p) == 0
	case jopUint8:
		return *(*uint8)(p) == 0
	case jopUint16:
		return *(*uint16)(p) == 0
	case jopUint32:
		return *(*uint32)(p) == 0
	case jopUint64:
		return *(*uint64)(p) == 0
	case jopUintptr:
		return *(*uintptr)(p) == 0
	case jopFloat32:
		return *(*float32)(p) == 0
	case jopFloat64:
		return *(*float64)(p) == 0
	case jopPtr, jopPtrString, jopPtrInt, jopPtrInt64, jopPtrBool, jopPtrFloat64, jopPtrTime, jopPtrStruct:
		return *(*unsafe.Pointer)(p) == nil
	case jopBytes, jopRawMessage, jopSliceStrings, jopSliceInts, jopSliceInt64s, jopSliceBools, jopSliceFloat64s, jopSliceStructs, jopSlicePtrStructs, jopSliceGeneric:
		return (*fastSliceHeader)(p).len == 0
	case jopArray:
		return op.arrayLen == 0
	case jopMapStrStr:
		return len(*(*map[string]string)(p)) == 0
	case jopMapStrInt:
		return len(*(*map[string]int)(p)) == 0
	case jopMapStrInt64:
		return len(*(*map[string]int64)(p)) == 0
	case jopMapStrBool:
		return len(*(*map[string]bool)(p)) == 0
	case jopMapStrFloat64:
		return len(*(*map[string]float64)(p)) == 0
	case jopAsString:
		return isScalarKindZero(op.asStrInner, p)
	default:
		return false
	}
}

func (sp *jsonStructPlan) encodePure(dst []byte, base unsafe.Pointer, depth int) ([]byte, error) {
	if depth > maxJSONDepth {
		return dst, errors.New("json: exceeded max depth")
	}
	ops := sp.ops
	if len(ops) == 0 {
		return append(dst, '{', '}'), nil
	}

	var err error
	if sp.guaranteedFirst {
		op0 := &ops[0]
		p0 := unsafe.Add(base, op0.offset)
		switch op0.kind {
		case jopBool:
			if *(*bool)(p0) {
				dst = append(dst, op0.boolOpenTrue...)
			} else {
				dst = append(dst, op0.boolOpenFalse...)
			}
		case jopInt64:
			dst = append(dst, op0.keyOpen...)
			dst = strconv.AppendInt(dst, *(*int64)(p0), 10)
		case jopInt:
			dst = append(dst, op0.keyOpen...)
			dst = strconv.AppendInt(dst, int64(*(*int)(p0)), 10)
		case jopString:
			dst = append(dst, op0.keyOpen...)
			dst = appendEscapedJSONBody(dst, *(*string)(p0))
			dst = append(dst, '"')
		default:
			dst = append(dst, op0.keyOpen...)
			dst, err = appendPureFieldVal(dst, op0, p0, depth)
			if err != nil {
				return dst, err
			}
		}

		for i := 1; i < len(ops); i++ {
			op := &ops[i]
			var p unsafe.Pointer
			if !op.hasChain {
				p = unsafe.Add(base, op.offset)
			} else {
				p = resolveChainPtr(base, op.ptrChain, op.offset)
				if p == nil {
					continue
				}
			}
			if op.omitEmpty && isPureFieldEmpty(op, p) {
				continue
			}
			switch op.kind {
			case jopBool:
				if *(*bool)(p) {
					dst = append(dst, op.boolCommaTrue...)
				} else {
					dst = append(dst, op.boolCommaFalse...)
				}
			case jopString:
				dst = append(dst, op.keyComma...)
				dst = appendEscapedJSONBody(dst, *(*string)(p))
				dst = append(dst, '"')
			case jopInt:
				dst = append(dst, op.keyComma...)
				dst = strconv.AppendInt(dst, int64(*(*int)(p)), 10)
			case jopInt64:
				dst = append(dst, op.keyComma...)
				dst = strconv.AppendInt(dst, *(*int64)(p), 10)
			case jopTime:
				dst = append(dst, op.keyComma...)
				dst, err = appendJSONTime(dst, *(*time.Time)(p))
				if err != nil {
					return dst, err
				}
				dst = append(dst, '"')
			default:
				dst = append(dst, op.keyComma...)
				dst, err = appendPureFieldVal(dst, op, p, depth)
				if err != nil {
					return dst, err
				}
			}
		}
		return append(dst, '}'), nil
	}

	dst = append(dst, '{')
	wrote := false
	for i := 0; i < len(ops); i++ {
		op := &ops[i]
		var p unsafe.Pointer
		if !op.hasChain {
			p = unsafe.Add(base, op.offset)
		} else {
			p = resolveChainPtr(base, op.ptrChain, op.offset)
			if p == nil {
				continue
			}
		}
		if op.omitEmpty && isPureFieldEmpty(op, p) {
			continue
		}
		if op.kind == jopBool {
			if wrote {
				if *(*bool)(p) {
					dst = append(dst, op.boolCommaTrue...)
				} else {
					dst = append(dst, op.boolCommaFalse...)
				}
			} else {
				wrote = true
				if *(*bool)(p) {
					dst = append(dst, op.boolFirstTrue...)
				} else {
					dst = append(dst, op.boolFirstFalse...)
				}
			}
			continue
		}
		if wrote {
			dst = append(dst, op.keyComma...)
		} else {
			wrote = true
			dst = append(dst, op.keyFirst...)
		}
		dst, err = appendPureFieldVal(dst, op, p, depth)
		if err != nil {
			return dst, err
		}
	}
	return append(dst, '}'), nil
}

func appendPureFieldVal(dst []byte, op *jsonFieldOp, p unsafe.Pointer, depth int) ([]byte, error) {
	switch op.kind {
	case jopString:
		dst = appendEscapedJSONBody(dst, *(*string)(p))
		return append(dst, '"'), nil
	case jopInt:
		return strconv.AppendInt(dst, int64(*(*int)(p)), 10), nil
	case jopInt8:
		return strconv.AppendInt(dst, int64(*(*int8)(p)), 10), nil
	case jopInt16:
		return strconv.AppendInt(dst, int64(*(*int16)(p)), 10), nil
	case jopInt32:
		return strconv.AppendInt(dst, int64(*(*int32)(p)), 10), nil
	case jopInt64:
		return strconv.AppendInt(dst, *(*int64)(p), 10), nil
	case jopUint:
		return strconv.AppendUint(dst, uint64(*(*uint)(p)), 10), nil
	case jopUint8:
		return strconv.AppendUint(dst, uint64(*(*uint8)(p)), 10), nil
	case jopUint16:
		return strconv.AppendUint(dst, uint64(*(*uint16)(p)), 10), nil
	case jopUint32:
		return strconv.AppendUint(dst, uint64(*(*uint32)(p)), 10), nil
	case jopUint64:
		return strconv.AppendUint(dst, *(*uint64)(p), 10), nil
	case jopUintptr:
		return strconv.AppendUint(dst, uint64(*(*uintptr)(p)), 10), nil
	case jopFloat32:
		return appendJSONFloat(dst, float64(*(*float32)(p)), 32)
	case jopFloat64:
		return appendJSONFloat(dst, *(*float64)(p), 64)
	case jopTime:
		var err error
		dst, err = appendJSONTime(dst, *(*time.Time)(p))
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopBytes:
		b := *(*[]byte)(p)
		if b == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '"')
		dst = base64.StdEncoding.AppendEncode(dst, b)
		return append(dst, '"'), nil
	case jopRawMessage:
		raw := *(*json.RawMessage)(p)
		if raw == nil {
			return append(dst, "null"...), nil
		}
		return appendCompactedJSON(dst, raw, typeRawMessage, nil)
	case jopJSONNumber:
		num := string(*(*json.Number)(p))
		if num == "" {
			return append(dst, '0'), nil
		}
		if !isValidJSONNumber(num) {
			return dst, fmt.Errorf("json: invalid number literal %q", num)
		}
		return append(dst, num...), nil
	case jopStruct:
		return op.subStruct.encodePure(dst, p, depth+1)
	case jopPtrString:
		sp := (*string)(*(*unsafe.Pointer)(p))
		if sp == nil {
			return append(dst, "null"...), nil
		}
		return appendQuotedJSONString(dst, *sp), nil
	case jopPtrInt:
		ip := (*int)(*(*unsafe.Pointer)(p))
		if ip == nil {
			return append(dst, "null"...), nil
		}
		return strconv.AppendInt(dst, int64(*ip), 10), nil
	case jopPtrInt64:
		ip := (*int64)(*(*unsafe.Pointer)(p))
		if ip == nil {
			return append(dst, "null"...), nil
		}
		return strconv.AppendInt(dst, *ip, 10), nil
	case jopPtrBool:
		bp := (*bool)(*(*unsafe.Pointer)(p))
		if bp == nil {
			return append(dst, "null"...), nil
		}
		if *bp {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case jopPtrFloat64:
		fp := (*float64)(*(*unsafe.Pointer)(p))
		if fp == nil {
			return append(dst, "null"...), nil
		}
		return appendJSONFloat(dst, *fp, 64)
	case jopPtrTime:
		tp := (*time.Time)(*(*unsafe.Pointer)(p))
		if tp == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '"')
		var err error
		dst, err = appendJSONTime(dst, *tp)
		if err != nil {
			return dst, err
		}
		return append(dst, '"'), nil
	case jopPtrStruct:
		sub := *(*unsafe.Pointer)(p)
		if sub == nil {
			return append(dst, "null"...), nil
		}
		return op.subStruct.encodePure(dst, sub, depth+1)
	case jopPtr:
		sub := *(*unsafe.Pointer)(p)
		if sub == nil {
			return append(dst, "null"...), nil
		}
		return encodePurePlan(dst, op.subPlan, sub, depth+1)
	case jopSliceStrings:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*string)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendQuotedJSONString(dst, s[i])
		}
		return append(dst, ']'), nil
	case jopSliceInts:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, int64(s[i]), 10)
		}
		return append(dst, ']'), nil
	case jopSliceInt64s:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*int64)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, s[i], 10)
		}
		return append(dst, ']'), nil
	case jopSliceBools:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*bool)(sh.data), sh.len)
		dst = append(dst, '[')
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			if s[i] {
				dst = append(dst, "true"...)
			} else {
				dst = append(dst, "false"...)
			}
		}
		return append(dst, ']'), nil
	case jopSliceFloat64s:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		s := unsafe.Slice((*float64)(sh.data), sh.len)
		dst = append(dst, '[')
		var err error
		for i := range s {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendJSONFloat(dst, s[i], 64)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceStructs:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = op.subStruct.encodePure(dst, unsafe.Add(sh.data, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSlicePtrStructs:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			ep := *(*unsafe.Pointer)(unsafe.Add(sh.data, uintptr(i)*ptrSize))
			if ep == nil {
				dst = append(dst, "null"...)
				continue
			}
			dst, err = op.subStruct.encodePure(dst, ep, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopSliceGeneric:
		sh := (*fastSliceHeader)(p)
		if sh.data == nil {
			return append(dst, "null"...), nil
		}
		if sh.len == 0 {
			return append(dst, '[', ']'), nil
		}
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < sh.len; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = encodePurePlan(dst, op.subPlan, unsafe.Add(sh.data, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopArray:
		dst = append(dst, '[')
		es := op.elemSize
		var err error
		for i := 0; i < op.arrayLen; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = encodePurePlan(dst, op.subPlan, unsafe.Add(p, uintptr(i)*es), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case jopMapStrStr:
		return appendMapStrStr(dst, *(*map[string]string)(p)), nil
	case jopMapStrInt:
		return appendMapStrInt(dst, *(*map[string]int)(p)), nil
	case jopMapStrInt64:
		return appendMapStrInt64(dst, *(*map[string]int64)(p)), nil
	case jopMapStrBool:
		return appendMapStrBool(dst, *(*map[string]bool)(p)), nil
	case jopMapStrFloat64:
		return appendMapStrFloat64(dst, *(*map[string]float64)(p))
	case jopAsString:
		return appendAsStringScalar(dst, p, op.asStrInner)
	default:
		return dst, nil
	}
}
