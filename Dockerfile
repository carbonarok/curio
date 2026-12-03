FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /curio ./cmd/curio

# Claude Code's native build, pinned by version and checksum. To move to a new
# version, take the linux-x64 and linux-arm64 checksums from
# https://downloads.claude.ai/claude-code-releases/<version>/manifest.json
FROM debian:trixie-slim AS claude
ARG TARGETARCH
ARG CLAUDE_CODE_VERSION=2.1.332
ARG CLAUDE_CODE_SHA256_AMD64=a2df1f41bb00250992926420d0063f89b127cb81abdd284dbefb80c50ff1d026
ARG CLAUDE_CODE_SHA256_ARM64=50c305fcb8912851ce774429131d94ed6f84edbe3d8d0ed7a59dade5d893acc0
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) platform=linux-x64;   sum=$CLAUDE_CODE_SHA256_AMD64 ;; \
      arm64) platform=linux-arm64; sum=$CLAUDE_CODE_SHA256_ARM64 ;; \
      *) echo "no Claude Code build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /claude "https://downloads.claude.ai/claude-code-releases/${CLAUDE_CODE_VERSION}/${platform}/claude"; \
    echo "$sum  /claude" | sha256sum -c -; \
    chmod 0755 /claude

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --user-group --home-dir /home/curio --create-home curio \
 && mkdir -p /data && chown 65532:65532 /data
COPY --from=claude /claude /usr/local/bin/claude
COPY --from=build /curio /usr/local/bin/curio
USER 65532:65532
ENV HOME=/home/curio DATA_DIR=/data DISABLE_AUTOUPDATER=1
EXPOSE 8080 9090
ENTRYPOINT ["curio"]
CMD ["serve"]
