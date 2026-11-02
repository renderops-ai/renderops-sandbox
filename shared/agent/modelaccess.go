package agent

import (
	"context"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// ModelAccessClient reaches whichever worker a sandbox is placed on.
type ModelAccessClient struct {
	workers *Pool
}

func NewModelAccessClient(workers *Pool) *ModelAccessClient {
	return &ModelAccessClient{workers: workers}
}

func (c *ModelAccessClient) GrantModelAccess(ctx context.Context, endpoint, sandboxID string, req plane.ModelAccessRequest) (plane.ModelAccessResponse, error) {
	return c.workers.Worker(endpoint).GrantModelAccess(ctx, sandboxID, req)
}

func (c *ModelAccessClient) RevokeModelAccess(ctx context.Context, endpoint, sandboxID string) error {
	return c.workers.Worker(endpoint).RevokeModelAccess(ctx, sandboxID)
}
