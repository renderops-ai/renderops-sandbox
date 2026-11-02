package worker

import "github.com/renderops-ai/renderops-sandbox/worker/internal/modelproxy"

type modelAccessProxy interface {
	Bind(sandboxID string, slot int, grant modelproxy.Grant) error
	Unbind(sandboxID string)
}

// SetModelProxy enables GrantModelAccess and RevokeModelAccess.
func (s *Server) SetModelProxy(proxy *modelproxy.Proxy) {
	s.model = proxy
}
