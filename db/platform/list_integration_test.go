package platform

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// GET /session lists live sandboxes, and a lost one only for a day after it
// was lost; never destroyed ones, nor anyone else's. Runs on the disposable
// database of the move tests (moveTestClient).
func TestListSandboxesShowsLostOnesForADay(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	owner := uuid.NewString()
	paused := addOwnedSandbox(t, pool, owner, "", "paused")
	lostToday := addOwnedSandbox(t, pool, owner, "", "lost")
	lostLastWeek := addOwnedSandbox(t, pool, owner, "", "lost")
	addOwnedSandbox(t, pool, owner, "", "destroyed")
	addOwnedSandbox(t, pool, uuid.NewString(), "", "lost")
	for id, age := range map[string]string{lostToday: "23 hours", lostLastWeek: "7 days"} {
		if _, err := pool.Exec(ctx, `UPDATE sandboxes SET updated_at=now()-$2::interval WHERE id=$1`, id, age); err != nil {
			t.Fatal(err)
		}
	}

	items, err := client.ListSandboxes(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.ID)
	}
	want := []string{paused, lostToday}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("listed %v, want the paused one and the one lost today %v", got, want)
	}
}
