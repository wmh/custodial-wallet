package base58

import (
	"bytes"
	"strings"
	"testing"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	cases := [][]byte{
		{},
		{0},
		{0, 0, 0},
		{1, 2, 3, 4, 5},
		bytes.Repeat([]byte{0xff}, 32),
		append([]byte{0, 0}, bytes.Repeat([]byte{0xab}, 30)...),
	}
	for _, in := range cases {
		got, err := Decode(Encode(in))
		if err != nil {
			t.Fatalf("decode(encode(%x)) error: %v", in, err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("round trip mismatch: got %x want %x", got, in)
		}
	}
}

// 32 zero bytes encode to 32 '1's — Solana's all-zero pubkey (System Program).
func TestEncodeZeroPubkey(t *testing.T) {
	got := Encode(make([]byte, 32))
	want := strings.Repeat("1", 32)
	if got != want {
		t.Fatalf("encode(32 zeros) = %q, want %q", got, want)
	}
}

func TestDecodeInvalidChar(t *testing.T) {
	if _, err := Decode("0OIl"); err == nil { // none are in the base58 alphabet
		t.Fatal("expected error for invalid base58 characters")
	}
}
