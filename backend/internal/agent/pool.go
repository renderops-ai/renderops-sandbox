// Package agent is how the control plane and the orchestrator reach workers:
// the worker's gRPC API (api/worker/v1) over one shared connection per worker.
package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"backend/internal/plane"
	workerv1 "backend/internal/rpc/worker/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

const workerTokenMetadata = "x-worker-token"

// Pool holds one gRPC connection per worker, opened on first use and shared by
// every call to that worker, sandbox calls and terminals alike. HTTP/2 carries
// any number of concurrent calls on it, so load never opens more connections.
// Every call presents the worker token. A Pool is safe for concurrent use.
type Pool struct {
	token  string
	mu     sync.Mutex
	conns  map[string]*grpc.ClientConn // by worker address (host:port)
	closed bool
}

var errPoolClosed = errors.New("worker connection pool is closed")

func NewPool(workerToken string) *Pool {
	return &Pool{token: workerToken, conns: make(map[string]*grpc.ClientConn)}
}

// Worker returns a client for the worker at endpoint, its registered URL
// (http://host:port). Every call of a client for an unusable endpoint fails.
func (p *Pool) Worker(endpoint string) *Client {
	conn, err := p.conn(endpoint)
	if err != nil {
		return &Client{err: err}
	}
	return &Client{api: workerv1.NewWorkerSandboxServiceClient(conn)}
}

// Close closes every worker connection; calls through the pool fail after.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var errs []error
	for address, conn := range p.conns {
		if err := conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close worker connection %s: %w", address, err))
		}
		delete(p.conns, address)
	}
	return errors.Join(errs...)
}

func (p *Pool) conn(endpoint string) (*grpc.ClientConn, error) {
	address, err := workerAddress(endpoint)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errPoolClosed
	}
	if conn := p.conns[address]; conn != nil {
		return conn, nil
	}
	conn, err := grpc.NewClient(address,
		// Plaintext on the private network, as before; the token
		// authenticates each call.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(workerToken(p.token)),
		// Ping an idle connection so a dead worker is noticed before a call
		// waits on it. Workers allow a ping every 10 s.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: 30 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true,
		}),
		// Reconnect to a restarted worker within seconds. gRPC's default
		// backoff grows to 2 minutes, and while it waits every call fails at
		// once as unreachable.
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay: 250 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second,
			},
			MinConnectTimeout: 5 * time.Second,
		}),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(plane.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(plane.MaxMessageBytes),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker connection %s: %w", address, err)
	}
	p.conns[address] = conn
	return conn, nil
}

// workerAddress is the host:port of a worker's registered endpoint URL; a URL
// without a port means 80, as it did for HTTP.
func workerAddress(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() == "" {
		return "", fmt.Errorf("invalid private worker endpoint %q", endpoint)
	}
	if parsed.Port() == "" {
		return net.JoinHostPort(parsed.Hostname(), "80"), nil
	}
	return parsed.Host, nil
}

// workerToken presents the worker token on every call, once: the worker
// refuses a call that carries it twice.
type workerToken string

func (t workerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{workerTokenMetadata: string(t)}, nil
}

// RequireTransportSecurity is false: the connection is plaintext on the
// private network.
func (workerToken) RequireTransportSecurity() bool { return false }
