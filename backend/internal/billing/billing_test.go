package billing

import (
	"math"
	"testing"
)

func TestRatePerSec(t *testing.T) {
	flat := Config{ExecutionRateUSDPerSec: 0.00002}
	sized := Config{ExecutionRateUSDPerSec: 0.00002, VCPURateUSDPerSec: 0.000014, GiBRateUSDPerSec: 0.0000045}
	cases := []struct {
		name            string
		cfg             Config
		vcpus, memoryMB int
		want            float64
	}{
		{"flat rate ignores the shape", flat, 8, 32768, 0.00002},
		{"2cpu-4gb", sized, 2, 4096, 2*0.000014 + 4*0.0000045},
		{"2cpu-8gb", sized, 2, 8192, 2*0.000014 + 8*0.0000045},
		{"nano", sized, 1, 256, 0.000014 + 0.25*0.0000045},
		{"unknown shape falls back to flat", sized, 0, 0, 0.00002},
	}
	for _, c := range cases {
		if got := c.cfg.RatePerSec(c.vcpus, c.memoryMB); math.Abs(got-c.want) > 1e-12 {
			t.Errorf("%s: RatePerSec = %g, want %g", c.name, got, c.want)
		}
	}
	if (Config{}).Charges() || !flat.Charges() || !(Config{GiBRateUSDPerSec: 1}).Charges() {
		t.Error("Charges")
	}
}
