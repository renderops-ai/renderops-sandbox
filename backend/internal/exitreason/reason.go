// Package exitreason carries trusted lifecycle causes between internal planes.
// Public callers cannot select a cause; the public delete handler sets Deleted.
package exitreason

import (
	"context"
	"errors"
	"net/http"
)

const (
	Header        = "X-Spawn-Exit-Reason"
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

// Send never copies an arbitrary inbound header. Only trusted context values
// cross the private HTTP boundary; an absent value preserves older callers.
func Send(request *http.Request) {
	if reason, ok := request.Context().Value(key{}).(string); ok && Valid(reason) {
		request.Header.Set(Header, reason)
	}
}

// Receive is ONLY for authenticated internal handlers, never a public API.
func Receive(request *http.Request) (context.Context, error) {
	reason := request.Header.Get(Header)
	if reason == "" {
		return request.Context(), nil
	}
	if !Valid(reason) {
		return nil, errors.New("invalid sandbox exit reason")
	}
	return With(request.Context(), reason), nil
}
