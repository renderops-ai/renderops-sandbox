package session

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// grantRecorder is a proxy seen through its keeper and revoker: it holds one
// grant for the test session and records where that grant is bound again.
type grantRecorder struct {
	detached []string
	revoked  []string
	rebound  []int
	held     bool
	err      error // what a rebind returns (e.g. an expired grant)
}

func (r *grantRecorder) keep(id string) func(int) error {
	r.detached = append(r.detached, id)
	if !r.held {
		return nil
	}
	r.held = false
	return func(slot int) error {
		if r.err != nil {
			return r.err
		}
		r.rebound = append(r.rebound, slot)
		return nil
	}
}

func (r *grantRecorder) revoke(id string) { r.revoked = append(r.revoked, id) }

// Pausing detaches the kept grants onto the session, and still runs every
// revoker before the slot is released, instead of dropping the grants.
func TestPauseParksTheGrants(t *testing.T) {
	m, sess, _ := lifetimeTestManager(t)
	proxy := &grantRecorder{held: true}
	m.AddSlotRevoker(proxy.revoke)
	m.AddSlotGrantKeeper(proxy.keep)

	// No idle re-check (zero time). The test VM is not running, so the pause
	// goes no further than the snapshot; the grants were parked before it.
	_ = m.pause(context.Background(), sess.ID, time.Time{})

	if !reflect.DeepEqual(proxy.detached, []string{sess.ID}) || len(proxy.revoked) == 0 || proxy.revoked[0] != sess.ID {
		t.Fatalf("detached %v, revoked %v; want the grant detached and revokers run before the slot is released",
			proxy.detached, proxy.revoked)
	}
}

// A session that runs again gets its parked grants on its slot; one that was
// destroyed meanwhile, or is not running, does not; an expired grant is
// dropped.
func TestRebindParkedGrants(t *testing.T) {
	for name, c := range map[string]struct {
		setup       func(m *Manager, s *Session)
		err         error
		wantRebound []int
		wantKept    bool
	}{
		"resumed on a new slot": {setup: func(_ *Manager, s *Session) { s.VM.Slot = 7 }, wantRebound: []int{7}},
		"destroyed meanwhile":   {setup: func(m *Manager, s *Session) { m.store.Delete(s.ID) }},
		"still paused":          {setup: func(_ *Manager, s *Session) { s.State = StatePaused }, wantKept: true},
		"grant expired":         {setup: func(*Manager, *Session) {}, err: errors.New("grant expired")},
	} {
		t.Run(name, func(t *testing.T) {
			m, sess, _ := lifetimeTestManager(t)
			proxy := &grantRecorder{held: true, err: c.err}
			m.AddSlotGrantKeeper(proxy.keep)
			m.parkSlotGrants(sess)
			c.setup(m, sess)

			m.rebindParkedGrants(sess)

			if !reflect.DeepEqual(proxy.rebound, c.wantRebound) {
				t.Fatalf("rebound on slots %v, want %v", proxy.rebound, c.wantRebound)
			}
			if kept := len(sess.parkedGrants) > 0; kept != c.wantKept {
				t.Fatalf("grants still parked = %v, want %v", kept, c.wantKept)
			}
		})
	}
}

// KeepSlotGrant turns a proxy's Detach and Bind into a keeper: nothing to
// keep without a grant; else the same grant, bound on the slot given.
func TestKeepSlotGrant(t *testing.T) {
	type grant struct{ token string }
	var bound []string
	keep := KeepSlotGrant(
		func(id string) (grant, bool) { return grant{"tok-" + id}, id == "with-grant" },
		func(id string, slot int, g grant) error {
			bound = append(bound, id+"@"+strconv.Itoa(slot)+":"+g.token)
			return nil
		},
	)
	if rebind := keep("no-grant"); rebind != nil {
		t.Fatal("a sandbox without a grant got a rebind")
	}
	rebind := keep("with-grant")
	if rebind == nil {
		t.Fatal("no rebind for a detached grant")
	}
	if err := rebind(4); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bound, []string{"with-grant@4:tok-with-grant"}) {
		t.Fatalf("bound %v", bound)
	}
}
