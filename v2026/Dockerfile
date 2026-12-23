# syntax=docker/dockerfile:1
FROM golang:1.27.5@sha256:136941523eae697a27517a6ecc060bdb3638096779dc6159a0760eb4f784a0cd AS builder
ADD . /build/
RUN mkdir /out
WORKDIR /build/
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod/ CGO_ENABLED=0 go build -o /out/ ./...
RUN rm /out/measure-throughput

FROM alpine
RUN apk add --no-cache
WORKDIR /app
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /out/* /app/
ENTRYPOINT []
CMD ["/bin/sh", "-c", "echo 'available binaries:' /app/*"]
