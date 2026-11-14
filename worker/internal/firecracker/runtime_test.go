package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeFirecrackerBinary writes an executable that answers --version like Firecracker.
func fakeFirecrackerBinary(t *testing.T, dir, version string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "firecracker")
	script := "#!/bin/sh\necho '" + version + "'\necho 'extra line'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBinaryVersion(t *testing.T) {
	bin := fakeFirecrackerBinary(t, t.TempDir(), "Firecracker v1.18.0")
	if v, err := BinaryVersion(bin); err != nil || v != "Firecracker v1.18.0" {
		t.Fatalf("version = %q, %v", v, err)
	}
	other := fakeFirecrackerBinary(t, t.TempDir(), "something else")
	if _, err := BinaryVersion(other); err == nil {
		t.Fatal("accepted a binary that isn't Firecracker")
	}
}

// A snapshot restores with the release that took it: the current one, or one
// the host kept after an upgrade, with that release's own jailer.
func TestRuntimeForPicksTheReleaseThatTookTheSnapshot(t *testing.T) {
	f := &FireCrackerManager{BinaryPath: "/assets/firecracker", jailCfg: &JailConfig{JailerPath: "/assets/jailer"}}
	f.SetRuntimes("Firecracker v1.18.0", []Runtime{
		{Version: "Firecracker v1.7.0", Binary: "/assets/firecracker-releases/v1.7.0/firecracker", Jailer: "/assets/firecracker-releases/v1.7.0/jailer"},
		{Version: "Firecracker v1.18.0", Binary: "/elsewhere/firecracker"}, // the current one: ignored
	})
	for version, want := range map[string]string{
		"":                    "/assets/firecracker",
		"Firecracker v1.18.0": "/assets/firecracker",
		"Firecracker v1.7.0":  "/assets/firecracker-releases/v1.7.0/firecracker",
	} {
		rt, err := f.runtimeFor(version)
		if err != nil || rt.Binary != want {
			t.Errorf("runtimeFor(%q) = %+v, %v; want %s", version, rt, err, want)
		}
	}
	old, _ := f.runtimeFor("Firecracker v1.7.0")
	if cfg := f.jailConfigFor(old); cfg.JailerPath != "/assets/firecracker-releases/v1.7.0/jailer" {
		t.Errorf("old release jails with %s", cfg.JailerPath)
	}
	current, _ := f.runtimeFor("")
	if cfg := f.jailConfigFor(current); cfg.JailerPath != "/assets/jailer" {
		t.Errorf("current release jails with %s", cfg.JailerPath)
	}
	if _, err := f.runtimeFor("Firecracker v1.5.0"); err == nil || !strings.Contains(err.Error(), "no longer has") {
		t.Errorf("a release the host dropped = %v", err)
	}
	if got := f.RetainedVersions(); len(got) != 1 || got[0] != "Firecracker v1.7.0" {
		t.Errorf("retained = %v", got)
	}
}
