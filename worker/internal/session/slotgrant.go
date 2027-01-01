package session

import (
	"fmt"
	"log/slog"
)

// Slot grants bind a worker-side proxy (git, model inference) to a sandbox's
// network slot so the guest can reach it on its gateway without holding a
// credential. A grant must never stay bound to a slot the sandbox gave up:
// slots are reused. A pausing sandbox gives up its slot, so its grants are
// detached first and kept on the session (parkSlotGrants); a resume binds them
// to its new slot (rebindParkedGrants), so an agent running across the pause
// keeps its access.

// AddSlotRevoker is configured before serving requests. revoke drops any
// grant a proxy has bound to the sandbox's slot. Every revoker runs before
// the slot is released on pause and destroy, so a reused slot never inherits
// another sandbox's grant.
func (m *Manager) AddSlotRevoker(revoke func(string)) {
	m.slotGrantMu.Lock()
	defer m.slotGrantMu.Unlock()
	m.slotRevokers = append(m.slotRevokers, revoke)
}

// AddSlotGrantKeeper is configured before serving requests, for a proxy whose
// grants survive a pause. keep detaches the sandbox's grant (closing its
// listener, like a revoker) and returns a function that binds the same grant
// on a slot again, or nil when there was none. See KeepSlotGrant.
func (m *Manager) AddSlotGrantKeeper(keep func(sandboxID string) (rebind func(slot int) error)) {
	m.slotGrantMu.Lock()
	defer m.slotGrantMu.Unlock()
	m.slotKeepers = append(m.slotKeepers, keep)
}

// KeepSlotGrant makes a slot grant keeper of a proxy's Detach and Bind.
func KeepSlotGrant[G any](detach func(sandboxID string) (G, bool), bind func(sandboxID string, slot int, grant G) error) func(string) func(int) error {
	return func(sandboxID string) func(int) error {
		grant, ok := detach(sandboxID)
		if !ok {
			return nil
		}
		return func(slot int) error { return bind(sandboxID, slot, grant) }
	}
}

// parkSlotGrants detaches the grants the keepers hold for a pausing session
// onto it (in memory only: they carry tokens, so never the manifest), then
// revokes anything else bound to its slot. Called with sess.mu held, before
// the slot is released.
func (m *Manager) parkSlotGrants(sess *Session) {
	m.slotGrantMu.RLock()
	keepers := m.slotKeepers
	m.slotGrantMu.RUnlock()
	for _, keep := range keepers {
		if rebind := keep(sess.ID); rebind != nil {
			sess.parkedGrants = append(sess.parkedGrants, rebind)
		}
	}
	m.revokeSlotGrants(sess.ID)
}

// rebindParkedGrants binds a session's parked grants to its slot once it runs
// again: after a resume, or when a pause did not happen. A grant that expired
// meanwhile is dropped (whoever granted it grants again). Called with sess.mu
// held; under slotBindMu, like BindSlotGrant, so a concurrent Destroy either
// revokes after it or has removed the session first.
func (m *Manager) rebindParkedGrants(sess *Session) {
	if len(sess.parkedGrants) == 0 || sess.State != StateActive || sess.VM == nil || sess.VM.Slot < 0 {
		return
	}
	parked := sess.parkedGrants
	sess.parkedGrants = nil
	m.slotBindMu.Lock()
	defer m.slotBindMu.Unlock()
	if current, ok := m.store.Get(sess.ID); !ok || current != sess {
		return
	}
	for _, rebind := range parked {
		if err := rebind(sess.VM.Slot); err != nil {
			slog.Info("grant not restored after pause", "session_id", sess.ID, "slot", sess.VM.Slot, "err", err)
		}
	}
}

func (m *Manager) revokeSlotGrants(id string) {
	m.slotGrantMu.RLock()
	revokers := m.slotRevokers
	m.slotGrantMu.RUnlock()
	for _, revoke := range revokers {
		revoke(id)
	}
}

// BindSlotGrant calls bind with the sandbox's current network slot while it is
// active. It holds the session lock (serializing with pause, which revokes
// under that lock) and slotBindMu (serializing with destroy, which removes the
// session and revokes under it), so a grant can never be bound to a slot that
// is being released. It waits for a running exec to finish.
func (m *Manager) BindSlotGrant(id string, bind func(slot int) error) error {
	sess, ok := m.store.Get(id)
	if !ok {
		return fmt.Errorf("session %s %w", id, ErrNotFound)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	m.slotBindMu.Lock()
	defer m.slotBindMu.Unlock()
	if current, ok := m.store.Get(id); !ok || current != sess {
		return fmt.Errorf("session %s %w", id, ErrNotFound)
	}
	if sess.State != StateActive || sess.VM == nil || sess.VM.Slot < 0 {
		return fmt.Errorf("session %s is not active", id)
	}
	return bind(sess.VM.Slot)
}
