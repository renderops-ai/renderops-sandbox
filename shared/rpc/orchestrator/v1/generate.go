// Package orchestratorv1 is the generated code for the orchestrator's gRPC API
// (api/orchestrator/v1). Regenerate it from shared/ with
// `go generate ./rpc/...` (needs protoc, protoc-gen-go and
// protoc-gen-go-grpc on PATH).
package orchestratorv1

//go:generate sh -c "cd ../../.. && protoc -I . --go_out=. --go_opt=module=github.com/renderops-ai/renderops-sandbox/shared --go-grpc_out=. --go-grpc_opt=module=github.com/renderops-ai/renderops-sandbox/shared api/orchestrator/v1/orchestrator.proto"
