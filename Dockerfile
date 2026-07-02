# syntax=docker/dockerfile:1

# Builds a static binary of the plugin and publishes it on a minimal busybox
# base (need `cp` for the init-container copy step; `scratch` has no shell
# or coreutils at all). Meant to be used as an init container that copies
# the binary onto a shared volume mounted into the argo-rollouts controller
# (see docs/analysis/plugins.md's "mounting the plugin executable" pattern
# and examples/rollout-canary-gate.yaml).
FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o /out/holmesgpt-metric-plugin .

FROM busybox:1.36-musl
COPY --from=builder /out/holmesgpt-metric-plugin /holmesgpt-metric-plugin
# Numeric UID/GID (no /etc/passwd entry needed) so this satisfies a pod-level
# `securityContext.runAsNonRoot: true`, as required by the argo-rollouts
# Helm chart's controller pod spec.
USER 65532:65532
ENTRYPOINT ["/holmesgpt-metric-plugin"]
