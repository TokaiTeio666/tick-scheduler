# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ ./cmd/scheduler ./cmd/worker ./cmd/migrate

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 tick
COPY --from=build /out/scheduler /out/worker /out/migrate /usr/local/bin/
USER tick
EXPOSE 8080 9090 9091
CMD ["/usr/local/bin/scheduler"]
