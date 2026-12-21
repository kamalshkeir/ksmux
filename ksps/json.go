package ksps

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"strconv"
	"sync"
	"unsafe"

	"github.com/kamalshkeir/ksmux"
	"github.com/kamalshkeir/ksmux/ws"
)

const maxKSPSBufCap = 64 << 10

var kspsBufPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, 0, 1024)
		return &b
	},
}

func writeWsMessageDirect(conn *ws.Conn, msg *WsMessage) error {
	bufPtr := kspsBufPool.Get().(*[]byte)
	buf := msg.MarshalKSMUXTo((*bufPtr)[:0])
	err := conn.WriteMessageDirect(ws.TextMessage, buf)
	if cap(buf) <= maxKSPSBufCap {
		*bufPtr = buf[:0]
		kspsBufPool.Put(bufPtr)
	}
	return err
}

// MarshalKSMUXTo appends the JSON serialization to the provided buffer (zero-copy)
// This avoids allocations by reusing the caller's buffer
func (m *WsMessage) MarshalKSMUXTo(buf []byte) []byte {
	buf = append(buf, `{"action":"`...)
	buf = appendEscaped(buf, m.Action)
	buf = append(buf, '"')

	if m.Topic != "" {
		buf = append(buf, `,"topic":"`...)
		buf = appendEscaped(buf, m.Topic)
		buf = append(buf, '"')
	}
	if m.From != "" {
		buf = append(buf, `,"from":"`...)
		buf = appendEscaped(buf, m.From)
		buf = append(buf, '"')
	}
	if m.To != "" {
		buf = append(buf, `,"to":"`...)
		buf = appendEscaped(buf, m.To)
		buf = append(buf, '"')
	}
	if m.ID != "" {
		buf = append(buf, `,"id":"`...)
		buf = appendEscaped(buf, m.ID)
		buf = append(buf, '"')
	}
	if m.Error != "" {
		buf = append(buf, `,"error":"`...)
		buf = appendEscaped(buf, m.Error)
		buf = append(buf, '"')
	}
	if m.AckID != "" {
		buf = append(buf, `,"ack_id":"`...)
		buf = appendEscaped(buf, m.AckID)
		buf = append(buf, '"')
	}

	if m.Data != nil {
		buf = append(buf, `,"data":`...)
		buf = appendValueFast(buf, m.Data)
	}

	if len(m.Status) > 0 {
		buf = append(buf, `,"status":{`...)
		first := true
		for k, v := range m.Status {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = appendEscaped(buf, k)
			if v {
				buf = append(buf, `":true`...)
			} else {
				buf = append(buf, `":false`...)
			}
			first = false
		}
		buf = append(buf, '}')
	}

	if len(m.Responses) > 0 {
		buf = append(buf, `,"responses":{`...)
		first := true
		for k, v := range m.Responses {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = appendEscaped(buf, k)
			buf = append(buf, `":{"ack_id":"`...)
			buf = appendEscaped(buf, v.AckID)
			buf = append(buf, `","client_id":"`...)
			buf = appendEscaped(buf, v.ClientID)
			if v.Success {
				buf = append(buf, `","success":true`...)
			} else {
				buf = append(buf, `","success":false`...)
			}
			if v.Error != "" {
				buf = append(buf, `,"error":"`...)
				buf = appendEscaped(buf, v.Error)
				buf = append(buf, '"')
			}
			buf = append(buf, '}')
			first = false
		}
		buf = append(buf, '}')
	}

	return append(buf, '}')
}

// MarshalKSMUX serializes WsMessage into a freshly allocated byte slice using
// the pooled buffer and MarshalKSMUXTo.
func (m WsMessage) MarshalKSMUX() ([]byte, error) {
	bufPtr := kspsBufPool.Get().(*[]byte)
	buf := m.MarshalKSMUXTo((*bufPtr)[:0])

	res := make([]byte, len(buf))
	copy(res, buf)

	if cap(buf) <= maxKSPSBufCap {
		*bufPtr = buf[:0]
		kspsBufPool.Put(bufPtr)
	}

	return res, nil
}

// appendValueFast appends a value to JSON buffer without reflection for common types,
// including ServerBus's Message envelope, Korm maps/slices, and compiled structs via DefaultAppend.
func appendValueFast(buf []byte, v interface{}) []byte {
	switch val := v.(type) {
	case nil:
		return append(buf, "null"...)
	case Message:
		buf = append(buf, `{"data":`...)
		buf = appendValueFast(buf, val.Data)
		buf = append(buf, `,"from":"`...)
		buf = appendEscaped(buf, val.From)
		return append(buf, `"}`...)
	case *Message:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, `{"data":`...)
		buf = appendValueFast(buf, val.Data)
		buf = append(buf, `,"from":"`...)
		buf = appendEscaped(buf, val.From)
		return append(buf, `"}`...)
	case string:
		buf = append(buf, '"')
		buf = appendEscaped(buf, val)
		return append(buf, '"')
	case []byte:
		buf = append(buf, '"')
		buf = appendEscaped(buf, string(val))
		return append(buf, '"')
	case int:
		return strconv.AppendInt(buf, int64(val), 10)
	case int64:
		return strconv.AppendInt(buf, val, 10)
	case int32:
		return strconv.AppendInt(buf, int64(val), 10)
	case int16:
		return strconv.AppendInt(buf, int64(val), 10)
	case int8:
		return strconv.AppendInt(buf, int64(val), 10)
	case uint:
		return strconv.AppendUint(buf, uint64(val), 10)
	case uint64:
		return strconv.AppendUint(buf, val, 10)
	case uint32:
		return strconv.AppendUint(buf, uint64(val), 10)
	case uint16:
		return strconv.AppendUint(buf, uint64(val), 10)
	case uint8:
		return strconv.AppendUint(buf, uint64(val), 10)
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return append(buf, "null"...)
		}
		return strconv.AppendFloat(buf, val, 'f', -1, 64)
	case float32:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return append(buf, "null"...)
		}
		return strconv.AppendFloat(buf, f, 'f', -1, 32)
	case bool:
		if val {
			return append(buf, "true"...)
		}
		return append(buf, "false"...)
	case map[string]any:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, '{')
		first := true
		for k, vv := range val {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = appendEscaped(buf, k)
			buf = append(buf, `":`...)
			buf = appendValueFast(buf, vv)
			first = false
		}
		return append(buf, '}')
	case map[string]string:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, '{')
		first := true
		for k, vv := range val {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = appendEscaped(buf, k)
			buf = append(buf, `":"`...)
			buf = appendEscaped(buf, vv)
			buf = append(buf, '"')
			first = false
		}
		return append(buf, '}')
	case []map[string]any:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, '[')
		for i, m := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendValueFast(buf, m)
		}
		return append(buf, ']')
	case []any:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, '[')
		for i, vv := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendValueFast(buf, vv)
		}
		return append(buf, ']')
	case []string:
		if val == nil {
			return append(buf, "null"...)
		}
		buf = append(buf, '[')
		for i, s := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = appendEscaped(buf, s)
			buf = append(buf, '"')
		}
		return append(buf, ']')
	default:
		// Zero-alloc compiled struct / slice / time.Time fast path from ksmux fast_json.
		startLen := len(buf)
		if out, err := ksmux.AppendJSON(buf, val); err == nil {
			return out
		} else {
			buf = out[:startLen]
		}
		if by, err := json.Marshal(val); err == nil {
			return append(buf, by...)
		}
		return append(buf, "null"...)
	}
}

var kspsNeedEscape = [256]bool{
	0x00: true, 0x01: true, 0x02: true, 0x03: true, 0x04: true, 0x05: true, 0x06: true, 0x07: true,
	0x08: true, 0x09: true, 0x0a: true, 0x0b: true, 0x0c: true, 0x0d: true, 0x0e: true, 0x0f: true,
	0x10: true, 0x11: true, 0x12: true, 0x13: true, 0x14: true, 0x15: true, 0x16: true, 0x17: true,
	0x18: true, 0x19: true, 0x1a: true, 0x1b: true, 0x1c: true, 0x1d: true, 0x1e: true, 0x1f: true,
	'"':  true,
	'\\': true,
}

const kspsHexDigits = "0123456789abcdef"

// appendEscaped appends an escaped JSON string value using zero-copy 64-bit SWAR scanning.
func appendEscaped(buf []byte, s string) []byte {
	n := len(s)
	if n == 0 {
		return buf
	}
	b := unsafe.Slice(unsafe.StringData(s), n)

	i := 0
	for i+8 <= n {
		w := binary.LittleEndian.Uint64(b[i:])
		hasCtrl := (w - 0x2020202020202020) & ^w & 0x8080808080808080
		vq := w ^ 0x2222222222222222
		hasQuote := (vq - 0x0101010101010101) & ^vq & 0x8080808080808080
		vb := w ^ 0x5c5c5c5c5c5c5c5c
		hasSlash := (vb - 0x0101010101010101) & ^vb & 0x8080808080808080
		if (hasCtrl | hasQuote | hasSlash) != 0 {
			return appendEscapedSlow(buf, s, b, i)
		}
		i += 8
	}
	for ; i < n; i++ {
		if kspsNeedEscape[b[i]] {
			return appendEscapedSlow(buf, s, b, i)
		}
	}
	return append(buf, s...)
}

func appendEscapedSlow(dst []byte, s string, b []byte, start int) []byte {
	n := len(b)
	last := 0
	i := start
	for i < n {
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
		if !kspsNeedEscape[c] {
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
			dst = append(dst, '\\', 'u', '0', '0', kspsHexDigits[c>>4], kspsHexDigits[c&0x0f])
		}
		i++
		last = i
	}
	if last < n {
		dst = append(dst, s[last:]...)
	}
	return dst
}

// UnmarshalKSMUX decodes a WsMessage envelope directly without reflection for
// common control and publish frames, falling back to encoding/json.Unmarshal
// for complex or non-standard payloads.
func (m *WsMessage) UnmarshalKSMUX(data []byte) error {
	if fastUnmarshalWsMessage(data, m) {
		return nil
	}
	return json.Unmarshal(data, m)
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// parseFastJSONStringBytes parses a JSON string starting at b[i] == '"',
// returning the raw unescaped slice when no backslash escapes are present,
// or an unescaped string when standard single-char escapes are used.
// Returns ok=false on malformed strings or \uXXXX escapes (triggering stdlib fallback).
func parseFastJSONString(b []byte, i int) (raw []byte, str string, hasEsc bool, next int, ok bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, "", false, i, false
	}
	i++
	start := i
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return b[start:i], "", false, i + 1, true
		}
		if c == '\\' {
			// Slow path with standard single-byte escapes.
			var out []byte
			out = append(out, b[start:i]...)
			for i < len(b) {
				ch := b[i]
				if ch == '"' {
					return nil, string(out), true, i + 1, true
				}
				if ch < 0x20 {
					return nil, "", false, i, false
				}
				if ch != '\\' {
					out = append(out, ch)
					i++
					continue
				}
				i++
				if i >= len(b) {
					return nil, "", false, i, false
				}
				esc := b[i]
				switch esc {
				case '"', '\\', '/':
					out = append(out, esc)
				case 'b':
					out = append(out, '\b')
				case 'f':
					out = append(out, '\f')
				case 'n':
					out = append(out, '\n')
				case 'r':
					out = append(out, '\r')
				case 't':
					out = append(out, '\t')
				default:
					// \uXXXX or invalid escape -> let DefaultUnmarshal handle it.
					return nil, "", false, i, false
				}
				i++
			}
			return nil, "", false, i, false
		}
		if c < 0x20 {
			return nil, "", false, i, false
		}
		i++
	}
	return nil, "", false, i, false
}

func parseFastActionVal(b []byte, i int) (val string, next int, ok bool) {
	if i+4 <= len(b) && string(b[i:i+4]) == "null" {
		return "", i + 4, true
	}
	raw, str, hasEsc, next, ok := parseFastJSONString(b, i)
	if !ok {
		return "", i, false
	}
	if hasEsc {
		return str, next, true
	}
	// Intern known KSPS protocol actions for 0-alloc string assignment.
	switch string(raw) {
	case publish:
		return publish, next, true
	case subscribe:
		return subscribe, next, true
	case unsubscribe:
		return unsubscribe, next, true
	case ping:
		return ping, next, true
	case "pong":
		return "pong", next, true
	case ack:
		return ack, next, true
	case "publish_ack":
		return "publish_ack", next, true
	case direct_message:
		return direct_message, next, true
	case server_to_server:
		return server_to_server, next, true
	case publish_to_server:
		return publish_to_server, next, true
	case publish_with_ack:
		return publish_with_ack, next, true
	case publish_to_id_with_ack:
		return publish_to_id_with_ack, next, true
	case get_ack_status:
		return get_ack_status, next, true
	case cancel_ack:
		return cancel_ack, next, true
	case "error":
		return "error", next, true
	default:
		return string(raw), next, true
	}
}

func parseFastJSONStringVal(b []byte, i int) (val string, next int, ok bool) {
	if i+4 <= len(b) && string(b[i:i+4]) == "null" {
		return "", i + 4, true
	}
	raw, str, hasEsc, next, ok := parseFastJSONString(b, i)
	if !ok {
		return "", i, false
	}
	if hasEsc {
		return str, next, true
	}
	return string(raw), next, true
}

func skipFastJSONCompound(b []byte, i int) (end int, ok bool) {
	depth := 0
	inStr := false
	esc := false
	for idx := i; idx < len(b); idx++ {
		c := b[idx]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			if c < 0x20 {
				return idx, false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return idx + 1, true
			}
			if depth < 0 {
				return idx, false
			}
		}
	}
	return len(b), false
}

func fastUnmarshalWsMessage(b []byte, dst *WsMessage) bool {
	i := skipJSONWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i = skipJSONWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		if skipJSONWS(b, i+1) != len(b) {
			return false
		}
		*dst = WsMessage{}
		return true
	}

	var out WsMessage
	for {
		keyRaw, keyStr, keyEsc, next, ok := parseFastJSONString(b, i)
		if !ok {
			return false
		}
		if keyEsc {
			keyRaw = []byte(keyStr)
		}
		i = skipJSONWS(b, next)
		if i >= len(b) || b[i] != ':' {
			return false
		}
		i = skipJSONWS(b, i+1)
		if i >= len(b) {
			return false
		}

		switch string(keyRaw) {
		case "action":
			out.Action, i, ok = parseFastActionVal(b, i)
		case "topic":
			out.Topic, i, ok = parseFastJSONStringVal(b, i)
		case "from":
			out.From, i, ok = parseFastJSONStringVal(b, i)
		case "to":
			out.To, i, ok = parseFastJSONStringVal(b, i)
		case "id":
			out.ID, i, ok = parseFastJSONStringVal(b, i)
		case "error":
			out.Error, i, ok = parseFastJSONStringVal(b, i)
		case "ack_id":
			out.AckID, i, ok = parseFastJSONStringVal(b, i)
		case "data":
			ok = false
			switch b[i] {
			case '"':
				var s string
				s, i, ok = parseFastJSONStringVal(b, i)
				out.Data = s
			case 't':
				if i+4 <= len(b) && string(b[i:i+4]) == "true" {
					out.Data = true
					i += 4
					ok = true
				}
			case 'f':
				if i+5 <= len(b) && string(b[i:i+5]) == "false" {
					out.Data = false
					i += 5
					ok = true
				}
			case 'n':
				if i+4 <= len(b) && string(b[i:i+4]) == "null" {
					out.Data = nil
					i += 4
					ok = true
				}
			case '{', '[':
				var end int
				end, ok = skipFastJSONCompound(b, i)
				if ok {
					var parsed any
					if err := json.Unmarshal(b[i:end], &parsed); err != nil {
						return false
					}
					out.Data = parsed
					i = end
				}
			default:
				if b[i] == '-' || (b[i] >= '0' && b[i] <= '9') {
					end := i + 1
					for end < len(b) {
						ch := b[end]
						if (ch >= '0' && ch <= '9') || ch == '.' || ch == 'e' || ch == 'E' || ch == '+' || ch == '-' {
							end++
						} else {
							break
						}
					}
					f, err := strconv.ParseFloat(string(b[i:end]), 64)
					if err != nil {
						return false
					}
					out.Data = f
					i = end
					ok = true
				}
			}
		default:
			// status, responses, or unknown keys -> full stdlib fallback.
			return false
		}

		if !ok {
			return false
		}
		i = skipJSONWS(b, i)
		if i >= len(b) {
			return false
		}
		if b[i] == '}' {
			if skipJSONWS(b, i+1) != len(b) {
				return false
			}
			*dst = out
			return true
		}
		if b[i] != ',' {
			return false
		}
		i = skipJSONWS(b, i+1)
	}
}
