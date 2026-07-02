# Builds a static binary of the plugin and publishes it as a scratch image
# containing only /holmesgpt-metric-plugin. Meant to be used as an init
# container that copies the binary onto a shared volume mounted into the
# argo-rollouts controller (see docs/analysis/plugins.md's "mounting the
# plugin executable" pattern and examples/rollout-canary-gate.yaml).
FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/holmesgpt-metric-plugin .

FROM scratch
COPY --from=builder /out/holmesgpt-metric-plugin /holmesgpt-metric-plugin
ENTRYPOINT ["/holmesgpt-metric-plugin"]
