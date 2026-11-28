# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/icloud-mcp ./cmd/icloud-mcp

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/icloud-mcp /icloud-mcp

EXPOSE 18420

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/icloud-mcp", "--healthcheck"]

ENTRYPOINT ["/icloud-mcp"]
