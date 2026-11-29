# Sounder 本地一键部署

## 启动

```bash
cp .env.example .env      # 填模型 key（可选）
make up
```

首次会构建两个镜像（worker / gateway），之后是增量构建。

## 服务与端口

| 服务 | 端口 | 用途 |
|---|---|---|
| `sounder-gateway` | 9090 | Worker 隧道、事件扇出 |
| `sounder-worker` | 8080 | Agent 执行（HTTP + SSE） |
| `sounder-postgres` | 5432 | 控制面元数据、Gateway Worker 状态与完整事件历史 |
| `sounder-redis` | 6379 | Gateway Worker 租约、RPC 跨副本转发和事件流 |
| `sounder-minio` | 9000 / 9001 | PiG 会话历史与任务计划归档（控制台 9001） |

Gateway 可以横向扩展。Worker 的 WebSocket 隧道仍由一个 Gateway 实例持有；Redis 记录实例归属并将 RPC 中继到对应实例，Redis Streams 跨实例扇出并短期重放事件。Postgres 保留 Worker 状态和完整事件历史，Redis 与 Postgres 都是 Gateway 启动和就绪的必需依赖。

Worker 使用绑定自身 Worker ID 的签名令牌，将会话 JSONL 与 `plan.json` 经 Gateway 归档：每轮对话完成后同步，另有 30 秒补同步；启动时从 Gateway 恢复本地缺失的历史。每轮完整消息对象由 Gateway 写入 MinIO，轮次摘要与统计写入 Postgres；Server 校验会话权限后直接从 Postgres 和 MinIO 读取历史。Worker 不连接 MinIO，MinIO 使用持久卷存储对象。

Server 使用 `MINIO_READ_USER` / `MINIO_READ_PASSWORD` 对应的只读账号读取轮次对象；`sounder-minio-init` 会创建该账号，只授予 `workers/*` 对象的读取权限。生产环境请为该账号设置独立强密码。

## 验证

```bash
# worker 直连
curl -s localhost:8080/healthz
curl -s localhost:8080/v1/meta

# gateway 是否看到 worker
curl -s localhost:9090/v1/workers -H "Authorization: Bearer $(grep SOUNDER_TOKEN .env | cut -d= -f2)"

# 通过隧道建会话
curl -s -X POST localhost:9090/v1/workers/worker-local-1/rpc \
  -H "Authorization: Bearer $(grep SOUNDER_TOKEN .env | cut -d= -f2)" \
  -H 'Content-Type: application/json' \
  -d '{"method":"POST","path":"/v1/sessions","body":{"model":"openai/gpt-5"}}'
```

## 本地调试

改代码后：

```bash
make up          # 只重建有变更的服务
make logs        # 跟日志
make sh-worker   # 进 worker 容器
```

如果只想重启进程不重建镜像：

```bash
docker compose restart worker
```

## 模型凭证

- 不填 key 也能启动，但 `prompt` 会返回 provider 错误。
- MiniMax 已验证可用：`MODEL=minimax-cn/MiniMax-M3`，凭证放 `MINIMAX_CN_API_KEY`。
- 需要本地模型时，把 `MODEL` 指向本地 provider，并在 `.env` 里配 `HTTPS_PROXY`（如需要）。

## 常见问题

| 现象 | 原因 | 处理 |
|---|---|---|
| 构建卡在 `go mod download` | 无法访问 proxy.golang.org | 设 `GOPROXY=https://goproxy.cn,direct` |
| worker 一直 unhealthy | 端口被占 / 模型初始化失败 | `docker compose logs worker` |
| gateway 看不到 worker | token 不一致 | 检查 `SOUNDER_TOKEN` |
| 权限问题写不了 workspace | 容器 uid 10001 | `sudo chown -R 10001 workspace` |
| 想彻底清空 | 卷残留 | `make reset` |
