# Control plane (cmd/control-plane): auth + Postgres + REST API, no VMs.
# Runs on any host — no KVM, Firecracker assets, or privileged networking.
# Build context: the repository root (the module needs shared/ and db/ next to
# it); Dockerfile.dockerignore keeps the context to those three folders. The
# host agent (worker/cmd/worker) is not containerized — it runs on the KVM host.
# Built for linux/amd64 (Azure) and linux/arm64 (AWS Graviton): Go
# cross-compiles on the build machine, so no emulation for the build itself.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build

ARG TARGETOS
ARG TARGETARCH

# Each module builds from its own go.mod (with replace paths to its siblings),
# never a workspace.
ENV GOWORK=off

WORKDIR /src
COPY shared/go.mod shared/go.sum ./shared/
COPY db/go.mod db/go.sum ./db/
COPY control-plane/go.mod control-plane/go.sum ./control-plane/
RUN cd control-plane && go mod download
COPY shared/ ./shared/
COPY db/ ./db/
COPY control-plane/ ./control-plane/
WORKDIR /src/control-plane
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags="-s -w" -o /out/control-plane ./cmd/control-plane
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags="-s -w" -o /out/preview-gateway ./cmd/preview-gateway

FROM alpine:3.21 AS runtime

# ca-certificates supports TLS to managed Postgres and private services.
RUN apk --no-cache add ca-certificates && adduser -D -H -u 10001 app
USER app

COPY --from=build /out/control-plane /usr/local/bin/control-plane
COPY --from=build /out/preview-gateway /usr/local/bin/preview-gateway

EXPOSE 8080
ENTRYPOINT ["control-plane"]
