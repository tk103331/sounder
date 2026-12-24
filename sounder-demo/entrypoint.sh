#!/bin/sh
set -eu

: "${SOUNDER_TOKEN:?set SOUNDER_TOKEN}"
: "${SOUNDER_WORKER_SECRET:?set SOUNDER_WORKER_SECRET}"
: "${SOUNDER_PUBLIC_GATEWAY:=ws://localhost:9090/v1/tunnel}"
: "${SOUNDER_PUBLIC_URL:=http://localhost:8000}"
: "${SOUNDER_PROVISIONER:=docker}"
: "${SOUNDER_WORKER_IMAGE:=sounder-sounder-demo-worker:latest}"
: "${SOUNDER_PROVISIONER_GATEWAY:=ws://sounder-demo:9090/v1/tunnel}"
: "${SOUNDER_PROVISIONER_CONTROL_PLANE:=http://sounder-demo:8000}"
: "${SOUNDER_DEMO_ACCOUNT_EMAIL:?set SOUNDER_DEMO_ACCOUNT_EMAIL}"
: "${SOUNDER_DEMO_ACCOUNT_PASSWORD:?set SOUNDER_DEMO_ACCOUNT_PASSWORD}"
: "${SOUNDER_DEMO_DB:=/data/sounder-demo.sqlite}"

sounder-gateway \
  -addr=0.0.0.0:9090 \
  -token="$SOUNDER_TOKEN" \
  -worker-secret="$SOUNDER_WORKER_SECRET" \
  -single-node=true &
gateway_pid=$!
server_pid=""

cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
	fi
	kill "$gateway_pid" 2>/dev/null || true
	wait "$server_pid" 2>/dev/null || true
	wait "$gateway_pid" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

sounder-server \
  -addr=0.0.0.0:8000 \
  -gateway=http://127.0.0.1:9090 \
  -gateway-token="$SOUNDER_TOKEN" \
  -worker-secret="$SOUNDER_WORKER_SECRET" \
  -public-gateway="$SOUNDER_PUBLIC_GATEWAY" \
  -store=sqlite \
  -dsn="$SOUNDER_DEMO_DB" \
  -auth=true \
  -local-auth=true \
  -registration=false \
  -demo-account-email="$SOUNDER_DEMO_ACCOUNT_EMAIL" \
  -demo-account-password="$SOUNDER_DEMO_ACCOUNT_PASSWORD" \
  -public-url="$SOUNDER_PUBLIC_URL" \
  -web-url="$SOUNDER_PUBLIC_URL" \
  -provisioner="$SOUNDER_PROVISIONER" \
  -worker-image="$SOUNDER_WORKER_IMAGE" \
  -provisioner-gateway="$SOUNDER_PROVISIONER_GATEWAY" \
  -provisioner-control-plane="$SOUNDER_PROVISIONER_CONTROL_PLANE" \
  -web-dir=/opt/sounder/web &
server_pid=$!
wait "$server_pid"
