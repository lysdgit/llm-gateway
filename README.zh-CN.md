# LLM Gateway（大模型网关）

[English](README.md)

一个极少依赖的 Go 服务，把多个免费/自定义大模型服务商接口聚合到一个 **OpenAI 兼容** API 后面。调用方像用 OpenAI API 一样使用它；网关把每个请求路由到真实上游，在账号池里轮转，失败自动切换。

配置（服务商、组合、用户、设置）存放在内嵌的 SQLite 数据库里，通过内置 Web 管理后台实时编辑。全部配置也可以导出/导入为纯 SQL 文本，便于备份或版本管理。

## 为什么用 Go

- 空闲内存约 10–15 MB（`modernc.org/sqlite` 是纯 Go，无 CGO），对比 Python FastAPI 栈约 80–120 MB
- 原生 goroutine 处理并发上游调用
- 单个静态二进制，Docker 镜像多架构开箱即用
- OpenAI 协议就是 HTTP + JSON，服务端不需要 SDK

## 功能

- **OpenAI 兼容 API**：`/v1/chat/completions`、`/v1/completions`、`/v1/responses`、`/v1/models`、`/v1/embeddings`（`/v1/embeddings` 必须直连服务商 ID，见[组合](#组合combos)）
- **终端用户与一人一密钥**：在管理后台创建终端用户，每人一把独立的 `sk-gw-…` API 密钥（只显示一次，库里只存哈希），支持启停、过期、配额（token 总量或请求次数可选）、每分钟限流，以及按密钥/按模型的用量统计（后台有汇总卡片、按模型明细与近 30 天每日用量）
- **组合（Combos）**：虚拟模型 ID，扇出到服务商池，可配置轮转策略与失败感知切换
- **四种轮转策略**：`round-robin`（轮询）、`weighted-round-robin`（平滑加权轮询，Nginx 风格）、`priority`（按序故障转移）、`random`（随机）
- **`/v1/responses` 转换**：不支持 Responses API 的上游会被透明地经 chat completions 转换
- **健康检查与冷却**：失败上游进入可配置时长的冷却期，选路时自动跳过
- **流式**：SSE 直通（chat completions 与转换后的 Responses 格式流）
- **出口代理池**：每个上游密钥可固定一个出口代理（http/https/socks5），应对按源 IP 限流的上游
- **SQL 导出/导入**：把全部配置备份或迁移为可读的 `.sql` 文件
- **Web 管理后台**：管理服务商、组合、用户、设置；查看请求日志、健康状态与每小时请求量图表；测试连通性
- **单二进制**：前端资源经 `go:embed` 内嵌，无 npm、无构建步骤

## 快速开始

### Docker

```bash
docker run \
  -e GATEWAY_API_KEY=你的全局密钥 \
  -e DASHBOARD_PASSWORD=后台密码 \
  -e DASHBOARD_SECRET=至少32字符的随机字符串 \
  -e DB_PATH=/data/gateway.db \
  -v gateway_data:/data \
  -p 8080:8080 \
  ghcr.io/foxy1402/llm-gateway:latest
```

然后打开 `http://localhost:8080/dashboard/`，用 `DASHBOARD_PASSWORD` 登录。`latest` 标签在每次推送 `main`/`master` 时重建，提供 `linux/amd64` + `linux/arm64`。

**数据目录权限**：镜像以 distroless `nonroot` 用户（uid/gid 65532）运行，内置 `/data` 目录归该用户所有。用命名卷（`-v gateway_data:/data`）首次挂载会继承属主，开箱即用。在挂载了其他路径或强制 root 属主卷的 PaaS 上，网关写不了 SQLite，会以 `unable to open database file (14)` 退出。解决办法（按优先级）：

- 把 `DB_PATH` 指向平台保证可写的路径（通常是挂载的应用存储卷）。
- 预先以 uid 65532 建卷，如 `docker run --rm -v gateway_data:/data alpine chown -R 65532:65532 /data`。
- 平台强制特定 uid 时，用 `docker run --user <uid> …` 并配可写的 `DB_PATH`。

### 从源码运行

需要 Go 1.25+（见 `go.mod` 与 `modernc.org/sqlite v1.55` 依赖）。

```bash
export GATEWAY_API_KEY=你的全局密钥
export DASHBOARD_PASSWORD=后台密码
export DASHBOARD_SECRET=至少32字符的随机字符串
go run ./cmd/gateway
```

首次启动会创建空的 SQLite 数据库。在管理后台添加服务商和组合。

### Docker Compose / Portainer

见 [`docker-compose.example.yml`](docker-compose.example.yml)。

## 环境变量

所有启动/密钥类配置来自环境变量，其余都在 SQLite 里、经管理后台维护。

| 变量 | 必填 | 默认 | 说明 |
|---|---|---|---|
| `GATEWAY_API_KEY` | 是 | — | 调用方访问 `/v1/*` 的全局 Bearer 密钥（与用户密钥并存） |
| `ADMIN_API_KEY` | 否 | 同 `GATEWAY_API_KEY` | `/admin/*` 管理接口的密钥；把全局密钥分发给客户端后建议单独设置 |
| `DASHBOARD_PASSWORD` | 是 | — | Web 管理后台登录密码 |
| `DASHBOARD_SECRET` | 是 | — | 签名会话 Cookie 的随机字符串（至少 32 字符），生成方法见下 |
| `GATEWAY_LISTEN` | 否 | `:8080` | 监听地址，接受 `:8080`、`8080`、`0.0.0.0:8080` |
| `GATEWAY_LOG_LEVEL` | 否 | `info` | `debug` \| `info` \| `warn` \| `error` |
| `DB_PATH` | 否 | `./gateway.db` | SQLite 文件路径（Docker 里用挂载卷） |
| `REQUEST_TIMEOUT` | 否 | `60s` | 单次尝试的连接 + 响应头超时；流式正文不受此限（90 秒无数据才判卡死） |
| `REQUEST_BUDGET` | 否 | `10m` | 单个客户端请求在全部轮转尝试上的总时长上限 |
| `STREAM_STALL_TIMEOUT` | 否 | `90s` | 流式响应多久没收到数据块判定卡死并终止 |
| `ATTEMPT_BACKOFF_BASE` | 否 | `100ms` | 轮转到下一个账号/服务商前的首次退避延迟（指数增长）；`0` 关闭 |
| `MAX_REQUEST_BODY_MB` | 否 | `25` | `/v1/*` 请求体大小上限（MB），发大图时调大 |
| `MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER` | 否 | `10` | 单个请求内同一服务商最多尝试几个账号（密钥） |
| `MIN_COMPLETION_TOKENS` | 否 | `16` | 智能修复把过小的 `max_tokens` 抬升到的下限；`0` 关闭该修复 |
| `MODEL_ALIASES` | 否 | — | 逗号分隔的 `传入名=目标名` 兜底映射，如 `gpt-4o=mycoding` |
| `ALLOW_PRIVATE_BASE_URL` | 否 | `0` | 设 `1` 允许服务商 `base_url` 指向内网/本机地址（本地模型服务时才需要） |
| `BAN_MAXFAIL` | 否 | `5` | 后台登录失败封禁阈值（窗口内失败次数）；`0` 关闭 |
| `BAN_FIND_TIME` | 否 | `10m` | 登录失败计数窗口 |
| `BAN_TIME` | 否 | `30m` | 基础封禁时长（重复触发翻倍） |
| `BAN_MAX_TIME` | 否 | `24h` | 封禁时长上限 |
| `TRUSTED_PROXY` | 否 | `0` | 封禁判定是否信任 `X-Forwarded-For`。仅当网关前面有你信任、且会重写该头的反向代理/平台边缘时设 `1`；裸云主机直接开端口、家里端口转发直达网关时必须保持 `0`，否则攻击者可伪造 IP 绕过封禁 |
| `DASHBOARD_SECURE_COOKIE` | 否 | 同 `TRUSTED_PROXY` | 后台会话 Cookie 是否强制带 `Secure` 属性 |

### 生成 DASHBOARD_SECRET

任意 ≥32 字符的密码学随机字符串即可，本地生成：

| 平台 | 命令 |
|---|---|
| Windows (PowerShell) | `-join ((48..57)+(65..90)+(97..122) \| Get-Random -Count 48 \| ForEach-Object {[char]$_})` |
| macOS / Linux | `openssl rand -base64 32` |

优先本地生成——它签名后台会话 Cookie，不要粘贴到第三方网站。

## 核心概念

### 终端用户与 API 密钥（一人一密钥）

除了全局 `GATEWAY_API_KEY`，网关可以给**每个终端用户发一把独立密钥**，把密钥分给不同的人、逐个管控。在管理后台 **Users** 页（或 `/dashboard/api/users`）管理：

- 创建用户时生成其唯一密钥（`sk-gw-` + 64 位十六进制）。明文**只显示一次**，库里只存 SHA-256 哈希，数据库泄露也不泄露可用密钥。把明文发给对应的人，让他当 `OPENAI_API_KEY` 用。
- **重置密钥（Reset key）**原地重新生成：旧明文立即失效，用量统计、配额、限流、过期设置保留。
- 每把密钥可**启用/停用**（用户也可整体停用）、设**过期时间**、设**配额**（可选按 **token 总量**或按**请求次数**，创建/编辑时选类型和数值，超限拒绝）、设**每分钟请求数限流（RPM）**。
- 用量按密钥、按调用方所用模型名统计：请求次数，以及上游 usage 报告的 prompt/completion/total token（流式也尽量提取；上游不报 usage 时该请求计次数、token 记 0）。请求日志记录每次调用的用户/密钥。Users 页顶部有汇总卡片（总用户数、累计请求/token、今日请求/token），每个用户点 **Stats** 可展开累计按模型明细和近 30 天每日用量（按服务器本地日期、来自请求日志；全局密钥的流量不计入）。`GET /dashboard/api/users` 返回 `{summary, users}`，每个用户含累计 `usage`、`today` 和补零的 `daily`（30 天）。
- 拒绝语义：未知/已删除密钥 `401 invalid_api_key`；用户停用/密钥停用/密钥过期 `403`（`user_disabled` / `key_disabled` / `key_expired`）；配额耗尽 `403 quota_exceeded`；限流 `429 rate_limit_exceeded` 并带 `Retry-After`。
- 全局 `GATEWAY_API_KEY` 与用户密钥并存，原有单密钥部署不受影响。token 配额在分发前按已累计用量检查，所以跨线那一次请求可能超额一点，下一次起拒绝；请求次数配额是精确的。限流窗口在内存里，重启清零（配额在 SQLite 里，重启不丢）。
- 用户、密钥哈希与用量计数包含在 SQL 导出/导入里，恢复后密钥继续可用。

管理 API（需后台登录会话）：

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/dashboard/api/users` | `{summary, users}`：汇总（总用户/累计/今日）+ 用户列表（含密钥状态、累计/今日/近30天用量，不含明文） |
| `POST` | `/dashboard/api/users` | 创建用户并生成密钥，响应含一次性明文 `api_key` |
| `PUT` | `/dashboard/api/users/{id}` | 改名、启停用户/密钥、过期、配额类型与数值、RPM |
| `POST` | `/dashboard/api/users/{id}/reset-key` | 重置密钥，响应含新明文，旧密钥失效 |
| `DELETE` | `/dashboard/api/users/{id}` | 删除用户及其密钥与用量统计 |

创建/编辑请求体示例：`{"name":"张三","quota_type":"tokens","quota_limit":1000000,"rate_limit_rpm":60,"expires_at":1893456000}`。`quota_type` 取 `none`（无配额）/ `tokens` / `requests`；`expires_at` 为 Unix 时间戳，`null` 表示永不过期。

### 服务商（Providers）

一个服务商是一个上游大模型接口：base URL、认证密钥、模型名、权重、标签、启用开关、是否原生支持 `/v1/responses`。它的 **ID** 就是调用方填的 `model`。

**base URL** 是包含版本路径的完整 OpenAI 兼容根地址，网关直接在其后拼端点路径，所以版本由你控制：

- `https://api.groq.com/openai/v1` → `…/openai/v1/chat/completions`
- `https://generativelanguage.googleapis.com/v1beta/openai` → `…/v1beta/openai/chat/completions`
- `https://open.bigmodel.cn/api/paas/v4` → `…/api/paas/v4/chat/completions`

不做版本探测启发式，任何 OpenAI 兼容地址（含自定义根路径）开箱可用。每个服务商可挂多个账号（密钥）轮转，被限流的密钥不会拖垮整个服务商；每个账号还可固定一个出口代理。

### 组合（Combos）

组合是一个虚拟模型 ID，绑定一组服务商成员和轮转策略。调用方发 `model: "<组合ID>"`，网关挑一个健康成员，失败换下一个。

| 策略 | 行为 |
|---|---|
| `round-robin` | 成员均匀轮转 |
| `weighted-round-robin` | 按权重比例平滑轮转 |
| `priority` | 永远按顺序尝试，跳过不健康成员（经典故障转移） |
| `random` | 按权重随机挑健康成员 |

**`/v1/embeddings` 不能走组合——这是设计，不是 bug。** 不同模型的向量维度/空间不互通，组合轮转会把文档和查询嵌到不同空间，检索结果无意义且不报错。embeddings 必须直连服务商 ID；同一服务商的多个密钥之间仍会轮转自愈。

### 失败与冷却

上游返回可重试状态（默认 `401, 402, 403, 408, 425, 429, 500, 502, 503, 504, 509`）或超时时，网关记录失败并冷却该**账号**（密钥）——同服务商的兄弟密钥继续轮转。冷却从 `health.cooldown` 秒（默认 60）起指数退避（翻倍，上限 30 分钟）加抖动。纯超时只记短暂软惩罚，避免慢但健康的服务商抖动。

### 智能模式（Smart mode）

- **`max_tokens` / `max_completion_tokens` 字段名**：某些推理模型只认其中一个。网关识别这类报错后自动改名重试一次并记住该账号的偏好，也可在后台手动固定。
- **token 预算太小**：请求被以「预算太小无法输出」拒绝时，自动抬升到下限（默认 16）重试一次。
- **工具调用被拒**：`/v1/chat/completions` 拒绝带 tools 的请求时，先改走 `/v1/responses` 转换，再退回注入 `reasoning_effort: "none"`。

## API 示例

```bash
# 列模型（全局密钥或任一用户密钥均可）
curl -H "Authorization: Bearer $GATEWAY_API_KEY" http://localhost:8080/v1/models

# 对话补全
curl -H "Authorization: Bearer sk-gw-用户密钥" \
     -H "Content-Type: application/json" \
     -d '{"model":"free-mix","messages":[{"role":"user","content":"你好"}]}' \
     http://localhost:8080/v1/chat/completions

# Responses API
curl -H "Authorization: Bearer sk-gw-用户密钥" \
     -H "Content-Type: application/json" \
     -d '{"model":"free-mix","input":"讲个笑话","instructions":"简短点"}' \
     http://localhost:8080/v1/responses
```

流式加 `"stream": true`，网关直通 SSE。上游不支持 Responses 时自动与 chat completions 互转。

管理接口（`ADMIN_API_KEY`，未设则用全局密钥）：`GET /admin/status`、`POST /admin/reload`、`GET /admin/export`、`POST /admin/import`。探活：`GET /healthz` 恒 200；`GET /readyz` 有启用服务商时 200，否则 503。

## 导出 / 导入

后台 Export/Import 页（或 `/admin/export|import`）生成纯 `.sql` 文件，包含服务商、账号、组合、代理、设置，以及终端用户、密钥哈希与用量计数。导入会整体替换这些配置（事务执行，出错回滚）。注意导出文件含上游密钥明文，请当作凭据材料保管；用户密钥在导出里只有哈希，明文不可恢复。

## 管理后台

位于 `/dashboard/`，用 `DASHBOARD_PASSWORD` 登录。页面：

- **Overview** — 服务商/组合计数、今日请求、健康表、最近请求
- **Providers** — 服务商增删改、权重/标签、启停、连通性测试、多账号与出口代理固定
- **Combos** — 组合增删改、拖拽排序成员、测试
- **Proxies** — 出口代理池管理与连通性测试
- **Users** — 终端用户一人一密钥：创建（密钥只显示一次）、启停、过期、配额（token/次数）、RPM 限流、重置密钥、按密钥/模型用量统计（汇总卡片、Stats 展开按模型与近30天每日明细）
- **Logs** — 按服务商/端点/错误过滤、分页、24 小时堆叠柱状图
- **Settings** — 冷却、轮转错误码、日志保留
- **Export/Import** — SQL 备份与恢复

前端是无构建步骤的原生 JS，经 `go:embed` 内嵌进二进制。

## 开发

```bash
go build ./...     # 构建
go test ./...      # 单元 + 集成测试
go vet ./...       # 静态检查
```

项目结构：

```
cmd/gateway/         入口、环境变量解析、启动
internal/config/     环境变量 + 领域类型
internal/store/      SQLite 打开/迁移、CRUD、导出/导入
internal/registry/   内存中的服务商/组合缓存 + 健康/冷却
internal/proxy/      请求转换、轮转/重试、SSE 流式
internal/auth/       Bearer 密钥（含用户密钥）+ 后台会话认证
internal/dashboard/  后台 JSON API + 内嵌 SPA
internal/middleware/ 日志 + panic 恢复
```

推送前可用 `scripts/deploy-smoke.ps1` 做 PaaS 冒烟测试（构建镜像、以 nonroot 启动、驱动后台 API、验证流式 usage 落日志）。

## 错误行为

| 场景 | 行为 |
|---|---|
| 上游 401 / 402 / 403 / 408 / 425 / 429 / 5xx | 轮转到下一个账号（先同服务商，再下一个组合成员），该账号进冷却 |
| 全部账号/成员耗尽且有上游响应 | 透传最后一个真实状态码与响应体（含 `Retry-After`、`X-RateLimit-*`） |
| 全部耗尽且无上游响应 | `502`，OpenAI 格式错误 |
| 密钥无效/已删除 | `401 invalid_api_key` |
| 用户/密钥停用、密钥过期 | `403 user_disabled` / `key_disabled` / `key_expired` |
| 配额耗尽（token 或次数） | `403 quota_exceeded` |
| 超过每分钟限流 | `429 rate_limit_exceeded`，带 `Retry-After` |
| 未知模型 | `404`，OpenAI 格式错误 |
| `/v1/embeddings` 用组合 ID | `404`（embeddings 必须直连服务商） |
| 请求体过大 | `413` |

## 许可证

MIT
