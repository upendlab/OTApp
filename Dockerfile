# Stage 1: Build Go static binary
FROM golang:1.25-bookworm AS go-builder

ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
ENV CGO_ENABLED=0

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -ldflags="-s -w" -o /out/otapp-server .

# Stage 2: Build Linux zsign from source
FROM debian:bookworm-slim AS zsign-builder

ARG ZSIGN_REPO=https://github.com/zhlynn/zsign.git
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates git g++ pkg-config libssl-dev make \
    && rm -rf /var/lib/apt/lists/* \
    && git clone --depth=1 "${ZSIGN_REPO}" /tmp/zsign \
    && cd /tmp/zsign/build/linux \
    && make

# Stage 3: Minimal runtime image
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates openssl libssl3 tzdata \
    && rm -rf /var/lib/apt/lists/*

ENV TZ=Asia/Shanghai
WORKDIR /app

COPY --from=go-builder /out/otapp-server /app/otapp-server
COPY --from=zsign-builder /tmp/zsign/bin/zsign /usr/local/bin/zsign
RUN ln -sf /usr/local/bin/zsign /app/zsign && mkdir -p /app/data

EXPOSE 8188

ENTRYPOINT ["/app/otapp-server"]
