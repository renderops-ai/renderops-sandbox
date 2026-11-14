package uploads

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestS3BlobsAgainstABucket signs real URLs and uses them like the CLI and
// the guest do. Set UPLOADS_S3_TEST_BUCKET (and UPLOADS_S3_TEST_REGION).
func TestS3BlobsAgainstABucket(t *testing.T) {
	bucket := os.Getenv("UPLOADS_S3_TEST_BUCKET")
	if bucket == "" {
		t.Skip("set UPLOADS_S3_TEST_BUCKET to run against a real bucket")
	}
	region := os.Getenv("UPLOADS_S3_TEST_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	blobs, err := NewS3Blobs(ctx, region, bucket)
	if err != nil {
		t.Fatal(err)
	}
	name := "test/uploads-" + uuid.NewString() + "/archive.tar.gz"
	t.Cleanup(func() { _ = blobs.Delete(context.Background(), name) })

	if _, exists, err := blobs.Size(ctx, name); err != nil || exists {
		t.Fatalf("size before upload = %v, %v", exists, err)
	}
	putURL, err := blobs.PutURL(name, time.Now().Add(PutTTL))
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("spawn"), 1000)
	req, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader(body))
	// What older clients still send for Azure: S3 must not mind it.
	req.Header.Set("x-ms-blob-type", "BlockBlob")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status %d", resp.StatusCode)
	}
	if size, exists, err := blobs.Size(ctx, name); err != nil || !exists || size != int64(len(body)) {
		t.Fatalf("size = %d, %v, %v", size, exists, err)
	}
	getURL, err := blobs.GetURL(name, time.Now().Add(GetTTL))
	if err != nil {
		t.Fatal(err)
	}
	got, err := http.Get(getURL)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if got.StatusCode != http.StatusOK || !bytes.Equal(data, body) {
		t.Fatalf("GET status %d, %d bytes", got.StatusCode, len(data))
	}
	// A read URL never writes, a write URL never reads.
	if r, err := http.Get(putURL); err == nil {
		r.Body.Close()
		if r.StatusCode == http.StatusOK {
			t.Fatal("the write URL can read")
		}
	}
	older, err := blobs.ListOlder(ctx, "test/", time.Now().Add(time.Minute))
	if err != nil || !slices.Contains(older, name) {
		t.Fatalf("list older = %v, %v", older, err)
	}
	if newer, _ := blobs.ListOlder(ctx, "test/", time.Now().Add(-time.Hour)); slices.Contains(newer, name) {
		t.Fatal("a new upload listed as older than an hour ago")
	}
	if err := blobs.Delete(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Delete(ctx, name); err != nil {
		t.Fatalf("second delete = %v", err)
	}
}
