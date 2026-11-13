package checkpoint

import (
	"context"
	"maps"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A version 4 checkpoint carries what another worker needs to adopt the
// sandbox, and Describe reads it without downloading anything.
func TestCheckpointRecordsWhatAdoptionNeeds(t *testing.T) {
	ctx := context.Background()
	store := newRecordingStore()
	writer, err := NewWriter(store, "sandbox-checkpoints")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := NewReader(store, "sandbox-checkpoints")
	if err != nil {
		t.Fatal(err)
	}
	sandboxID := uuid.NewString()
	dir := t.TempDir()
	env := map[string]string{"API_KEY": "user-value", "MODE": "dev"}
	image := ImageRef{Name: "agents", Version: "agents-202611011702-7a97b6a", SHA256: strings.Repeat("ab", 32)}
	manifestKey, err := writer.Save(ctx, Input{
		SandboxID: sandboxID, VCPUs: 2, MemoryMB: 4096, DiskGB: 10,
		RootfsPath: "/data/images/agents/v1/rootfs.ext4", VsockPath: "/v.sock", TapName: "tap0",
		SnapshotPath: writeTestFile(t, dir, "snap", "vm-state"), MemoryPath: writeTestFile(t, dir, "mem", "guest-memory"),
		WritableDiskPath: writeTestFile(t, dir, "disk", "disk-data"),
		Env:              env, Image: image, RuntimeClass: "amd64|Xeon 8375C|Firecracker v1.7.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	reads := len(store.objects)

	description, err := reader.Describe(ctx, sandboxID, "")
	if err != nil {
		t.Fatal(err)
	}
	if description.ManifestKey != manifestKey || description.Version != 4 {
		t.Fatalf("described %s v%d, want %s v4", description.ManifestKey, description.Version, manifestKey)
	}
	if !maps.Equal(description.Env, env) || description.Image == nil || *description.Image != image ||
		description.RuntimeClass != "amd64|Xeon 8375C|Firecracker v1.7.0" {
		t.Fatalf("description = %+v", description)
	}
	if description.Resources != (Resources{VCPUs: 2, MemoryMB: 4096, DiskGB: 10}) {
		t.Fatalf("resources = %+v", description.Resources)
	}
	if err := description.Adoptable(); err != nil {
		t.Fatalf("a v4 checkpoint is not adoptable: %v", err)
	}
	if len(store.objects) != reads {
		t.Fatal("Describe wrote to the store")
	}

	restored, err := reader.Restore(ctx, sandboxID, "", RestorePaths{
		Snapshot: filepath.Join(dir, "r-snap"), Memory: filepath.Join(dir, "r-mem"), WritableDisk: filepath.Join(dir, "r-disk"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(restored.Description.Env, env) || restored.Description.Image == nil {
		t.Fatalf("restore lost the adoption metadata: %+v", restored.Description)
	}
	assertFileContent(t, filepath.Join(dir, "r-mem"), []byte("guest-memory"))
}

// Checkpoints that can't say exactly what they run on stay with their worker.
func TestAdoptableNeedsTheExactRootfsAndClass(t *testing.T) {
	full := Description{Version: 4, Image: &ImageRef{Name: "alpine", SHA256: strings.Repeat("0", 64)}, RuntimeClass: "c"}
	if err := full.Adoptable(); err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]Description{
		"version 3":   {Version: 3, Image: full.Image, RuntimeClass: "c"},
		"no image":    {Version: 4, RuntimeClass: "c"},
		"no checksum": {Version: 4, Image: &ImageRef{Name: "alpine"}, RuntimeClass: "c"},
		"no class":    {Version: 4, Image: full.Image},
	} {
		if d.Adoptable() == nil {
			t.Errorf("%s: adoptable", name)
		}
	}
}

// Version 3 checkpoints (before adoption) still restore.
func TestReaderStillReadsVersion3(t *testing.T) {
	ctx := context.Background()
	sandboxID := uuid.NewString()
	base := path.Join("sandbox-checkpoints", sandboxID, "generations", "g1")
	recording := newRecordingStore()
	snapshot := putTestArtifact(t, recording, path.Join(base, "vmstate.snap"), []byte("state"))
	memory := putTestChunk(t, recording, path.Join("sandbox-checkpoints", sandboxID, "memory-chunks", "m0"), 0, []byte("memory"))
	disk := putTestChunk(t, recording, path.Join("sandbox-checkpoints", sandboxID, "disk-chunks", "d0"), 0, []byte("disk"))
	manifest := map[string]any{
		"version": 3, "sandbox_id": sandboxID, "generation": "g1",
		"resources":     Resources{VCPUs: 1, MemoryMB: 1024, DiskGB: 1},
		"snapshot":      snapshot,
		"writable_disk": WritableDisk{LogicalSizeBytes: 4, ChunkSizeBytes: defaultChunkSize, Chunks: []DiskChunk{disk}},
		"memory_chunks": WritableDisk{LogicalSizeBytes: 6, ChunkSizeBytes: defaultChunkSize, Chunks: []DiskChunk{memory}},
	}
	putTestJSON(t, recording, path.Join(base, "manifest.json"), manifest)
	putTestJSON(t, recording, path.Join("sandbox-checkpoints", sandboxID, "latest.json"),
		activePointer{Version: 3, SandboxID: sandboxID, Generation: "g1", ManifestKey: path.Join(base, "manifest.json")})

	reader, err := NewReader(recording, "sandbox-checkpoints")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	result, err := reader.Restore(ctx, sandboxID, "", RestorePaths{
		Snapshot: filepath.Join(dir, "snap"), Memory: filepath.Join(dir, "mem"), WritableDisk: filepath.Join(dir, "disk"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Description.Version != 3 || result.Description.Adoptable() == nil {
		t.Fatalf("v3 description = %+v", result.Description)
	}
	assertFileContent(t, filepath.Join(dir, "mem"), []byte("memory"))
}
