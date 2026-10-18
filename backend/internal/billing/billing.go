package billing

const PAYG = "payg"

type Config struct {
	Model string
	// ExecutionRateUSDPerSec matches the system-wide unit: the DB column
	// (pricing_rates.rate_execution_sec) and the sk platform both bill
	// per-second; per-hour figures are display-only conversions in sk.
	ExecutionRateUSDPerSec float64
	// VCPURateUSDPerSec and GiBRateUSDPerSec price a running sandbox by its
	// shape (pricing_rates.rate_vcpu_sec, rate_gb_ram_sec), the way E2B and
	// Daytona do: a 2cpu-8gb sandbox costs more per second than a nano. While
	// both are 0, the flat ExecutionRateUSDPerSec applies to every size.
	VCPURateUSDPerSec float64
	GiBRateUSDPerSec  float64
}

// Charges reports whether any rate is set (a zero config bills nothing).
func (c Config) Charges() bool {
	return c.ExecutionRateUSDPerSec > 0 || c.VCPURateUSDPerSec > 0 || c.GiBRateUSDPerSec > 0
}

// RatePerSec is the price of one second of a running sandbox with vcpus and
// memoryMB: vCPUs × the vCPU rate + GiB × the GiB rate, or the flat rate when
// no per-resource rate is set or the shape is unknown.
func (c Config) RatePerSec(vcpus, memoryMB int) float64 {
	if (c.VCPURateUSDPerSec <= 0 && c.GiBRateUSDPerSec <= 0) || (vcpus <= 0 && memoryMB <= 0) {
		return c.ExecutionRateUSDPerSec
	}
	return float64(vcpus)*c.VCPURateUSDPerSec + float64(memoryMB)/1024*c.GiBRateUSDPerSec
}
