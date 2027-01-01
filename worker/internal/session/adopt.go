package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// Moving sandboxes between workers. A paused sandbox whose worker is
// unavailable resumes on another worker of the same runtime class: that worker
// adopts it from its durable checkpoint (Adopt). The worker it left drops its
// stale copy when the orchestrator says so (Release), and never deletes the
// checkpoint, which the new worker now owns (expirePaused).

// ErrNotOwner is what the exit hook returns when the orchestrator refuses a
// worker's report because the sandbox is no longer placed on it.
var ErrNotOwner = errors.New("sandbox is placed on another worker")

// SetRuntimeClass sets what this worker's memory snapshots are tied to
// (template.RuntimeClass: architecture|CPU|Firecracker release). Checkpoints
// record it; Adopt refuses a checkpoint of other hardware, or of a release
// this worker neither runs nor kept.
func (m *Manager) SetRuntimeClass(class string) {
	m.runtimeClass = class
}

// runtimeClassFor is this host's runtime class with Firecracker release
// version: what a snapshot that release takes here is tied to.
func (m *Manager) runtimeClassFor(version string) string {
	i := strings.LastIndex(m.runtimeClass, "|")
	if version == "" || i < 0 {
		return m.runtimeClass
	}
	return m.runtimeClass[:i+1] + version
}

// firecrackerVersionOf is the Firecracker release in a runtime class.
func firecrackerVersionOf(class string) string {
	if i := strings.LastIndex(class, "|"); i >= 0 {
		return class[i+1:]
	}
	return ""
}

// restorableVersion is the Firecracker release that restores a snapshot of
// class here: on this hardware, the current release or one this host kept.
func (m *Manager) restorableVersion(class string) (string, bool) {
	version := firecrackerVersionOf(class)
	if m.runtimeClass == "" || version == "" || m.runtimeClassFor(version) != class {
		return "", false
	}
	if version == m.vmManager.CurrentVersion() || slices.Contains(m.vmManager.RetainedVersions(), version) {
		return version, true
	}
	return "", false
}

// Adopt takes over a sandbox this worker does not hold, from its durable
// checkpoint, and resumes it: one moving here from another worker, or one
// whose local copy this worker dropped. adoption is what the database knows;
// the checkpoint adds the environment and the exact rootfs. On failure nothing
// is left behind on this worker, and the checkpoint is untouched.
//
// The session is recorded, locked, before anything is read: a Pause or a
// Resume for it waits for the adoption instead of finding nothing.
func (m *Manager) Adopt(ctx context.Context, sessionID string, adoption plane.Adoption) error {
	if m.checkpointReader == nil {
		return errors.New("adopt sandbox: durable checkpoints are disabled on this worker")
	}
	now := time.Now()
	createdAt := adoption.CreatedAt
	if createdAt.IsZero() || createdAt.After(now) {
		createdAt = now
	}
	sess := &Session{
		ID:              sessionID,
		UserID:          adoption.UserID,
		Image:           adoption.Image,
		BillingModel:    adoption.BillingModel,
		VCPUs:           adoption.VCPUs,
		MemoryMB:        adoption.MemoryMB,
		DiskGB:          adoption.DiskGB,
		Internet:        adoption.Internet,
		IdleTimeout:     time.Duration(adoption.IdleTimeoutS) * time.Second,
		MaxLifetime:     time.Duration(adoption.MaxLifetimeS) * time.Second,
		PausedRetention: time.Duration(adoption.PausedRetentionS) * time.Second,
		CreatedAt:       createdAt,
		LastUsed:        now,
		State:           StatePaused,
		PausedAt:        now,
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	// Usage on this worker starts now (the sandbox's earlier life was metered
	// where it ran), set before the meter ticker can see the session.
	m.meterMu.Lock()
	m.meterLast[sessionID] = now
	m.meterMu.Unlock()
	if err := m.store.Add(sess); err != nil {
		m.forgetMeter(sessionID)
		return fmt.Errorf("adopt sandbox: %w", err)
	}
	fail := func(err error) error {
		if sess.State == StateActive {
			// Started, then failed (its report): see resumeLocked. Left for the
			// orchestrator's cleanup to pause.
			return fmt.Errorf("adopt sandbox: %w", err)
		}
		if current, ok := m.store.Get(sessionID); ok && current == sess {
			m.detachLocked(sess)
		}
		sess.State = StateLost
		m.dropFiles(sess)
		return fmt.Errorf("adopt sandbox: %w", err)
	}

	description, err := m.checkpointReader.Describe(ctx, sessionID, "")
	if err != nil {
		return fail(fmt.Errorf("read checkpoint: %w", err))
	}
	if err := description.Adoptable(); err != nil {
		return fail(err)
	}
	version, ok := m.restorableVersion(description.RuntimeClass)
	if !ok {
		return fail(fmt.Errorf("checkpoint was taken on %q, this worker is %q (keeping %v)",
			description.RuntimeClass, m.runtimeClass, m.vmManager.RetainedVersions()))
	}
	if r := description.Resources; r.VCPUs != adoption.VCPUs || r.MemoryMB != adoption.MemoryMB || r.DiskGB != adoption.DiskGB {
		return fail(fmt.Errorf("checkpoint is %dvcpu/%dMB/%dGB, the sandbox %dvcpu/%dMB/%dGB",
			r.VCPUs, r.MemoryMB, r.DiskGB, adoption.VCPUs, adoption.MemoryMB, adoption.DiskGB))
	}
	if adoption.Image != "" && description.Image.Name != adoption.Image {
		return fail(fmt.Errorf("checkpoint is image %q, the sandbox %q", description.Image.Name, adoption.Image))
	}
	sess.Image = description.Image.Name
	sess.Env = description.Env
	sess.CheckpointRef = description.ManifestKey
	sess.FirecrackerVersionAtPause = version

	if err := m.resumeLocked(ctx, sess); err != nil {
		return fail(err)
	}
	// Destroy doesn't wait on the session lock: one that ran meanwhile took the
	// session out of the store, and the VM just started must not outlive it.
	if current, ok := m.store.Get(sessionID); !ok || current != sess {
		m.stopUntrackedLocked(ctx, sess)
		return fmt.Errorf("adopt sandbox: session %s was destroyed while being adopted", sessionID)
	}
	slog.Info("sandbox adopted", "session_id", sessionID, "from_worker_id", adoption.FromWorkerID,
		"image", description.Image.Name, "image_version", description.Image.Version, "checkpoint", description.ManifestKey)
	return nil
}

// stopUntrackedLocked stops a VM the orchestrator doesn't place here (its
// "active" report was refused, or the session was destroyed while starting)
// and drops the local copy. The sandbox's state is in its durable checkpoint,
// which stays; a resume through the orchestrator adopts it again.
func (m *Manager) stopUntrackedLocked(ctx context.Context, sess *Session) {
	slog.Warn("stopping a sandbox VM this worker does not own", "session_id", sess.ID)
	m.stopLogs(sess.ID)
	if sess.VsockConn != nil {
		sess.VsockConn.Close()
		sess.VsockConn = nil
	}
	if sess.VM != nil {
		m.unbindVM(sess.VM.ID)
		if err := m.vmManager.TeardownKeepDisk(ctx, sess.VM.ID); err != nil {
			slog.Error("stop untracked sandbox VM failed", "session_id", sess.ID, "vm_id", sess.VM.ID, "err", err)
		}
		sess.VM = nil
	}
	if sess.Cgroup != nil {
		sess.Cgroup.Destroy()
		sess.Cgroup = nil
	}
	if current, ok := m.store.Get(sess.ID); ok && current == sess {
		m.detachLocked(sess)
	}
	sess.State = StateLost
	m.dropFiles(sess)
}

// Release drops a paused sandbox that moved to another worker: its local
// files and record go, its durable checkpoint (now the new worker's) stays,
// and nothing is reported. A sandbox that isn't paused here is left alone.
func (m *Manager) Release(sessionID string) error {
	sess, ok := m.store.Get(sessionID)
	if !ok {
		return nil
	}
	// Busy (a resume or an adoption holds it): the next inventory retries.
	// Waiting here would stall the heartbeat loop that calls this.
	if !sess.mu.TryLock() {
		return fmt.Errorf("release session %s: it is busy; will retry", sessionID)
	}
	if sess.State != StatePaused {
		state := sess.State
		sess.mu.Unlock()
		return fmt.Errorf("release session %s: it is %s here, not paused", sessionID, state)
	}
	m.detachLocked(sess)
	sess.mu.Unlock()
	m.dropFiles(sess)
	slog.Info("released sandbox that moved to another worker", "session_id", sessionID)
	return nil
}

// detachLocked takes the session out of the store; called with sess.mu held,
// it leaves the session lost so a caller that waited on the lock finds it gone.
func (m *Manager) detachLocked(sess *Session) {
	m.slotBindMu.Lock()
	if current, ok := m.store.Get(sess.ID); ok && current == sess {
		m.store.Delete(sess.ID)
	}
	m.revokeSlotGrants(sess.ID)
	m.slotBindMu.Unlock()
	sess.State = StateLost
}

func (m *Manager) dropFiles(sess *Session) {
	m.cleanupPausedFiles(sess)
	m.persistManifest()
	m.forgetMeter(sess.ID)
}

// expirePaused deletes a paused sandbox whose time is up (pause retention or
// max lifetime). Unlike Destroy it reports first: if the sandbox moved to
// another worker, the orchestrator refuses (ErrNotOwner) and only the local
// copy goes, never the checkpoint the new worker owns. If the report fails
// for another reason nothing is deleted, and the next reaper pass retries.
func (m *Manager) expirePaused(ctx context.Context, sessionID string) error {
	sess, ok := m.store.Get(sessionID)
	if !ok {
		return nil
	}
	sess.mu.Lock()
	if sess.State != StatePaused {
		sess.mu.Unlock()
		return nil // resumed meanwhile; the reaper decides again next pass
	}
	m.meterSession(sess, StatePaused, time.Now())
	err := m.notifyExit(sess, exitreason.From(ctx))
	if err != nil && !errors.Is(err, ErrNotOwner) {
		sess.mu.Unlock()
		return fmt.Errorf("report expired paused session %s: %w", sessionID, err)
	}
	m.stopLogs(sessionID)
	m.detachLocked(sess)
	sess.mu.Unlock()
	m.dropFiles(sess)
	if err != nil {
		slog.Warn("expired paused sandbox is placed on another worker; dropped only the local copy",
			"session_id", sessionID, "err", err)
		return nil
	}
	m.purgeCheckpoints(sessionID)
	slog.Info("expired paused session destroyed", "session_id", sessionID)
	return nil
}
