FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/omni-dav ./cmd/omni-dav

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
  && adduser -D -u 10001 omni \
  && mkdir -p /config /data \
  && chown -R omni:omni /config /data

COPY --from=builder /out/omni-dav /usr/local/bin/omni-dav

USER omni
EXPOSE 18080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:18080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/omni-dav"]
CMD ["serve", "--config", "/config/config.json"]
