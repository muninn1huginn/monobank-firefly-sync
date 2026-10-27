FROM golang:1.24-alpine3.22 AS build
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN go vet ./... && go test -count=1 ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app .

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 fbs \
 && mkdir -p /data/spool && chown -R fbs:fbs /data
COPY --from=build /out/app /app/app
USER fbs
WORKDIR /app
ENV SPOOL_DIR=/data/spool
VOLUME /data
EXPOSE 3000
# Assumes the default LISTEN_ADDRESS=:3000
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD wget -q -O /dev/null http://127.0.0.1:3000/healthz || exit 1
ENTRYPOINT ["/app/app"]
