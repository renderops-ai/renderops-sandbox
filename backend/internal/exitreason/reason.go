// Package exitreason carries trusted lifecycle causes between internal planes,
// in a context and as a gRPC request field. Public callers cannot select a
// cause; the public delete handler sets Deleted.
package exitreason

import "context"

const (
	Unknown       = "unknown"
	Deleted       = "deleted"
	MaxLifetime   = "max_lifetime"
	PausedExpired = "paused_expired"
)

type key struct{}

func Valid(reason string) bool {
	switch reason {
	case Unknown, Deleted, MaxLifetime, PausedExpired:
		return true
	}
	return false
}

func With(ctx context.Context, reason string) context.Context {
	if !Valid(reason) {
		reason = Unknown
	}
	return context.WithValue(ctx, key{}, reason)
}

func From(ctx context.Context) string {
	reason, _ := ctx.Value(key{}).(string)
	if !Valid(reason) {
		return Unknown
	}
	return reason
}
