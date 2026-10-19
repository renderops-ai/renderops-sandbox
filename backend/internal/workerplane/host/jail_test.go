package host

import (
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/executor/firecracker"
	"backend/internal/writabledisk"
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

// Unset (or any other value), the jail stays off and nothing is touched.
func TestJailIsOffUnlessAskedFor(t *testing.T) {
	for _, mode := range []string{"", "off", "yes"} {
		t.Setenv("WORKER_JAILER", mode)
		m, root := testManager(t)
		if err := enableJail(m, root, root); err != nil {
			t.Fatalf("WORKER_JAILER=%q: %v", mode, err)
		}
	}
}

// Asked for, a jail that can't be set up stops startup.
func TestRequestedJailFailsClosed(t *testing.T) {
	for _, mode := range []string{"on", "restore-only"} {
		t.Setenv("WORKER_JAILER", mode)
		m, root := testManager(t)
		t.Setenv("JAILER_PATH", filepath.Join(root, "missing-jailer"))
		err := enableJail(m, root, root)
		if err == nil || !strings.Contains(err.Error(), "WORKER_JAILER="+mode) {
			t.Fatalf("mode %s: err = %v", mode, err)
		}
	}
}
