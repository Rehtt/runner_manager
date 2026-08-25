FROM golang:1.27-alpine AS builder

ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY} \
    CGO_ENABLED=0 \
    GOTOOLCHAIN=local

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o /out/runner_manager ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && adduser -D -H -u 65532 app

COPY --from=builder /out/runner_manager /usr/local/bin/runner_manager

USER app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/runner_manager"]
CMD ["-config", "/config.yaml"]
