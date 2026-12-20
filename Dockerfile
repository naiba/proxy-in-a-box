# Build proxy-in-a-box (pure Go with glebarez/sqlite, no CGO — Alpine is fine)
FROM golang:1.26.12-alpine AS builder
RUN apk add --no-cache git
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=${VERSION}" -o proxy-in-a-box ./cmd/proxy-in-a-box

# Moli's Linux release requires glibc, libstdc++ and fontconfig.
FROM debian:trixie-slim

ARG TARGETARCH
COPY scripts/install-moli.sh /usr/local/share/proxy-in-a-box/install-moli.sh
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       ca-certificates curl libfontconfig1 libstdc++6 tini zlib1g \
    && rm -rf /var/lib/apt/lists/* \
    && sh /usr/local/share/proxy-in-a-box/install-moli.sh /usr/local "$TARGETARCH" \
    && moli --version

COPY --from=builder /build/proxy-in-a-box /usr/local/bin/proxy-in-a-box
COPY docker-entrypoint.sh /usr/local/bin/
WORKDIR /app
RUN mkdir -p /app/data

EXPOSE 8080 8081 8083

# BUG-FIX: 不能在此处 USER 65534，因为 volume 挂载会覆盖构建阶段的 chown。
# entrypoint 以 root 启动修复权限后再降权到 nobody(65534)。
ENTRYPOINT ["/usr/bin/tini", "--", "docker-entrypoint.sh"]
CMD ["proxy-in-a-box", "-c", "/app/data/pb.yaml"]
