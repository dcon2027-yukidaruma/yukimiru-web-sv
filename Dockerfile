FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/yukimiru-api ./cmd/yukimiru-api

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 yukimiru \
    && adduser -S -D -H -u 10001 -G yukimiru yukimiru
COPY --from=build /out/yukimiru-api /usr/local/bin/yukimiru-api
COPY --from=build /src/migrations /opt/yukimiru/migrations
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/yukimiru-api"]
