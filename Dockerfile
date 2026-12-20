FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /musicbot ./cmd/bot

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg ca-certificates \
    && rm -rf /var/lib/apt/lists/*
RUN useradd -m -d /data -s /bin/sh app \
    && mkdir -p /data/cache /data/session \
    && chown -R app:app /data
COPY --from=build /musicbot /usr/local/bin/musicbot
USER app
WORKDIR /data
ENV MUSIC_CACHE_DIR=/data/cache \
    ASSISTANT_SESSION_FILE=/data/session/session.json
VOLUME ["/data/cache", "/data/session"]
ENTRYPOINT ["/usr/local/bin/musicbot"]
