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

func TestEnsureRootfsFetchesMissingVersions(t *testing.T) {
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
	// Alpine versions are published by the workers that run them, so another
	// worker fetches them like any image.
	alpine := checkpoint.ImageRef{Name: "alpine", Version: "0f3c2a1", SHA256: strings.Repeat("cd", 32)}
	if path, err := catalog.ensure(ctx, alpine); err != nil || path != "/images/alpine/0f3c2a1/rootfs.ext4" {
		t.Fatalf("ensure alpine = %q, %v", path, err)
	}
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v7"}); err == nil {
		t.Fatal("ensured a rootfs without a checksum")
	}
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "alpine", SHA256: strings.Repeat("ef", 32)}); err == nil {
		t.Fatal("ensured a rootfs without a version to fetch")
	}

	catalog.fetch = func(context.Context, extraImage) (string, error) { return "", errors.New("not in the store") }
	if _, err := catalog.ensure(ctx, checkpoint.ImageRef{Name: "agents", Version: "v8", SHA256: strings.Repeat("ef", 32)}); err == nil {
		t.Fatal("a failed fetch was ensured")
	}
}

// A worker publishes the rootfs it serves once: the release is immutable,
// and readers get the rootfs back exactly.
func TestPublishOwnRootfs(t *testing.T) {
	ctx := context.Background()
	store, err := template.NewLocalStore(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "versions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rootfs-0f3c2a1.ext4")
	content := append([]byte("alpine"), make([]byte, 1<<20)...)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	sum, _ := template.SHA256File(path)
	puts := 0
	catalog := newRootfsCatalog()
	catalog.publish = func(ctx context.Context, img extraImage, p string) error {
		puts++
		return publishImageRootfs(ctx, store, img, p)
	}
	catalog.publishAll(ctx, []published{{image: "alpine", path: path}})
	catalog.publishAll(ctx, []published{{image: "alpine", path: path}}) // again: already there

	if got := catalog.ref("alpine", path); got != (checkpoint.ImageRef{Name: "alpine", Version: "0f3c2a1", SHA256: sum}) {
		t.Fatalf("ref = %+v", got)
	}
	keys, err := store.List(ctx, "rootfs-release/alpine/0f3c2a1/")
	if err != nil || len(keys) != 2 {
		t.Fatalf("published %v (%v), want rootfs.ext4 and SHA256SUMS", keys, err)
	}
	// Another worker downloads it through the same path as pinned images.
	fetched, err := fetchImageRootfs(ctx, template.NewCompressedStore(store), t.TempDir(),
		extraImage{Name: "alpine", Version: "0f3c2a1", SHA256: sum})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := template.SHA256File(fetched); got != sum {
		t.Fatalf("fetched sha256 %s, want %s", got, sum)
	}
	if puts != 2 {
		t.Fatalf("publish called %d times", puts)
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

// A rootfs that can't be hashed is given up on, not hashed again and again.
func TestUnhashableRootfsIsNotRetried(t *testing.T) {
	hashes := 0
	catalog := newRootfsCatalog()
	catalog.hash = func(string) (string, error) { hashes++; return "", errors.New("unreadable") }
	catalog.publish = func(context.Context, extraImage, string) error {
		t.Fatal("published a rootfs without a checksum")
		return nil
	}
	done := make(chan struct{})
	go func() {
		catalog.publishAll(context.Background(), []published{{image: "alpine", path: "/versions/rootfs-1.ext4"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publishAll kept waiting on a rootfs that can't be hashed")
	}
	catalog.ref("alpine", "/versions/rootfs-1.ext4")
	time.Sleep(20 * time.Millisecond)
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	if hashes != 1 {
		t.Fatalf("hashed %d times, want 1", hashes)
	}
}
