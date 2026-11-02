package worker

import "github.com/renderops-ai/renderops-sandbox/worker/internal/gitproxy"

type gitAccessProxy interface {
	Bind(sandboxID string, slot int, grant gitproxy.Grant) error
	Unbind(sandboxID string)
}

// gitSlotBinder runs a bind against a sandbox's live network slot without
// racing pause or destroy (see session.Manager.BindSlotGrant).
type gitSlotBinder interface {
	BindSlotGrant(id string, bind func(slot int) error) error
}

// SetGitProxy enables GrantGitAccess and RevokeGitAccess.
func (s *Server) SetGitProxy(proxy *gitproxy.Proxy) {
	s.git = proxy
}
