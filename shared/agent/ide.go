package agent

import (
	"context"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// IDEClient starts a sandbox's browser IDE on whichever worker it is placed on.
type IDEClient struct {
	workers *Pool
}

func NewIDEClient(workers *Pool) *IDEClient {
	return &IDEClient{workers: workers}
}

func (c *IDEClient) StartIDE(ctx context.Context, endpoint, sandboxID string) (plane.IDEInstance, error) {
	return c.workers.Worker(endpoint).StartIDE(ctx, sandboxID)
}
