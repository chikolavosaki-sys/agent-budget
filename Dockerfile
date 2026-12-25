# One image with two programs: /proxy (default) and /fakellm (for demos).
#
#   docker build -t agent-budget:dev .
#   docker run --rm -p 8080:8080 agent-budget:dev
#   docker run --rm -p 9090:9090 --entrypoint /fakellm agent-budget:dev

# ---- Stage 1: build (big image with the Go compiler) ----
# 1.27 = the newest 1.27.x patch when the image is built, so it gets Go's
# security fixes (govulncheck in CI checks the same version).
FROM golang:1.27-trixie AS build
WORKDIR /src

# Dependencies first: this layer stays cached until go.mod or go.sum change,
# so editing Go code does not download every module again.
COPY go.mod go.sum ./
RUN go mod download

COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

# CGO_ENABLED=0  fully static binary, no C library needed, runs on distroless/static
# -trimpath      no paths from the build machine inside the binary
# -s -w          no debug symbols: smaller binary
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/proxy ./cmd/proxy && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/fakellm ./cmd/fakellm

# ---- Stage 2: run (tiny image: no shell, no package manager) ----
FROM gcr.io/distroless/static-debian13:nonroot
# Links the image on ghcr.io to this repository (and its access rules).
LABEL org.opencontainers.image.source=https://github.com/chikolavosaki-sys/agent-budget
COPY --from=build /out/proxy /out/fakellm /
# 65532 is the "nonroot" user of distroless images: never run as root.
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/proxy"]
