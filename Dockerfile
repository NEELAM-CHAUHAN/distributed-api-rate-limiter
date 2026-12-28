
FROM golang:1.26-alpine AS builder

WORKDIR /src

# Download dependencies using committed module files.
COPY go.mod go.sum ./
RUN go mod download

# Copy source code and build the application.
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

# Minimal runtime image.
FROM alpine:3.21

RUN adduser -D -H appuser

WORKDIR /app

COPY --from=builder /out/server /app/server

USER appuser

EXPOSE 8080

ENTRYPOINT ["/app/server"]
