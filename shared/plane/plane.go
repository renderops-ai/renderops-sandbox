// Package plane defines the wire contract between the control plane and host
// agents: routes, auth header, lifecycle states, and request/response types.
// It must import nothing else from the backend so that neither plane pulls in
// the other's runtime (Firecracker/cgroups on one side, Postgres/auth on the
// other).
package plane

// MaxMessageBytes bounds one gRPC message to or from a worker. A command's
// whole output, or a file the dashboard reads or writes, travels in one.
const MaxMessageBytes = 64 << 20

// A worker serves its gRPC API and its HTTP routes on one port
// (DefaultAgentAddr unless configured). Every call presents the worker token:
// the AuthHeader over HTTP, x-worker-token metadata over gRPC.
const (
	DefaultAgentAddr = "127.0.0.1:9876"

	AuthHeader = "X-Worker-Token"

	RouteHealth = "/worker/health"
	// RouteSandboxPrefix is the preview proxy into a sandbox's ports:
	// {id}/ports/{port}/{path}. Sandbox operations are gRPC (api/worker/v1).
	RouteSandboxPrefix = "/worker/sandbox/"

	// RouteModelRelay is the control plane's model relay, called by worker model
	// proxies with the worker token: /internal/model/{provider}/{api path}.
	RouteModelRelay = "/internal/model/"
	// SandboxIDHeader names the sandbox a worker relays a model request for.
	SandboxIDHeader = "X-Sandbox-ID"
)

// DefaultIDEPort is the port a sandbox's IDE (openvscode-server) listens on.
const DefaultIDEPort uint16 = 3001

type IDEInstance struct {
	Port  uint16 `json:"port"`
	State string `json:"state"`
}

// SessionState is a sandbox lifecycle state as it crosses the wire.
type SessionState string

const (
	StateActive SessionState = "active" // live VM holding a slot + RAM
	StatePaused SessionState = "paused" // snapshotted to disk; no live VM, slot/RAM freed
)
