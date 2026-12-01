# Build stage
FROM golang:1.27.4-alpine3.24 AS builder

WORKDIR /build

# Optional Moses in-cluster package cache (Nexus). Empty = upstream default.
ARG GOPROXY=""
ENV GOPROXY=${GOPROXY:-https://proxy.golang.org,direct}

COPY go.mod go.sum* ./
RUN go mod download

# Source. The SQL schema is embedded (postgresql/embed.go) and the OpenAPI spec
# is embedded (internal/handler/openapi.go): the binary is self-contained.
COPY . .

# Verify rather than tidy: keeps builds reproducible.
RUN go mod verify
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o server ./cmd/server

# Runtime stage
FROM alpine:3.24.4

# ca-certificates: the bot calls the Telegram Bot API over HTTPS.
RUN apk --no-cache add ca-certificates wget \
    && addgroup -g 1000 appuser \
    && adduser -D -u 1000 -G appuser appuser

WORKDIR /app

COPY --from=builder /build/server .

EXPOSE 8080

# Numeric: Kubernetes cannot verify runAsNonRoot for a user NAME.
USER 1000:1000

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --quiet --tries=1 --spider http://localhost:8080/health || exit 1

CMD ["./server"]
