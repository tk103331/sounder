# 桌面「本地容器」与云端 K8s 使用同一镜像 digest。
FROM --platform=linux/amd64 golang:1.27.3 AS build
ARG GOPROXY=https://proxy.golang.org,direct
ARG VERSION=dev
ARG COMMIT=
ENV GOPROXY=${GOPROXY} \
    CGO_ENABLED=0
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN go build -trimpath \
      -ldflags "-s -w \
        -X github.com/getsounder/sounder-worker/internal/buildinfo.Version=${VERSION} \
        -X github.com/getsounder/sounder-worker/internal/buildinfo.Commit=${COMMIT}" \
      -o /out/sounder-worker ./cmd/sounder-worker

FROM --platform=linux/amd64 kasmweb/desktop:1.19.0
USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
      bash ca-certificates git ripgrep fd-find curl \
    && ln -sf "$(command -v fdfind)" /usr/local/bin/fd \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /data /workspace \
    && chown -R 1000:1000 /data /workspace

COPY --from=build /out/sounder-worker /usr/local/bin/sounder-worker
COPY docker/sounder-entrypoint.sh /usr/local/bin/sounder-entrypoint
RUN chmod 0755 /usr/local/bin/sounder-entrypoint

USER 1000
ENV PIG_HOME=/data \
    VNC_PW=sounder-worker-desktop
WORKDIR /workspace
EXPOSE 8080 3128 6901

ENTRYPOINT ["/usr/local/bin/sounder-entrypoint"]
CMD ["-addr=0.0.0.0:8080", "-data=/data", "-max=4"]
