package platform

import (
	"testing"
	"time"
)

func TestCountersAddUpPerMinute(t *testing.T) {
	c := NewCounters(nil)
	at := time.Date(2026, 10, 18, 10, 0, 5, 0, time.UTC)
	c.now = func() time.Time { return at }
	c.Add("model_relay", "u1|200", 2*time.Second)
	c.Add("model_relay", "u1|200", 4*time.Second)
	c.Add("model_relay", "u1|401", 0)
	at = at.Add(time.Minute)
	c.Add("model_relay", "u1|200", time.Second)

	rows := c.drain()
	first := CounterKey{Bucket: time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC), Name: "model_relay", Key: "u1|200"}
	if got := rows[first]; got == nil || *got != (CounterRow{Count: 2, SumMs: 6000, MaxMs: 4000}) {
		t.Fatalf("first minute = %+v", got)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3 (two keys in minute one, one in minute two)", len(rows))
	}
	if len(c.drain()) != 0 {
		t.Fatal("drain must empty the counters")
	}
}
