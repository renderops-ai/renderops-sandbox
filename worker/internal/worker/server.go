package worker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"
)

// Server runs the worker's sandbox operations (sandbox_ops.go), which its
// gRPC API serves, and serves the HTTP routes that carry other traffic: the
// health check and the preview proxy into a sandbox's ports. The control plane
// and orchestrator call it; users never reach it directly.
type Server struct {
	svc       session.Service
	token     string
	admission *Admission
	draining  atomic.Bool
	dialer    namespaceDialer
	git       gitAccessProxy   // nil until SetGitProxy
	model     modelAccessProxy // nil until SetModelProxy
	adopting  keyedMutex       // one adoption decision per sandbox at a time
}

// NewServer builds a worker server without local admission control. token is
// the internal shared secret callers must present.
func NewServer(svc session.Service, token string) *Server {
	return &Server{svc: svc, token: token, dialer: systemNamespaceDialer{}}
}

func NewServerWithAdmission(svc session.Service, token string, admission *Admission) *Server {
	return &Server{svc: svc, token: token, admission: admission, dialer: systemNamespaceDialer{}}
}

// BeginDrain immediately rejects new sandbox creates while allowing lifecycle
// operations for existing sandboxes to finish during graceful shutdown.
func (s *Server) BeginDrain() {
	s.draining.Store(true)
}

// Handler returns the worker's HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(plane.RouteHealth, s.health)
	mux.HandleFunc(plane.RouteSandboxPrefix, s.authed(s.sandboxPort)) // /{id}/ports/{port}/{path}
	return mux
}

// authed enforces the internal shared token before dispatching. It fails
// closed: with no token configured, every request is refused.
func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !tokenMatches(r.Header.Get(plane.AuthHeader), s.token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid or missing worker token")
			return
		}
		next(w, r)
	}
}

// tokenMatches compares a presented worker token with the configured one in
// constant time. An empty configured token matches nothing.
func tokenMatches(provided, expected string) bool {
	return expected != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	status := "ok"
	if s.draining.Load() {
		status = "draining"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status, "role": "worker"})
}

// sandboxPort routes /worker/sandbox/{id}/ports/{port}/{path} to the preview
// proxy.
func (s *Server) sandboxPort(w http.ResponseWriter, r *http.Request) {
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, plane.RouteSandboxPrefix), "/")
	port, ok := strings.CutPrefix(rest, "ports/")
	if id == "" || !ok {
		writeErr(w, http.StatusNotFound, "not_found", "unknown worker route")
		return
	}
	s.portProxy(w, r, id, port)
}

type portTargetResolver interface {
	ResolvePortTarget(string) (int, error)
}

func (s *Server) portProxy(w http.ResponseWriter, r *http.Request, sandboxID, rest string) {
	portText, upstreamPath, _ := strings.Cut(rest, "/")
	parsedPort, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || parsedPort == 0 {
		writeErr(w, http.StatusBadRequest, "invalid_preview_port", "port must be between 1 and 65535")
		return
	}
	resolver, ok := s.svc.(portTargetResolver)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "preview_unavailable", "worker preview proxy is unavailable")
		return
	}
	slot, err := resolver.ResolvePortTarget(sandboxID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "sandbox_not_found", "sandbox is not active")
		return
	}
	if upstreamPath == "" {
		upstreamPath = "/"
	} else {
		upstreamPath = "/" + upstreamPath
	}
	address := net.JoinHostPort("172.16.0.2", portText)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return s.dialer.DialContext(ctx, slot, address)
	}
	originalHost := r.Header.Get("X-Forwarded-Host")
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL = &url.URL{
				Scheme: "http", Host: address, Path: upstreamPath,
				RawQuery: request.In.URL.RawQuery,
			}
			request.Out.Host = originalHost
			request.Out.Header.Del(plane.AuthHeader)
			request.SetXForwarded()
			request.Out.Header.Set("X-Forwarded-Host", originalHost)
			request.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		Transport: transport, FlushInterval: -1,
		ErrorHandler: func(response http.ResponseWriter, _ *http.Request, proxyErr error) {
			writeErr(response, http.StatusBadGateway, "preview_upstream_unavailable", fmt.Sprintf("sandbox port %d is unavailable", parsedPort))
		},
	}
	proxy.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, plane.ErrorResponse{Code: code, Error: msg})
}
