FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/cpa-sync ./cmd/cpa-sync

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && mkdir -p /etc/cpa-sync /var/lib/cpa-sync
COPY --from=build /out/cpa-sync /usr/local/bin/cpa-sync
VOLUME ["/etc/cpa-sync", "/var/lib/cpa-sync"]
EXPOSE 8320
ENTRYPOINT ["cpa-sync"]
CMD ["run", "-config", "/etc/cpa-sync/config.yaml"]
