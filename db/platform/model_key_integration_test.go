package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// A model grant pins the sandbox to a saved key, the relay reads it back,
// and a grant naming no key unpins it; none of it moves updated_at (the
// lost list's window). Runs on the disposable database of the move tests.
func TestSandboxModelKeyPin(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	owner := uuid.NewString()
	id := addOwnedSandbox(t, pool, owner, "", "running")
	if _, err := pool.Exec(ctx, `UPDATE sandboxes SET updated_at='2026-12-01T00:00:00Z' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	read := func() ModelSandboxRef {
		t.Helper()
		ref, ok, err := client.ModelSandbox(ctx, id)
		if err != nil || !ok {
			t.Fatalf("ModelSandbox(%s) = ok %v, err %v", id, ok, err)
		}
		return ref
	}

	if got := read(); got.ID != id || got.State != "running" || got.UserID != owner || got.ModelKeyID != "" {
		t.Fatalf("new sandbox read as %+v, want it unpinned", got)
	}
	key := uuid.NewString()
	if err := client.SetSandboxModelKey(ctx, id, key); err != nil {
		t.Fatal(err)
	}
	if got := read().ModelKeyID; got != key {
		t.Fatalf("pinned to %q, want %q", got, key)
	}
	other := uuid.NewString()
	if err := client.SetSandboxModelKey(ctx, id, other); err != nil {
		t.Fatal(err)
	}
	if got := read().ModelKeyID; got != other {
		t.Fatalf("re-pinned to %q, want %q", got, other)
	}
	if err := client.SetSandboxModelKey(ctx, id, ""); err != nil {
		t.Fatal(err)
	}
	if got := read().ModelKeyID; got != "" {
		t.Fatalf("a grant naming no key left the pin %q", got)
	}
	var updated time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM sandboxes WHERE id=$1`, id).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	if !updated.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("pinning moved updated_at to %v", updated)
	}

	// Only the canonical lowercase form is a key id (the handler checks the
	// same before it gets here).
	for _, bad := range []string{"not-a-key", strings.ToUpper(key)} {
		if err := client.SetSandboxModelKey(ctx, id, bad); err == nil {
			t.Fatalf("key id %q was stored", bad)
		}
	}
	if got := read().ModelKeyID; got != "" {
		t.Fatalf("a refused pin left %q", got)
	}
	missing := uuid.NewString()
	if err := client.SetSandboxModelKey(ctx, missing, key); !errors.Is(err, orchestrator.ErrSandboxNotFound) {
		t.Fatalf("pinning an unknown sandbox: %v, want ErrSandboxNotFound", err)
	}
	if _, ok, err := client.ModelSandbox(ctx, missing); ok || err != nil {
		t.Fatalf("unknown sandbox: ok %v, err %v", ok, err)
	}
	if _, ok, err := client.ModelSandbox(ctx, "not-a-sandbox"); ok || err != nil {
		t.Fatalf("malformed sandbox id: ok %v, err %v", ok, err)
	}
}
