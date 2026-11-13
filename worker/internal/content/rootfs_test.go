package content

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
)

// A rootfs whose checksum isn't known yet is reported without one (so pausing
// never waits on hashing) and hashed in the background.
func TestRootfsRefHashesInTheBackground(t *testing.T) {
	path := filepath.Join(t.TempDir(), "versions", "rootfs-20261101.ext4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("alpine rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, err := template.SHA256File(path)
	if err != nil {
		t.Fatal(err)
	}
	catalog := newRootfsCatalog()
	first := catalog.ref("alpine", path)
	if first.Name != "alpine" || first.Version != "20261101" {
		t.Fatalf("first ref = %+v", first)
	}
	deadline := time.Now().Add(5 * time.Second)
	for catalog.ref("alpine", path).SHA256 == "" {
		if time.Now().After(deadline) {
			t.Fatal("rootfs never hashed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := catalog.ref("alpine", path); got.SHA256 != want {
		t.Fatalf("sha256 = %s, want %s", got.SHA256, want)
	}
	// Another worker's checkpoint naming this checksum finds the local file.
	local, err := catalog.ensure(context.Background(), checkpoint.ImageRef{Name: "alpine", Version: "20261101", SHA256: want})
	if err != nil || local != path {
		t.Fatalf("ensure = %q, %v; want %q", local, err, path)
	}
}

func TestEnsureRootfsFetchesOnlyPinnedImages(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	var fetched []extraImage
	catalog := newRootfsCatalog()
	catalog.fetch = func(_ context.Context, img extraImage) (string, error) {
		fetched = append(fetched, img)
		return "/images/" + img.Name + "/" + img.Version + "/rootfs.ext4", nil
	}
	ctx := context.Background()

	path, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v7", SHA256: sum})
	if err != nil || path != "/images/agents/v7/rootfs.ext4" {
		t.Fatalf("ensure = %q, %v", path, err)
	}
	if len(fetched) != 1 || fetched[0] != (extraImage{Name: "agents", Version: "v7", SHA256: sum}) {
		t.Fatalf("fetched %+v", fetched)
	}
	// Known now: no second download.
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v7", SHA256: sum}); err != nil || len(fetched) != 1 {
		t.Fatalf("second ensure = %v after %d fetches", err, len(fetched))
	}
	// The default image's versions are not in Blob.
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "alpine", Version: "old", SHA256: strings.Repeat("cd", 32)}); err == nil {
		t.Fatal("ensured an alpine version this worker doesn't have")
	}
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v7"}); err == nil {
		t.Fatal("ensured a rootfs without a checksum")
	}

	catalog.fetch = func(context.Context, extraImage) (string, error) { return "", errors.New("checksum mismatch") }
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v8", SHA256: strings.Repeat("ef", 32)}); err == nil {
		t.Fatal("a failed fetch was ensured")
	}
}

func TestVersionFromPath(t *testing.T) {
	for _, c := range []struct{ image, path, want string }{
		{"agents", "/data/images/agents/agents-2026-abc/rootfs.ext4", "agents-2026-abc"},
		{"alpine", "/opt/renderops/worker/assets/rootfs/versions/rootfs-20261101.ext4", "20261101"},
		{"alpine", "/opt/renderops/worker/assets/rootfs/rootfs-alpine.ext4", "alpine"},
		{"debian", "/somewhere/else.ext4", ""},
	} {
		if got := versionFromPath(c.image, c.path); got != c.want {
			t.Errorf("versionFromPath(%q, %q) = %q, want %q", c.image, c.path, got, c.want)
		}
	}
}
