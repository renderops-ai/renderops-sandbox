package platform

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A user's saved model keys, several of a kind, come back oldest first, only
// theirs and only of the kinds asked for. Runs on the disposable database of
// the move tests (moveTestClient).
func TestProviderSecretsListsEveryKeyOldestFirst(t *testing.T) {
	c, pool := moveTestClient(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		CREATE TABLE secrets(id uuid PRIMARY KEY, user_id uuid NOT NULL, kind text NOT NULL, name text,
			keys jsonb NOT NULL DEFAULT '[]'::jsonb, ciphertext text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	user, other := uuid.NewString(), uuid.NewString()
	add := func(owner, kind, name, ciphertext, age string) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO secrets(id, user_id, kind, name, ciphertext, created_at)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, now() - $6::interval)`, id, owner, kind, name, ciphertext, age); err != nil {
			t.Fatal(err)
		}
		return id
	}
	newer := add(user, "azure_foundry", "eu", "c-eu", "1 hour")
	older := add(user, "azure_foundry", "calciumate", "c-calc", "2 days")
	direct := add(user, "anthropic", "", "c-direct", "3 hours")
	add(user, "openai", "", "c-openai", "4 days")        // another kind
	add(other, "azure_foundry", "", "c-other", "5 days") // another user

	got, err := c.ProviderSecrets(ctx, user, []string{"anthropic", "azure_foundry"})
	if err != nil {
		t.Fatal(err)
	}
	want := []StoredSecret{
		{ID: older, Kind: "azure_foundry", Name: "calciumate", Ciphertext: "c-calc"},
		{ID: direct, Kind: "anthropic", Name: "", Ciphertext: "c-direct"},
		{ID: newer, Kind: "azure_foundry", Name: "eu", Ciphertext: "c-eu"},
	}
	if len(got) != len(want) {
		t.Fatalf("secrets = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("secret %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if none, err := c.ProviderSecrets(ctx, "not-a-uuid", []string{"anthropic"}); err != nil || none != nil {
		t.Fatalf("malformed user = %+v, %v", none, err)
	}
	if none, err := c.ProviderSecrets(ctx, user, nil); err != nil || none != nil {
		t.Fatalf("no kinds = %+v, %v", none, err)
	}
}
