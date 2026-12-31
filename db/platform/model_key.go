package platform

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// ModelSandboxRef is what the model relay needs of a sandbox on every model
// call: who owns it, whether it is active, and the saved key its model grant
// is pinned to.
type ModelSandboxRef struct {
	ID     string
	State  string
	UserID string
	// ModelKeyID is the secrets.id the current model grant named; "" when it
	// named none, and each call goes to the first key that saved its model.
	ModelKeyID string
}

// ModelSandbox reads one sandbox for the model relay. ok=false when no row
// matches; a malformed id matches none and never reaches the database.
func (c *Client) ModelSandbox(ctx context.Context, id string) (ModelSandboxRef, bool, error) {
	key, ok := sandboxKey(id)
	if !ok {
		return ModelSandboxRef{}, false, nil
	}
	var ref ModelSandboxRef
	err := c.pool.QueryRow(ctx, `SELECT id::text, state, user_id::text, COALESCE(model_key_id::text, '') FROM sandboxes WHERE id=$1::uuid`, key).
		Scan(&ref.ID, &ref.State, &ref.UserID, &ref.ModelKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelSandboxRef{}, false, nil
	}
	if err != nil {
		return ModelSandboxRef{}, false, fmt.Errorf("get sandbox for the model relay: %w", err)
	}
	return ref, true, nil
}

// SetSandboxModelKey pins the sandbox's model grant to the saved key keyID
// (a secrets.id), or unpins it when keyID is "". It leaves updated_at alone:
// a grant is not a change to the sandbox (the lost list's window reads it).
// orchestrator.ErrSandboxNotFound when no sandbox has that id.
func (c *Client) SetSandboxModelKey(ctx context.Context, sandboxID, keyID string) error {
	key, ok := sandboxKey(sandboxID)
	if !ok {
		return orchestrator.ErrSandboxNotFound
	}
	var pin *string
	if keyID != "" {
		k, ok := uuidKey(keyID)
		if !ok {
			return fmt.Errorf("pin sandbox %s to a model key: %q is not a key id", sandboxID, keyID)
		}
		pin = &k
	}
	tag, err := c.pool.Exec(ctx, `UPDATE sandboxes SET model_key_id=$2::uuid WHERE id=$1::uuid`, key, pin)
	if err != nil {
		return fmt.Errorf("pin sandbox %s to a model key: %w", sandboxID, err)
	}
	if tag.RowsAffected() == 0 {
		return orchestrator.ErrSandboxNotFound
	}
	return nil
}
