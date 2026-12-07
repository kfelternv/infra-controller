# syntax=docker/dockerfile:1.7

# nico-go image for the scale-test plan in this directory (README.md).
#
# Build from the repository root, because the module replaces
# github.com/NVIDIA/infra-controller/rest-api with ../rest-api and the image
# carries Core's migrations:
#
#   docker build -f nico-go/dev/scale-test/Dockerfile -t nico-go:<tag> .
#
# The build version the Version RPC reports is not baked in: the Deployment
# passes it as -version (manifests/30-nico-go.yaml).
#
# Base images are pinned by digest. The two digests are the ones
# dev/k8s/scale-test/Dockerfile and dev/k8s/dpf-sim-controller/Dockerfile pin
# for the same tags; they were copied, not re-resolved, when this file was
# written. Check each with
#   docker buildx imagetools inspect <ref> | head -1
# and bump the tag and the digest together.
ARG GO_IMAGE=golang:1.27.3@sha256:f20d83a83e18dbd2a4714b8ffd4b30b287b6243962dd75608e86abcc63ba4efc
ARG RUNTIME_IMAGE=gcr.io/distroless/static:nonroot@sha256:f7f8f729987ad0fdf6b05eeeae94b26e6a0f613bdf46feea7fc40f7bd72953e6

FROM ${GO_IMAGE} AS build
WORKDIR /src/nico-go
# The Forge stubs come from the sibling module through the replace directive.
COPY rest-api/ /src/rest-api/
COPY nico-go/go.mod nico-go/go.sum ./
RUN go mod download
COPY nico-go/cmd/ cmd/
COPY nico-go/internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/nico-go ./cmd/nico-go

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/nico-go /nico-go
# Core's migrations, applied at startup (-migrations-dir).
COPY crates/api-db/migrations/ /opt/nico-go/migrations/
ENV NICO_GO_MIGRATIONS_DIR=/opt/nico-go/migrations
USER 65532:65532
ENTRYPOINT ["/nico-go"]
