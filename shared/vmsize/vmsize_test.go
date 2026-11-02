package vmsize

import "testing"

func TestAgentSizes(t *testing.T) {
	cases := []struct {
		name, want, label string
		vcpus, memoryMB   int
	}{
		{"2cpu-4gb", "2cpu-4gb", "2 vCPU · 4 GB", 2, 4096},
		{"large", "2cpu-4gb", "2 vCPU · 4 GB", 2, 4096}, // the old name still works
		{"2cpu-8gb", "2cpu-8gb", "2 vCPU · 8 GB", 2, 8192},
		{"4cpu-16gb", "4cpu-16gb", "4 vCPU · 16 GB", 4, 16384},
		{"8cpu-32gb", "8cpu-32gb", "8 vCPU · 32 GB", 8, 32768},
		{"nano", "nano", "1 vCPU · 256 MB", 1, 256},
	}
	for _, c := range cases {
		s, err := ByName(c.name)
		if err != nil {
			t.Fatalf("ByName(%q): %v", c.name, err)
		}
		if s.Name != c.want || s.VCPUs != c.vcpus || s.MemoryMB != c.memoryMB || s.Label() != c.label {
			t.Errorf("ByName(%q) = %+v %q, want %s %d/%d %q", c.name, s, s.Label(), c.want, c.vcpus, c.memoryMB, c.label)
		}
	}
	if _, err := ByName("xlarge"); err == nil {
		t.Error("an unknown size must be refused")
	}
}

func TestAgentSizeKeysAreUnique(t *testing.T) {
	// The original agents size keeps its pool key, so sandboxes paused at
	// "large" resume on the same pool.
	if Large.Key() != "2-4096-20" {
		t.Fatalf("2cpu-4gb key = %q; paused sandboxes created at large would not find their pool", Large.Key())
	}
	seen := map[string]string{}
	for _, s := range All() {
		if other, dup := seen[s.Key()]; dup {
			t.Fatalf("%s and %s share key %s", s.Name, other, s.Key())
		}
		seen[s.Key()] = s.Name
		if got, err := Resolve(s.VCPUs, s.MemoryMB, s.DiskGB); err != nil || got.Name != s.Name {
			t.Errorf("Resolve(%s) = %+v, %v", s.Name, got, err)
		}
	}
	if _, err := ByName(DefaultAgent.Name); err != nil || DefaultAgent.MemoryMB < 4096 {
		t.Errorf("DefaultAgent = %+v", DefaultAgent)
	}
	if Canonical("large") != "2cpu-4gb" || Canonical("medium") != "medium" {
		t.Error("Canonical")
	}
}
