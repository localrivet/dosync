# Builder stage: build a small, static Go binary
FROM golang:1.27-alpine AS builder

WORKDIR /app

# Copy Go module files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

ARG VERSION=v0.4.0
ENV CGO_ENABLED=0
RUN go build -ldflags="-s -w -X dosync/cmd.Version=${VERSION}" -trimpath -o dosync .
# Optionally, run 'upx --best --lzma dosync' here for further compression

# Create final minimal image
FROM alpine:latest

# Install Docker CLI and Docker Compose v2 plugin for container control
RUN apk add --no-cache docker-cli docker-compose

WORKDIR /app

# Copy the binary from the builder stage
COPY --from=builder /app/dosync .

# Make the binary executable
RUN chmod +x dosync

# Create directory for backups
RUN mkdir -p /app/backups && chmod 777 /app/backups

# We can't use a non-root user because we need access to the Docker socket
# and to modify the docker-compose.yml file

ENTRYPOINT ["./dosync"]

# Default command uses modern compose.yaml filename
# Override with 'command:' in your compose file if using a different name
CMD ["sync", "-f", "/app/compose.yaml"] 