FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build

WORKDIR /src
ARG TARGETOS
ARG TARGETARCH
COPY go.mod go.sum ./
RUN go mod download
COPY main.go main_test.go ./
RUN go test ./...
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/nest2rtsp .

FROM alpine:3.22
RUN apk add --no-cache ca-certificates && \
    addgroup -S app && adduser -S -G app app
COPY --from=build /out/nest2rtsp /usr/local/bin/nest2rtsp
USER app
EXPOSE 8554/tcp 50000-50100/udp
ENTRYPOINT ["/usr/local/bin/nest2rtsp"]
