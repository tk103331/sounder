<p align="center"><img src="docs/assets/logo.svg" width="92" alt="Sounder"></p>

# Sounder

**English** | [中文](README.zh-CN.md)

An agent cloud platform built on [PiG](https://pi-in-go.dev), the Go implementation of Pi.

Sounder splits the control plane from execution. Clients never run an agent; every tool call
happens inside a Worker that you can put in a container, a Kubernetes pod, or on a laptop.

```
Web / Desktop / Android
        │  HTTP + SSE
        ▼
   sounder-server          session orchestration, auth, event proxy
        │  RPC
        ▼
  sounder-gateway          reverse tunnel + Redis coordination/RPC relay + SSE fan-out
        │  WebSocket
        ▼
  sounder-worker           Go + PiG SDK, one Runtime per session
```

## Why this shape

- **Workers are replaceable.** PiG writes an append-only JSONL log; Workers archive session logs,
  per turn message objects and task plans through the authenticated Gateway, then restore missing files on boot. The Server reads archived history from Postgres and MinIO after checking session access; Workers do not connect to MinIO.
- **Desktop workers live behind NAT.** They dial out to the gateway, so no inbound port is needed.
- **The UI is a thin client.** Web, Desktop and Android share one HTML file; the only difference
  is where the API base URL comes from.

## Components

| Path | Binary | Role |
|---|---|---|
| `sounder-worker/` | `sounder-worker` | Runs PiG sessions, tools, policy and approvals |
| `sounder-gateway/` | `sounder-gateway` | Worker tunnel, Redis routing and RPC relay, SSE fan-out |
| `sounder-server/` | `sounder-server` | Session lifecycle, PG persistence, event proxy |
| `sounder-web/` | nginx | Static web client |
| `sounder-desktop/` | `sounder-desktop`, `sounder.apk` | Wails v3 shell for desktop and Android |
| `sounder-verify/` | `v2-isolation`, `v3-recovery` | Verification tools for the architecture assumptions |

## Deployment modes

| Mode | Entry | Notes |
|---|---|---|
| Development | `docker-compose.yml` | Builds images from source |
| Production (Compose) | `docker-compose.prod.yml` | Pulls registry images, fail-fast on missing secrets, per-service limits |
| Kubernetes | `deploy/k8s/` | Kustomize; StatefulSet worker, NetworkPolicy, HPA |

## Quick start

```bash
cp .env.example .env
# put a model key in .env, for example:
#   MINIMAX_CN_API_KEY=...
make up
open http://localhost:3000
```

`make up` starts eight services: `sounder-web`, `sounder-server`, `sounder-gateway`,
`sounder-worker`, `postgres`, `redis`, `minio` and `minio-init`.

`SOUNDER_TOKEN` and `SOUNDER_WORKER_SECRET` are service-to-service credentials:
the control plane uses the first to call the gateway, and the gateway uses both to
authenticate cloud workers and device-key tokens. They have nothing to do with
user login — the web UI signs in with a regular account.

### Single-machine demo

The demo profile serves the Web UI and API from one Sounder container. That
container runs Server and a single-node Gateway; an optional demo Worker connects
to it. SQLite stores the demo session/device index in the `demodata` volume.
Worker history is read live, so the Worker must be online. Redis, PostgreSQL,
MinIO, and the separate Web container are not started.
Public registration is disabled. The server creates one local demo account on
first start; set `DEMO_ACCOUNT_EMAIL` and `DEMO_ACCOUNT_PASSWORD` in `.env`.

```bash
docker compose --profile demo up --build sounder-demo sounder-demo-worker
open http://localhost:8000
```

Set `DEMO_WORKER_MODEL` and the matching model API key in `.env` before starting
the Worker. If port 8000 or 9090 is already in use, set `DEMO_SERVER_PORT` or
`DEMO_GATEWAY_PORT`. Demo state persists in `demodata`; remove that volume only
when you want to reset the demo.

## Local model with Ollama

```bash
ollama pull qwen2.5:3b        # 必须支持 tools；llama2 不支持工具调用
# .env
#   MODEL=ollama/qwen2.5:3b
#   OLLAMA_HOST=http://host.docker.internal:11434/v1
docker compose up -d sounder-worker
```

The worker writes a per-session `models.json` for the `ollama` provider, so no
manual PiG configuration is needed. For other OpenAI-compatible servers
(LM Studio, llama.cpp), pass `-models-file /path/to/models.json` or set
`SOUNDER_MODELS_FILE`.

## Run from source

```bash
# terminal 1
cd sounder-gateway && go run ./cmd/sounder-gateway \
  -addr=127.0.0.1:9090 -token=dev -worker-secret=dev

# terminal 2
cd sounder-worker && go run ./cmd/sounder-worker \
  -addr=127.0.0.1:8080 -data=/tmp/sounder -model=minimax-cn/MiniMax-M3 \
  -gateway=ws://127.0.0.1:9090/v1/tunnel -gateway-token=dev -worker-id=w1

# terminal 3（-auth=false = 单租户本地模式，无需登录，身份固定为 usr_local）
cd sounder-server && go run ./cmd/sounder-server \
  -addr=127.0.0.1:8000 -gateway=http://127.0.0.1:9090 \
  -gateway-token=dev -worker-secret=dev -auth=false
```

Create a session and send a prompt:

```bash
SID=$(curl -s -X POST localhost:8000/v1/sessions \
  -H 'Content-Type: application/json' \
  -d '{"workerId":"w1","model":"minimax-cn/MiniMax-M3"}' | jq -r .id)

curl -s -X POST localhost:8000/v1/sessions/$SID/prompts \
  -H 'Content-Type: application/json' \
  -d '{"message":"Use bash to run echo hello"}'

curl -N localhost:8000/v1/sessions/$SID/events
```

When a tool needs approval, `approval.requested` shows up in the stream. Approve it with:

```bash
curl -s -X POST "localhost:8000/v1/approvals/<id>?workerId=w1" \
  -H 'Content-Type: application/json' \
  -d '{"allow":true}'
```

## Local end-to-end check

The whole stack can be exercised without a cloud account:

```bash
docker compose up -d --build          # 8 services
curl localhost:8000/healthz           # {"status":"ok"}
curl -H "Authorization: Bearer dev-token" localhost:19090/v1/workers  # 网关管理接口
./scripts/e2e-auth.sh                 # user system e2e: 74 assertions
```

The auth e2e script covers local registration/login, Cookie + Bearer sessions,
session ownership isolation, admin (is_admin) visibility, session revocation,
password change/reset, identity unbinding, CORS, OAuth-disabled behavior,
body limits and registration rate limiting. It creates throwaway accounts in
the local database (random emails) and deletes the session it creates.

- session create → prompt → SSE (`message.*`, `turn.end`, `error`) works end to end;
- the worker container can write `/data` (the Dockerfile chowns the named volume);
- `OPTIONS` preflight returns `204`; configured Web origins are echoed with credentials.
- the Android APK (`sounder-desktop/bin/sounder.apk`) connects to `http://10.0.2.2:8000`
  from the emulator, lists sessions, opens history and streams events.

Real model output needs a real key in `.env` (`MINIMAX_CN_API_KEY`, `OPENAI_API_KEY` or
`ANTHROPIC_API_KEY`). With a placeholder key the turn ends with a provider `401`, which is
expected; the control-plane flow above still works.

## What is verified

| Capability | Status |
|---|---|
| Real model streaming (MiniMax M3) | ✅ |
| Tool execution with human approval | ✅ |
| Session recovery after `kill -9` | ✅ |
| Control plane persistence (PostgreSQL) | ✅ |
| Gateway tunnel end to end | ✅ |
| Android APK build + emulator session flow | ✅ |
| Local auth e2e (`scripts/e2e-auth.sh`, 74 assertions) | ✅ |
| Full docker-compose stack (8 services) | ✅ |
| CI (build/vet/test, fresh-DB migrations) | ✅ |
| Versioned DB migrations + backup/restore drill | ✅ |
| Desktop GUI on a graphical session | ⚠️ app exits spontaneously, under investigation |
| iOS build | ⚠️ needs full Xcode |
| Kubernetes manifests (kustomize) | ✅ |

## Policy and safety

PiG does not sandbox model output. Sounder adds a policy layer in front of every tool call:

- `read` / `grep` / `ls` run freely.
- `write` / `edit` are checked against the workspace path.
- `bash` and outbound tools block on human approval, and a rejection is returned to the model as
  an error tool result.
- Ten high-risk command patterns (`curl | sh`, writes to `.git/hooks`, `rm -rf /`, …) always
  require approval, regardless of session state.

## Release and backup

```bash
make check-js        # inline frontend syntax + web/desktop source drift
make test            # server / worker / gateway
./scripts/backup.sh  # PostgreSQL + worker /data
./scripts/restore.sh backups/<timestamp> -y
```

Tagging `v*` runs `.github/workflows/release.yml`, which builds the three images
with `VERSION`/`COMMIT` injected and publishes them to GHCR. `/v1/meta` reports the
version and the live store implementation.

## Documentation

- [Architecture and design notes (Chinese)](pig-agent-cloud-architecture.md)
- [User system: local accounts + Google/GitHub (Chinese)](docs/user-system.md)
- [Backup and restore (Chinese)](docs/backup.md)
- [Worker](sounder-worker/README.md)
- [Gateway](sounder-gateway/README.md)
- [Control plane](sounder-server/README.md)
- [Web](sounder-web/README.md)
- [Desktop / Android](sounder-desktop/README.md)

## Status

Early. The core loop works end to end, but the project is pre-1.0 and PiG itself is still 0.x.
Pin the PiG commit in `go.sum` and expect breaking changes when upgrading.

License: [MIT](LICENSE).
