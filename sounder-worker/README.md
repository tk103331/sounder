# Sounder Worker

唯一执行层。桌面（本地容器 / 裸进程）与云端（K8s Pod）运行同一份二进制。
内部用 PiG Go SDK，**每会话一个 `coding.Runtime`**。

> 代码未在本机编译（项目规则禁止构建）。`API-CHECK` 注释处需按 pin 的 PiG commit 校准签名。

## 结构

```
cmd/sounder-worker/        启动器：flags、监听、信号、优雅终止
internal/protocol/     控制端与 Worker 的唯一契约（Envelope / 请求体）
internal/session/      Actor（PiG 生命周期）与 Manager（多会话 + 配额）
internal/api/          HTTP + SSE + 多端订阅
Dockerfile             与云端同 digest
```

## 运行

```bash
go mod tidy
go run ./cmd/sounder-worker -addr=127.0.0.1:8080 -data=/tmp/sounder-data -model=openai/gpt-5 -max=4

# 本地 Ollama（模型必须支持 tools，例如 qwen2.5:3b）
OLLAMA_HOST=http://127.0.0.1:11434/v1 go run ./cmd/sounder-worker \
  -addr=127.0.0.1:8080 -data=/tmp/sounder-data -model=ollama/qwen2.5:3b -max=4

# 其他 OpenAI 兼容服务：用 models.json 指定 baseUrl/api
go run ./cmd/sounder-worker -models-file=/path/to/models.json ...

# 需要被远程控制时，连上 Gateway（桌面 Worker 在 NAT 后面走这条）
go run ./cmd/sounder-worker -addr=127.0.0.1:8080 -data=/tmp/sounder-data \
  -model=openai/gpt-5 -gateway=ws://127.0.0.1:9090/v1/tunnel -worker-kind=desktop
```

启动后输出一行，供桌面启动器解析：

```text
READY {"addr":"127.0.0.1:8080","token":"...","capacity":4}
```

## API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/meta` | 协议版本、PiG 版本、feature 列表 |
| POST | `/v1/sessions` | 创建会话 |
| GET | `/v1/sessions` | 列表 + 容量 |
| DELETE | `/v1/sessions/{id}` | 销毁会话 |
| POST | `/v1/sessions/{id}/prompts` | 发送 prompt，立即返回 `started` |
| POST | `/v1/sessions/{id}/cancel` | 取消当前 turn |
| GET | `/v1/sessions/{id}/events?after=N` | SSE，多端可同时订阅 |
| GET | `/v1/sessions/{id}/history?turns=20` | 返回最近 N 轮完整消息；`limit` 可按消息条数读取 |
| GET | `/v1/approvals` | 待审批列表 |
| POST | `/v1/approvals/{id}` | 批准 / 拒绝 / 改参数 |
| GET | `/healthz` `/readyz` | 存活 / 就绪（满员时 503） |

## 已验证的模型

- `minimax-cn/MiniMax-M3`（`MINIMAX_CN_API_KEY`）：文本流、历史、settled 均正常。

## 已实现的设计要点

- **每会话四件套独立**：`CWD` / `AgentDir` / `SettingsManager` / `SessionManager` 由 Manager 按 `sessions/<id>/` 分配。
- **事件归一化**：PiG 的 `AgentEvent` 不透给前端，统一成 `Envelope`；未知类型以 `raw.<type>` 保留。
- **多端订阅**：`Actor.Subscribe(after)` 每人一条 channel + 内存历史补发，慢消费者丢弃不阻塞 Agent。
- **立即返回**：`prompts` 返回 202 + `started`，结果走 SSE，与 PiG RPC 语义一致。
- **优雅终止**：SIGTERM → 停止接新请求 → `CloseAll()`（session → runtime → services）。
- **固定 `PIG_HOME`**：绝不读宿主 `~/.pig`。

## 限制与持久化

- **审批**：通过 PiG 官方 `SessionStartOptions.BeforeToolCall` 钩子挂载。L2（`bash`）等工具执行前会阻塞等待人工确认，拒绝时以 error tool result 回给模型。
- **工具白名单**：当前用 PiG 默认工具集，按级别审批但不裁剪。
- **历史展示**：Web 和桌面页默认展示最近 20 轮；history API 支持 `turns=1..100`，完整归档仍保留在 Session JSONL 和 MinIO 中。
- **事件重放**：`after` 目前只回放内存中的最近 2048 条事件；完整消息历史由 history API 从 Session JSONL 读取。
- **会话归档**：配置 Gateway 和绑定当前 Worker ID 的签名 Gateway token 后，Worker 通过 Gateway 恢复本地缺失的 JSONL 与 `plan.json`，每轮完成后上传该轮完整消息 JSONL 和摘要统计；Worker 不持有对象存储凭据，也不连接 MinIO。轮次 Token 包含 cache read/write 子项，`inputTokens` 包含普通输入与缓存 Token，`totalTokens=inputTokens+outputTokens`；无法完整统计时标为 `partial` 或 `unknown`。
- **轮次计数口径**：`message_count` 统计 user、assistant、toolResult 消息；`tool_call_count` 统计 assistant 消息中的 toolCall 块；`model_call_count` 统计带 provider/model/API 信息的 assistant 模型响应。
- **认证**：只有静态 Bearer token，没有 mTLS / 设备证书。
