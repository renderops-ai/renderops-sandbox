package middleware_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/middleware"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// An API request's id reaches the orchestrator: the control plane's HTTP
// middleware sends it as rpc.RequestIDMetadata with every gRPC call made for
// the request. (The orchestrator reading that key into its logs is
// TestGRPCRequestID, in the orchestrator module.)
func TestAPIRequestIDReachesTheOrchestrator(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 1)
	capture := func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		seen <- strings.Join(metadata.ValueFromIncomingContext(ctx, rpc.RequestIDMetadata), ",")
		return handler(ctx, request)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(capture))
	orchestratorv1.RegisterOrchestratorSandboxServiceServer(server, orchestratorv1.UnimplementedOrchestratorSandboxServiceServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client := orchestrator.NewClient("http://"+listener.Addr().String(), "control-secret")
	t.Cleanup(func() { _ = client.Close() })
	api := httptest.NewServer(middleware.Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = client.Placement(r.Context(), "sandbox-1") // Unimplemented: only the request id matters
	})))
	t.Cleanup(api.Close)

	response, err := http.Get(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	want := response.Header.Get("X-Request-ID")
	select {
	case got := <-seen:
		if want == "" || got != want {
			t.Fatalf("orchestrator request id = %q, want the API request's %q", got, want)
		}
	default:
		t.Fatal("the call never reached the orchestrator")
	}
}
