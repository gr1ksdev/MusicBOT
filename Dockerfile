FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# WITH_NTGCALLS=1 builds the native NTgCalls voice engine (CGO + build
# tag ntgcalls, pinned lib via scripts/fetch-ntgcalls.sh). Default 0
# keeps the pure-Go static binary exactly as before.
ARG WITH_NTGCALLS=0
RUN if [ "$WITH_NTGCALLS" = "1" ]; then \
      apt-get update && apt-get install -y --no-install-recommends unzip curl ca-certificates zlib1g-dev \
      && rm -rf /var/lib/apt/lists/* \
      && bash scripts/fetch-ntgcalls.sh \
      && CGO_ENABLED=1 go build -tags ntgcalls -trimpath -o /musicbot ./cmd/bot \
      && cp third_party/ntgcalls/libntgcalls.so /libntgcalls.so ; \
    else \
      CGO_ENABLED=0 go build -trimpath -o /musicbot ./cmd/bot \
      && touch /libntgcalls.so ; \
    fi

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg ca-certificates libstdc++6 zlib1g \
    && rm -rf /var/lib/apt/lists/*
RUN useradd -m -d /data -s /bin/sh app \
    && mkdir -p /data/cache /data/session /data/accounts \
    && chown -R app:app /data
COPY --from=build /musicbot /usr/local/bin/musicbot
# Present (real lib) only in WITH_NTGCALLS=1 builds; empty placeholder
# otherwise. The binary's rpath points at the build tree, so the lib
# is found via the standard loader path here.
COPY --from=build /libntgcalls.so /usr/local/lib/libntgcalls.so
RUN ldconfig
USER app
WORKDIR /data
ENV MUSIC_CACHE_DIR=/data/cache \
    ASSISTANT_SESSION_FILE=/data/session/session.json \
    ACCOUNTS_DIR=/data/accounts
VOLUME ["/data/cache", "/data/session", "/data/accounts"]
ENTRYPOINT ["/usr/local/bin/musicbot"]
