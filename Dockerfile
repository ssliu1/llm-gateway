# Multi-stage build: compile in the Go image, run in a small image.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGET=gateway
RUN CGO_ENABLED=0 go build -o /out/app ./cmd/${TARGET}

FROM alpine:3.20
RUN apk add --no-cache ca-certificates wget
COPY --from=build /out/app /usr/local/bin/app
# An unprivileged user. Numeric, so Kubernetes can check it for runAsNonRoot; the binaries write no files.
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/app"]
