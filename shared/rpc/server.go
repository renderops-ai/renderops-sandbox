// Package rpc holds what the platform's gRPC services and clients share; the
// generated APIs are in its subpackages (worker/v1, orchestrator/v1).
package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"runtime/debug"

	"github.com/soheilhy/cmux"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RecoverUnary turns a panic in a call into an Internal error for that call.
// Unlike net/http, grpc-go does not recover a handler's panic: it would end
// the whole process, and every call in flight with it.
func RecoverUnary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (response any, err error) {
		defer recoverInto(info.FullMethod, &err)
		return handler(ctx, request)
	}
}

// RecoverStream is RecoverUnary for streaming calls.
func RecoverStream() grpc.StreamServerInterceptor {
	return func(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer recoverInto(info.FullMethod, &err)
		return handler(service, stream)
	}
}

func recoverInto(method string, err *error) {
	if recovered := recover(); recovered != nil {
		slog.Error("gRPC call panicked", "method", method, "panic", recovered, "stack", string(debug.Stack()))
		*err = status.Error(codes.Internal, "internal error")
	}
}

// ListenerClosed reports whether a server's Serve error only means its
// listener was closed on shutdown: a cmux listener closes when the port's
// other server shuts down.
func ListenerClosed(err error) bool {
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, cmux.ErrServerClosed) ||
		errors.Is(err, cmux.ErrListenerClosed) ||
		errors.Is(err, grpc.ErrServerStopped)
}
