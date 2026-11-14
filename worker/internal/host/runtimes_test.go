package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

func writeFakeFirecracker(t *testing.T, dir, version string, withJailer bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "firecracker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '"+version+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if withJailer {
		if err := os.WriteFile(filepath.Join(dir, "jailer"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// The releases kept under assets/firecracker-releases are registered; one
// without its jailer is left out when VMs are jailed.
func TestRegisterRuntimesFindsKeptReleases(t *testing.T) {
	assets := t.TempDir()
	current := writeFakeFirecracker(t, assets, "Firecracker v1.18.0", true)
	writeFakeFirecracker(t, filepath.Join(assets, RetainedReleasesDir, "v1.7.0"), "Firecracker v1.7.0", true)
	writeFakeFirecracker(t, filepath.Join(assets, RetainedReleasesDir, "v1.6.0"), "Firecracker v1.6.0", false)

	disks, err := writabledisk.NewFilesystem(t.TempDir(), writabledisk.CloneAuto)
	if err != nil {
		t.Fatal(err)
	}
	for jailed, want := range map[bool][]string{
		true:  {"Firecracker v1.7.0"},
		false: {"Firecracker v1.6.0", "Firecracker v1.7.0"},
	} {
		vm := firecracker.NewFirecrackerManager(t.TempDir(), assets, current, disks, 1, 1, 0, 0)
		registerRuntimes(vm, current, assets, jailed)
		if vm.CurrentVersion() != "Firecracker v1.18.0" {
			t.Fatalf("current = %q", vm.CurrentVersion())
		}
		got := vm.RetainedVersions()
		if len(got) != len(want) {
			t.Fatalf("jailed=%v: retained %v, want %v", jailed, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("jailed=%v: retained %v, want %v", jailed, got, want)
			}
		}
	}
}
