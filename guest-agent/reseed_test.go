package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// A restored sandbox takes the host's time, to the nanosecond it was sent.
func TestSetClockSetsTheHostTime(t *testing.T) {
	var got *unix.Timespec
	defer func(real func(*unix.Timespec) error) { settimeofday = real }(settimeofday)
	settimeofday = func(ts *unix.Timespec) error { got = ts; return nil }

	host := time.Date(2026, 10, 31, 20, 15, 3, 123456789, time.UTC)
	if err := setClock(host.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Sec != host.Unix() || got.Nsec != 123456789 {
		t.Fatalf("clock set to %+v, want %s", got, host)
	}
}

// A zero or garbled host time would send the clock back to 1970: refused,
// and the clock is left alone.
func TestSetClockRefusesAnImplausibleTime(t *testing.T) {
	defer func(real func(*unix.Timespec) error) { settimeofday = real }(settimeofday)
	settimeofday = func(*unix.Timespec) error { t.Fatal("the clock was set"); return nil }
	for _, ns := range []int64{-1, 1, time.Date(2001, 9, 9, 0, 0, 0, 0, time.UTC).UnixNano()} {
		if err := setClock(ns); err == nil {
			t.Fatalf("host time %d accepted", ns)
		}
	}
}

// Inside a sandbox (root), GUEST_CLOCK_TEST_UNIX_NANO=<the real time> sets
// the guest's clock for real, as a restore does: the kernel must allow it.
func TestSetClockForReal(t *testing.T) {
	raw := os.Getenv("GUEST_CLOCK_TEST_UNIX_NANO")
	if raw == "" {
		t.Skip("set GUEST_CLOCK_TEST_UNIX_NANO to the real time, inside a sandbox")
	}
	host, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := setClock(host); err != nil {
		t.Fatal(err)
	}
	if drift := time.Since(time.Unix(0, host)); drift < 0 || drift > 2*time.Second {
		t.Fatalf("clock is %s from the host time after setting it (was %s off)", drift, time.Unix(0, host).Sub(before))
	}
}
