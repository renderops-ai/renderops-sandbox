package host

import (
	"path/filepath"
	"strings"
	"testing"

	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

func testManager(t *testing.T) (*firecracker.FireCrackerManager, string) {
	t.Helper()
	root := t.TempDir()
	disks, err := writabledisk.New(writabledisk.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	return firecracker.NewFirecrackerManager(root, root, "/fc", disks, 1, 1, 0, 0), root
}

// Only an explicit "off" runs VMs unjailed, and then nothing is touched.
func TestJailIsOnUnlessSwitchedOff(t *testing.T) {
	t.Setenv("WORKER_JAILER", "off")
	m, root := testManager(t)
	t.Setenv("JAILER_PATH", filepath.Join(root, "missing-jailer"))
	if err := enableJail(m, workerconfig.Load().Jail, root, root); err != nil {
		t.Fatalf("WORKER_JAILER=off: %v", err)
	}
}

// The jail is on by default (unset), and a jail that can't be set up stops
// startup instead of running VMs without it.
func TestJailFailsClosed(t *testing.T) {
	for mode, want := range map[string]string{"": "WORKER_JAILER=on", "on": "WORKER_JAILER=on", "restore-only": "WORKER_JAILER=restore-only"} {
		t.Setenv("WORKER_JAILER", mode)
		m, root := testManager(t)
		t.Setenv("JAILER_PATH", filepath.Join(root, "missing-jailer"))
		err := enableJail(m, workerconfig.Load().Jail, root, root)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("WORKER_JAILER=%q: err = %v", mode, err)
		}
	}
}

// A mistyped value must not quietly turn the jail off.
func TestUnknownJailSettingStopsStartup(t *testing.T) {
	for _, mode := range []string{"yes", "true", "0", "ON"} {
		t.Setenv("WORKER_JAILER", mode)
		m, root := testManager(t)
		if err := enableJail(m, workerconfig.Load().Jail, root, root); err == nil {
			t.Fatalf("WORKER_JAILER=%q accepted", mode)
		}
	}
}
