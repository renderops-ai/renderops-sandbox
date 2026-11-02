module github.com/renderops-ai/renderops-sandbox/worker

go 1.25.0

require (
	github.com/Azure/azure-sdk-for-go/sdk/storage/azblob v1.8.0
	github.com/google/uuid v1.6.0
	github.com/soheilhy/cmux v0.1.5
	google.golang.org/grpc v1.83.0
	google.golang.org/protobuf v1.36.11
)

require (
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.22.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.12.0 // indirect
	golang.org/x/net v0.56.0 // indirect
	golang.org/x/text v0.38.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa // indirect
)

require (
	github.com/renderops-ai/renderops-sandbox/shared v0.0.0
	golang.org/x/sys v0.46.0
)

replace github.com/renderops-ai/renderops-sandbox/shared => ../shared
