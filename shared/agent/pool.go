// Package agent is how the control plane and the orchestrator reach workers:
// the worker's gRPC API (api/worker/v1) over one shared connection per worker.
package agent

import (
	"errors"
	"fmt"
	"sync"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"

	"google.golang.org/grpc"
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
	options := append(rpc.DialOptions(workerTokenMetadata, p.token), grpc.WithDefaultCallOptions(
		grpc.MaxCallRecvMsgSize(plane.MaxMessageBytes),
		grpc.MaxCallSendMsgSize(plane.MaxMessageBytes),
	))
	conn, err := grpc.NewClient(address, options...)
	if err != nil {
		return nil, fmt.Errorf("create worker connection %s: %w", address, err)
	}
	p.conns[address] = conn
	return conn, nil
}

// workerAddress is the host:port of a worker's registered endpoint URL.
func workerAddress(endpoint string) (string, error) {
	address, err := rpc.Address(endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid private worker endpoint: %w", err)
	}
	return address, nil
}
