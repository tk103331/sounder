# Sounder 远程桌面方案调研

> 调研日期：2026-11-26。目标是让用户通过浏览器查看并操作运行在 Sounder Worker 上的 Linux 图形桌面，包括 Agent 使用 GUI 应用的场景。

## 结论

实施决策：使用包含 KasmVNC 的 `sounder-worker` 镜像，让 Worker API 与图形桌面运行在同一容器和 workspace。桌面端本机容器用 loopback 端口和本机反代访问；云端 Docker Worker 通过控制面私有网络访问，Server 以短期桌面票据反代 HTTP/WebSocket。每个云端 Worker 单独生成 VNC 密码，密码只由 Server 读取并注入上游认证。

桌面媒体不经过 Gateway RPC/SSE；目前云端 WebSocket 经 Server 的同源反代直连私有 Docker 网络中的 Worker。该实现适用于 Docker Provisioner 与共网部署；Kubernetes 和认领式 Worker 仍需独立的媒体转发链路。若公网延迟或编码效率成为瓶颈，再评估 WebRTC/TURN 或 Selkies。

这里的“远程桌面”指的是远程查看、鼠标键盘操作 Linux 桌面，不是把现有 Worker 的终端/API 画面重新包装成桌面。桌面必须有独立显示服务、桌面环境和输入通道。

两种项目都能提供浏览器桌面；KasmVNC 通过 Webtop 容器能更快接入本机桌面原型，Selkies 的强项是后续需要更低延迟视频编码时的调优空间。两者都不能把媒体帧塞进 Sounder 现有 RPC/SSE 通道。

## 项目比较

| 项目 | 设计与传输 | 优势 | 代价与适用边界 |
|---|---|---|---|
| [Selkies](https://github.com/selkies-project/selkies) | Linux X11 / Wayland；浏览器客户端；默认 WebSocket，支持可选 WebRTC；H.264/H.265/VP8/VP9/AV1，尽可能用 GPU 编码 | 面向容器、Kubernetes、HPC；兼顾低延迟视频、键鼠、剪贴板、音视频外设；WebSocket 可复用 HTTP/TCP 入口，WebRTC 可用于较低延迟场景 | 服务端主要是 Python 应用，媒体路径含 Rust 扩展；要验证具体镜像、GPU 编码器、浏览器解码及反向代理；WebRTC 需要 ICE/STUN/TURN 网络规划。MPL-2.0，分发修改版时需审查被修改文件及依赖组件许可证 |
| [KasmVNC](https://github.com/kasmtech/kasmvnc) | 自带 WebSocket/Web 服务，以现代浏览器技术显示远端桌面；支持 WebRTC/TURN、WebP/JPEG、QOI 等 | 独立运行相对直接；有多用户权限、剪贴板、IME、相对鼠标、瓶颈统计；可用 WebSocket 反向代理，适合作为成熟 VNC 风格方案或原型 | 目标是 Web VNC，但已不遵循标准 RFB；要核对客户端嵌入能力、发行版/桌面环境与音频体验。与 Kasm Workspaces 平台的企业级编排能力是不同产品范围；部署前需按选定版本核查许可证及组件清单 |
| [Apache Guacamole](https://guacamole.apache.org/) | guacd 代理 RDP/VNC/SSH，浏览器通过 Guacamole 协议连接 | 多协议接入成熟，适合连接已有 RDP/VNC 服务器；浏览器无客户端安装 | 对 Sounder 自己创建 Linux 图形会话，仍要另建 VNC/RDP 服务；通常需额外代理层，视频型 GUI/3D 的交互体验不是首选 |

## 与 Sounder 当前架构的对应

仓库已有 Worker → Gateway 出站隧道、按 `workerId` 转发 RPC、SSE 事件扇出和桌面设备注册。相关实现见 [sounder-gateway README](../sounder-gateway/README.md)、[gateway client](../sounder-server/internal/gateway/client.go) 和 [tunnel connection](../sounder-gateway/internal/tunnel/conn.go)。

当前通道不适合媒体：RPC 采用请求/响应 JSON，Server 端读响应体上限为 8 MiB；事件通道是 SSE 和有界 ring buffer。这些机制适合控制与状态通知，不适合连续、双向、大流量的视频与输入数据。

建议新增独立的 **Desktop Session** 概念，和 Agent 会话关联但不混为同一个协议：

```text
Web Client
   ├── HTTPS/WSS ── Sounder API：登录、授权、创建/关闭桌面
   └── HTTPS/WSS ── Sounder Server 反代 ── 私有网络 ── Worker + KasmVNC
                                                         ├── Xfce/KDE + X11/Wayland
                                                         └── 与 Agent Worker 共享 workspace
```

桌面运行在 **Linux Worker 容器** 中。Kasm 与 Worker 共用容器、UID、display 和 workspace；桌面端口不映射到公网，只由控制面代理访问。不要让浏览器连接宿主机显示服务，也不要把桌面开放到公网入站端口。

## 传输设计

### 阶段一：WebSocket/TCP 中继

客户端到 Gateway 建立专用 WSS 连接。Gateway 做身份校验、桌面会话授权、字节转发和限流；控制帧与媒体帧可在同一连接内复用，但必须有连接级别的会话绑定与配额。Worker 继续主动出站连 Gateway，桌面服务端口只绑定容器内部回环/私网。

优点是可穿过常见 HTTPS 代理和企业防火墙，部署拓扑与现有反向隧道相近。缺点是媒体经过 TCP 时，丢包会造成队头阻塞，公网高延迟下的交互手感可能下降。应先做真实网络体验验证，再决定是否扩大部署。

### 阶段二：WebRTC 媒体直连/中继

控制和信令仍经 Sounder API/Gateway；媒体改走 WebRTC。客户端优先尝试 ICE 直连，失败后通过 TURN 中继。TURN 凭证由控制面按桌面会话短期签发，不在客户端暴露长期凭证。若网络环境阻断 UDP，回退到 WebSocket/TCP。

不能假设“用了 WebRTC 就不用 Gateway”：设备发现、登录、授权、会话建立、密钥/ICE 参数下发仍需控制面；TURN 也可能承载媒体流量并产生显著带宽成本。

## 鉴权与会话授权

- API 登录令牌只用于控制面，**不直接作为桌面媒体长期凭证**。
- 每次桌面连接签发短期、单会话、具备 `viewer` 或 `controller` 角色的 token；关闭会话或撤销设备时立即失效。
- 同一桌面会话支持多个 viewer；键鼠控制用单一 driver 租约，避免多个用户抢输入。任何时刻可以本机暂停/断开远程控制。
- Gateway 按已授权的 `desktopSessionId → workerId` 路由，不提供任意 HTTP 代理或通用端口转发。
- 不将主 token、Worker 静态 token 放入 URL 查询参数；浏览器无法在原生 WebSocket 握手中设置任意 Authorization header 时，使用短效一次性票据或受约束的子协议，并确保代理访问日志不记录凭证。
- 桌面页面与 Sounder UI 同源嵌入或使用严格 CSP 的受信 origin；限制 `frame-ancestors`、跨源访问和剪贴板权限。
- 记录连接建立/结束、用户、设备、角色和网络路径。屏幕内容与键鼠输入默认不写审计日志。

Selkies Secure Mode 提供 master token 与按会话配置的 viewer/controller token 表，可作为角色模型参考；master token 必须只留在控制面，绝不能发给浏览器。KasmVNC 也支持多用户权限，但需确认其当前版本 API 与 Sounder 授权模型的集成方式。

## 生命周期与资源

桌面会话状态建议为 `starting → ready → connected → idle → stopping → stopped/failed`。控制面创建/销毁；Worker 报告就绪和健康状态。无连接空闲一段时间后可冻结/关闭桌面，用户重连时恢复图形进程或重新创建会话。

资源限制需要按桌面而非只按 Agent turn 配置：CPU 编码回退、GPU 编码器并发、内存、共享内存、屏幕分辨率/帧率、视频带宽和最大连接数。首版默认 1080p、30fps、H.264，自适应码率；允许用户在设置中降低帧率/分辨率。Agent 操作和人工控制共享同一桌面状态，需在 UI 明确显示实时控制者。

## 许可证与供应链检查

- Selkies 主项目采用 MPL-2.0，官方文档指出媒体扩展和 vendored 组件还包含其他许可证，需按实际镜像做 SBOM 与分发义务审查。
- KasmVNC 与其镜像/工作区产品要分别核对许可证，不能把 Kasm Workspaces 的许可条件直接套到独立 KasmVNC，也不能只看仓库主许可证。
- 固定容器镜像 digest 和上游版本；升级前检查 CVE、浏览器兼容、编码器可用性与许可证变化。

## 建议落地顺序

1. **Worker 镜像**：在 `sounder-worker` 镜像内运行 KasmVNC，Worker 与桌面共享同一 workspace；云端每个容器使用独立 VNC 密码。
2. **产品链路**：短期桌面票据、Web UI 嵌入和关闭/重连已接入；控制面验证设备归属后代理 WebSocket。
3. **运行拓扑**：Docker Provisioner 将 Worker 加入控制面私有网络；Kubernetes 与认领式 Worker 后续接入独立的媒体转发链路。
4. **WebRTC**：以真实公网网络测量交互延迟、带宽与 TURN 命中率后再启用；保留 TCP 回退。
5. **GPU 与规模化**：再按 NVIDIA/Intel/AMD 环境加入硬件编码、Kubernetes GPU 调度、桌面镜像池和空闲回收。

首轮验收关注：桌面启动时间、端到端输入延迟、1080p 画质与带宽、弱网恢复、无 GPU 时 CPU 占用、多个 viewer 下的授权正确性、设备吊销后的断连时效，以及容器崩溃后 workspace/Agent 会话是否仍可恢复。

## 参考资料

- [Selkies 文档与架构](https://docs.selkies.io/latest/design/)
- [Selkies Secure Mode](https://docs.selkies.io/latest/secure-mode/)
- [Selkies WebRTC 与防火墙说明](https://docs.selkies.io/latest/firewall/)
- [Selkies Licensing](https://docs.selkies.io/latest/licensing/)
- [KasmVNC 项目与功能](https://github.com/kasmtech/KasmVNC)
- [KasmVNC 1.5.2 文档](https://docs.kasmvnc.com/docs/)
- [KasmVNC 反向代理配置](https://docs.kasmvnc.com/how-to/reverse_proxy/)
- [Apache Guacamole 架构](https://guacamole.apache.org/doc/gug/guacamole-architecture.html)
