package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

const (
	adoptSandboxID = "5f0c8b52-6a39-4b7e-9d0e-3f2a1c4b5d6e"
	adoptClass     = "amd64|Xeon 8375C|Firecracker v1.7.0"
	adoptRelease   = "Firecracker v1.7.0"
)

// fakeCheckpoints is a durable checkpoint store holding one sandbox.
type fakeCheckpoints struct {
	mu          sync.Mutex
	description checkpoint.Description
	describeErr error
	restored    int
	deleted     []string
}

func (f *fakeCheckpoints) Save(context.Context, checkpoint.Input) (string, error) { return "", nil }

func (f *fakeCheckpoints) DeleteSandbox(_ context.Context, id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return 1, nil
}

func (f *fakeCheckpoints) deletes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakeCheckpoints) Describe(context.Context, string, string) (checkpoint.Description, error) {
	return f.description, f.describeErr
}

func (f *fakeCheckpoints) Restore(_ context.Context, _ string, _ string, dst checkpoint.RestorePaths) (checkpoint.RestoreResult, error) {
	f.restored++
	for _, name := range []string{dst.Snapshot, dst.Memory, dst.WritableDisk} {
		if err := os.WriteFile(name, []byte("restored"), 0o644); err != nil {
			return checkpoint.RestoreResult{}, err
		}
	}
	return checkpoint.RestoreResult{
		ManifestKey: f.description.ManifestKey,
		Resources:   f.description.Resources,
		Resume:      f.description.Resume,
		Paths:       dst,
		Description: f.description,
	}, nil
}

// rootfsImages resolves every checkpoint's rootfs to one local file.
type rootfsImages struct {
	defaultOnlyImages
	path    string
	ensured []checkpoint.ImageRef
}

func (r *rootfsImages) EnsureRootfs(_ context.Context, ref checkpoint.ImageRef) (string, error) {
	r.ensured = append(r.ensured, ref)
	return r.path, nil
}

func adoptableDescription() checkpoint.Description {
	return checkpoint.Description{
		ManifestKey: "sandbox-checkpoints/" + adoptSandboxID + "/generations/g1/manifest.json",
		Version:     4,
		Resources:   checkpoint.Resources{VCPUs: 2, MemoryMB: 4096, DiskGB: 10},
		// A jailed snapshot on a worker without a jail: the restore fails at
		// once, standing in for any Firecracker failure.
		Resume:       checkpoint.ResumeMetadata{RootfsPath: "/on/the/old/worker/rootfs.ext4", VsockPath: "/v.sock", TapName: "tap0"},
		Env:          map[string]string{"API_KEY": "user-value"},
		Image:        &checkpoint.ImageRef{Name: "agents", Version: "v7", SHA256: strings.Repeat("ab", 32)},
		RuntimeClass: adoptClass,
	}
}

func adoptionFor() plane.Adoption {
	return plane.Adoption{UserID: "user-1", Image: "agents", VCPUs: 2, MemoryMB: 4096, DiskGB: 10,
		CreatedAt: time.Now().Add(-time.Hour), MaxLifetimeS: 86400, FromWorkerID: "worker-a"}
}

func newAdoptTestManager(t *testing.T, store *fakeCheckpoints) (*Manager, *rootfsImages) {
	t.Helper()
	disks, err := writabledisk.NewFilesystem(t.TempDir(), writabledisk.CloneAuto)
	if err != nil {
		t.Fatal(err)
	}
	images := &rootfsImages{path: filepath.Join(t.TempDir(), "rootfs.ext4")}
	vmManager := firecracker.NewFirecrackerManager(t.TempDir(), t.TempDir(), "/bin/true", disks, 4, 4, 0, 0)
	vmManager.SetRuntimes(adoptRelease, nil)
	m := &Manager{
		store:            NewStore(10),
		vmManager:        vmManager,
		images:           images,
		pauseDir:         t.TempDir(),
		manifestPath:     filepath.Join(t.TempDir(), "paused-sessions.json"),
		meterLast:        make(map[string]time.Time),
		meterTotals:      make(map[string]MeterSample),
		checkpoints:      store,
		checkpointReader: store,
		runtimeClass:     adoptClass,
	}
	return m, images
}

// A checkpoint another worker can't safely restore is refused before
// anything is downloaded or recorded.
func TestAdoptRefusesWhatCannotMove(t *testing.T) {
	for name, change := range map[string]func(*checkpoint.Description, *plane.Adoption){
		"older checkpoint": func(d *checkpoint.Description, _ *plane.Adoption) { d.Version = 3 },
		"other CPU": func(d *checkpoint.Description, _ *plane.Adoption) {
			d.RuntimeClass = "amd64|AMD EPYC|Firecracker v1.7.0"
		},
		"no checksum": func(d *checkpoint.Description, _ *plane.Adoption) { d.Image.SHA256 = "" },
		"other size":  func(_ *checkpoint.Description, a *plane.Adoption) { a.MemoryMB = 8192 },
		"other image": func(_ *checkpoint.Description, a *plane.Adoption) { a.Image = "debian" },
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCheckpoints{description: adoptableDescription()}
			adoption := adoptionFor()
			change(&store.description, &adoption)
			m, _ := newAdoptTestManager(t, store)
			if err := m.Adopt(context.Background(), adoptSandboxID, adoption); err == nil {
				t.Fatal("adopted")
			}
			if store.restored != 0 {
				t.Fatal("downloaded a checkpoint it then refused")
			}
			if _, held := m.store.Get(adoptSandboxID); held {
				t.Fatal("a refused sandbox was recorded")
			}
		})
	}
}

func TestAdoptWithoutAClassTakesNothing(t *testing.T) {
	store := &fakeCheckpoints{description: adoptableDescription()}
	m, _ := newAdoptTestManager(t, store)
	m.runtimeClass = ""
	store.description.RuntimeClass = ""
	if err := m.Adopt(context.Background(), adoptSandboxID, adoptionFor()); err == nil {
		t.Fatal("a worker with no runtime class adopted a sandbox")
	}
}

// An adoption whose restore fails leaves nothing on the worker, and never
// touches the checkpoint the sandbox still depends on.
func TestFailedAdoptLeavesNothingBehind(t *testing.T) {
	store := &fakeCheckpoints{description: adoptableDescription()}
	m, images := newAdoptTestManager(t, store)

	err := m.Adopt(context.Background(), adoptSandboxID, adoptionFor())
	if err == nil {
		t.Fatal("adopt succeeded without Firecracker")
	}
	if store.restored != 1 {
		t.Fatalf("checkpoint restored %d times, want 1", store.restored)
	}
	// The old worker's rootfs path doesn't exist here: the rootfs was found by checksum.
	if len(images.ensured) != 1 || images.ensured[0] != *store.description.Image {
		t.Fatalf("ensured rootfs %+v", images.ensured)
	}
	if _, held := m.store.Get(adoptSandboxID); held {
		t.Fatal("a failed adoption stayed recorded")
	}
	if _, err := os.Stat(filepath.Join(m.pauseDir, adoptSandboxID)); !os.IsNotExist(err) {
		t.Fatalf("downloaded snapshot left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.vmManager.WritableDiskRoot(), "writable-"+adoptSandboxID+".ext4")); !os.IsNotExist(err) {
		t.Fatalf("downloaded disk left behind: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // purgeCheckpoints runs in the background
	if deleted := store.deletes(); len(deleted) != 0 {
		t.Fatalf("checkpoint deleted: %v", deleted)
	}
}

func pausedSession(t *testing.T, m *Manager) *Session {
	t.Helper()
	sess := &Session{ID: adoptSandboxID, UserID: "user-1", State: StatePaused, PausedAt: time.Now().Add(-defaultPausedRetention - time.Hour),
		CreatedAt: time.Now().Add(-defaultPausedRetention - 2*time.Hour), WritableDiskPath: filepath.Join(m.vmManager.WritableDiskRoot(), "writable-"+adoptSandboxID+".ext4")}
	if err := os.WriteFile(sess.WritableDiskPath, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.store.Add(sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

// Release drops the local copy of a sandbox that moved, not its checkpoint,
// and reports nothing.
func TestReleaseDropsOnlyTheLocalCopy(t *testing.T) {
	store := &fakeCheckpoints{}
	m, _ := newAdoptTestManager(t, store)
	reported := 0
	m.SetExitHook(func(string, string, string) error { reported++; return nil })
	sess := pausedSession(t, m)

	if err := m.Release(sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, held := m.store.Get(sess.ID); held {
		t.Fatal("released sandbox still recorded")
	}
	if _, err := os.Stat(sess.WritableDiskPath); !os.IsNotExist(err) {
		t.Fatalf("local disk kept: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if deleted := store.deletes(); len(deleted) != 0 || reported != 0 {
		t.Fatalf("deleted %v, reported %d times; want neither", deleted, reported)
	}
	if err := m.Release(sess.ID); err != nil {
		t.Fatalf("second release = %v, want no-op", err)
	}
}

func TestReleaseLeavesARunningSandbox(t *testing.T) {
	m, _ := newAdoptTestManager(t, &fakeCheckpoints{})
	sess := pausedSession(t, m)
	sess.State = StateActive
	if err := m.Release(sess.ID); err == nil {
		t.Fatal("released a running sandbox")
	}
	if _, held := m.store.Get(sess.ID); !held {
		t.Fatal("running sandbox dropped")
	}
}

// The reaper's expiry of a paused sandbox asks first: when it moved, only the
// local copy goes; when the orchestrator can't be reached, nothing does.
func TestExpirePausedDeletesTheCheckpointOnlyAsOwner(t *testing.T) {
	for name, c := range map[string]struct {
		reportErr  error
		wantHeld   bool
		wantPurged bool
	}{
		"owner":       {nil, false, true},
		"moved":       {ErrNotOwner, false, false},
		"unreachable": {errors.New("orchestrator unreachable"), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCheckpoints{}
			m, _ := newAdoptTestManager(t, store)
			m.SetExitHook(func(string, string, string) error { return c.reportErr })
			sess := pausedSession(t, m)

			m.reapOnce(context.Background(), time.Now())

			if _, held := m.store.Get(sess.ID); held != c.wantHeld {
				t.Fatalf("held = %v, want %v", held, c.wantHeld)
			}
			if _, err := os.Stat(sess.WritableDiskPath); os.IsNotExist(err) == c.wantHeld {
				t.Fatalf("local disk exists = %v, want %v", !os.IsNotExist(err), c.wantHeld)
			}
			time.Sleep(50 * time.Millisecond)
			if purged := len(store.deletes()) > 0; purged != c.wantPurged {
				t.Fatalf("checkpoint deleted = %v, want %v", purged, c.wantPurged)
			}
		})
	}
}

// gatedCheckpoints holds Describe until released, to catch an adoption mid-way.
type gatedCheckpoints struct {
	*fakeCheckpoints
	entered chan struct{}
	release chan struct{}
}

func (g *gatedCheckpoints) Describe(ctx context.Context, id, key string) (checkpoint.Description, error) {
	close(g.entered)
	<-g.release
	return g.fakeCheckpoints.Describe(ctx, id, key)
}

// A Pause (the orchestrator's cleanup after its Adopt call gave up) waits for
// the adoption instead of finding nothing and letting the sandbox be resumed
// elsewhere while this worker starts it.
func TestPauseWaitsForAnAdoption(t *testing.T) {
	inner := &fakeCheckpoints{description: adoptableDescription()}
	gated := &gatedCheckpoints{fakeCheckpoints: inner, entered: make(chan struct{}), release: make(chan struct{})}
	m, _ := newAdoptTestManager(t, inner)
	m.checkpointReader = gated

	adopted := make(chan error, 1)
	go func() { adopted <- m.Adopt(context.Background(), adoptSandboxID, adoptionFor()) }()
	<-gated.entered
	paused := make(chan error, 1)
	go func() { paused <- m.Pause(context.Background(), adoptSandboxID) }()
	select {
	case err := <-paused:
		t.Fatalf("pause returned during the adoption: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(gated.release)
	if err := <-adopted; err == nil {
		t.Fatal("adopt succeeded without Firecracker")
	}
	<-paused
	if _, held := m.store.Get(adoptSandboxID); held {
		t.Fatal("failed adoption left the session")
	}
}

// Destroying a copy of a sandbox that moved keeps the checkpoints, which the
// new worker owns; the owner's destroy deletes them.
func TestDestroyKeepsCheckpointsOfAMovedSandbox(t *testing.T) {
	for name, c := range map[string]struct {
		reportErr  error
		wantPurged bool
	}{
		"owner": {nil, true},
		"moved": {ErrNotOwner, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCheckpoints{}
			m, _ := newAdoptTestManager(t, store)
			m.SetExitHook(func(string, string, string) error { return c.reportErr })
			sess := pausedSession(t, m)
			if err := m.Destroy(context.Background(), sess.ID); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if purged := len(store.deletes()) > 0; purged != c.wantPurged {
				t.Fatalf("checkpoint deleted = %v, want %v", purged, c.wantPurged)
			}
		})
	}
}

// A lost or dropped session is never metered again: with its last-meter time
// forgotten, it would be charged from its creation.
func TestLostSessionsAreNotMetered(t *testing.T) {
	m, _ := newAdoptTestManager(t, &fakeCheckpoints{})
	var samples []MeterSample
	m.onMeter = func(s MeterSample) { samples = append(samples, s) }
	sess := &Session{ID: adoptSandboxID, UserID: "user-1", DiskGB: 10, CreatedAt: time.Now().Add(-30 * 24 * time.Hour)}
	m.meterSession(sess, StateLost, time.Now())
	if len(samples) != 0 {
		t.Fatalf("metered a lost session: %+v", samples)
	}
}

// A checkpoint taken by an older Firecracker release this worker kept is
// adopted and restored with that release; one taken by a release it doesn't
// have, or on other hardware, is refused before anything is downloaded.
func TestAdoptAcceptsAKeptRelease(t *testing.T) {
	for name, c := range map[string]struct {
		class    string
		accepted bool
	}{
		"current release":         {adoptClass, true},
		"kept older release":      {"amd64|Xeon 8375C|Firecracker v1.6.0", true},
		"release not kept":        {"amd64|Xeon 8375C|Firecracker v1.5.0", false},
		"kept release, other cpu": {"amd64|EPYC 9V74|Firecracker v1.6.0", false},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCheckpoints{description: adoptableDescription()}
			store.description.RuntimeClass = c.class
			m, _ := newAdoptTestManager(t, store)
			m.vmManager.SetRuntimes(adoptRelease, []firecracker.Runtime{{Version: "Firecracker v1.6.0", Binary: "/bin/true"}})
			err := m.Adopt(context.Background(), adoptSandboxID, adoptionFor())
			if err == nil {
				t.Fatal("adopt succeeded without Firecracker")
			}
			if accepted := store.restored == 1; accepted != c.accepted {
				t.Fatalf("restored = %d (err %v), want accepted=%v", store.restored, err, c.accepted)
			}
		})
	}
}

func TestRuntimeClassForARelease(t *testing.T) {
	m := &Manager{runtimeClass: "amd64|Xeon 8375C|Firecracker v1.18.0"}
	if got := m.runtimeClassFor("Firecracker v1.7.0"); got != "amd64|Xeon 8375C|Firecracker v1.7.0" {
		t.Fatalf("class = %q", got)
	}
	if got := m.runtimeClassFor(""); got != m.runtimeClass {
		t.Fatalf("class for no release = %q", got)
	}
	if got := firecrackerVersionOf("amd64|Xeon 8375C|Firecracker v1.7.0"); got != "Firecracker v1.7.0" {
		t.Fatalf("version = %q", got)
	}
}

// Sessions paused before releases were recorded are stamped with the current
// one when the worker starts, so they keep resuming with it after an upgrade.
func TestRecoveryStampsTheReleaseOnOldPausedSessions(t *testing.T) {
	m, _ := newAdoptTestManager(t, &fakeCheckpoints{})
	// Durable checkpoints keep them recoverable without local files.
	old := &Session{ID: adoptSandboxID, UserID: "user-1", State: StatePaused, PausedAt: time.Now(), CreatedAt: time.Now(),
		CheckpointRef: "sandbox-checkpoints/" + adoptSandboxID + "/generations/g1/manifest.json"}
	stamped := &Session{ID: "6a1d9c63-7b4a-4c8f-9e1f-4a3b2c5d6e7f", UserID: "user-1", State: StatePaused,
		PausedAt: time.Now(), CreatedAt: time.Now(), FirecrackerVersionAtPause: "Firecracker v1.6.0",
		CheckpointRef: "sandbox-checkpoints/6a1d9c63-7b4a-4c8f-9e1f-4a3b2c5d6e7f/generations/g1/manifest.json"}
	if err := writeManifest(m.manifestPath, []*Session{old, stamped}); err != nil {
		t.Fatal(err)
	}
	m.recoverPaused()
	for id, want := range map[string]string{old.ID: adoptRelease, stamped.ID: "Firecracker v1.6.0"} {
		sess, ok := m.store.Get(id)
		if !ok || sess.FirecrackerVersionAtPause != want {
			t.Fatalf("session %s release = %+v, want %q", id, sess, want)
		}
	}
	// And the stamp is written back for the next start.
	again, err := readManifest(m.manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, sess := range again {
		if sess.FirecrackerVersionAtPause == "" {
			t.Fatalf("session %s lost its release in the manifest", sess.ID)
		}
	}
}

// The worker keeps any number of sandboxes: admission bounds the running ones.
func TestStoreWithoutALimit(t *testing.T) {
	store := NewStore(0)
	for i := range 5000 {
		if err := store.Add(&Session{ID: fmt.Sprintf("s-%d", i)}); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if store.Count() != 5000 {
		t.Fatalf("count = %d", store.Count())
	}
}
