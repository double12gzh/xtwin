# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /src

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG GIT_TAG=none
ARG BUILD_TIME=unknown
ARG BUILD_USER=docker

RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w \
      -X github.com/double12gzh/xtwin/pkg/version.Version=${VERSION} \
      -X github.com/double12gzh/xtwin/pkg/version.GitTag=${GIT_TAG} \
      -X github.com/double12gzh/xtwin/pkg/version.GitCommit=${GIT_COMMIT} \
      -X github.com/double12gzh/xtwin/pkg/version.BuildTime=${BUILD_TIME} \
      -X github.com/double12gzh/xtwin/pkg/version.BuildUser=${BUILD_USER}" \
    -o /out/xtwin ./cmd/xtwin

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S xtwin \
    && adduser -S -G xtwin -h /home/xtwin xtwin \
    && mkdir -p /workspace \
    && chown -R xtwin:xtwin /workspace

COPY --from=builder /out/xtwin /usr/local/bin/xtwin
COPY --from=builder /src/LICENSE /src/NOTICE /usr/share/licenses/xtwin/

USER xtwin
WORKDIR /workspace

ENV XTWIN_WORKSPACE=/workspace

ENTRYPOINT ["xtwin"]
CMD ["doctor"]
