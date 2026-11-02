package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
)

// With no token configured the worker's preview proxy refuses everything
// instead of running open; with one, only the exact token passes (on to a
// sandbox port that has nothing listening here).
func TestWorkerHTTPAuthFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		configured, presented string
		want                  int
	}{
		{"", "", http.StatusUnauthorized},
		{"", "anything", http.StatusUnauthorized},
		{"worker-secret", "", http.StatusUnauthorized},
		{"worker-secret", "worker-secreT", http.StatusUnauthorized},
		{"worker-secret", "worker-secret-and-more", http.StatusUnauthorized},
		{"worker-secret", "worker-secret", http.StatusBadGateway},
	} {
		server := NewServer(&fakeSessionService{}, tc.configured)
		server.dialer = fixedDialer{address: "127.0.0.1:1"}
		req := httptest.NewRequest(http.MethodGet, plane.RouteSandboxPrefix+"sandbox-1/ports/3000/", nil)
		if tc.presented != "" {
			req.Header.Set(plane.AuthHeader, tc.presented)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("configured %q, presented %q: status %d, want %d", tc.configured, tc.presented, rec.Code, tc.want)
		}
	}
}

func TestWorkerGRPCAuthFailsClosedWithoutAToken(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(workerTokenMetadata, ""))
	info := &grpc.UnaryServerInfo{FullMethod: workerv1.WorkerTerminalService_OpenTerminal_FullMethodName}
	handler := func(context.Context, any) (any, error) { return "ok", nil }
	if _, err := UnaryTokenAuth("")(ctx, nil, info, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unary with no configured token: %v", err)
	}
	stream := &fakeServerStream{ctx: ctx}
	err := StreamTokenAuth("")(nil, stream, &grpc.StreamServerInfo{}, func(any, grpc.ServerStream) error { return nil })
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("stream with no configured token: %v", err)
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *fakeServerStream) Context() context.Context { return s.ctx }
