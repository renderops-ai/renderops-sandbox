package rpc

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// RequestIDMetadata is the metadata key that carries the id of the API request
// a call is made for: the control plane sends it, and the services the call
// reaches log with the same id.
const RequestIDMetadata = "x-request-id"

// DialOptions are the options of a long-lived connection to an internal
// service on the private network, carrying every call to it: plaintext, the
// caller's token on each call (as metadata key), keepalive pings, and
// reconnects within seconds.
func DialOptions(key, token string) []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(tokenCredentials{key: key, token: token}),
		// Ping an idle connection so a dead service is noticed before a call
		// waits on it. Servers allow a ping every 10 s.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: 30 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true,
		}),
		// Reconnect to a restarted service within seconds. gRPC's default
		// backoff grows to 2 minutes, and while it waits every call fails at
		// once as unreachable.
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay: 250 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second,
			},
			MinConnectTimeout: 5 * time.Second,
		}),
	}
}

// Invoke runs one call to service within timeout (or ctx's earlier deadline).
// A call cut short by its own deadline or cancellation fails with that context
// error; any other failure goes through mapErr, which turns the call's status
// into the errors its callers act on.
func Invoke[Response any](ctx context.Context, service string, timeout time.Duration, call func(context.Context) (Response, error), mapErr func(error) error) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := call(ctx)
	if err == nil {
		return response, nil
	}
	var zero Response
	if ctx.Err() != nil {
		return zero, fmt.Errorf("%s call: %w", service, ctx.Err())
	}
	return zero, mapErr(err)
}

// Address is the host:port of a service's http:// URL; a URL without a port
// means 80, as it did for HTTP.
func Address(serviceURL string) (string, error) {
	parsed, err := url.Parse(serviceURL)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() == "" {
		return "", fmt.Errorf("not an http:// service URL: %q", serviceURL)
	}
	if parsed.Port() == "" {
		return net.JoinHostPort(parsed.Hostname(), "80"), nil
	}
	return parsed.Host, nil
}

// tokenCredentials presents a token on every call, once: services refuse a
// call that carries it twice.
type tokenCredentials struct {
	key, token string
}

func (c tokenCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{c.key: c.token}, nil
}

// RequireTransportSecurity is false: the connection is plaintext on the
// private network.
func (tokenCredentials) RequireTransportSecurity() bool { return false }
