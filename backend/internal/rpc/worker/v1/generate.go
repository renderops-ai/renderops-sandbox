// Package workerv1 is the generated code for the worker's gRPC API
// (api/worker/v1). Regenerate it from backend/ with `go generate ./internal/rpc/...`
// (needs protoc, protoc-gen-go and protoc-gen-go-grpc on PATH).
package workerv1

//go:generate sh -c "cd ../../../.. && protoc -I . --go_out=. --go_opt=module=backend --go-grpc_out=. --go-grpc_opt=module=backend api/worker/v1/terminal.proto api/worker/v1/sandbox.proto"
