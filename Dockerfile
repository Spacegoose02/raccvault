# Compile on the build machine's own platform and cross-compile for the target,
# so multi-arch builds don't run the Go compiler under emulation.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/raccvault . \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/raccvault-sync ./cmd/raccvault-sync
RUN mkdir -p /out/data

# Slim image: no video/PDF thumbnails. Build with `docker build --target slim .`
FROM gcr.io/distroless/static-debian12:nonroot AS slim
ARG VERSION=dev
LABEL org.opencontainers.image.title="RaccVault" org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/raccvault /raccvault
COPY --from=build --chown=99:100 /out/data /data
USER 99:100
ENV DATA_DIR=/data LISTEN_ADDR=:8080
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK NONE
ENTRYPOINT ["/raccvault"]

# Default image: adds ffmpeg and pdftoppm for video and PDF thumbnails, and a
# shell for running `raccvault restore` from the container console.
FROM alpine:3.22 AS full
ARG VERSION=dev
LABEL org.opencontainers.image.title="RaccVault" org.opencontainers.image.version="${VERSION}"
RUN apk add --no-cache ffmpeg poppler-utils ca-certificates tzdata
COPY --from=build /out/raccvault /usr/local/bin/raccvault
COPY --from=build /out/raccvault-sync /usr/local/bin/raccvault-sync
COPY --from=build --chown=99:100 /out/data /data
# Unraid convention: nobody:users (99:100). Override with `user:` / --user.
USER 99:100
ENV DATA_DIR=/data LISTEN_ADDR=:8080
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/raccvault"]
