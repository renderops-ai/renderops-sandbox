package platform

import (
	"context"
)

type KeyResolver interface {
	ResolveKey(keyHash string) (KeyRecord, error)
}

type SessionResolver interface {
	ResolveSession(token string) (SessionRecord, error)
}

type UsageLogger interface {
	InsertUsageLog(ctx context.Context, log UsageLog)
	UpsertSandbox(ctx context.Context, sb Sandbox)
	UpdateSandboxDetails(ctx context.Context, sb Sandbox) error
	UpdateSandboxState(ctx context.Context, id, state string)
	InsertSandboxLog(ctx context.Context, l SandboxLog)
	InsertSandboxRun(ctx context.Context, run SandboxRun)
	InsertAuditEvent(ctx context.Context, event AuditEvent) error
	ListSandboxes(ctx context.Context, userID string) ([]SandboxListItem, error)
	// RunningSandboxes returns the owner's running sandboxes and its limit on
	// them (an account exception, or the policy's).
	RunningSandboxes(ctx context.Context, userID string) (RunningCount, error)
}

type Service interface {
	KeyResolver
	SessionResolver
	UsageLogger
}
