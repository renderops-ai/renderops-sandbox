package rpc

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A call that panics fails alone; the process and other calls go on.
func TestRecoverTurnsAPanicIntoAnError(t *testing.T) {
	unary := &grpc.UnaryServerInfo{FullMethod: "/svc/Method"}
	_, err := RecoverUnary()(context.Background(), nil, unary, func(context.Context, any) (any, error) {
		panic("boom")
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("unary panic: %v, want Internal", err)
	}
	stream := &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}
	err = RecoverStream()(nil, nil, stream, func(any, grpc.ServerStream) error { panic("boom") })
	if status.Code(err) != codes.Internal {
		t.Fatalf("stream panic: %v, want Internal", err)
	}
	if _, err := RecoverUnary()(context.Background(), nil, unary, func(context.Context, any) (any, error) { return "ok", nil }); err != nil {
		t.Fatalf("a call that does not panic: %v", err)
	}
}
