package session

import (
	"context"
	"errors"
	"testing"
)

// Every way to reach a sandbox the worker does not hold fails with
// ErrNotFound: the worker reports it to callers as not found, and a destroy
// of it releases the sandbox's reservation.
func TestUnknownSandboxIsNotFound(t *testing.T) {
	m := &Manager{store: NewStore(10)}
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"exec": func() error {
			_, err := m.Exec(ctx, "missing", "true", 5)
			return err
		},
		"exec with options": func() error {
			_, err := m.ExecWithOptions(ctx, "missing", "true", 5, ExecOptions{ActiveOnly: true})
			return err
		},
		"run": func() error {
			_, err := m.Execute(ctx, "missing", "1", "python", 5)
			return err
		},
		"pause":   func() error { return m.Pause(ctx, "missing") },
		"resume":  func() error { return m.Resume(ctx, "missing") },
		"destroy": func() error { return m.Destroy(ctx, "missing") },
		"bind slot grant": func() error {
			return m.BindSlotGrant("missing", func(int) error { return nil })
		},
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: error = %v, want ErrNotFound", name, err)
		}
	}
}
