package worker

import "backend/internal/modelproxy"

type modelAccessProxy interface {
	Bind(sandboxID string, slot int, grant modelproxy.Grant) error
	Unbind(sandboxID string)
}

// SetModelProxy enables GrantModelAccess and RevokeModelAccess.
func (s *Server) SetModelProxy(proxy *modelproxy.Proxy) {
	s.model = proxy
}
