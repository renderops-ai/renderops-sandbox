package template

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// TestS3StoreAgainstABucket runs the store against a real bucket, under a
// prefix it removes. Set S3_TEST_BUCKET (and S3_TEST_REGION, default us-east-1).
func TestS3StoreAgainstABucket(t *testing.T) {
	bucket := os.Getenv("S3_TEST_BUCKET")
	if bucket == "" {
		t.Skip("set S3_TEST_BUCKET to run against a real bucket")
	}
	region := os.Getenv("S3_TEST_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	store, err := NewS3Store(ctx, region, bucket)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "test/s3store-" + uuid.NewString() + "/"
	t.Cleanup(func() {
		keys, _ := store.List(context.Background(), prefix)
		for _, key := range keys {
			_ = store.Delete(context.Background(), key)
		}
	})

	if _, err := store.Get(ctx, prefix+"missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get of a missing key = %v, want ErrNotFound", err)
	}
	if _, exists, err := store.Stat(ctx, prefix+"missing"); err != nil || exists {
		t.Fatalf("stat of a missing key = %v, %v", exists, err)
	}

	small := []byte("hello")
	if err := store.Put(ctx, prefix+"small", bytes.NewReader(small)); err != nil {
		t.Fatal(err)
	}
	// Bigger than one part: the multipart path, as a rootfs takes.
	big := make([]byte, s3PartSize+3*1024*1024)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, prefix+"dir/big", io.NopCloser(bytes.NewReader(big))); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]byte{prefix + "small": small, prefix + "dir/big": big} {
		size, exists, err := store.Stat(ctx, key)
		if err != nil || !exists || size != int64(len(want)) {
			t.Fatalf("stat %s = %d, %v, %v", key, size, exists, err)
		}
		r, err := store.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("get %s: %d bytes, %v", key, len(got), err)
		}
	}
	keys, err := store.List(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{prefix + "dir/big", prefix + "small"}) {
		t.Fatalf("list = %v", keys)
	}
	if err := store.Delete(ctx, prefix+"small"); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, prefix+"small"); err != nil {
		t.Fatalf("second delete = %v, want success", err)
	}
	if _, exists, _ := store.Stat(ctx, prefix+"small"); exists {
		t.Fatal("deleted key still exists")
	}
}
