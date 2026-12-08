FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/raccvault .
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="RaccVault" org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/raccvault /raccvault
# Unraid convention: nobody:users (99:100). Override with `user:` / --user.
COPY --from=build --chown=99:100 /out/data /data
USER 99:100
ENV DATA_DIR=/data LISTEN_ADDR=:8080
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK NONE
ENTRYPOINT ["/raccvault"]
