FROM golang:1.27.3 AS build
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0
WORKDIR /src

COPY sounder-server/go.mod sounder-server/go.sum ./sounder-server/
WORKDIR /src/sounder-server
RUN go mod download
COPY sounder-server/ .
RUN go build -trimpath -o /out/sounder-server ./cmd/sounder-server

COPY sounder-gateway/go.mod sounder-gateway/go.sum /src/sounder-gateway/
WORKDIR /src/sounder-gateway
RUN go mod download
COPY sounder-gateway/ .
RUN go build -trimpath -o /out/sounder-gateway ./cmd/sounder-gateway

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /data /opt/sounder/web/vendor \
    && chown -R 65534:65534 /data
COPY --from=build /out/sounder-server /usr/local/bin/sounder-server
COPY --from=build /out/sounder-gateway /usr/local/bin/sounder-gateway
COPY sounder-web/index.html /opt/sounder/web/index.html
COPY sounder-web/landing.html /opt/sounder/web/landing.html
COPY sounder-web/vendor/ /opt/sounder/web/vendor/
COPY sounder-web/downloads/ /opt/sounder/web/downloads/
COPY sounder-demo/entrypoint.sh /usr/local/bin/sounder-demo
RUN chmod 0555 /usr/local/bin/sounder-demo
USER 65534:65534
WORKDIR /data
EXPOSE 8000 9090
ENTRYPOINT ["/usr/local/bin/sounder-demo"]
