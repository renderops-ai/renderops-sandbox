// Package orchestratorv1 is the generated code for the orchestrator's gRPC API
// (api/orchestrator/v1). Regenerate it from backend/ with
// `go generate ./internal/rpc/...` (needs protoc, protoc-gen-go and
// protoc-gen-go-grpc on PATH).
package orchestratorv1

//go:generate sh -c "cd ../../../.. && protoc -I . --go_out=. --go_opt=module=backend --go-grpc_out=. --go-grpc_opt=module=backend api/orchestrator/v1/orchestrator.proto"
