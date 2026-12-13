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

ARG XTWIN_UID=1000
ARG XTWIN_GID=1000

RUN apk add --no-cache ca-certificates tzdata git openssh-client tini \
    && addgroup -g "${XTWIN_GID}" xtwin \
    && adduser -D -u "${XTWIN_UID}" -G xtwin -h /home/xtwin xtwin \
    && mkdir -p /workspace /home/xtwin/.ssh \
    && chown -R "${XTWIN_UID}:${XTWIN_GID}" /workspace /home/xtwin

COPY --from=builder /out/xtwin /usr/local/bin/xtwin
COPY --from=builder /src/LICENSE /src/NOTICE /usr/share/licenses/xtwin/

USER ${XTWIN_UID}:${XTWIN_GID}
WORKDIR /workspace

ENV XTWIN_WORKSPACE=/workspace

EXPOSE 8080

ENTRYPOINT ["/sbin/tini", "--", "xtwin"]
CMD ["doctor"]
