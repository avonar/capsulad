package sbc

import (
	"fmt"
	"testing"
)

// refBitReader is the original one-bit-at-a-time reader, kept as the
// reference for the decoder's reader: same MSB-first order, same errors, and
// no consumption on a failed read.
type refBitReader struct {
	data []byte
	bit  int
}

func (r *refBitReader) read(n uint) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n > 16 {
		return 0, fmt.Errorf("sbc: %d-bit read", n)
	}
	if r.bit+int(n) > len(r.data)*8 {
		return 0, fmt.Errorf("sbc: bitstream exhausted")
	}
	var v uint32
	for i := uint(0); i < n; i++ {
		b := r.data[r.bit>>3]
		bit := (b >> (7 - uint(r.bit&7))) & 1
		v = (v << 1) | uint32(bit)
		r.bit++
	}
	return v, nil
}

func TestBitReaderMatchesReference(t *testing.T) {
	r := testRand(0xb17b17b17)
	for trial := 0; trial < 3000; trial++ {
		data := make([]byte, int(r.next()%40))
		for i := range data {
			data[i] = r.byte()
		}
		ref := refBitReader{data: data}
		got := newBitReader(data)
		for step := 0; step < 80; step++ {
			// Mostly valid widths, sometimes 0 and the rejected 17..20.
			n := uint(r.next() % 21)
			wv, werr := ref.read(n)
			gv, gerr := got.read(n)
			if fmt.Sprint(werr) != fmt.Sprint(gerr) || wv != gv {
				t.Fatalf("trial %d step %d read(%d) on %d bytes = %d, %v; want %d, %v",
					trial, step, n, len(data), gv, gerr, wv, werr)
			}
		}
	}
}

func TestBitReaderExhaustion(t *testing.T) {
	br := newBitReader([]byte{0xa5, 0x0f})
	if v, err := br.read(12); err != nil || v != 0xa50 {
		t.Fatalf("read(12) = %x, %v", v, err)
	}
	if _, err := br.read(5); err == nil || err.Error() != "sbc: bitstream exhausted" {
		t.Fatalf("read past end: %v", err)
	}
	// A failed read consumes nothing: the remaining four bits still read.
	if v, err := br.read(4); err != nil || v != 0xf {
		t.Fatalf("read(4) after failure = %x, %v", v, err)
	}
	if _, err := br.read(1); err == nil {
		t.Fatal("read from empty reader succeeded")
	}
	if _, err := br.read(17); err == nil || err.Error() != "sbc: 17-bit read" {
		t.Fatalf("read(17): %v", err)
	}
	if v, err := br.read(0); err != nil || v != 0 {
		t.Fatalf("read(0) = %d, %v", v, err)
	}
}
