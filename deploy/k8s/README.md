# Kubernetes manifests

用 Kustomize 组织，一条命令部署：

```bash
kubectl apply -k deploy/k8s
```

## 部署前必须改

| 文件 | 改什么 |
|---|---|
| `config.yaml` | `sounder-secrets` 里的 `SOUNDER_TOKEN`、`POSTGRES_PASSWORD`、`MINIO_ROOT_USER`、`MINIO_ROOT_PASSWORD`、`MINIO_READ_USER`、`MINIO_READ_PASSWORD`、`MINIMAX_CN_API_KEY` |
| 各 `*.yaml` | 镜像 `ghcr.io/getsounder/*:dev` → 你的 registry 与 digest |
| `web.yaml` | Ingress 的 `host` 与 `tls.secretName` |

> `config.yaml` 里的 Secret 是示例值，不要直接用于生产。建议用 External Secrets / Sealed Secrets
> 管理，或 `kubectl create secret` 单独创建后从 kustomization 里移除该文件。
> `MINIO_READ_USER` / `MINIO_READ_PASSWORD` 由 MinIO 初始化 Job 配置为只读账号；生产环境请设置独立强密码。

## 资源清单

| 资源 | 数量 | 说明 |
|---|---|---|
| Namespace | 1 | `sounder` |
| ConfigMap / Secret | 1 / 1 | 环境变量与凭证 |
| Deployment | 4 | gateway、server、web、redis |
| Job | 1 | 初始化 MinIO bucket 和 Server 的只读归档账号 |
| StatefulSet | 3 | postgres、minio、worker |
| Service | 7 | 含 Worker、Redis、MinIO 的无头 Service |
| Ingress | 1 | nginx，SSE 关闭缓冲 |
| HPA | 1 | worker 按 CPU 70% 扩到 10 |
| PDB | 2 | server `minAvailable: 0`，gateway `minAvailable: 1` |
| NetworkPolicy | 10 | 默认拒绝 + 按组件和端口放行 |

## 关键设计

**worker 用 StatefulSet，不是 Deployment**
每个 Pod 有独立 PVC，PiG 的 Session JSONL 写在 `/data`。Pod 重建后 `Manager.Restore`
扫描 `sessions/*/agent` 重新打开，会话不丢。

**Gateway 可多副本运行**
每个 Gateway 实例持有自己接入的 WebSocket 隧道。Redis 租约记录 Worker 所属实例，Redis Pub/Sub 把 RPC 送到持有隧道的实例，Redis Streams 提供跨实例事件分发和短期重放。Postgres 保存 Worker 在线状态和完整事件历史。Redis 使用 10 GiB PVC 并开启 AOF；Postgres 与 Redis 都是 Gateway 的就绪依赖。

**会话历史归档到 MinIO**
Worker 持有绑定自身 Worker ID 的签名令牌，启动时通过 Gateway 恢复本地缺失的 PiG JSONL，完成一轮对话后同步，并每 30 秒补同步一次；正常退出时再同步。每轮完整消息对象由 Gateway 写入 MinIO，轮次索引和 Token/工具/消息统计写入 Postgres。Server 校验会话权限后直接从 Postgres 和 MinIO 读取已归档历史。Worker 不持有 MinIO 凭据，也无 MinIO 网络权限。MinIO 使用 100 GiB PVC。

**探针免认证**
`/healthz` 和 `/readyz` 在鉴权中间件之前放行。否则 `httpGet` 探针无法携带 Bearer token，
会一直 401。

**NetworkPolicy 默认拒绝**
worker 只能出站到 `sounder-gateway:9090` 和公网 443（模型 API），不能访问 MinIO、Postgres 或 Redis。
MinIO 只接受 Gateway、Server 和 MinIO 初始化 Job 连接；Server 使用只读归档账号。Postgres 和 Redis 只接受对应的 Server、Gateway 连接。

**`terminationGracePeriodSeconds: 300`**
留足一轮工具执行的时间，避免 SIGKILL 丢掉 Session 尾部。

**HPA 依赖 metrics-server**
集群没装 metrics-server 时 HPA 不会生效，但不会影响 Pod 运行。

## 已知缺口

- Postgres、Redis、MinIO 均为单副本，没有高可用；生产建议用托管服务或配置多节点存储。
- 没有 PodSecurityAdmission 标签（`restricted`），但容器已按该标准配置。
- 没有 ServiceMonitor / PrometheusRule，指标需要自行接入。
- 镜像未签名，供应链校验（cosign / SBOM）未配置。
