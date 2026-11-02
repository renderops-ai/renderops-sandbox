module github.com/renderops-ai/renderops-sandbox/control-plane

go 1.25.0

require (
	github.com/Azure/azure-sdk-for-go/sdk/storage/azblob v1.8.0
	github.com/coder/websocket v1.8.15
	github.com/google/uuid v1.6.0
	github.com/jackc/pgx/v5 v5.10.0 // indirect
	github.com/soheilhy/cmux v0.1.5 // indirect
	google.golang.org/grpc v1.83.0
	google.golang.org/protobuf v1.36.11 // indirect
)

require (
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.22.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.12.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/net v0.56.0 // indirect
	golang.org/x/sync v0.21.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	golang.org/x/text v0.38.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa // indirect
)

require (
	github.com/renderops-ai/renderops-sandbox/db v0.0.0
	github.com/renderops-ai/renderops-sandbox/shared v0.0.0
)

replace (
	github.com/renderops-ai/renderops-sandbox/db => ../db
	github.com/renderops-ai/renderops-sandbox/shared => ../shared
)
