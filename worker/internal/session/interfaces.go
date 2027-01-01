package session

import (
	"context"
	"time"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"

	"github.com/renderops-ai/renderops-sandbox/shared/executor"
	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
)

// Images are the images the worker serves (content.Images): a VM pool and a
// snapshot template per image and size, by sandboximage.PoolKey.
type Images interface {
	// Pool is nil when the worker doesn't serve the image at the size.
	Pool(key string) *firecracker.VMPool
	// Template is nil when there is none (not served, or booting cold).
	Template(key string) *firecracker.SnapshotTemplate
	// DefaultTemplate is the default image's template at the default size.
	DefaultTemplate() *firecracker.SnapshotTemplate
	Pools() []*firecracker.VMPool
	// TemplateDisks are the templates' golden writable disks.
	TemplateDisks() []string
	// RootfsRef identifies the exact rootfs at path (image's) for a
	// checkpoint; SHA256 is empty while it isn't known yet.
	RootfsRef(image, path string) checkpoint.ImageRef
	// EnsureRootfs returns a local path holding exactly ref's rootfs.
	EnsureRootfs(ctx context.Context, ref checkpoint.ImageRef) (string, error)
}

type Service interface {
	Create(ctx context.Context, userID, billingModel, image string, env map[string]string, vcpus, memoryMB, diskGB int, internet bool, idleTimeout, maxLifetime, pausedRetention time.Duration) (*Session, error)
	CreateWithID(ctx context.Context, sandboxID, userID, billingModel, image string, env map[string]string, vcpus, memoryMB, diskGB int, internet bool, idleTimeout, maxLifetime, pausedRetention time.Duration) (*Session, error)
	Execute(ctx context.Context, sessionID, code, language string, timeoutSec int) (executor.ExecutionResult, error)
	Exec(ctx context.Context, sessionID, command string, timeoutSec int) (executor.ExecutionResult, error)
	OpenTerminal(ctx context.Context, sessionID, terminalID, shell string, columns, rows uint16) error
	CloseTerminal(ctx context.Context, sessionID, terminalID string) error
	AttachTerminal(ctx context.Context, sessionID, terminalID string, stream terminal.Stream) error
	Pause(ctx context.Context, sessionID string) error
	Resume(ctx context.Context, sessionID string) error
	Destroy(ctx context.Context, sessionID string) error
	GetSession(id string) (*Session, bool)
	Stats() map[string]int
}
