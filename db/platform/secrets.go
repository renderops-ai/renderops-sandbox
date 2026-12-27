package platform

import (
	"context"
	"fmt"
)

// StoredSecret is one model key a user saved on the Secrets page (a
// connection: one provider key, or one Azure AI Foundry resource), still
// encrypted. A user can save several of a kind.
type StoredSecret struct {
	ID   string
	Kind string
	// Name is the user's name for it, "" when unnamed.
	Name string
	// Ciphertext decrypts with internal/secrets and Kind.
	Ciphertext string
}

// ProviderSecrets returns the model keys userID saved of the given kinds,
// oldest first; none for a malformed user id or no kinds.
func (c *Client) ProviderSecrets(ctx context.Context, userID string, kinds []string) ([]StoredSecret, error) {
	key, ok := uuidKey(userID)
	if !ok || len(kinds) == 0 {
		return nil, nil
	}
	rows, err := c.pool.Query(ctx, `
		SELECT id::text, kind, coalesce(name, ''), ciphertext
		FROM secrets
		WHERE user_id = $1::uuid AND kind = ANY($2)
		ORDER BY created_at, id`, key, kinds)
	if err != nil {
		return nil, fmt.Errorf("load provider secrets: %w", err)
	}
	defer rows.Close()
	var out []StoredSecret
	for rows.Next() {
		var s StoredSecret
		if err := rows.Scan(&s.ID, &s.Kind, &s.Name, &s.Ciphertext); err != nil {
			return nil, fmt.Errorf("read provider secret: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read provider secrets: %w", err)
	}
	return out, nil
}
