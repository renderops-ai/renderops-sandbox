# Internal orchestrator: worker registration, health, capacity, and placement.
# It has no public routes and does not proxy sandbox execution traffic.
# Build context: the repository root (the module needs shared/ and db/ next to
# it); Dockerfile.dockerignore keeps the context to those three folders.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build

ARG TARGETOS
ARG TARGETARCH

# Each module builds from its own go.mod (with replace paths to its siblings),
# never a workspace.
ENV GOWORK=off

WORKDIR /src
COPY shared/go.mod shared/go.sum ./shared/
COPY db/go.mod db/go.sum ./db/
COPY orchestrator/go.mod orchestrator/go.sum ./orchestrator/
RUN cd orchestrator && go mod download
COPY shared/ ./shared/
COPY db/ ./db/
COPY orchestrator/ ./orchestrator/
WORKDIR /src/orchestrator
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags="-s -w" -o /out/orchestrator ./cmd/orchestrator

FROM alpine:3.21 AS runtime

RUN apk --no-cache add ca-certificates && adduser -D -H -u 10001 app
USER app

COPY --from=build /out/orchestrator /usr/local/bin/orchestrator

EXPOSE 8090
ENTRYPOINT ["orchestrator"]
