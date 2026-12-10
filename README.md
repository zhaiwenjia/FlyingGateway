<div align="center">

<img src="images/flying-gateway-icon.jpg" alt="FlyingGateway" width="220">

# FlyingGateway

**智能体 LLM 网关** —— 多供应商端点注册、路由、统一计量与治理。

</div>

## 一、项目概述

面向智能体（agent）的多供应商 LLM 网关：客户端用**一个 OpenAI 兼容入口**打任意注册模型，
网关负责把请求映射到对应供应商上游，并在转发链路上补齐网关该有的治理语义。

**设计要点**：

- **统一入口、注册表映射** —— `/v1/chat/completions`、`/v1/responses`、`/v1/messages`（Anthropic Messages）三入口同管线；
  用户面只认注册表里的模型别名，别名 → 上游模型 / 端点 / 协议形状的映射全在注册表，
  新增供应商只加注册表条目与适配器，不改调用方。
- **11 家供应商适配** —— OpenAI、Anthropic、Gemini、DeepSeek、Qwen、智谱、Kimi（moonshot）、
  MiniMax、MiMo（xiaomi）、Grok（xai）、Ollama；出站优先 OpenAI SDK Response API
  （Responses 形，Claude 走 Anthropic Messages、Gemini 走原生 SDK），
  usage 逐家归一到统一口径，费用按费率表计量。
- **路由与熔断** —— `priority`（按 Priority 选端点）/ `round_robin` 两种策略；
  路由决策可复现（同输入 + 同注册表 + 同配置 ⇒ 同一决策）。模型在请求发出时已确定，
  FG 不在请求内换模型/端点；失败原样返回，退避/换模型由 NGAS 负责。
- **治理语义** —— 错误九分类与可重试性（⛔ 网关不重试）、端点熔断三态
  （连续失败熔断冷却、半开探测、熔断期间直接报错）、token 级限流与预算、
  超时 / 取消 / 上游错误三分、流式逐帧转发与断连检测、显式取消（`/v1/cancel`）。
- **安全** —— 凭据只从环境变量读（注册表只存来源引用）、日志与轨迹统一脱敏
  （`[REDACTED:<类型>]`）、出网目标校验（默认禁内网，环回需显式放行）、
  数据面非环回强制 TLS（可选 mTLS）、用户级虚拟 key 经 NGAS 内省验证（fail-closed）。

技术栈 **Go 1.27**，核心链路纯标准库（供应商 SDK 仅 3 个官方库）。

## 二、架构设计

一次调用的分层路径（自上而下；注册表是横切的唯一真源）：

```
客户端（OpenAI / Anthropic SDK、智能体 Harness）
  │  POST /v1/chat/completions · /v1/responses · /v1/messages
  ▼
┌ 入口层（server / codec）──────────────────────────────┐
│ 三形解码归一为统一契约 → 调用方鉴权（key_hash → scope）│
│ → 入站校验（模型别名 / 上下文估算 / 护栏 / 32MB 上限） │
│ → 鉴权与 scope 判定写审计（caller_decision 四元组）     │
├ 治理层（policy）─────────────────────────────────────┤
│ 配额与过载裁决：调用方桶 / 契约桶 / 并发位 / 过载闸     │
│ → 超限 429 + Retry-After（⛔ 网关不重试，调用方控制）  │
├ 路由层（registry / breaker）──────────────────────────┤
│ 注册表选端点（priority / round_robin）                 │
│ 熔断三态（连续失败冷却 → 半开探测 → 期间直接报错）     │
├ 适配层（adapter / stream）───────────────────────────┤
│ 11 家供应商出站（Responses 形优先；Claude / Gemini 原生）│
│ 多 key 令牌池选键（per_key / shared / key_limits）     │
│ SSE 逐帧回传 + 断连检测 + 显式取消                     │
├ 归一与观测（usage / cost / errors / telemetry）────────┤
│ usage 逐家归一 → 费率表计费（预估扣减、收口结算）       │
│ 错误九分类 · 异步批量日志与 Prometheus 指标             │
└───────────────────────────────────────────────────────┘
```

**请求生命周期**（成功路径八步，错误锚点见 6.3）：

1. **解码归一** —— 三形入口解码为统一请求契约；入口协议与模型族绑定在此判定（违配 400 `ingress_protocol_mismatch`）。
2. **调用方鉴权** —— **默认强制**校验 key（401，三态同形防枚举；`callers` 为空也拒绝，开放模式只由 `--allow-open` 显式开启）与 scope（模型集 / 端点集 / 预算，403 `scope_exceeded`），判定写审计。
3. **入站校验** —— 模型别名查注册表（404 `model_not_found`）、估算输入 + 输出上限对上下文窗口（400 `context_exceeded`）、护栏（403）、请求体 32 MB（413）。
4. **配额裁决** —— 按登记的契约桶（`tpm` / `rpm` / `burst_s`）、调用方桶、在途并发位与过载闸逐道判定；超限 429 + `Retry-After`；发起前按 `max_tokens` 预估扣减、收口按实际用量结算。
5. **路由与熔断** —— `strategy` 选端点；熔断命中时直接返回 502 `endpoint_cooling`（⛔ 不换端点/模型，降级由 NGAS 负责）。
6. **出站适配** —— 按 `provider_name` 选适配器出站（同族协议零翻译）、多 key 池先探后扣选键、流式 SSE 逐帧回传。
7. **计量结算** —— usage 逐家归一（缓存相分列），费率表计费；预估扣减收口退还差额。
8. **收口观测** —— 错误九分类归一返回、断连检测收口、取消注册表兑现，日志与指标异步批量落出。

**关键机制**：

- **注册表唯一真源** —— 模型别名、端点、协议形状、配额、熔断参数全在 `-config` JSON；路由决策可复现（同输入 + 同注册表 ⇒ 同决策）。
- **两态热加载** —— `SIGHUP` / `POST /admin/reload` 先校验后原子替换：费率表与路由参数可热更；端点增删与运行时组件（`rate_limit` / `concurrency_limit` / `breaker` / `callers` …）显式拒绝、需重启（保护桶余额 / 冷却 / 熔断状态）。
- **两域解耦** —— 调用方令牌（管理本系统消费额度）与上游自有令牌互不相通，调用方凭据永不发给供应商。
- **多实例共享配额** —— `-redis-addr` 接 Redis 后限流 / 预算 / 上游 429 冷却跨实例一份（Lua 原子扣减）；Redis 故障 fail-open 放行 + 告警。
- **源码映射** —— 分层与包一一对应：入口 `server` + `codec`、治理 `policy`、路由 `registry` + `routing`、适配 `adapter` + `stream`、归一观测 `usage` + `cost` + `errors` + `telemetry`，横切安全在 `security`（出网校验 / 凭据 / 脱敏）；共享计数在 `share`（内存 / Redis 双实现）、虚拟 key 内省在 `introspect`。

## 三、功能总览

| 能力 | 要点 | 详见 |
|---|---|---|
| 三入口统一管线 | Chat / Responses / Anthropic Messages 同一转发管线，同族协议零翻译 | 6.1 |
| 11 家供应商适配 | 出站优先 Responses 形，Claude 走 Anthropic Messages、Gemini 走原生 SDK；usage 逐家归一 | 6.4 |
| 路由 | `priority`（同输入同决策）/ `round_robin`（按调用顺序轮转，跨请求不可复现）；模型在请求发出时已确定，FG 不换模型/端点 | 6.4 |
| 熔断三态 | 连续可归因失败阈值 → 冷却 → 半开探测；期间直接返回 502 `endpoint_cooling` | 6.4 |
| 熔断状态边界 | **仅进程内**（不跨实例、不走 Redis）：多实例部署时各实例独立计数；需要全局熔断请在外层（如 LB / 调用方）做，⛔ 不要指望 FG 内部共享（R23 显式声明） | — |
| 多层限流 | 契约桶（端点 / 调用方 `tpm·rpm·burst_s`）+ 并发位 + 过载闸；未登记不限流、无默认值 | 6.4、6.5 |
| 多 key 令牌池 | 同供应商多 key 三层配额（`per_key` / `shared` / `key_limits`），N key = N 份容量 | 6.4 |
| 预算与护栏 | 调用方 token 预算（触顶 403 / 429）、正则 + Webhook 护栏 | 6.5、七 |
| 调用方鉴权与 scope | `key_hash` + 必填过期 + 模型 / 端点 / 预算 scope；审计四元组，明文与哈希不入日志 | 6.5 |
| 虚拟 key 内省 | 静态 `callers` 未命中时问 NGAS；active 5s / inactive 30s 缓存；依赖不可用 fail-closed | 6.5 |
| 数据面 TLS | 非环回（含全接口 / 主机名）强制加密，最低 TLS 1.2；`-tls-client-ca` 可选 mTLS | 七 |
| 两段式停机 | readiness 503 摘流量 → 排空在途（默认 10s）→ 超时强制取消 | 5.6 |
| 费用回传 | `usage.cost_yuan`（元，字符串，小数点后 6 位）：非流式注入响应体；流式注入最后一个带 usage 的事件；取消 / 失败同样回传 | 6.2 |
| 流式与断连检测 | SSE 逐帧转发、断连延迟上界检测、usage 末帧归一 | 6.2 |
| 显式取消 | `X-Client-Request-Id` + `/v1/cancel`，在途 409 语义、fire-and-forget | 6.1 |
| 错误九分类 | 归一 type + 具体 code；429 一律带 `Retry-After`；网关不重试 | 6.3 |
| 配置热加载 | 两态清单（可热更 / 需重启），先校验后原子替换 | 6.4 |
| 多实例部署 | Redis 跨实例共享配额；故障 fail-open + 告警 | 6.4、8.3 |
| 管理面与指标 | `/admin/*` + Prometheus `/metrics`（默认关闭，⛔ 不绑公网） | 6.4 |
| 费用计量 | 费率表驱动，预估扣减、收口结算 | 6.4 |
| 安全 | 凭据只存环境变量引用、日志轨迹统一脱敏、出网默认禁内网 | 一 |

## 四、目录结构

```
FlyingGateway/                  ← 仓库根
├── go.mod / go.sum             module github.com/zhaiwenjia/FlyingGateway（go 1.27）
├── .env / .env.example         运行配置（真值只存 .env，⛔ 不入库）
├── AGENTS.md                   ★ 协作规则的唯一来源
├── README.md
├── LICENSE
├── images/                     logo 等静态资源
├── cmd/
│   └── gateway/                程序入口（flag 解析、装配、启动）
├── internal/
│   ├── server/                 HTTP 服务：三入口管线、调用方鉴权、取消注册表、管理面
│   ├── core/                   核心契约（请求/响应/流帧/Provider 枚举）
│   ├── codec/                  入站编解码（Chat / Responses / Messages 三形）
│   ├── stream/                 流式转发、SSE 扫描与帧编码
│   ├── adapter/                11 家供应商适配器（出站协议转换、usage 归一）
│   ├── registry/               端点注册表（路由的唯一真源）
│   ├── routing/                上下文越界判定
│   ├── policy/                 限流与预算（令牌桶、token 预算）
│   ├── security/               出网校验、凭据脱敏
│   ├── share/                  共享计数存储（内存 / Redis 双实现：限流、预算、冷却）
│   ├── introspect/             虚拟 key 内省客户端（HTTP 问 NGAS，进程内缓存）
│   ├── usage/                  用量归一
│   ├── cost/                   费用计量（费率表驱动）
│   ├── errors/                 错误九分类
│   ├── telemetry/              日志与指标（异步批量）
│   └── version/                版本载体（-ldflags 注入点）
├── config/
│   ├── gateway.example.json    端点注册表样例
│   ├── gateway.json            端点注册表（正式配置，11 端点 + 1 embedding）
│   └── rates.json              费率表（费用计量数据源）
```

> `docs/`、`tests/`、`specs/`、`progress/`、`reference/` 为本地留档（`.gitignore` 排除，不入库）。

## 五、快速开始

需 Go 1.27+（[go.dev](https://go.dev/dl/)）。

**1. 构建**

```bash
go build -o bin/gateway ./cmd/gateway
```

**2. 配环境变量**（凭据只从环境变量读，⛔ 不入库、不进命令行明文）

| 变量                    | 用途                                                                                                                                      |
| ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------------- |
| `<credential_ref>`    | 上游凭据。注册表每条 endpoint 的 `credential_ref` 写**环境变量名**（如 `OPENAI_API_KEY`、`DEEPSEEK_API_KEY`），真值由环境注入 |
| `GATEWAY_ADMIN_TOKEN` | 管理面鉴权 token（仅开管理面时需要）                                                                                                      |
| `GATEWAY_REDIS_PASSWORD` | Redis 密码（仅 `-redis-addr` 多实例模式时需要）                                                                                       |
| `virtual_keys.token_env` 指定的变量 | 启用虚拟 key 内省时的 FG 服务令牌（如 `FG_INTROSPECT_TOKEN`；⛔ 不存配置）                                                       |

**3. 配置文件**

- `config/gateway.example.json` —— 端点注册表（字段说明见「六、出入口使用 / 出口」）；
- `config/rates.json` —— 费率表（每模型各类 token 的绝对单价，费用计量数据源）。

**4. 开启服务**

```bash
./bin/gateway -config config/gateway.example.json -rates config/rates.json -listen 127.0.0.1:8080
# 或免构建直接跑：
go run ./cmd/gateway -config config/gateway.example.json -rates config/rates.json -listen 127.0.0.1:8080
```

三个路径参数都有默认值（`config/gateway.example.json` / `config/rates.json` / `:8080`），
但**默认监听 `:8080` 是全接口 + 明文，未启用 TLS 时拒绝启动**（同网段任何设备都能读到
prompt 与 API key）⇒ 本机起服务请显式绑环回（上面示例的 `-listen 127.0.0.1:8080`）；
对外部署给 `-tls-cert` / `-tls-key`，非环回**强制** TLS（可选 `-tls-client-ca` 开 mTLS）。
启动日志走 stderr，`{"status":"ok"}` 出现即就绪。
⚠️ **2026-12-02 起**：`callers` 为空且监听非环回 ⇒ **拒绝启动**（R15：无鉴权开放网关，任何能连到该端口的人都能烧上游额度）。
⚠️ **2026-12-10 起（R25）**：**环回不再豁免** —— `callers` 为空且未启用 `virtual_keys` 时，**任何监听地址**都拒绝启动；本机任意进程同样能用网关自己的上游凭据烧额度。要保留无鉴权形态，必须显式加 `--allow-open`（启动日志会打 WARN 承认风险）。

可选开关（全表见「七、运行参数」）：

- **管理面**（默认关闭）：`-admin-listen 127.0.0.1:8090` + 环境变量 `GATEWAY_ADMIN_TOKEN`
  （缺 token 拒启），提供 `/admin/*` 与 `/metrics`；监听地址须 IP 字面量（环回 / 私网），⛔ 不绑公网；
- **数据面 TLS**（非环回强制）：`-tls-cert` + `-tls-key`（成对，最低 TLS 1.2）；
  再加 `-tls-client-ca` 即启用 mTLS（强制校验每个连入的客户端证书）；
- **本地环回上游**（Ollama 等）：加 `-allow-loopback`；
- **多实例共享配额**：`-redis-addr host:port`（密码走 `GATEWAY_REDIS_PASSWORD`；
  容器对接、验证命令与限制见 8.3）。

**5. 验证**

```bash
curl http://127.0.0.1:8080/health
# {"status":"ok"}
curl http://127.0.0.1:8080/health/readiness
# {"status":"ready"}
```

**6. 停止与热加载**

- 停止：`Ctrl+C`（SIGINT）或 SIGTERM ⇒ **两段式停机**：readiness 先转 503 摘流量 →
  等在途请求自然收口（默认 10s，`-drain-grace` 可调，≤0 按 10s）→ 超时仍有在途则强制取消
  （以 `shutdown` 原因收口）后退出；
- 热加载：`SIGHUP` 或管理面 `POST /admin/reload` 重读注册表 / 费率表（先校验后原子替换，
  失败保留旧表；端点增删等需重启项会显式拒绝，见 6.4）。

## 六、出入口使用

入口是**调用面**（客户端怎么调），出口是**运维面**（上游怎么配）。调用顺序看 6.1 → 6.2 → 6.3；部署配置看 6.4。

### 6.1 入口（客户端 → 网关）

OpenAI 兼容 HTTP API。`/v1/*` **默认强制** `Authorization: Bearer <key>`（缺失 / 无效 / 过期 ⇒ 401
通用错误，三态不区分防枚举；超 scope ⇒ 403 `scope_exceeded`）。`callers` 为空也**不**放行：
没有登记就没有身份，只有显式 `--allow-open` 才回到无鉴权形态。调用方登记与密钥生命周期见 6.5。

**入口协议与模型族绑定（强制）**：Claude 模型（`provider_name: "anthropic"`）**只走**
`/v1/messages`（Anthropic 形，由始至终 Anthropic SDK）；其它供应商模型**只走**
`/v1/chat/completions` / `/v1/responses`（OpenAI 形）。违配 ⇒ `400 ingress_protocol_mismatch`，
⛔ 不静默跨形状翻译 —— 同族全程协议零翻译（thinking / 签名 / 缓存控制保真）。

| 方法与路径                    | 说明                                                                      |
| ----------------------------- | ------------------------------------------------------------------------- |
| `POST /v1/chat/completions` | Chat Completions 兼容（流式 / 非流式）。`model` 填注册表的模型别名      |
| `POST /v1/responses`        | OpenAI Responses 兼容入口（同一转发管线）                                 |
| `POST /v1/messages`        | Anthropic Messages 兼容入口（Anthropic SDK / Claude Code 类客户端可直连；同一转发管线） |
| `POST /v1/embeddings`      | OpenAI 兼容 embedding（独立 `embeddings` 路由表；`model` 填 embedding 别名） |
| `GET /v1/models`            | 列出注册表模型别名与能力（tools / stream / vision、上下文窗口、输出上限） |
| `GET /v1/rates`             | 下发费率快照（元 / 1M tokens 单价 + 峰时倍率），供下游算请求前预扣 |
| `GET /v1/limits`            | 下发并发口径：**按模型分组**的每把 key 上限与模型内合计（⛔ 不含令牌本身），供下游按模型定 worker 数 |
| `POST /v1/cancel`           | 显式取消在途执行，请求体 `{"client_request_id": "..."}`                 |
| `GET /health`               | 存活探针（不鉴权）                                                        |
| `GET /health/readiness`     | 就绪探针（不鉴权）：就绪 200 / 优雅关闭中 503                              |

**Embedding 调用**（2026-11-30；独立于对话端点，`input` 支持字符串或字符串数组）：

```bash
curl http://127.0.0.1:8080/v1/embeddings \
  -H "Authorization: Bearer $GATEWAY_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"bge-m3","input":["会话到期判断","token 格式"]}'
```

`config/gateway.json` 的 `embeddings` 节登记 `base_url` / `model` / `upstream_model` /
`credential_ref`；网关只做鉴权、路由、凭据注入与 usage 记账，⛔ 不解析向量语义。
上游非 2xx 原状态透传（`Retry-After` 保留），错误原文脱敏。

**非流式调用**：

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "OpenAI/GPT-6-Luna", "messages": [{"role": "user", "content": "你好"}], "stream": false}'
```

**流式调用**（`"stream": true`，收 SSE 帧；末帧带 usage 归一后计量）：

```bash
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "OpenAI/GPT-6-Luna", "messages": [{"role": "user", "content": "你好"}], "stream": true}'
```

**请求标识与取消**：可选请求头 `X-Client-Request-Id` 携带本轮唯一标识（不传则网关生成），
后续用它取消：`POST /v1/cancel` 传 `{"client_request_id": "..."}`，返回 `{"cancelled": true|false}`
（fire-and-forget：查不到 / 已收口静默忽略）。同 id 已有执行在途 ⇒ 409 `request_in_flight`；
该 id 已进取消终态 ⇒ 409 `request_cancelled`。

**请求上限**：请求体 32 MB（超出 413 `request_too_large`）。
出错时的错误对象形状与全部错误码见 6.3。

### 6.2 请求 / 响应 Schema（输入 / 输出）

**通用 HTTP 头**（两个入口一致）：

| 头 | 说明 |
|---|---|
| `Authorization: Bearer <key>` | 调用方 key（默认必带，`callers` 为空也 401；只做调用方鉴权，⛔ 永不发给上游） |
| `Content-Type: application/json` | 请求体为 JSON |
| `X-Client-Request-Id` | 可选。本轮唯一标识，供 `/v1/cancel` 与请求合并；不传则网关生成 |

**输入 · `POST /v1/chat/completions`**：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `model` | string | ✅ | 注册表模型别名（列表外 ⇒ 404 `model_not_found`） |
| `messages` | array | ✅ | 消息数组（见下） |
| `stream` | bool | — | `true` = SSE 流式 |
| `temperature` / `top_p` | number | — | 采样参数 |
| `stop` | string 或 [string] | — | 停止序列 |
| `max_tokens` / `max_completion_tokens` | int | — | 输出上限（参与上下文越界估算与预估扣减） |
| `tools` | array | — | `[{type:"function", function:{name, description, parameters}}]` |
| `tool_choice` | string 或 object | — | `auto` / `none` / `required` / 指定函数 |
| `reasoning_effort` | string | — | 推理强度（透传给支持的上游） |

`messages[]` 元素：`role`（`system` / `user` / `assistant` / `tool`）、`content`（string 或
part 数组：`{type:"text", text}` / `{type:"image_url", image_url:{url}}`）、
`reasoning_content`（多轮带思考回填）、`tool_calls[]`（`{id, type, function:{name, arguments}}`）、
`tool_call_id`（tool 角色回填）、`name`。

**输入 · `POST /v1/responses`**：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `model` | string | ✅ | 注册表模型别名 |
| `input` | string 或 array | ✅ | 文本或 item 数组（`message` / `reasoning` / `function_call` / `function_call_output` …） |
| `instructions` | string | — | 系统指令 |
| `tools` / `tool_choice` | array / string·object | — | 同 Chat 语义 |
| `max_output_tokens` | int | — | 输出上限 |
| `temperature` / `top_p` | number | — | 采样参数 |
| `stream` | bool | — | `true` = 事件流 |
| `previous_response_id` | string | — | 前轮响应续接（端点不支持时 ⇒ 400 `unsupported_capability`） |
| `conversation` | string 或 {id} | — | 会话引用 |
| `prompt_cache_key` | string | — | 缓存亲和键 |
| `reasoning` | object | — | `{effort, summary, context, mode}` |

**输出 · 非流式（Chat，`object:"chat.completion"`）**：

```json
{
  "id": "chatcmpl-xxx",
  "object": "chat.completion",
  "created": 1731560000,
  "model": "OpenAI/GPT-6-Luna",
  "choices": [{
    "index": 0,
    "message": {
      "role": "assistant",
      "content": "你好",
      "reasoning_content": "（思考过程，可选）",
      "tool_calls": [{"id": "call_x", "type": "function",
                       "function": {"name": "f", "arguments": "{}"}}]
    },
    "finish_reason": "stop"
  }],
  "usage": {
    "prompt_tokens": 9, "completion_tokens": 3, "total_tokens": 12,
    "prompt_tokens_details": {"cached_tokens": 0, "cache_write_tokens": 0},
    "completion_tokens_details": {"reasoning_tokens": 0}
  },
  "x_gateway": {"degradations": [{"field": "...", "reason": "...", "detail": "..."}]}
}
```

`finish_reason` 取值：`stop` / `length` / `tool_calls` / `content_filter` / `function_call`。
`x_gateway.degradations[]` 是跨供应商映射的**不可逆语义丢失标记**（`field` / `reason` / `detail`），
无丢失则不出现。

**输出 · 流式（Chat，`stream:true`）**：SSE 帧序列，每帧一条 `data: {chat.completion.chunk}`
（`choices[].delta` 增量：`content` / `reasoning_content` / `tool_calls[]`，`tool_calls[]` 带
`index`/`id`/`function{name,arguments}` 增量）；末帧带 `finish_reason` 与归一 `usage`，
以 `data: [DONE]` 收尾。

**输出 · Responses（`object:"response"`）**：

```json
{
  "id": "resp_xxx",
  "object": "response",
  "created_at": 1731560000,
  "status": "completed",
  "model": "OpenAI/GPT-6-Luna",
  "output": [{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "你好"}]}],
  "output_text": "你好",
  "usage": {
    "input_tokens": 9, "output_tokens": 3, "total_tokens": 12,
    "input_tokens_details": {"cached_tokens": 0, "cache_write_tokens": 0},
    "output_tokens_details": {"reasoning_tokens": 0}
  },
  "incomplete_details": {"reason": "max_output_tokens"},
  "x_gateway": {"degradations": []}
}
```

`status` 六值原值透传：`completed` / `failed` / `in_progress` / `cancelled` / `queued` /
`incomplete`（Responses 体系用 `status`，不用 `finish_reason`）；`incomplete_details.reason`：
`max_output_tokens` / `max_messages` / `content_filter` / `steered`。流式为 `event: response.*` +
`data:` 双字段事件流（`response.output_text.delta` / `response.reasoning_text.delta` /
`response.function_call_arguments.delta` / 终止事件等）。

**输出 · usage 归一口径**（两入口一致语义）：`input`/`prompt` 侧为**总输入**（缓存命中与缓存写入
分列在 `*_tokens_details`，不打折并入）；`output`/`completion` 侧含 `reasoning_tokens` 维度。
所有 usage 经逐家归一（MiMo 两拍收口、Kimi `choices[0].usage` 等差异在适配层抹平）。

**费用回传（`usage.cost_yuan`）**：计量结果按**元**回传（**字符串**，小数点后 6 位，
例如 `"0.000500"`）—— 非流式注入响应体的 usage：Responses / Messages 是 `usage.cost_yuan`，
Gemini 是 `usageMetadata.cost_yuan`；流式注入**最后一个携带 usage 的事件**：Responses 的
`response.completed` / `response.incomplete`、Messages 的 `message_delta`、Gemini 每个带
`usageMetadata` 的 SSE 块（累计值，末帧即终值）。**不造新事件类型**（避免对应 SDK 当未知事件
丢弃）；非流式同时保留 `X-Gateway-Cost-CNY` 响应头（同一取数口、同值）。取消 / 失败路径同样
回传已发生费用（R20）。

**输入 / 输出 · `POST /v1/messages`（Anthropic Messages）**：

输入（`application/json`）：`model` 与 `max_tokens` 必填；`messages[]` 的 `content` 为 string 或
块数组（`text` / `image{source:{type:"base64"|"url", …}}` / `tool_use` / `tool_result` /
`thinking{thinking, signature}` / `redacted_thinking`）；`system` 为 string 或 text 块数组；
`tools[]` 用 `input_schema`（JSON Schema）；`tool_choice` 为 `{type: auto|any|tool|none, name?}`；
采样与生成控制 `temperature` / `top_p` / `top_k` / `stop_sequences` / `stream` /
`thinking{type, budget_tokens}`；`metadata` 接受但网关不消费。⚠️ 当前仅支持**单个**
`cache_control` 断点（多断点显式报错，⛔ 不静默取一）。

输出（非流式）为 Messages 响应体：`{id, type:"message", role:"assistant", model,
content:[text|thinking|redacted_thinking|tool_use 块], stop_reason, stop_sequence, usage}`。
`stop_reason` 取值：`end_turn` / `max_tokens` / `tool_use` / `stop_sequence` / `refusal`
（Chat 家族值自动翻译：`stop`→`end_turn`、`length`→`max_tokens` 等）；`usage` 为 Anthropic
三项口径（`input_tokens` 为**未缓存**输入，`cache_creation_input_tokens` /
`cache_read_input_tokens` 分列缓存相）。流式为 Anthropic 事件流：`message_start` →
`content_block_start` / `content_block_delta`（`text_delta` / `thinking_delta` /
`signature_delta` / `input_json_delta`）/ `content_block_stop` → `message_delta`（stop_reason +
usage）→ `message_stop`。

**辅助端点**：

| 端点 | 输入 | 输出 |
|---|---|---|
| `GET /v1/models` | — | `{"object":"list","data":[{id, object:"model", owned_by, context_window, max_output_tokens, capabilities:{supports_tools, supports_stream, supports_vision}}]}` |
| `GET /v1/rates` | — | `{"object":"list","snapshot_date":"…","models":[{model, input_cny_per_mtok, output_cny_per_mtok, cache_read_cny_per_mtok, peak_multiplier, context_window}]}` |
| `GET /v1/limits` | — | `{"object":"list","models":[{model, endpoint_concurrency_limit, key_concurrency_total, concurrency_limit, pools:[{credential_ref, key_concurrency_total, keys:[{index, concurrency_limit}]}]}]}`（`concurrency_limit` = 两道闸取小） |
| `POST /v1/cancel` | `{"client_request_id": "..."}` | `{"cancelled": true\|false}` |
| `GET /health` | — | `{"status":"ok"}` |

`/v1/models` 的 `id` 是**对外展示/调用名**（`供应商/模型`，如 `Qwen/Qwen4-Max`）；
内部 `upstream_model`（如 `qwen4-max`）只用于出站与计费，不出现在响应中。

### 6.3 错误代码列表

错误对象为 OpenAI 风格 `{"error": {"type", "code", "message"}}`：`type` 是归一化分类（九类），
`code` 是具体错误码；429 一律带 `Retry-After`；上游错误对内保留原始上游状态码与请求 ID。

**分类 → HTTP 状态**：

| 分类（type） | HTTP | 含义 |
|---|---|---|
| `invalid_request` | 400 | 请求不合法（解析失败 / 参数非法 / 能力不匹配） |
| `context_exceeded` | 400 | 估算输入 + 输出上限超出注册表上下文窗口 |
| `content_policy` | 403 | 护栏命中（正则 / Webhook） |
| `auth` | 401 | 鉴权失败 |
| `rate_limit` | 429 | 限流（各闸，带 `Retry-After`） |
| `budget_exceeded` | 429 | 预算触顶（发起上游前拒绝） |
| `timeout` | 504 | 上游超时 |
| `cancelled` | 499 | 执行取消（客户端断连 / 显式取消 / 进程关闭） |
| `upstream_error` | 502 | 上游失败 |

**具体错误码**：

| HTTP | code | 触发场景 |
|---|---|---|
| 400 | `invalid_request` | 请求体解析失败 / 字段非法 |
| 400 | `context_exceeded` | 估算输入 + 输出上限超出 `context_window` |
| 400 | `unsupported_capability` | 请求能力超出端点能力（如不支持的 `previous_response_id`） |
| 400 | `ingress_protocol_mismatch` | 入口协议与模型族错配（Claude 模型须走 `/v1/messages`，其它供应商须走 OpenAI 形入口） |
| 400 | `invalid_content_part` / `invalid_tool_arguments` / `invalid_tool_schema` | 请求内容或工具定义不合法 |
| 401 | `unauthorized` | 调用方 API key 缺失 / 无效 / 过期（`/v1/*` 默认强制，`callers` 为空也拒；三态同形防枚举，归因见审计） |
| 403 | `scope_exceeded` | 超调用方 scope（模型集 / 端点集 / token 预算，见 6.5） |
| 403 | `content_policy` | 护栏命中 |
| 403 | `egress_denied` | 出网目标被拒（内网地址；本地环回需 `-allow-loopback`） |
| 404 | `model_not_found` | 模型名不在注册表（⛔ 不透传任意模型名） |
| 409 | `request_in_flight` | 同 `client_request_id` 已有执行在途 |
| 409 | `request_cancelled` | 该 id 已进取消终态 |
| 413 | `request_too_large` | 请求体超 32 MB |
| 429 | `rate_limit` | 限流超限（全局桶 / 调用方桶 / 契约桶 / 并发位 / 端点配额），带 `Retry-After` |
| 429 | `token_pool_exhausted` | 全部自有令牌受限（`Retry-After` = 最短等待） |
| 429 | `overloaded` | 过载闸满（`--max-in-flight`），带 `Retry-After` |
| 429 | `budget_exceeded` | 预算触顶 |
| 499 | `cancelled` | 执行取消收口 |
| 500 | `internal` | 网关内部错误 |
| 500 | `credential_unresolved` | `credential_ref` 环境变量解析失败 |
| 500 | `auth_scheme_missing` | 适配器未声明鉴权头 |
| 502 | `upstream_error` | 上游 5xx / 错误体 / 响应解析失败（对内诊断子码：`response_parse_failed`、`encode_failed`、`stream_encode_failed`、`stream_finish_failed`、`request_build_failed`、`request_marshal_failed` 等） |
| 502 | `endpoint_cooling` | 端点熔断冷却中（状态见 `/admin/health`） |
| 504 | `timeout` | 单次上游调用超时（端点 `timeout_s` 预算） |

**可重试性**：网关 ⛔ 不做模型调用重试 —— 重试由 harness / 调用方系统控制，失败原样返回
（上游 HTTP 状态码透传、`429` 一律带 `Retry-After` 供调用方尊重等待）。对调用方而言
`429` / `502` / `504` 可重试；`499` 取消后抑制令牌轮换与降级（⛔ 不再打上游）；
其余 4xx 为请求问题，不值得重试。

### 6.4 出口（网关 → 上游）

出口由**端点注册表**（`-config` 指定的 JSON）描述，`strategy` 定路由策略，
`endpoints[]` 每条登记一个上游端点：

| 字段                  | 含义                                                                                                                                                                      |
| --------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `name`              | 端点名（日志 / 指标用）                                                                                                                                                   |
| `base_url`          | 上游地址（含 `/v1`）                                                                                                                                                    |
| `model`             | **用户面模型别名**（客户端 `model` 字段填它）                                                                                                                     |
| `upstream_model`    | 上游真实模型名（网关出站时替换）                                                                                                                                          |
| `provider_name`     | 适配器：`openai` / `anthropic` / `gemini` / `deepseek` / `qwen` / `zhipu` / `moonshot` / `minimax` / `xai` / `xiaomi` / `ollama`                    |
| `context_window`    | 上下文窗口（token）                                                                                                                                                       |
| `max_output_tokens` | 输出上限（token）                                                                                                                                                         |
| `capabilities`      | 能力标记：`supports_tools` / `supports_stream` / `supports_vision`                                                                                                  |
| `credential_ref`    | **凭据来源引用**（环境变量名，⛔ 不是凭据本身）                                                                                                                     |
| `timeout_s`         | 单次上游调用超时（秒）                                                                                                                                                    |
| `priority`          | 降级优先级（`strategy=priority` 时数值小者先）                                                                                                                          |
| `rate_limit`        | 可选，套餐契约配额 `{tpm, rpm, burst_s}`（tokens/min、requests/min、桶深折算秒数）；**未登记 ⇒ 不限流**，⛔ 无默认值                                             |
| `concurrency_limit` | 可选，在途上游请求数上限（0 = 不限）；并发按**在途上游尝试**计（发起 +1 / 收口 −1，流式占位到流收口）                                                              |
| `limits_group`      | 可选，配额共享组名：同组端点共享一份 `rate_limit` / `concurrency_limit` 计数（同供应商多模型 / 多 key / 多部署共享配额池的语义）；空 = 自成一组，同组声明必须逐字一致 |
| `breaker`           | 可选，端点熔断三态配置 `{failure_threshold, cooldown_s, probe}`（连续可归因失败阈值 / 冷却秒数 / 半开同时放行探测数）；缺省 = `5 / 30 / 1` |

- **路由语义**：`priority` = 按 Priority 选端点（同输入同决策）；`round_robin` = 轮转
  （计数器驱动，**跨请求不可复现**：第 N 次请求落到哪家取决于此前调用次数）。
  模型在请求发出时已确定，FG 不在请求内换模型/端点。
- **配额与过载（锚点分离）**：限流锚定套餐契约（端点 `rate_limit` / 调用方 `callers.rate_limit`
  按登记走，未登记 ⇒ 不限流），过载保护锚定实测容量（`--max-in-flight`）；
  两道闸并联判定，超限一律 `429` + `Retry-After`。每次上游尝试占它命中端点
  （或其共享组）的并发位与配额。
- **上游多 key（`credential_rate_limits`）**：同一供应商多个 key（`credential_ref` 环境变量值
  逗号/换行分隔）可按三层登记套餐配额 —— `per_key` 每 key 一份桶（N key = N 份容量）、
  `shared` 全池共享（org/项目级配额池）、`key_limits` 逐 key 覆盖（不同订阅档混池）；
  未登记不限流。**核算**：聚合稳态 = min(Σ 各 key 配额, shared)——10 个同规格 key = 10 份
  套餐容量，共享桶封顶取 min；选键先探后扣、桶空溢出下一槽，429 只冷却命中的 key；
  每 key 桶余量可查管理面 `GET /admin/credential-pools`。
  ⭐ **每把 key 的并发上限**（`concurrency_per_key`，0 = 不限）：与端点级
  `concurrency_limit` 是两层 —— 那个管「整端点/共享组」的总在途，这个管「单把 key」；
  多 key 各自一份、可叠加（两把 key 各 2 ⇒ 同时可跑 4 个在途）。选键时满额的 key 被跳过、
  溢出到下一把；下游可用 `GET /v1/limits` 读到这个数字来定自己的并发（如 agentd 的 worker 数）。
  ⚠️ **只按模型叠加**：不同模型的 key 不能互相顶替，端点因此按模型分组下发，
  ⛔ 不提供跨模型的全局合计（那会给出永远用不上、只会撞 429 的数字）。
  ⚠️ **生效上限取小**：`concurrency_limit = min(端点总闸, 令牌池每 key 之和)`——
  这两道闸在网关里是**同时**强制的，取大等于给下游一个跑不到的数字（某侧为 0 表示
  该侧不限，取另一侧；两侧都 0 才是 0 = 未知）。
  ⚠️ **两域解耦**：调用方令牌（外部项目签发，只管理本系统的消费额度）与上游自有令牌
  互不相通，⛔ 调用方凭据永不发给供应商。
- **出站协议**：优先 Responses 形（`POST {base}/responses`；Claude 走 Anthropic Messages、
  Gemini 走原生 SDK），流式经 SSE 逐帧转发（`response.completed` 等终态事件收口）；
  usage 逐家归一后计量费用（费率表）。
- **出网校验**：默认拒绝内网目标地址；本地 Ollama 等环回上游用 `-allow-loopback` 放行。
- **管理面**（默认关闭）：`-admin-listen <内网地址>` + `GATEWAY_ADMIN_TOKEN` 开启后提供
  `GET /admin/endpoints`（注册表全量视图，只含凭据来源引用，可安全输出）、
  `GET /admin/health`（含端点熔断状态 `breakers` 与巡检 `probes`）、`GET /admin/credential-pools`、
  `GET /metrics`（Prometheus 文本暴露格式 0.0.4：请求/取消/token 计数、断连检测
  延迟直方图、usage 缺失率、熔断状态 gauge）与 `POST /admin/reload`（配置热加载）。
  ⛔ 管理面不绑公网。
- **配置热加载**：`SIGHUP` 或 `POST /admin/reload` 重读注册表/费率表，先校验后原子替换、
  失败保留旧表。可热更：费率表、端点 `base_url`/`upstream_model`/`timeout_s`/
  `priority`/`context_window`/`max_output_tokens`/`capabilities`/`protocol`；
  **需重启**（显式拒绝并列出）：端点增删、`rate_limit`/`concurrency_limit`/`limits_group`/
  `breaker`/`credential_rate_limits`/`callers`（运行时组件绑定，热换会洗掉
  桶余额/冷却/熔断状态）。
  ⚠️ `virtual_keys` 在启动期装配（内省客户端 + 缓存）：改配置后须**重启生效**，热加载不重接客户端。
- **多实例部署**：`-redis-addr` 接 Redis 后限流/预算/上游 429 冷却计数**跨实例一份配额**
  （Lua 原子扣减 + `TIME` 统一时钟；不设 = 内存单实例模式）；Redis 故障时限流/预算
  fail-open 放行 + warn 告警（业务可用性优先，恢复自动回归）。容器接法、验证与对接限制见 8.3。

### 6.5 调用方校验（注册表 `callers`）

调用方的**身份 + 密钥 + 过期 + scope + 配额**在注册表 `callers` 节合一登记（单源）。
`/v1/*` **默认强制鉴权**：`callers` 为空、且未启用 `virtual_keys` 内省时，请求一律 401，
启动阶段也直接拒绝（R25）。⛔ 不再有「`callers` 为空 = 开放模式」的隐含默认 ——
要无鉴权必须显式 `--allow-open`，那是运维对风险的明确承认，不是配置缺失的副作用。
⚠️ 本仓 `config/gateway.json` 登记了本地 NGAS 的调用方（`ngas`，只存 `FG_CALLER_KEY` 的
SHA-256）：轮换 key 后用 `printf '%s' '<new-key>' | shasum -a 256` 更新 `key_hash`；
新增模型 / 端点时同步 `scope.models` / `scope.endpoints`（注册表要求两者显式非空）。

```json
"callers": [
  {
    "name": "frontend",
    "keys": [
      { "key_hash": "<sha256 小写 hex 64 位>", "expires_at": "2027-02-18T00:00:00Z" }
    ],
    "scope": {
      "models": ["OpenAI/GPT-6-Luna", "DeepSeek/DeepSeek-V4.1-Flash"],
      "endpoints": ["primary", "backup"],
      "token_budget": 0
    },
    "rate_limit": { "tpm": 600000, "rpm": 600, "burst_s": 10 }
  }
]
```

| 字段 | 含义 |
|---|---|
| `name` | 调用方标识（审计 / 预算 / 限流按它归并；全局唯一） |
| `keys[]` | 密钥登记 1–2 把：`key_hash` = key 的 **SHA-256 小写 hex**（⛔ 明文不入配置，非此形状启动报错）；`expires_at` = 过期时刻（RFC3339，必填、必须未来，⛔ 永不过期） |
| `scope.models` | 允许的模型集（显式非空，须引用已登记模型；⛔ 不设默认全集） |
| `scope.endpoints` | 允许的端点集（显式非空） |
| `scope.token_budget` | token 预算上限（0 = 不限）；触顶 ⇒ 403 `scope_exceeded` |
| `rate_limit` | 可选，契约配额 `{tpm, rpm, burst_s}`；**未登记 ⇒ 不限流**，⛔ 不套默认值 |

运行期 scope 按**轴**判空：某轴为空 = 该轴不限制（虚拟 key 只带 `models` 时不会被空
`endpoints` 全拒）；非空才按白名单拒，403 message 会带出该调用方的 `allowed` 模型列表
（只回自己的权限，不泄露其他调用方）。⚠️ 静态登记仍要求两轴显式非空 —— 按轴判空是
虚拟 key 的占位语义，不是配置容错。

**密钥签发与轮换**：
1. 生成 key（≥ 128 bit 熵）：`openssl rand -hex 32`；
2. 只把哈希入配置：`printf '%s' '<key>' | shasum -a 256`（或 `openssl dgst -sha256`），
   明文 key 通过安全信道交给调用方，⛔ 不落配置 / 日志 / 命令行；
3. 轮换 = 新旧两把 key 并存（`keys` 放 2 条）→ 调用方切新 key → 旧 key 到期自动失效
   或从配置移除（轮换窗口不断流，⛔ 不堆历史 key）；
4. 过期：运行期到 `expires_at` 立即拒（401）；配置里留着过期 key 会在下次启动时报错。

**虚拟 key 内省（`virtual_keys`，可选）**：用户级虚拟 key（`ngk_*`）不落网关配置，
静态 `callers` 未命中时由网关向 NGAS 内省端点验证（RFC 7662 形态）。FG **只经 HTTP**
问 NGAS，⛔ 不访问它的数据库：

```json
"virtual_keys": {
  "enabled": true,
  "introspect_url": "https://ngas.internal/internal/virtual-keys/introspect",
  "token_env": "FG_INTROSPECT_TOKEN",
  "cache_ttl": "5s",
  "neg_cache_ttl": "30s",
  "timeout": "300ms",
  "fail_mode": "closed"
}
```

| 字段 | 含义 |
|---|---|
| `enabled` | 开关；`false`（默认）⇒ 行为与只走静态 `callers` 逐位一致 |
| `introspect_url` | NGAS 内省端点**完整 URL**（网关对它发 `POST {"token":"<key>"}`，带 `Authorization: Bearer <token_env 的值>`） |
| `token_env` | FG 服务令牌的**环境变量名**（⛔ 不存令牌本身；启用时必须非空且环境变量有值，否则启动失败） |
| `cache_ttl` / `neg_cache_ttl` | 有效 / 无效结果缓存（默认 `5s` / `30s`）：有效结果短缓存让吊销秒级生效，无效结果长缓存防未知 key 扫描打爆 NGAS |
| `timeout` | 单次内省超时（默认 `300ms`） |
| `fail_mode` | 只允许 `closed`：NGAS 不可达 / 服务令牌被拒 ⇒ **拒绝**（401）；写 `open` 在加载期直接报错 |

判定语义：NGAS 返回 `active=true` ⇒ 以 `user:<user_id>` 身份放行（`scope.models` 取自内省结果，
空 = 该轴不限）；`active=false` ⇒ 401 `unauthorized`（**不是错误**，按无效 key 处理）；
依赖不可用 / 服务令牌错 ⇒ 401（fail-closed，服务令牌错不重试）。同一 key 的并发未命中只打
一次 NGAS（singleflight），缓存超 10000 条整体清空（缓存不是真相）。

**判定与留痕**：鉴权（401）与 scope（403）判定都写审计行（结构化日志
`caller_decision`）：`caller` / `route` / `decision` / `correlation_id` 四元组 + `reason`，
⛔ 明文 key 与哈希都不入日志。入口剥离外部身份类 header（`X-User-Id` / `X-Org-Id` /
`X-Role` / `X-Tenant-Id` / `X-Forwarded-User`，⛔ 公网 header 直通），身份一律以 key
鉴权结果为准（网关自设）。

## 七、运行参数

长选项与单字母缩写双形式等价（如 `--config` / `-c`）。

| 参数                           | 短     | 说明                                                                            | 默认                            |
| ------------------------------ | ------ | ------------------------------------------------------------------------------- | ------------------------------- |
| `--config`                   | `-c` | 端点注册表配置路径（JSON）                                                      | `config/gateway.example.json` |
| `--rates`                    | `-r` | 费率表路径（JSON）                                                              | `config/rates.json`           |
| `--listen`                   | `-l` | 数据面监听地址（host:port）                                                     | `:8080`（全接口）             |
| `--tls-cert`                 | —    | 数据面 TLS 证书路径（非环回监听时必填）                                         | —                              |
| `--tls-key`                  | —    | 数据面 TLS 私钥路径（与 `--tls-cert` 成对）                                     | —                              |
| `--tls-client-ca`            | —    | 客户端 CA 路径（给了就启用 mTLS：强制校验每个连入的客户端证书）                 | —                              |
| `--admin-listen`             | `-a` | 管理面监听地址（须内网 IP，⛔ 不绑公网）                                        | 关闭                            |
| `--allow-loopback`           | `-L` | 出网校验放行环回地址（本地 Ollama 等）                                          | 关                              |
| `--allow-open`               | —    | 允许「callers 为空」的无鉴权开放网关（默认拒绝；任何监听地址都一样）            | 关                              |
| `--drain-grace`              | —    | 停机排空窗口：摘流量后等待在途请求收口的最长时间                                | `10s`（≤0 按 10s）            |
| `--pprof-listen`             | `-p` | pprof 排障端点（只绑环回，⛔ 不绑公网）                                         | 关闭                            |
| `--cancel-grace`             | `-g` | 延迟取消窗口（0 = 立即取消）                                                    | `0`                           |
| `--cancel-grace-provider`    | `-G` | 按 provider 覆盖延迟窗口（`provider=时长`，可重复）                           | —                              |
| `--detect-bound`             | `-d` | 断连检测延迟上界                                                                | `1s`                          |
| `--rate-capacity`            | `-C` | token 限流桶容量（0 = 不限流）                                                  | `0`                           |
| `--rate-refill`              | `-R` | token 限流补充速率（token/秒）                                                  | `0`                           |
| `--budget-tokens`            | `-B` | 每调用方 token 预算上限（0 = 不限）                                             | `0`                           |
| `--upstream-bucket-capacity` | `-U` | 每自有令牌的本地令牌桶容量（契约配额走注册表 `rate_limit`；0 = 关闭）         | `0`                           |
| `--upstream-bucket-refill`   | `-u` | 每自有令牌的本地令牌桶补充速率（token/秒）                                      | `0`                           |
| `--rate-limit-cooldown`      | `-k` | 上游 429 无 Retry-After 时的令牌默认冷却                                        | `30s`                         |
| `--max-token-wait`           | `-m` | 全部令牌受限时的最长等待（超上限 ⇒ 429 + Retry-After）                         | `3s`                          |
| `--max-in-flight`            | `-i` | 过载保护：在途请求数上限（0 = 不限；按实测容量标定，超限 ⇒ 429 + Retry-After） | `0`                           |
| `--upstream-probe-interval`  | `-I` | 上游周期巡检间隔（HTTP 可达性巡检、⛔ 不发模型调用；0 = 不启用）              | `0`                           |
| `--upstream-probe-timeout`   | `-T` | 单次上游巡检探测超时                                                          | `3s`                          |
| `--redis-addr`               | `-A` | Redis 地址（空 = 内存单实例模式）：限流/预算/冷却计数跨实例共享；密码走 `GATEWAY_REDIS_PASSWORD` | —                             |
| `--guardrail-pattern`        | `-P` | 护栏正则（可重复）                                                              | —                              |
| `--guardrail-webhook`        | `-W` | 护栏 Webhook URL（空 = 只做正则）                                               | —                              |
| `--version`                  | `-V`  | 打印版本号后退出                                                                | —                              |

## 八、配置与外部依赖对接

配置分三层，另有一个可选的外部依赖：命令行参数管启动形态与治理阈值，环境变量管凭据与密码，
注册表 / 费率表（JSON）管端点与计价；Redis 不是配置文件里的字段，靠 `-A` + 环境变量接线（8.3）。
凭据规则不变：
**注册表只写变量名（`credential_ref`），真值只进进程环境**，⛔ 不入库、不进日志、不进命令行明文。

| 依赖 | 是否必需 | 用途 | 配置入口 |
| --- | --- | --- | --- |
| 上游模型端点 | 必需（至少一个） | 模型调用 | 注册表 `endpoints[]`（6.4） |
| Redis | 否（仅多实例共享计数） | 限流 / 预算 / 429 冷却跨实例一份 | `-A` + `GATEWAY_REDIS_PASSWORD`（8.3） |
| PostgreSQL | ⛔ FG 不使用 | 由 NGAS 连接（账号 / run 台账 / 回合队列） | NGAS 侧 `AGENT_PG_DSN`（8.5） |
| NGAS 内省端点 | 否（仅虚拟 key） | 静态 `callers` 未命中时校验虚拟 key | 注册表 `virtual_keys`（6.5） |
| 本地 Ollama（可选） | 否 | embedding / 环回上游 | 注册表 + `-allow-loopback` |

### 8.1 环境变量与 `.env`

变量清单见「五、快速开始 / 2. 配环境变量」，这里只补三条容易踩的：

- **上游凭据**：注册表 `credential_ref` 写的是**变量名**，真值由环境注入；同一端点多把 key 用
  逗号 / 换行分隔（见 6.4）。
- **Redis 密码**：`GATEWAY_REDIS_PASSWORD` 只在 `-A` 模式读；留空 = 不发 `AUTH`。
- **管理面 / 虚拟 key**：`GATEWAY_ADMIN_TOKEN` 缺失时开 `-admin-listen` 直接拒启；
  `virtual_keys.token_env` 同样只写**变量名**，⛔ 不写令牌本身（见 6.5）。

⚠️ **网关不自动读 `.env`**（代码里没有 dotenv 加载）：`.env` 只是给 shell 的模板，启动前显式导入：

```bash
set -a; . ./.env; set +a
```

systemd / 容器部署把同样的键值放进 `Environment=` / `-e` / 编排 secret，
⛔ 不要把凭据写进注册表或启动参数。

### 8.2 注册表与费率表

- `config/gateway.example.json` —— 端点注册表（字段逐条见 6.4；`callers` / `virtual_keys` 见 6.5）；
- `config/rates.json` —— 费率表（每模型各类 token 的绝对单价，费用计量数据源）。

热加载（`SIGHUP` / `POST /admin/reload`）只覆盖 6.4 列出的可热更字段；端点增删、
`rate_limit` / `concurrency_limit` / `limits_group` / `breaker` / `credential_rate_limits` /
`callers` / `virtual_keys` **需重启**（显式拒绝并列出）。

### 8.3 Redis 容器对接（多实例共享计数）

**什么时候需要**：单实例**不需要** —— 内存存储与 Redis 语义逐条对齐，单实例零损失。
多实例且要「所有实例合计一份配额」时才接 Redis，接上后共享的是：

- 端点 / `limits_group` 的契约限流桶（`rate_limit`）、调用方 `callers.rate_limit` 桶；
- 上游多 key 令牌池的三层配额桶（`credential_rate_limits`）；
- 调用方 token 预算（`-B` 或 `callers.scope.token_budget`）；
- 上游 429 冷却截止时刻。

⚠️ **仍然不共享**（多实例 = N 份，别指望 Redis）：`-C/-R` 全局限流桶、`-i` 并发闸、
熔断三态（R23 显式声明）。Redis 只外置**计数**，不改这三者的进程内边界。

**1）起容器**（单机形态即可）：

```bash
export GATEWAY_REDIS_PASSWORD='<强密码>'   # ⛔ 别把密码直接写在命令行里
docker run -d --name fg-redis --restart unless-stopped \
  -p 127.0.0.1:6379:6379 \
  redis:7-alpine \
  redis-server --requirepass "$GATEWAY_REDIS_PASSWORD" \
               --maxmemory-policy noeviction \
               --appendonly no
```

或 compose（同目录的 `.env` 由 compose 自己读取 —— 那是 compose 的行为，不是网关的）：

```yaml
services:
  redis:
    image: redis:7-alpine
    restart: unless-stopped
    command: ["redis-server", "--requirepass", "${GATEWAY_REDIS_PASSWORD}",
              "--maxmemory-policy", "noeviction", "--appendonly", "no"]
    ports:
      - "127.0.0.1:6379:6379"
```

⚠️ 密码会进容器启动参数（`docker inspect` 可见）与 shell 历史；仅限受控宿主机，
生产用编排 secret / 密钥管理注入。网关若也在容器里，把 `-A` 改成 compose 服务名
（`redis:6379`）并去掉宿主端口映射；本仓**不提供 Dockerfile / 镜像**，默认以宿主机二进制运行。

**2）启动网关指向它**：

```bash
export GATEWAY_REDIS_PASSWORD='<强密码>'
./bin/gateway -config config/gateway.json -rates config/rates.json \
  -listen 127.0.0.1:8080 \
  -A 127.0.0.1:6379 \
  -B 1000000
```

⚠️ `-A` 只换**计数存储**，不等于开了限流：桶仍要按注册表 `rate_limit` / `callers.rate_limit`
登记，预算要 `-B` 或 `callers.scope.token_budget`。两样都没开时 Redis 里不会出现任何 `fg:*` 键，
接了等于没接；`-C/-R` 与 `-i` 走进程内，不会碰 Redis。

启动日志出现这行即接线完成（带地址）：

```
共享计数存储已启用（Redis） addr=127.0.0.1:6379
```

**3）验证**：

```bash
# 连通性 + Lua 可用（FG 的扣减全是 EVAL，Redis 必须允许脚本）
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli PING          # PONG
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli EVAL "return 1" 0   # (integer) 1
```

跑一点流量后核对键（键名即上面列的共享面）：

```bash
docker exec -e REDISCLI_AUTH="$GATEWAY_REDIS_PASSWORD" -i fg-redis redis-cli --scan --pattern 'fg:*'
# fg:rl:group:<limits_group> / fg:rl:caller:<name> / fg:budget:caller:<name> / fg:cool:<credential_ref>:<n>
```

⚠️ **启动不拨号**：`-A` 只在内存里记下地址，**不做连接自检**（新建连接也只发 `AUTH`）。
地址不通 / 密码错时网关照样启动、`/health` 照样 ok，故障要到请求路径上才暴露：

```
共享计数存储故障（限流/预算 fail-open 放行，恢复后自动回归）
```

⇒ 限流 / 预算 / 冷却**退化为放行**（显式告警，⛔ 不静默）。部署验收必须做上面的
`PING` / `EVAL` + 键核对，**别只看启动成功**。

**4）对接限制**（实现口径，不是建议值）：

| 项 | 口径 |
| --- | --- |
| 拓扑 | 单一静态 `host:port`（单机 / 主从都行）；⛔ 不支持 Redis Cluster —— `TryTake` 一次 `EVAL` 可能带多个计数键，跨 slot 直接 `CROSSSLOT`；⛔ 不支持 Sentinel 自动故障转移（地址不做发现） |
| 认证 | 只发 `AUTH <password>`（`GATEWAY_REDIS_PASSWORD`）；⛔ 不支持 ACL 用户名（Redis 6 的 `AUTH user pass` 形态） |
| 加密 | 明文 RESP2，⛔ **不支持 TLS**；跨主机部署走私网或外层加密通道 |
| 淘汰 | 计数键**不设 TTL**（只有冷却键 `SET … PX`）⇒ 必须 `maxmemory-policy noeviction`；键被淘汰 = 配额瞬间回满、预算清零。内存打满时写入报错 ⇒ 走同一 fail-open 告警，建议独占实例、⛔ 不与业务缓存混用 |
| 持久化 | 容器重建、或未做持久化时重启 ⇒ 桶回满、预算归零、冷却清空 —— 口径等同「进程重启」，不是数据丢失故障 |
| 连接与命令 | 每实例连接池 8、单次读写超时 3s；命令面只有 `EVAL` / `GET` / `AUTH`（自研最小 RESP2 客户端，⛔ 不引第三方 Redis 库） |

### 8.4 PostgreSQL：本项目不连接

**结论**：FlyingGateway **没有 PostgreSQL 依赖，也没有任何 PG 连接参数** —— `go.mod` 无 PG 驱动，
代码里没有 DSN / 连接池 / ORM，注册表与命令行都没有数据库字段。给网关起一个 PG 容器，
对 FG **不产生任何配置项，也不会被连接**。

为什么：FG 是**无状态网关** ——

- 端点注册表、费率表是**文件**（`-config` / `-rates`），热加载原子替换；
- 运行期计数在**进程内存**（单实例）或 **Redis**（多实例），不落库；
- 用量与费用以响应里的 `usage.cost_yuan` 回传，并以 Prometheus `GET /metrics` 暴露，不做库内记账。

⚠️ **别把两个系统的库搞混**：FG 与 NGAS 是独立两家，FG 只经 **HTTP** 调 NGAS 的虚拟 key
内省端点（`internal/introspect`），**⛔ 不访问 NGAS 的 PostgreSQL**（见 6.5）。NGAS 的 PG 怎么起、
怎么连，由 NGAS 仓负责；联调所需的 PG 容器与内省端点见 8.5。

要把用量持久化：在 FG 之外采集 `/metrics` 或结构化日志（Prometheus + 远端存储、日志管道），
或自行改代码加存储层 —— 现有配置**没有**这个开关。

### 8.5 与 NGAS 联调：PG 容器与内省端点

本节是**跨仓边界**：PG 归 NGAS，FG 只配 HTTP 内省；NGAS 侧细节以其仓 README / `api.md` 为准。

**1）PG 容器（NGAS 用，FG 不连）**：

```bash
export NGAS_PG_PASSWORD='<强密码>'
docker run -d --name ngas-pg --restart unless-stopped \
  -p 127.0.0.1:5432:5432 \
  -e POSTGRES_PASSWORD="$NGAS_PG_PASSWORD" \
  -e POSTGRES_DB=ngas_logs \
  -v ngas-pg-data:/var/lib/postgresql/data \
  --health-cmd "pg_isready -U postgres -d ngas_logs" \
  postgres:16-alpine
```

- 默认库 `ngas_logs`、用户 `postgres`；NGAS 的默认 DSN 是
  `postgresql://postgres:ngas@127.0.0.1:5432/ngas_logs` —— 改了密码就同步改 `AGENT_PG_DSN`。
- 表由 NGAS **首次登录幂等建好**（库要事先存在；上面的 `POSTGRES_DB` 已建）。
- NGAS 侧只认 DSN：`AGENT_PG_DSN`（读写）；TUI / WebUI 读可另配 `AGENT_PG_DSN_RO`（空 = 回落读写 DSN）。
- ⚠️ 端口只给 NGAS：FG **不连 PG**，`-p` 绑 `127.0.0.1` 即可；生产别用 NGAS 仓的默认口令 `ngas`。

**2）NGAS 内省端点（FG 校验虚拟 key 的唯一接口）**：

```bash
# 在 NGAS 仓执行；服务令牌与 FG 侧必须是同一个值
export AGENT_PG_DSN='postgresql://postgres:<强密码>@127.0.0.1:5432/ngas_logs'
export FG_INTROSPECT_TOKEN='<服务令牌>'
uv run python -m app.introspect_api --port 8898
```

- 默认只绑 `127.0.0.1`（⛔ 不绑公网），路径 `/internal/virtual-keys/introspect`；
- `FG_INTROSPECT_TOKEN` 缺失 ⇒ 端点拒绝启动；请求必须带 `Authorization: Bearer <同一个 token>`；
- 依赖 PG：`AGENT_PG_DSN` 不通 ⇒ 端点回 503 `dependency unavailable`；
- ⚠️ 它不是 NGAS 的 REST / Web 端口：REST 默认 8081、Web 默认 8787，内省默认 **8898**。

**3）FG 侧只配 `virtual_keys`**（注册表，改后需重启；字段全表见 6.5）：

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

FG 进程环境给同一个令牌：`FG_INTROSPECT_TOKEN='<服务令牌>'`（`token_env` 只写**变量名**，⛔ 令牌不入配置）。
`fail_mode` 只允许 `closed`：NGAS 不可达 / 令牌被拒 ⇒ FG 401（不放行）；有效结果缓存 5s、无效 30s，
同一 key 的并发未命中只打一次 NGAS。

**4）联调验收**：

```bash
# 直连内省（不经过 FG）
curl -s -X POST http://127.0.0.1:8898/internal/virtual-keys/introspect \
  -H "Authorization: Bearer $FG_INTROSPECT_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"token":"ngk_..."}'
# {"active": true, ...} / {"active": false}

# 经 FG 入口用 NGAS 签发的虚拟 key
curl -s http://127.0.0.1:8080/v1/models -H "Authorization: Bearer ngk_..."
```

启动顺序：NGAS 调模型要先有 FG（NGAS README 的「运行前先启动 FG」），而 FG 校验虚拟 key 要先有
NGAS 内省端点 ⇒ **两边都起来后再放流量**。PG 端口只对 NGAS 开放，FG 侧没有任何 PG 连接参数。

## 九、与 LiteLLM 的性能对比

受控基准（固定 300ms 上游延迟，闭合式 1→16384 并发指数阶梯，2 轮取中位；两侧同假上游同压测器；
生产形配置 = 契约桶开 + 并发闸 16000 + 过载闸 16500）：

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
go test -race ./...   # 全量测试（含竞态检测）
```

最新 release tag **v0.17.0**。版本 = **git tag**（`v主.大.小`），⛔ 不在源码硬编码版本常量；需要运行时版本的构建用
`-ldflags` 注入 `internal/version` 的 `Version` 变量。协作规则见 [`AGENTS.md`](AGENTS.md)。

## 试用与反馈

测试是不完整的，这点说在前面：适配了 11 家供应商，其中 8 家打过真实调用
（OpenAI、DeepSeek、Kimi、Qwen、智谱、MiMo、MiniMax、Ollama；Responses 形四项电池
basic / tools / reasoning / stream，真实响应样本 30 份入 `internal/adapter/testdata/real/`），
其余 3 家（Grok、Gemini、Claude）只过了单元测试与文档口径核对；
所有功能测试与压测都在单机上跑，真实网络下的表现会有出入，没覆盖到的组合还有很多。

欢迎试用。遇到问题、发现 bug、或者对设计有不同看法，[提 issue](https://github.com/zhaiwenjia/FlyingGateway/issues) 就好。
