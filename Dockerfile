# SPDX-License-Identifier: Apache-2.0
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
RUN npm install -g pnpm@12
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -tags ui -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION}" -o /out/factory ./cmd/factory

FROM alpine:3.21
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 -S factory \
    && adduser -u 10001 -S -G factory -H factory \
    && install -d -o factory -g factory -m 0700 /data
COPY --from=build /out/factory /usr/local/bin/factory
USER 10001:10001
ENV FACTORY_BIND=0.0.0.0 \
    FACTORY_PORT=17400 \
    FACTORY_DB=/data/factory.db \
    FACTORY_DATA_DIR=/data/content
VOLUME /data
EXPOSE 17400
HEALTHCHECK --interval=30s --timeout=5s \
    CMD wget -q -O /dev/null "http://127.0.0.1:${FACTORY_PORT}/v1/health" || exit 1
ENTRYPOINT ["factory"]
CMD ["daemon"]
