# Build stage
FROM golang:1.27-alpine AS build
WORKDIR /src
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bot ./cmd/bot

# Runtime stage
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -S santa && adduser -S santa -G santa && \
    mkdir -p /app/templates /data && chown -R santa:santa /data
WORKDIR /app
COPY --from=build /out/bot /app/bot
COPY templates /app/templates
COPY config.example.yaml /app/config.example.yaml
USER santa
ENTRYPOINT ["/app/bot"]
