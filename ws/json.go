package ws

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
)

const maxWSJSONBufCap = 64 << 10

var (
	wsJSONBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 512)
			return &b
		},
	}
	fastJSONAppend atomic.Pointer[func(dst []byte, v any) ([]byte, error)]
)

// SetFastJSONAppender wires ksmux's zero-alloc AppendJSON engine into the ws
// subpackage without introducing a cyclic package import.
func SetFastJSONAppender(fn func(dst []byte, v any) ([]byte, error)) {
	if fn == nil {
		fastJSONAppend.Store(nil)
		return
	}
	fastJSONAppend.Store(&fn)
}

type ksmuxFastEncoder interface {
	MarshalKSMUX() ([]byte, error)
}

type ksmuxFastAppender interface {
	MarshalKSMUXTo(buf []byte) []byte
}

type ksmuxFastUnmarshaler interface {
	UnmarshalKSMUX(data []byte) error
}

func (c *Conn) WriteJSON(v interface{}) error {
	if m, ok := v.(ksmuxFastAppender); ok {
		bp := wsJSONBufPool.Get().(*[]byte)
		buf := m.MarshalKSMUXTo((*bp)[:0])
		err := c.WriteMessageDirect(TextMessage, buf)
		if cap(buf) <= maxWSJSONBufCap {
			*bp = buf[:0]
			wsJSONBufPool.Put(bp)
		}
		return err
	}
	if m, ok := v.(ksmuxFastEncoder); ok {
		data, err := m.MarshalKSMUX()
		if err == nil {
			return c.WriteMessageDirect(TextMessage, data)
		}
	}
	if fnPtr := fastJSONAppend.Load(); fnPtr != nil {
		fn := *fnPtr
		bp := wsJSONBufPool.Get().(*[]byte)
		buf, err := fn((*bp)[:0], v)
		if err != nil {
			if cap(buf) <= maxWSJSONBufCap {
				*bp = buf[:0]
				wsJSONBufPool.Put(bp)
			}
			return err
		}
		err = c.WriteMessageDirect(TextMessage, buf)
		if cap(buf) <= maxWSJSONBufCap {
			*bp = buf[:0]
			wsJSONBufPool.Put(bp)
		}
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteMessageDirect(TextMessage, data)
}

func (c *Conn) ReadJSON(v interface{}) error {
	_, r, err := c.NextReader()
	if err != nil {
		return err
	}

	bp := wsJSONBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	if cap(buf) == 0 {
		buf = make([]byte, 0, 512)
	}

	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if nextCap < 512 {
				nextCap = 512
			}
			next := make([]byte, len(buf), nextCap)
			copy(next, buf)
			buf = next
		}
		n, readErr := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			if cap(buf) <= maxWSJSONBufCap {
				*bp = buf[:0]
				wsJSONBufPool.Put(bp)
			}
			return readErr
		}
	}

	trimmed := bytes.TrimSpace(buf)
	if len(trimmed) == 0 {
		if cap(buf) <= maxWSJSONBufCap {
			*bp = buf[:0]
			wsJSONBufPool.Put(bp)
		}
		return io.ErrUnexpectedEOF
	}

	if u, ok := v.(ksmuxFastUnmarshaler); ok {
		err = u.UnmarshalKSMUX(trimmed)
	} else {
		err = json.Unmarshal(trimmed, v)
	}

	if cap(buf) <= maxWSJSONBufCap {
		*bp = buf[:0]
		wsJSONBufPool.Put(bp)
	}
	return err
}

func ReadJSONFromBytes(data []byte, v interface{}) error {
	if u, ok := v.(ksmuxFastUnmarshaler); ok {
		return u.UnmarshalKSMUX(data)
	}
	return json.Unmarshal(data, v)
}

func WriteJSONToBytes(v interface{}) ([]byte, error) {
	if m, ok := v.(ksmuxFastEncoder); ok {
		return m.MarshalKSMUX()
	}
	if fnPtr := fastJSONAppend.Load(); fnPtr != nil {
		return (*fnPtr)(nil, v)
	}
	return json.Marshal(v)
}
