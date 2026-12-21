//go:build !appengine
// +build !appengine

package ws

import "unsafe"

func maskBytes(key [4]byte, pos int, b []byte) int {
	if len(b) < 16 {
		for i := range b {
			b[i] ^= key[pos&3]
			pos++
		}
		return pos & 3
	}

	// Align to 8-byte boundary for 64-bit word XOR.
	if rem := int(uintptr(unsafe.Pointer(&b[0])) & 7); rem != 0 {
		align := 8 - rem
		for i := 0; i < align; i++ {
			b[i] ^= key[pos&3]
			pos++
		}
		b = b[align:]
	}

	var k8 [8]byte
	for i := 0; i < 8; i++ {
		k8[i] = key[(pos+i)&3]
	}
	kw := *(*uint64)(unsafe.Pointer(&k8[0]))

	words := len(b) / 8
	if words > 0 {
		w := unsafe.Slice((*uint64)(unsafe.Pointer(&b[0])), words)
		i := 0
		// Unroll 4x uint64 = 32 bytes per iteration.
		for ; i+4 <= words; i += 4 {
			w[i] ^= kw
			w[i+1] ^= kw
			w[i+2] ^= kw
			w[i+3] ^= kw
		}
		for ; i < words; i++ {
			w[i] ^= kw
		}
		consumed := words * 8
		b = b[consumed:]
	}

	for i := range b {
		b[i] ^= key[pos&3]
		pos++
	}
	return pos & 3
}
