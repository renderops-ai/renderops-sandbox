package platform

import (
	"context"
	"errors"
	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type exitTx struct {
	pgx.Tx
	worker          *string
	state           string
	commits, events int
	auditArgs       []any
	failAudit       bool
}
type exitRow struct{ tx *exitTx }

func (r exitRow) Scan(dest ...any) error {
	values := []any{r.tx.worker, 2, 4096, 20, r.tx.state, "11111111-1111-4111-8111-111111111111"}
	for i, v := range values {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(v))
	}
	return nil
}
func (tx *exitTx) QueryRow(context.Context, string, ...any) pgx.Row { return exitRow{tx} }
func (tx *exitTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(query, "INSERT INTO audit_events") {
		if tx.failAudit {
			return pgconn.CommandTag{}, errors.New("audit write failed")
		}
		tx.events++
		tx.auditArgs = args
	} else {
		tx.state = args[1].(string)
		tx.worker = nil
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}
func (tx *exitTx) Commit(context.Context) error { tx.commits++; return nil }

func TestTerminalStateAndReasonRecordedOnce(t *testing.T) {
	worker := "worker-1"
	tx := &exitTx{worker: &worker, state: "active"}
	ctx := exitreason.With(context.Background(), exitreason.MaxLifetime)
	if err := releasePlacementTx(ctx, tx, "sandbox-1", worker, "destroyed"); err != nil {
		t.Fatal(err)
	}
	if tx.events != 1 || tx.commits != 1 || tx.auditArgs[2] != exitreason.MaxLifetime {
		t.Fatal("missing cause or commit")
	}
	if err := releasePlacementTx(exitreason.With(ctx, exitreason.Deleted), tx, "sandbox-1", "", "destroyed"); err != nil {
		t.Fatal(err)
	}
	if tx.events != 1 || tx.auditArgs[2] != exitreason.MaxLifetime {
		t.Fatal("retry duplicated or overwrote first cause")
	}
}

func TestAuditFailureDoesNotCommitTerminalState(t *testing.T) {
	tx := &exitTx{state: "active", failAudit: true}
	if err := releasePlacementTx(context.Background(), tx, "sandbox-1", "", "destroyed"); err == nil || tx.commits != 0 {
		t.Fatal("committed without audit event")
	}
}

func TestExitRequiresAssignedWorker(t *testing.T) {
	worker := "worker-1"
	tx := &exitTx{worker: &worker, state: "active"}
	err := releasePlacementTx(context.Background(), tx, "sandbox-1", "wrong-worker", "destroyed")
	if !errors.Is(err, orchestrator.ErrInvalidState) || tx.commits != 0 || tx.events != 0 {
		t.Fatal("unauthorized worker release", err)
	}
}

func TestNonterminalReleaseDoesNotCreateExit(t *testing.T) {
	worker := "worker-1"
	tx := &exitTx{worker: &worker, state: "active"}
	if err := releasePlacementTx(context.Background(), tx, "sandbox-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if tx.events != 0 {
		t.Fatal("placement release became a sandbox exit")
	}
}
