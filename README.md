<div align="center">

## 一、项目概述

面向智能体（agent）的多供应商 LLM 网关：客户端按**模型族**使用原生协议，网关在转发链路上补齐治理语义。

薄层边界只有三步：

1. **只读治理字段** —— 从原生请求体里取 `model`（Gemini 取路径）与 `stream` / 输出上限，其余字段不解析；
2. **只改一个字段** —— 请求体的 `model` 由注册表别名改写为 `upstream_model`，其余字段逐字保留（值不重编码，键序可能重排）；
3. **只注入一处费用** —— 响应逐字转发，唯一注入是 usage 上的 `cost_yuan`（元，6 位小数字符串）。

**设计要点**：

- **三条原生入口** —— `/v1/responses`（OpenAI Responses）、`/v1/messages`（Anthropic Messages）、`/v1beta/models/{model}:generateContent|streamGenerateContent`（Gemini 原生），另有 `/v1/embeddings`。入口协议与模型族由注册表 `protocol` **强制绑定**，错配 400，⛔ 不静默跨形状翻译。
- **注册表唯一真源** —— 模型别名、上游模型、协议、能力、上下文窗口、配额、熔断参数、调用方与虚拟 key 全在 `-config` JSON；`GET /v1/models` 由注册表生成；列表外模型 404，⛔ 不透传任意模型名。
- **路由可复现** —— `priority`（同输入 + 同注册表 + 同配置 ⇒ 同决策）/ `round_robin`（显式计数器驱动，跨请求不可复现）。模型在请求发出时已确定：**网关不重试、不换端点、不换模型**，失败原样返回，退避与换模型由调用方负责。
- **熔断三态** —— 连续可归因失败 → 冷却 → 半开探测；冷却期直接 502 `endpoint_cooling`（状态见管理面 `/admin/health`）。熔断状态只在**进程内**，不跨实例、不走 Redis。
- **多层治理** —— 调用方鉴权与 scope、端点契约配额（`tpm` / `rpm` / `concurrency_limit`）、上游多 key 令牌池、调用方级配额、过载闸 `--max-in-flight`；限流 / 并发 / 过载超限 429 + `Retry-After`（预算触顶只回 429）。
- **统一计量** —— usage 按协议与供应商归一（缓存读 / 写分列、reasoning 单列），费率表计费（峰时倍率、阶梯价、长上下文档）；流式与非流式回传同值 `cost_yuan`。
- **安全** —— 凭据只从环境变量读（注册表只存 `credential_ref`）、调用方 key 与供应商 key 两域解耦、日志统一脱敏、出网默认禁内网、非环回强制 TLS（可选 mTLS）、管理面与 pprof 只绑内网 / 环回。
- **无状态** —— 注册表与费率表是文件，运行期计数在内存（单实例）或 Redis（多实例），⛔ 不连数据库。

技术栈 **Go 1.27**，核心链路纯标准库。⚠️ `go.mod` 仍列着三个供应商 SDK（`anthropic-sdk-go` / `openai-go` / `genai`），删除 adapter 后代码已无引用，属待清理依赖；当前二进制不依赖它们。

## 二、能力总览

| 能力          | 要点                                                                                                                      | 详见                               |
| ------------- | ------------------------------------------------------------------------------------------------------------------------- | ---------------------------------- |
| 原生入口      | Responses / Messages / Gemini 三条透传 + Embeddings；只改 `model`                                                       | [ARCHITECTURE](ARCHITECTURE.md) 5   |
| 注册表        | 端点、模型别名、协议、能力、配额、熔断、调用方、虚拟 key                                                                  | 6.3                                |
| 路由          | `priority` / `round_robin`；不重试、不换模型、不静默降级                                                              | [ARCHITECTURE](ARCHITECTURE.md) 6   |
| 熔断          | 三态；冷却期 502 `endpoint_cooling`；进程内状态                                                                         | [ARCHITECTURE](ARCHITECTURE.md) 6.3 |
| 限流与过载    | 端点契约桶、调用方桶、端点 / 调用方并发位、过载闸；限流 / 并发 / 过载 429 + `Retry-After` + `wait`（预算 429 不带）   | [ARCHITECTURE](ARCHITECTURE.md) 6.1 |
| 多 key 令牌池 | `per_key` / `shared` / `key_limits` / `concurrency_per_key`；Responses / Messages 入口在上游 429 时轮换同端点 key | [ARCHITECTURE](ARCHITECTURE.md) 6.2 |
| 调用方鉴权    | `key_hash` + 必填过期 + scope（模型 / 端点 / 预算）；401 三态同形                                                       | 6.3.2                              |
| 虚拟 key 内省 | 静态未命中时经 HTTP 问 NGAS；有效 5s / 无效 30s 缓存；fail-closed                                                         | 6.3.4                              |
| 计量与费用    | usage 归一；`cost_yuan`（元 / 6 位）；费用响应头                                                                        | [API](API.md) 3–6                  |
| 取消          | `X-Client-Request-Id` + `/v1/cancel`；断连检测；延迟取消窗口                                                          | [ARCHITECTURE](ARCHITECTURE.md) 7   |
| 配置热加载    | 费率表与路由参数热更；运行时组件变更显式拒绝并列出                                                                        | 6.4                                |
| 多实例        | Redis 共享计数；并发位与熔断不共享                                                                                        | 8.3                                |
| 可观测        | 结构化日志、Prometheus 指标、管理面视图                                                                                   | [ARCHITECTURE](ARCHITECTURE.md) 10  |
| 传输安全      | 非环回强制 TLS；`--tls-client-ca` 可选 mTLS                                                                             | 七                                 |
| 两段式停机    | readiness 503 摘流量 → 排空 → 超时强制取消                                                                              | 6.4                                |

## 三、架构速览

```mermaid
flowchart LR
  C["调用方<br/>NGAS / Harness / SDK"] --> E["入口层<br/>Responses · Messages · Gemini"]
  E --> A["调用方鉴权<br/>key_hash · scope · 审计"]
  A --> G["治理<br/>配额 · 预算 · 护栏 · 过载"]
  G --> R["注册表路由<br/>registry.Lookup"]
  R --> B{"熔断允许?"}
  B -- 否 --> X["502 endpoint_cooling"]
  B -- 是 --> T["令牌池选 key<br/>并发位 · 429 冷却"]
  T --> U["上游<br/>Responses / Messages / Gemini"]
  U --> N["usage 归一 + 计费<br/>cost.CalculateCost"]
  N --> O["响应逐字转发<br/>+ usage.cost_yuan"]
  S[("Redis（可选）")] -.->|共享计数| G
```

分层、包映射、请求生命周期与失败语义见 **[ARCHITECTURE.md](ARCHITECTURE.md)**。

## 四、目录结构

```text
FlyingGateway/
├── go.mod / go.sum
├── .env / .env.example          运行凭据模板（真值只进环境，⛔ 不入库）
├── AGENTS.md                    协作规则唯一来源
├── README.md / ARCHITECTURE.md / API.md
├── LICENSE
├── images/                      logo 等静态资源
├── cmd/
│   └── gateway/                 程序入口：flag 解析、装配、启动、信号与两段式停机
├── internal/
│   ├── server/                  HTTP 数据面与管理面：三条原生入口、执行、取消、熔断、令牌池、models/rates/limits 端点
│   ├── core/                    核心契约：Provider / APIShape / Usage / Cost(Yuan6) / ErrorCategory
│   ├── registry/                端点注册表（唯一真源）、调用方登记、虚拟 key 配置
│   ├── routing/                 上下文越界判定
│   ├── policy/                  令牌桶、契约限流桶、预算、护栏
│   ├── security/                出网校验、凭据注入形态、脱敏
│   ├── share/                   共享计数存储（内存 / Redis 双实现）
│   ├── introspect/              虚拟 key 内省客户端与进程内缓存
│   ├── usage/                   usage 归一（testdata/real 为真实样本）
│   ├── cost/                    费率表、峰时 / 阶梯 / 长上下文档、费用计算
│   ├── errors/                  错误九分类与上游错误解析
│   ├── telemetry/               异步批量日志、指标、span
│   └── version/                 版本载体（-ldflags 注入点）
├── config/
│   ├── gateway.example.json     端点注册表样例
│   ├── gateway.json             本仓正式注册表（当前 17 个端点 + 1 个 embedding）
│   └── rates.json               费率表（费用计量唯一数据源）
```

> `docs/`、`tests/`、`specs/`、`progress/`、`reference/` 为本地留档（`.gitignore` 排除，不入库）。

## 五、快速开始

### 5.1 构建

```bash
go build -o bin/gateway ./cmd/gateway

# 需要 --version 打印发布版本时注入 tag（版本唯一真值是 git tag）
go build -ldflags "-X github.com/zhaiwenjia/FlyingGateway/internal/version.Version=$(git describe --tags --always)" -o bin/gateway ./cmd/gateway
```

构建只产出 `bin/gateway`，不会启动服务；启动见 5.4。

### 5.2 环境变量

| 变量                                  | 用途                                                                                                                                        |
| ------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `<credential_ref>`                  | 上游凭据。注册表 `credential_ref` 写**变量名**（如 `DEEPSEEK_API_KEY`），真值由环境注入；同一端点多把 key 用逗号 / 换行分隔       |
| `EMBEDDING_API_KEY`                 | embedding 端点的凭据（本仓 `embeddings[].credential_ref` 当前值）；本地 Ollama 不校验，任意非空值即可；缺失 ⇒ 500 `credential_missing` |
| `GATEWAY_ADMIN_TOKEN`               | 管理面 Bearer token（仅开管理面时需要，缺失拒启）                                                                                           |
| `GATEWAY_REDIS_PASSWORD`            | Redis 密码（仅 `-redis-addr` 时需要；空 = 不发 AUTH）                                                                                     |
| `virtual_keys.token_env` 指定的变量 | 虚拟 key 内省服务令牌（仅启用内省时需要；⛔ 不写令牌本身）                                                                                  |

网关**不自动读 `.env`**（代码里没有 dotenv 加载），启动前显式导入：

```bash
set -a; . ./.env; set +a
```

systemd / 容器部署把同样的键值放进 `Environment=` / `-e` / 编排 secret，⛔ 不要把凭据写进注册表或启动参数。

### 5.3 配置

- `config/gateway.example.json` —— 注册表样例（字段逐条见 6.3）；
- `config/gateway.json` —— 本仓正式注册表（当前 17 个端点 + 1 个 embedding）；
- `config/rates.json` —— 费率表（每模型各类 token 的绝对单价，费用计量唯一数据源）。

### 5.4 启动与后台驻留

```bash
./bin/gateway -config config/gateway.json -rates config/rates.json -listen 127.0.0.1:8080

# 免构建直接跑
go run ./cmd/gateway -config config/gateway.json -rates config/rates.json -listen 127.0.0.1:8080
```

前台启动会一直占住终端，`Ctrl+C` 停止。要后台驻留：

```bash
set -a; . ./.env; set +a
mkdir -p logs
nohup ./bin/gateway -config config/gateway.json -rates config/rates.json -listen 127.0.0.1:8080 >> logs/gateway.log 2>&1 &
echo $! > logs/gateway.pid
```

停止用 `kill $(cat logs/gateway.pid)`（SIGTERM，同样走两段式停机）。`nohup` 只保证终端退出后继续运行，不负责开机自启或崩溃重启；需要时用 launchd / systemd。端口与日志文件名按部署替换。

三个路径参数都有默认值（`config/gateway.example.json` / `config/rates.json` / `:8080`）。⚠️ 默认 `:8080` 绑全接口且明文，**未启用 TLS 会拒绝启动**（同网段任何设备都能读到 prompt 与 API key）；本机请显式绑环回，对外部署给 `--tls-cert` / `--tls-key`（非环回**强制** TLS，可选 `--tls-client-ca` 开 mTLS）。

启动期还会拒绝以下形态：

- **没有调用方身份** —— `callers` 为空且 `virtual_keys` 未启用时，**任何监听地址**都拒绝启动（R25）；要保留无鉴权形态必须显式 `--allow-open`（启动日志打 WARN 承认风险）；
- 数据面绑全接口 / 非环回 / 主机名但未启用 TLS；
- 管理面地址不是环回或私网 IP 字面量、`GATEWAY_ADMIN_TOKEN` 为空；
- pprof 地址不是环回 IP 字面量；
- `--tls-cert` / `--tls-key` 不成对。

### 5.5 验证

```bash
curl http://127.0.0.1:8080/health           # {"status":"ok"}
curl http://127.0.0.1:8080/health/readiness # {"status":"ready"}
curl http://127.0.0.1:8080/v1/models -H "Authorization: Bearer $FG_CALLER_KEY"
```

### 5.6 停止与热加载

- **停止**：`Ctrl+C`（SIGINT）或 SIGTERM ⇒ 两段式停机：readiness 先转 503 摘流量 → 等在途请求收口（`--drain-grace`，默认 10s）→ 超时仍有在途则强制取消（`shutdown` 原因）后退出；
- **热加载**：`SIGHUP` 或管理面 `POST /admin/reload` 重读注册表 / 费率表（先校验后原子替换，失败保留旧表）；可热更与需重启清单见 6.4。

## 六、使用

### 6.1 调模型

`/v1/*` **默认强制** `Authorization: Bearer <caller key>`（缺失 / 无效 / 过期 ⇒ 401 通用错误，三态不区分防枚举）。请求体 `model` 填注册表别名（`GET /v1/models` 可查），不是上游真实模型名。

| 方法与路径                                                    | 说明                                                                |
| ------------------------------------------------------------- | ------------------------------------------------------------------- |
| `POST /v1/responses`                                        | OpenAI Responses 原生透传；只接受 `protocol: "responses"` 的端点  |
| `POST /v1/messages`                                         | Anthropic Messages 原生透传；只接受 `protocol: "messages"` 的端点 |
| `POST /v1beta/models/{model}:generateContent`               | Gemini 原生；只接受 `protocol: "gemini"` 的端点                   |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | Gemini 原生流式                                                     |
| `POST /v1/embeddings`                                       | OpenAI 兼容 embedding（独立 `embeddings` 路由表）                 |
| `POST /v1/tools/search` / `POST /v1/tools/fetch`          | DeepSeek Search / Fetch 代理（独立 `tools[]` 路由表，按次计费） |

**Responses**（当前注册表 17 个端点中 11 个是 responses 协议，可直接用；另有 3 个 messages、3 个 gemini）：

```bash
curl http://127.0.0.1:8080/v1/responses -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"model":"DeepSeek/DeepSeek-V4.1-Flash","input":"你好","stream":false}'
```

**Messages**（形状示例；`model` 须是注册表里 `protocol: "messages"` 的别名）：

```bash
curl http://127.0.0.1:8080/v1/messages -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"model":"<messages 模型别名>","max_tokens":256,"messages":[{"role":"user","content":"你好"}]}'
```

**Gemini**（形状示例；`model` 是注册表别名，写在路径上；`?alt=sse` 保留，`?key=` 会被剥离）：

```bash
curl "http://127.0.0.1:8080/v1beta/models/<gemini 模型别名>:generateContent" -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"contents":[{"role":"user","parts":[{"text":"你好"}]}]}'
```

⚠️ **Gemini SDK 注意**：网关的调用方鉴权只认 `Authorization: Bearer`；`x-goog-api-key` / `x-api-key` / `api-key` 属于调用方凭据头，**会被剥离**（凭据隔离），不会出网。用 google-genai 时把 key 放进 `Authorization` 头。

**Embeddings**：

```bash
curl http://127.0.0.1:8080/v1/embeddings -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"model":"qwen3-embedding","input":["会话到期判断","token 格式"]}'
```

⚠️ embedding 端点使用独立的 `credential_ref`（本仓为 `EMBEDDING_API_KEY`）。本地 Ollama 不校验 key，任意非空值即可；变量缺失 ⇒ 500 `credential_missing`。

**工具代理（DeepSeek Search / Fetch）**：

```bash
curl -i http://127.0.0.1:8080/v1/tools/search -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"query":"DeepSeek","count":1}'
curl -i http://127.0.0.1:8080/v1/tools/fetch -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" -d '{"url":"https://example.com/"}'
```

调用方需在 `scope.tools` 显式授权 `["search","fetch"]`（空 = 默认拒绝）；上游凭据复用 FG 已有 `DEEPSEEK_API_KEY`；成功 200 返回 `X-Gateway-Cost-CNY` / `X-Gateway-Cost-Source: estimated`（按 `config/rates.json` 的 `tools[]` 按成功请求计价，5 元/千次 ⇒ `0.005000`；成功但无结果/空正文 ⇒ `0.000000`）。细节见 [API.md](API.md) 14。

**流式**：请求体 `"stream": true`（Gemini 用 `:streamGenerateContent?alt=sse`）。SSE 逐帧转发；收到协议终态事件（`response.completed` / `response.incomplete` / `response.failed` / `message_stop`）即收口，不依赖上游关流。

**费用回传**：非流式响应体带 `usage.cost_yuan`（元，6 位小数字符串）与 `X-Gateway-Cost-CNY` 响应头；流式在**最后一个携带 usage 的事件**里注入同值（Responses 的 `response.completed` / `response.incomplete`、Messages 的 `message_delta`、Gemini 每个带 `usageMetadata` 的块）。取消 / 失败时以已转发的 usage 帧为准，网关不补造终值。字段细节见 [API.md](API.md)。

**请求标识与取消**：可选头 `X-Client-Request-Id`（不传则网关生成）；同 id 已有执行在途 ⇒ 409 `request_in_flight`，已进取消终态 ⇒ 409 `request_cancelled`；取消用 `POST /v1/cancel`，请求体 `{"client_request_id":"..."}`。

**请求上限**：请求体 32 MB（超出 413 `request_too_large`）；非流式上游响应体 64 MB。

### 6.2 辅助端点

| 端点                      | 说明                                                                                                                                 |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `GET /v1/models`        | 注册表模型别名与能力：`capabilities.tools` / `stream` / `vision`、`context_window`、`max_output_tokens`；⛔ 不含 embedding |
| `GET /v1/rates`         | 费率快照（元 / 1M tokens、峰时倍率），供下游请求前预扣；费率表未装载时回 200 + 空列表                                                |
| `GET /v1/limits`        | **按模型分组**的并发口径（端点总闸、每 key 上限之和、生效值 = 两者取小）；⛔ 不含令牌本身                                      |
| `POST /v1/cancel`       | 按 `client_request_id` 取消在途执行；查不到 / 已收口 ⇒ `{"cancelled":false}`                                                    |
| `GET /health`           | 存活探针（不鉴权）                                                                                                                   |
| `GET /health/readiness` | 就绪探针（不鉴权）：就绪 200 / 停机排空中 503                                                                                        |

响应形状与字段逐条见 [API.md](API.md) 7。

### 6.3 注册表

注册表（`-config` 指定的 JSON）是路由与配额的唯一真源。加载口径：**未知字段拒绝**（顶层 / 端点 / capabilities 三层）；`name` / `base_url` / `model` / `upstream_model` / `provider_name` / `credential_ref` 缺失、`capabilities` 键缺失、`context_window` ≤ 0、`timeout_s` ≤ 0 ⇒ 启动报错，⛔ 不用默认值静默补齐。

#### 6.3.1 端点 `endpoints[]`

| 字段                  | 含义                                                                                                                                                                                                     |
| --------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `name`              | 端点名（日志 / 指标 / scope 用；全局唯一）                                                                                                                                                               |
| `base_url`          | 上游地址（含版本段，如 `https://api.deepseek.com/v1`）                                                                                                                                                 |
| `model`             | **用户面模型别名**（客户端 `model` 填它）                                                                                                                                                        |
| `upstream_model`    | 上游真实模型名（网关出站时替换别名）                                                                                                                                                                     |
| `provider_name`     | 适配口径：`openai` / `anthropic` / `deepseek` / `zhipu` / `qwen` / `minimax` / `xiaomi` / `xai` / `gemini` / `ollama`（代码仍识别 `moonshot`，但 2026-12-09 起已从正式注册表下线） |
| `protocol`          | 上游协议：`responses` / `messages` / `gemini`；入口协议必须与它一致                                                                                                                                |
| `context_window`    | 上下文窗口（token）；越界判定与 `/v1/models` 都用它                                                                                                                                                    |
| `max_output_tokens` | 输出上限（token）；请求未声明时的回落值                                                                                                                                                                  |
| `capabilities`      | `supports_tools` / `supports_stream` / `supports_vision`（配置键名）；`/v1/models` 输出时映射为 `tools` / `stream` / `vision`                                                              |
| `credential_ref`    | **凭据来源引用**（环境变量名，⛔ 不是凭据本身）                                                                                                                                                    |
| `timeout_s`         | 单次上游尝试的墙钟超时（秒，含流式全程）                                                                                                                                                                 |
| `priority`          | `strategy=priority` 时的优先级（数值小者先）                                                                                                                                                           |
| `rate_limit`        | 可选，套餐契约配额 `{tpm, rpm, burst_s}`；**未登记 ⇒ 不限流**，⛔ 无默认值                                                                                                                      |
| `concurrency_limit` | 可选，端点在途上游请求数上限（0 = 不限）；按**在途上游尝试**计                                                                                                                                     |
| `limits_group`      | 可选，配额共享组：同组端点共享一份 `rate_limit` / `concurrency_limit` 计数；同组声明必须逐字一致                                                                                                     |
| `breaker`           | 可选，`{failure_threshold, cooldown_s, probe}`；缺省 = `5 / 30 / 1`，负数报错                                                                                                                        |

- **路由语义**：`priority` = 按 `priority` 选端点（同输入同决策）；`round_robin` = 轮转（计数器驱动，跨请求不可复现）。模型在请求发出时已确定，网关不换模型 / 端点。
- **配额与过载（锚点分离）**：限流锚定套餐契约（端点 `rate_limit` / 调用方 `rate_limit` 按登记走，未登记 ⇒ 不限流），过载保护锚定实测容量（`--max-in-flight`）；两道闸并联判定，限流 / 并发 / 过载超限 429 + `Retry-After`（预算触顶只回 429）。
- **出站鉴权形态**：`messages` 协议用 `X-Api-Key` + `anthropic-version: 2023-06-01`；`gemini` 协议用 `x-goog-api-key`；其余用 `Authorization: Bearer`。
- **出网校验**：默认拒绝内网目标；本地 Ollama 等环回上游用 `--allow-loopback` 放行。

#### 6.3.2 调用方 `callers[]`

调用方的身份 + 密钥 + 过期 + scope + 配额在 `callers` 节合一登记。

| 字段                   | 含义                                                                                                                                                                                      |
| ---------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `name`               | 调用方标识（审计 / 预算 / 限流按它归并；全局唯一）                                                                                                                                        |
| `keys[]`             | 1–2 把：`key_hash` = key 的 **SHA-256 小写 hex**（⛔ 明文不入配置）；`expires_at` = 过期时刻（RFC3339，必填、必须未来）                                                        |
| `scope.models`       | 允许的模型集（静态登记要求显式非空，且引用已登记模型）                                                                                                                                    |
| `scope.endpoints`    | 允许的端点集（静态登记要求显式非空）                                                                                                                                                      |
| `scope.token_budget` | token 预算上限（0 = 不限）；触顶 ⇒ 403 `scope_exceeded`                                                                                                                                |
| `rate_limit`         | 可选，`{tpm, rpm, burst_s}`；未登记 ⇒ 不限流                                                                                                                                           |
| `concurrency_limit`  | 调用方在途请求上限（0 = 不限）；超限 429 + `Retry-After: 1`（`wait.phase=waiting_for_concurrency`）。覆盖 Responses / Messages / Gemini 三个模型调用入口；Embeddings 与只读端点不计入 |

调用方并发位在 scope / 限流 / 预算 / 护栏之前判定：被并发拒绝的请求不消耗限流桶与预算（避免拒绝本身白扣配额）。

运行期 scope 按**轴**判空：某轴为空 = 该轴不限制（虚拟 key 只带 `models` 时不会被空 `endpoints` 全拒）；非空才按白名单拒，403 message 会带出该调用方自己的 `allowed` 列表。静态登记仍要求两轴显式非空。

**密钥签发与轮换**：

1. 生成 key（≥ 128 bit 熵）：`openssl rand -hex 32`；
2. 只把哈希入配置：`printf '%s' '<key>' | shasum -a 256`；明文通过安全信道交给调用方，⛔ 不落配置 / 日志 / 命令行；
3. 轮换 = 新旧两把并存 → 调用方切新 key → 旧 key 到期自动失效或从配置移除；
4. 过期：运行期到 `expires_at` 立即拒（401）；配置里留着过期 key 会在下次启动时报错。

**判定与留痕**：鉴权（401）与 scope（403）判定都写结构化日志 `caller_decision`（`caller` / `route` / `decision` / `reason` / `correlation_id`），⛔ 明文 key 与哈希都不入日志。入口剥离外部身份类 header（`X-User-Id` / `X-Org-Id` / `X-Role` / `X-Tenant-Id` / `X-Forwarded-User`），身份一律以 key 鉴权结果为准。

#### 6.3.3 上游令牌池 `credential_rate_limits[]`

同一供应商多个 key（`credential_ref` 环境变量值逗号 / 换行分隔）可按三层登记套餐配额：

| 字段                    | 含义                                                                                 |
| ----------------------- | ------------------------------------------------------------------------------------ |
| `key_ref`             | 与端点 `credential_ref` 同名的环境变量（池内多 key 分隔）                          |
| `per_key`             | 每 key 一份桶（N key = N 份容量）                                                    |
| `shared`              | 全池共享一份桶（org / 项目级配额池）                                                 |
| `key_limits[]`        | 逐 key 覆盖（按池内顺序；缺省用 `per_key`）                                        |
| `concurrency_per_key` | **每把 key** 的在途并发上限（0 = 不限；与端点级 `concurrency_limit` 是两层） |

至少登记一项（全空 = 不限，请省略该登记）。核算：聚合稳态 = `min(Σ 各 key 配额, shared)`；选键先探后扣、桶空溢出下一槽，429 只冷却命中的 key；每 key 桶余量可查 `GET /admin/credential-pools`。下游可用 `GET /v1/limits` 读并发口径。

#### 6.3.4 虚拟 key `virtual_keys`

用户级虚拟 key（`ngk_*`）不落网关配置：静态 `callers` 未命中时，网关向 NGAS 内省端点验证（RFC 7662 形态）。FG **只经 HTTP** 问 NGAS，⛔ 不访问它的数据库。

| 字段                              | 含义                                                                                               |
| --------------------------------- | -------------------------------------------------------------------------------------------------- |
| `enabled`                       | 开关；`false`（默认）⇒ 只走静态 `callers`                                                     |
| `introspect_url`                | NGAS 内省端点完整 URL（POST `{"token":"<key>"}`，带 `Authorization: Bearer <token_env 的值>`） |
| `token_env`                     | FG 服务令牌的**环境变量名**（⛔ 不存令牌本身；启用时必须非空且环境有值）                     |
| `cache_ttl` / `neg_cache_ttl` | 有效 / 无效结果缓存（默认 `5s` / `30s`）                                                       |
| `timeout`                       | 单次内省超时（默认 `300ms`）                                                                     |
| `fail_mode`                     | 只允许 `closed`：NGAS 不可达 / 服务令牌被拒 ⇒ 401；写 `open` 加载期报错                       |

判定语义：`active=true` ⇒ 以 `user:<user_id>` 身份放行（`scope.models` 取自内省结果，空 = 该轴不限）；`active=false` ⇒ 401 `unauthorized`；依赖不可用 ⇒ 401（fail-closed）。同一 key 的并发未命中只打一次 NGAS（singleflight），缓存超 10000 条整体清空。

### 6.4 热加载与停机

热加载（`SIGHUP` 或 `POST /admin/reload`）**先校验后原子替换**，失败保留旧表：

- **可热更**：费率表全量；端点字段 `base_url` / `upstream_model` / `provider_name` / `protocol` / `timeout_s` / `priority` / `context_window` / `max_output_tokens` / `capabilities`；
- **需重启**（HTTP 409 返回 `restart_required` 列表，⛔ 不静默半生效）：端点增删、`rate_limit` / `concurrency_limit` / `limits_group` / `breaker` / `credential_rate_limits` / `callers` 变更 —— 这些在启动时构建运行时组件（令牌池 / 配额组 / 熔断器 / 调用方桶），热换会洗掉桶余额、429 冷却与熔断状态；
- `virtual_keys` 在启动期装配（内省客户端 + 缓存），改配置后**须重启**；热加载不会重接客户端。

停机两段式：readiness 503 → 排空（`--drain-grace`）→ 超时强制取消。取消原因四分类（`client_disconnect` / `upstream_error` / `timeout` / `shutdown`）都进日志与 span；显式 `/v1/cancel` 记 `client_disconnect` 并标记 explicit（立即收口，不等延迟窗口）。

### 6.5 错误与重试

错误对象为归一化分类 + 具体 code；限流 / 过载 / 令牌池类 429 带 `Retry-After`，并发与限流拒绝另带 `error.wait`（`phase` + `retry_after_s`）；预算 429 两者都不带。上游非 2xx 在原生入口上**状态码与响应体逐字透传**（只剥离逐跳头与凭据头），网关不改写成自己的错误形状。

| 分类（type）         | HTTP | 含义                                                      |
| -------------------- | ---- | --------------------------------------------------------- |
| `invalid_request`  | 400  | 请求不合法 / 字段缺失 / 协议错配                          |
| `context_exceeded` | 400  | 估算输入 + 输出上限超出 `context_window`                |
| `content_policy`   | 403  | 护栏命中                                                  |
| `auth`             | 401  | 鉴权失败                                                  |
| `rate_limit`       | 429  | 限流 / 并发 / 过载（带 `Retry-After`，部分带 `wait`） |
| `budget_exceeded`  | 429  | 全局 token 预算触顶                                       |
| `timeout`          | 504  | 单次上游调用超时                                          |
| `upstream_error`   | 502  | 网关生成的上游失败（熔断 / 读失败 / 响应过大）            |
| `cancelled`        | 502  | 取消收口（响应未提交时；流已提交则直接断流）              |

**网关 ⛔ 不做模型调用重试**：失败原样返回，重试 / 退避 / 换模型由调用方控制。对调用方而言 429 / 502 / 504 可重试；其余 4xx 是请求问题，不值得重试。

完整错误码、三种协议的 error 形状与 `wait` 字段见 [API.md](API.md) 10。

## 七、运行参数

长选项与单字母缩写双形式等价（如 `--config` / `-c`）。

| 参数                           | 短     | 说明                                                         | 默认                            |
| ------------------------------ | ------ | ------------------------------------------------------------ | ------------------------------- |
| `--config`                   | `-c` | 端点注册表路径（JSON）                                       | `config/gateway.example.json` |
| `--rates`                    | `-r` | 费率表路径（JSON）                                           | `config/rates.json`           |
| `--listen`                   | `-l` | 数据面监听地址（host:port）                                  | `:8080`（全接口，需 TLS）     |
| `--tls-cert`                 | —     | 数据面 TLS 证书路径（非环回必填）                            | —                              |
| `--tls-key`                  | —     | 数据面 TLS 私钥路径（与 cert 成对）                          | —                              |
| `--tls-client-ca`            | —     | 客户端 CA；给了就启用 mTLS（强制校验每个连入证书）           | —                              |
| `--admin-listen`             | `-a` | 管理面监听地址（须环回 / 私网 IP 字面量）                    | 关闭                            |
| `--allow-loopback`           | `-L` | 出网校验放行环回（本地 Ollama 等）                           | 关                              |
| `--allow-open`               | —     | 允许无鉴权开放网关（默认拒绝；任何监听地址都一样）           | 关                              |
| `--drain-grace`              | —     | 停机排空窗口                                                 | `10s`（≤0 按 10s）           |
| `--pprof-listen`             | `-p` | pprof 端点（只绑环回；无鉴权）                               | 关闭                            |
| `--cancel-grace`             | `-g` | 延迟取消窗口（0 = 立即取消）                                 | `0`                           |
| `--cancel-grace-provider`    | `-G` | 按 provider 覆盖延迟窗口（`provider=时长`，可重复）        | —                              |
| `--detect-bound`             | `-d` | 断连检测延迟上界（轮询周期 = 上界 / 4）                      | `1s`                          |
| `--rate-capacity`            | `-C` | 全局 token 限流桶容量（0 = 不限）                            | `0`                           |
| `--rate-refill`              | `-R` | 全局 token 补充速率（token/s）                               | `0`                           |
| `--budget-tokens`            | `-B` | 每调用方 token 预算（0 = 不限）                              | `0`                           |
| `--upstream-bucket-capacity` | `-U` | 每自有令牌本地令牌桶容量（0 = 关）                           | `0`                           |
| `--upstream-bucket-refill`   | `-u` | 每自有令牌本地补充速率（token/s）                            | `0`                           |
| `--rate-limit-cooldown`      | `-k` | 上游 429 无 `Retry-After` 时的默认冷却                     | `30s`                         |
| `--max-token-wait`           | `-m` | 全部自有令牌受限时的最长等待（超限 ⇒ 429）                  | `3s`                          |
| `--max-in-flight`            | `-i` | 过载保护：在途请求上限（0 = 不限）                           | `0`                           |
| `--upstream-probe-interval`  | `-I` | 上游周期巡检间隔（HTTP 可达性，⛔ 不发模型调用；0 = 不启用） | `0`                           |
| `--upstream-probe-timeout`   | `-T` | 单次巡检探测超时                                             | `3s`                          |
| `--redis-addr`               | `-A` | Redis 地址（空 = 内存单实例）：限流 / 预算 / 冷却跨实例共享  | —                              |
| `--guardrail-pattern`        | `-P` | 护栏正则（可重复）                                           | —                              |
| `--guardrail-webhook`        | `-W` | 护栏 Webhook URL（空 = 只做正则）                            | —                              |
| `--version`                  | `-V` | 打印版本号后退出                                             | —                              |

## 八、配置与外部依赖对接

配置分三层：命令行管启动形态与治理阈值，环境变量管凭据与密码，注册表 / 费率表（JSON）管端点与计价。Redis 不是配置文件字段，靠 `-A` + 环境变量接线。

| 依赖          | 是否必需               | 用途                                       | 配置入口                            |
| ------------- | ---------------------- | ------------------------------------------ | ----------------------------------- |
| 上游模型端点  | 必需（至少一个）       | 模型调用                                   | 注册表 `endpoints[]`              |
| Redis         | 否（仅多实例共享计数） | 限流 / 预算 / 429 冷却跨实例一份           | `-A` + `GATEWAY_REDIS_PASSWORD` |
| PostgreSQL    | ⛔ FG 不使用           | 由 NGAS 连接（账号 / run 台账 / 回合队列） | NGAS 侧 `AGENT_PG_DSN`            |
| NGAS 内省端点 | 否（仅虚拟 key）       | 静态 `callers` 未命中时校验虚拟 key      | 注册表 `virtual_keys`             |
| 本地 Ollama   | 否                     | 环回上游 / embedding                       | 注册表 + `--allow-loopback`       |

### 8.1 环境变量与 `.env`

变量清单见 `5.2`，这里只补三条容易踩的：

- **上游凭据**：`credential_ref` 写的是**变量名**，真值由环境注入；同一端点多把 key 用逗号 / 换行分隔（见 6.3.3）。
- **Redis 密码**：`GATEWAY_REDIS_PASSWORD` 只在 `-A` 模式读；留空 = 不发 `AUTH`。
- **管理面 / 虚拟 key**：`GATEWAY_ADMIN_TOKEN` 缺失时开 `--admin-listen` 直接拒启；`virtual_keys.token_env` 同样只写**变量名**，⛔ 不写令牌本身。

网关不自动读 `.env`；systemd / 容器把同样的键值放进 `Environment=` / `-e` / 编排 secret。

### 8.2 注册表与费率表

- `config/gateway.example.json` —— 端点注册表样例（字段见 6.3）；
- `config/rates.json` —— 费率表（每模型各类 token 的绝对单价；费率快照日期与限价有效期都在表内）。

热加载只覆盖 `6.4` 列出的可热更字段。

### 8.3 Redis 容器对接（多实例共享计数）

**什么时候需要**：单实例**不需要** —— 内存存储与 Redis 语义逐条对齐。只有「多实例合计一份配额」才接 Redis。接上后共享：

- 端点 / `limits_group` 的契约限流桶（`rate_limit`）、调用方 `rate_limit` 桶；
- 上游多 key 令牌池的三层配额桶（`credential_rate_limits`）；
- 调用方 token 预算（`-B` 或 `scope.token_budget`）；
- 上游 429 冷却截止时刻。

⚠️ **仍然不共享**（多实例 = N 份）：并发位（端点 `concurrency_limit`、每 key `concurrency_per_key`、调用方在途位）、`-C/-R` 全局桶、`-i` 过载闸、熔断三态。Redis 只外置**计数**。

**1）起容器**：

```bash
export GATEWAY_REDIS_PASSWORD='<强密码>'
docker run -d --name fg-redis --restart unless-stopped -p 127.0.0.1:6379:6379 redis:7-alpine redis-server --requirepass "$GATEWAY_REDIS_PASSWORD" --maxmemory-policy noeviction --appendonly no
```

**2）启动网关指向它**：

```bash
export GATEWAY_REDIS_PASSWORD='<强密码>'
./bin/gateway -config config/gateway.json -rates config/rates.json -listen 127.0.0.1:8080 -A 127.0.0.1:6379 -B 1000000
```

启动日志出现这行即接线完成：

```text
共享计数存储已启用（Redis） addr=127.0.0.1:6379
```

**3）验证**（启动不拨号，故障要到请求路径才暴露）：

```bash
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli PING
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli EVAL "return 1" 0
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli --scan --pattern 'fg:*'
```

键名形如 `fg:rl:group:<limits_group>` / `fg:rl:caller:<name>` / `fg:rl:pool:<credential_ref>:<n>` / `fg:budget:caller:<name>` / `fg:cool:<credential_ref>:<n>`。

**4）对接限制**：

| 项         | 口径                                                                                                                 |
| ---------- | -------------------------------------------------------------------------------------------------------------------- |
| 拓扑       | 单一静态 `host:port`；⛔ 不支持 Cluster（一次 `EVAL` 可能跨 slot）、⛔ 不支持 Sentinel                           |
| 认证       | 只发 `AUTH <password>`；⛔ 不支持 ACL 用户名                                                                       |
| 加密       | 明文 RESP2，⛔ 不支持 TLS；跨主机走私网或外层加密                                                                    |
| 淘汰       | 计数键**不设 TTL** ⇒ 必须 `maxmemory-policy noeviction`；键被淘汰 = 配额回满、预算清零                      |
| 持久化     | 容器重建 / 重启 ⇒ 桶回满、预算归零、冷却清空（等同进程重启）                                                        |
| 连接与命令 | 连接池 8、单次读写超时 3s；命令面只有 `EVAL` / `GET` / `AUTH`（自研最小 RESP2 客户端，⛔ 不引第三方 Redis 库） |

Redis 故障时限流 / 预算 fail-open 放行 + 显式告警，恢复后自动回归。

### 8.4 PostgreSQL：本项目不连接

**结论**：FlyingGateway **没有 PostgreSQL 依赖，也没有任何 PG 连接参数** —— `go.mod` 无 PG 驱动，代码里没有 DSN / 连接池 / ORM，注册表与命令行都没有数据库字段。

原因：FG 是**无状态网关** —— 注册表 / 费率表是文件（`-config` / `-rates`），热加载原子替换；运行期计数在内存或 Redis；用量与费用以 `usage.cost_yuan` 回传、以 Prometheus `/metrics` 暴露，不做库内记账。

⚠️ **别把两个系统的库搞混**：FG 与 NGAS 是独立两家，FG 只经 **HTTP** 调 NGAS 的虚拟 key 内省端点，**⛔ 不访问 NGAS 的 PostgreSQL**。

要把用量持久化：在 FG 之外采集 `/metrics` 或结构化日志，或自行改代码加存储层 —— 现有配置**没有**这个开关。

### 8.5 与 NGAS 联调：PG 容器与内省端点

本节是**跨仓边界**：PG 归 NGAS，FG 只配 HTTP 内省。

**1）PG 容器（NGAS 用，FG 不连）**：

```bash
export NGAS_PG_PASSWORD='<强密码>'
docker run -d --name ngas-pg --restart unless-stopped -p 127.0.0.1:5432:5432 -e POSTGRES_PASSWORD="$NGAS_PG_PASSWORD" -e POSTGRES_DB=ngas_logs -v ngas-pg-data:/var/lib/postgresql/data --health-cmd "pg_isready -U postgres -d ngas_logs" postgres:16-alpine
```

- 默认库 `ngas_logs`、用户 `postgres`；NGAS 默认 DSN `postgresql://postgres:<密码>@127.0.0.1:5432/ngas_logs`，改了密码同步改 `AGENT_PG_DSN`；
- 表由 NGAS 首次登录幂等建好（库要事先存在）；
- 端口只给 NGAS；FG 没有任何 PG 连接参数。

**2）NGAS 内省端点**：

```bash
export AGENT_PG_DSN='postgresql://postgres:<强密码>@127.0.0.1:5432/ngas_logs'
export FG_INTROSPECT_TOKEN='<服务令牌>'
uv run python -m app.introspect_api --port 8898
```

- 默认只绑 `127.0.0.1`，路径 `/internal/virtual-keys/introspect`；
- `FG_INTROSPECT_TOKEN` 缺失 ⇒ 端点拒绝启动；请求必须带 `Authorization: Bearer <同一个 token>`；
- 依赖 PG：`AGENT_PG_DSN` 不通 ⇒ 503 `dependency unavailable`；
- ⚠️ 它不是 NGAS 的 REST / Web 端口：REST 默认 8081、Web 默认 8787，内省默认 **8898**。

**3）FG 侧只配 `virtual_keys`**（注册表，改后需重启）：

```json
"virtual_keys": {
  "enabled": true,
  "introspect_url": "http://127.0.0.1:8898/internal/virtual-keys/introspect",
  "token_env": "FG_INTROSPECT_TOKEN",
  "cache_ttl": "5s",
  "neg_cache_ttl": "30s",
  "timeout": "300ms",
  "fail_mode": "closed"
}
```

**4）联调验收**：

```bash
curl -s -X POST http://127.0.0.1:8898/internal/virtual-keys/introspect -H "Authorization: Bearer $FG_INTROSPECT_TOKEN" -H 'Content-Type: application/json' -d '{"token":"ngk_..."}'
curl -s http://127.0.0.1:8080/v1/models -H "Authorization: Bearer ngk_..."
```

启动顺序：NGAS 调模型要先有 FG，而 FG 校验虚拟 key 要先有 NGAS 内省端点 ⇒ **两边都起来后再放流量**。

## 九、性能基线

2026-11-14 的受控基准（固定 300ms 上游延迟，闭合式 1→16384 并发指数阶梯，2 轮取中位；两侧同假上游同压测器；生产形配置 = 契约桶开 + 并发闸 16000 + 过载闸 16500）。⚠️ 该基准测的是当时的 chat 管线；12-09 改成原生透传后**未重测**，数值是历史记录，不是当前路径的承诺。

![吞吐量与延迟](images/20261114-perf-throughput-latency.png)

| 指标                               | FlyingGateway                             | LiteLLM               |
| ---------------------------------- | ----------------------------------------- | --------------------- |
| 峰值吞吐量（成功 req/s，2 轮中位） | **5797**（c=4096）                  | 219（c=256）          |
| 端到端延迟 P50，c≤1024            | **301–316ms**（贴 300ms 上游基线） | 325ms 起爬升至 1.5s   |
| 最大并发容量（成功在途）           | **~16.5k**（超限 502 优雅拒绝）     | ~2k（超限断连丢请求） |
| 单连接内存（RSS/连接）             | **~146KB**                          | ~450KB                |

![并发容量与单连接内存](images/20261114-perf-capacity-mem.png)

- 过载语义：FlyingGateway 超限返回 502 优雅拒绝、恢复 P50 1.5ms；LiteLLM 断连丢弃在途请求、恢复 267ms→4.9s。
- 口径注记：吞吐为**成功口径**；顶档（c≥8192）轮间方差大（一轮出 502 浪潮、一轮排队无失败），图为 2 轮中位。
- 单源 IP 出站本地端口 bind 排他（16384 端口池）是超高并发的硬上限；部署建议：多源 IP / 多实例横向扩出站。

## 十、测试与版本

```bash
gofmt -l .            # 格式门禁（有输出即失败）
go vet ./...          # 静态检查
go build ./...        # 编译
go test -race ./...   # 全量测试（含竞态检测）
```

CI（`.github/workflows/ci.yml`）只在 **PR 到 main** 时触发，且只在 `**/*.go` / `go.mod` / `go.sum` / `.github/workflows/**` 变更时跑；两个 job：`lint`（gofmt + vet + build）与 `unit-test`（go test -race），Go 版本取自 `go.mod`。没有 `push` 触发器，推分支不烧 Actions 分钟。

最新 release tag **v0.17.0**。版本唯一真值是 **git tag**（`v主.大.小`），⛔ 不在源码硬编码；需要运行时版本时用 `-ldflags` 注入 `internal/version.Version`（构建命令见 5.1）。协作规则见 [AGENTS.md](AGENTS.md)。

## 试用与反馈

测试是不完整的，这点说在前面：代码识别 11 个 `provider_name` 取值（openai / anthropic / deepseek / moonshot / zhipu / qwen / minimax / xiaomi / xai / gemini / ollama），本仓正式注册表登记了 **17 个端点**（responses 11 个、messages 3 个、gemini 3 个）+ 1 个 embedding；Messages 与 Gemini 入口已有登记端点（是否打通取决于部署方是否登记对应协议的端点）。Kimi 曾于 2026-12-09 下线，2026-12-15 经 paratera 以 `Moonshot/Kimi-K3.1-Pro` 重新登记。

usage 归一有真实样本钉住：`internal/usage/testdata/real/` 收录 16 份真实录制 / 厂商公开响应样本（Anthropic 缓存命中与写入、OpenAI Responses、Azure OpenAI Chat、Gemini、DeepSeek、Kimi、智谱、Qwen、MiniMax、MiMo、Grok、Ollama），口径与样本出入逐条写在同目录 `README.md`。

没覆盖到的：真实网络下的高并发与长时压测（现有压测都是单机假上游）、跨供应商故障组合、各供应商全部模型的端到端回归。

欢迎试用。遇到问题、发现 bug、或者对设计有不同看法，[提 issue](https://github.com/zhaiwenjia/FlyingGateway/issues) 就好。
