package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestRandPoolInfoLayout(t *testing.T) {
	seed := bytes.Repeat([]byte{0xab}, 64)
	info := randPoolInfo(seed)
	if len(info) != 8+64 {
		t.Fatalf("len = %d", len(info))
	}
	if bits := binary.NativeEndian.Uint32(info[0:4]); bits != 512 {
		t.Fatalf("entropy_count = %d, want 512", bits)
	}
	if size := binary.NativeEndian.Uint32(info[4:8]); size != 64 {
		t.Fatalf("buf_size = %d, want 64", size)
	}
	if !bytes.Equal(info[8:], seed) {
		t.Fatal("buf is not the seed")
	}
}

func TestReseedRefusesBadSeeds(t *testing.T) {
	if err := reseedCRNG(nil); err == nil {
		t.Fatal("empty seed accepted")
	}
	if err := reseedCRNG(make([]byte, maxReseedBytes+1)); err == nil {
		t.Fatal("oversized seed accepted")
	}
}
