// Package workerv1 is the generated code for the worker's gRPC API
// (api/worker/v1). Regenerate it from shared/ with `go generate ./rpc/...`
// (needs protoc, protoc-gen-go and protoc-gen-go-grpc on PATH).
package workerv1

//go:generate sh -c "cd ../../.. && protoc -I . --go_out=. --go_opt=module=github.com/renderops-ai/renderops-sandbox/shared --go-grpc_out=. --go-grpc_opt=module=github.com/renderops-ai/renderops-sandbox/shared api/worker/v1/terminal.proto api/worker/v1/sandbox.proto"
