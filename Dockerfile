# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build

RUN apk add --no-cache ca-certificates
WORKDIR /src

# Allow module downloads in networks where proxy.golang.org is unreachable.
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/misstube .

FROM alpine:3.22

RUN apk add --no-cache ca-certificates ffmpeg tzdata su-exec

COPY --from=build /out/misstube /usr/local/bin/misstube
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh

ENV TZ=Asia/Shanghai \
    PUID=1000 \
    PGID=1000 \
    MISSTUBE_DOWNLOAD_DIR=/downloads \
    MISSTUBE_DATA_DIR=/data \
    MISSTUBE_PORT=8080

WORKDIR /app
VOLUME ["/downloads", "/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/misstube", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
