# FlyingGateway 架构设计

> 本文回答「为什么这样分层、边界怎么来、失败路径怎么闭合」。
> 接口用法见 [API.md](API.md)，能力清单与快速开始见 [README.md](README.md)。

## 一、设计目标与非目标

**目标**：

1. **一个网关承载多供应商、多协议** —— 调用方按模型族直发原生请求，网关只在转发链路上补齐治理语义，不做字段级翻译。
2. **治理与协议解耦** —— 鉴权、配额、熔断、计费对协议透明；新增协议不改治理代码。
3. **路由可复现** —— 同一输入 + 同一注册表 + 同一配置 ⇒ 同一决策；顺序敏感处显式排序，不靠遍历顺序或随机数。
4. **失败显式** —— 不重试、不静默换端点 / 模型、不把失败记成成功；每个拒绝都有稳定 code 与可查状态。
5. **凭据不出网关** —— 调用方 key 只做本系统鉴权，供应商 key 只在出站瞬间注入；日志与错误体统一脱敏。

**非目标**（明确不做，避免把职责搅在一起）：

- ⛔ 协议翻译 / 能力补齐（例如把 Responses 的字段翻译成 Chat 形状）；
- ⛔ 模型调用重试、端点降级链、模型自动切换 —— 由调用方（如 NGAS）决定；
- ⛔ 会话持久化、prompt / 响应全文落盘；
- ⛔ 跨实例熔断或全局并发控制 —— 状态只在进程内；
- ⛔ 数据库记账 —— 用量经响应 usage、费用头、Prometheus 与结构化日志输出。

## 二、总体架构

```mermaid
flowchart LR
  subgraph 调用方
    C1["NGAS / Harness"]
    C2["OpenAI / Anthropic / Gemini SDK"]
  end

  subgraph 数据面["数据面（-listen）"]
    E["入口层<br/>/v1/responses · /v1/messages · /v1beta · /v1/embeddings"]
    A["调用方鉴权<br/>key_hash · 过期 · scope · 虚拟 key"]
    G["治理<br/>限流 · 预算 · 护栏 · 过载闸"]
    R["注册表路由<br/>registry.Lookup"]
    B{"端点熔断<br/>closed / half-open / open"}
    T["令牌池<br/>选 key · 每 key 并发 · 429 冷却"]
    N["usage 归一 + 计费<br/>usage.Normalize · cost.CalculateCost"]
    O["响应转发<br/>逐字透传 + cost_yuan"]
  end

  subgraph 配置与状态
    CFG[("注册表 + 费率表<br/>原子快照")]
    REDIS[("Redis（可选）<br/>跨实例计数")]
  end

  subgraph 上游
    U1["Responses 上游"]
    U2["Messages 上游"]
    U3["Gemini 上游"]
  end

  subgraph 管理与观测
    M["管理面<br/>/admin/* · /metrics"]
    L["结构化日志 / span"]
  end

  C1 --> E
  C2 --> E
  E --> A --> G --> R --> B
  B -- 拒绝 --> X["502 endpoint_cooling"]
  B -- 放行 --> T --> U1
  T --> U2
  T --> U3
  U1 --> N
  U2 --> N
  U3 --> N
  N --> O --> C1
  N --> L
  CFG -.读取.-> A
  CFG -.读取.-> R
  CFG -.读取.-> N
  G <-.共享计数.-> REDIS
  M -.读取.-> B
  M -.读取.-> T
  M -.读取.-> L
```

**数据面**只有一条主链路：入口 → 鉴权 → 治理 → 路由 → 熔断 → 令牌池 → 上游 → 计量 → 转发。**控制面**是注册表与费率表（文件 + 热加载），**观测面**是日志、指标、管理视图。三者不互相写状态。

## 三、分层与包映射

| 层 | 包 | 关键文件 | 职责 | 明确不做 |
| --- | --- | --- | --- | --- |
| 入口 | `internal/server` | `server.go`（路由 / 管理面）、`native_ingress.go`（透传引擎）、`native_protocols.go`（Responses / Messages 协议描述）、`gemini_ingress.go`（Gemini 路径与流） | 解码治理字段、协议校验、改写 `model`、转发、流式收口 | 不翻译业务字段、不缓存响应 |
| 契约 | `internal/core` | `resolve.go`、`usage.go`、`cost.go`、`error.go` | Provider / APIShape 枚举、Usage / Cost(Yuan6) / ErrorCategory 类型 | 不含 I/O |
| 配置 | `internal/registry` | `registry.go` | 端点、embedding、callers、credential_rate_limits、virtual_keys 的加载与自检 | 不构造运行时组件 |
| 治理 | `internal/server` + `internal/policy` | `caller.go`、`tokenpool.go`、`breaker.go`、`limitGroup`、`policy/rate_limit.go`、`policy/budget.go`、`policy/guardrail.go` | 鉴权、scope、配额、并发、预算、护栏、熔断 | 不碰上游协议 |
| 安全 | `internal/security` | `egress.go`、`credential.go`、`redact.go` | 出网目标校验、凭据注入形态、脱敏 | 不做用户身份判定 |
| 计量 | `internal/usage` + `internal/cost` | `normalize.go`、`cost.go`、`rates.go`、`holiday.go` | 各家 usage 归一、费率查找、峰时 / 阶梯 / 长上下文计费 | 不写账本 |
| 错误 | `internal/errors` | `classify.go`、`errors.go` | 上游错误分类、传输错误归一 | 不直接写响应 |
| 观测 | `internal/telemetry` | `metrics.go`、`prom.go`、`batch.go`、`span.go` | 指标、Prometheus 输出、异步批量日志、span | 不采集 prompt / 响应全文 |
| 共享 | `internal/share` + `internal/introspect` | `redis.go`、`memory.go`、`cache.go` | 跨实例计数存储、虚拟 key 内省与缓存 | 不存业务数据 |
| 入口进程 | `cmd/gateway` | `main.go` | flag、装配、信号、热加载、两段式停机 | 不含业务逻辑 |

> 包边界的一条硬规则：**依赖方向单向** —— `server → policy / registry / usage / cost / errors / security / share / introspect / core`；`usage / cost / policy` 不反向依赖 `server`。`core` 为最底层契约，无内部依赖。

## 四、请求生命周期

以 Responses / Messages 为例（Gemini 只替换「路径解析」这一步，其余同构）：

```mermaid
flowchart TD
  S["请求到达"] --> OV{"max-in-flight<br/>已满?"}
  OV -- 是 --> R429["429 overloaded"]
  OV -- 否 --> RB["读取请求体<br/>上限 32 MB"]
  RB --> P["解析 model / stream"]
  P --> LK{"model 在注册表?"}
  LK -- 否 --> R404["404 model_not_found"]
  LK -- 是 --> PM{"端点 protocol<br/>与入口一致?"}
  PM -- 否 --> R400["400 ingress_protocol_mismatch"]
  PM -- 是 --> RW["只改写 model<br/>别名 → upstream_model"]
  RW --> CR{"client_request_id<br/>可登记?"}
  CR -- 在途 --> R409A["409 request_in_flight"]
  CR -- 已取消 --> R409B["409 request_cancelled"]
  CR -- 可登记 --> CX{"输入估算 + 输出上限<br/>≤ context_window?"}
  CX -- 否 --> R400C["400 context_exceeded"]
  CX -- 是 --> CC{"调用方并发位可用?"}
  CC -- 否 --> R429C["429 rate_limit / waiting_for_concurrency"]
  CC -- 是 --> SC{"scope 允许?"}
  SC -- 否 --> R403S["403 scope_exceeded"]
  SC -- 是 --> RL{"全局桶 / 调用方桶<br/>可支付?"}
  RL -- 否 --> R429R["429 rate_limit"]
  RL -- 是 --> BD{"预算可预占?"}
  BD -- 否 --> R429B["429 budget_exceeded"]
  BD -- 是 --> GD{"护栏命中?"}
  GD -- 是 --> R403G["403 content_policy"]
  GD -- 否 --> BR{"端点熔断允许?"}
  BR -- 否 --> R502["502 endpoint_cooling"]
  BR -- 是 --> LG{"端点配额 / 并发位<br/>可获取?"}
  LG -- 否 --> R429L["429 rate_limit / waiting_for_concurrency"]
  LG -- 是 --> EG{"出网目标允许?"}
  EG -- 否 --> R502E["502 egress_denied"]
  EG -- 是 --> TP{"令牌池有可用 key?"}
  TP -- 否 --> R429T["429 token_pool_exhausted"]
  TP -- 是 --> UP["上游调用<br/>timeout_s 预算"]
  UP --> N2{"上游 2xx?"}
  N2 -- 否 --> PASS["状态码 + 响应体逐字透传"]
  N2 -- 是 --> ST{"流式?"}
  ST -- 是 --> SSE["SSE 逐帧转发<br/>终态事件收口"]
  ST -- 否 --> BUF["整包读取 + 校验上限"]
  SSE --> ACC["usage 归一 + 计费<br/>metrics / 日志 / span"]
  BUF --> ACC
  ACC --> OUT["转发（注入 cost_yuan）"]
```

**八个阶段**：

1. **入口与过载** —— 数据面外层先记在途数（停机排空用）；模型调用入口再过 `max-in-flight` 闸。请求体上限 32 MB。
2. **协议解析与路由** —— 只取 `model` / `stream`（Gemini 取路径与 `generationConfig.maxOutputTokens`）；注册表 `Lookup` 返回端点副本（404 由它产生）；入口协议与端点 `protocol` 不一致即 400。
3. **改写与取消登记** —— 请求体只改 `model` 一处；`client_request_id` 进取消注册表（同 id 在途 409 / 已取消 409）。
4. **上下文与治理** —— 输入取保守上界（请求文本的字节数折半，不引 tokenizer；JSON 骨架与 inlineData 不计）；先占调用方在途并发位（满 ⇒ 429 `waiting_for_concurrency`），再判 scope 三轴、全局限流桶、调用方桶、预算、护栏。
5. **熔断与配额** —— 端点熔断器先判「是否放行」；共享组取 `rate_limit` 双维桶与并发位。
6. **出网与选 key** —— 出网目标校验；令牌池按 `credential_rate_limits` 选 key（每 key 并发、桶余量、429 冷却），全部受限时最多等 `max-token-wait`。
7. **上游调用与流式** —— 单次尝试受 `timeout_s` 约束；上游 429 且池里还有未冷却 key ⇒ 同端点换 key 重打（Responses / Messages 路径，上界 = 池大小）；响应逐字转发，终态事件到达即收口。
8. **计量与收口** —— usage 归一、费率计费、注入 `cost_yuan`、记 metrics / 计费日志 / span；取消与失败同样收口。

## 五、协议透传设计

### 5.1 三条入口的差异收敛在「协议描述」

透传引擎（`native_ingress.go`）只认识 `nativeFlavor` 接口；每条入口只提供协议差异：

| 维度 | Responses | Messages | Gemini |
| --- | --- | --- | --- |
| 入口 | `POST /v1/responses` | `POST /v1/messages` | `POST /v1beta/models/{model}:generateContent` |
| 注册表 `protocol` | `responses` | `messages` | `gemini` |
| 上游 URL | `{base_url}/responses` | `{base_url}/messages` | `{base_url}/models/{upstream}:{action}` |
| 上游鉴权头 | `Authorization: Bearer` | `X-Api-Key` + `anthropic-version: 2023-06-01` | `x-goog-api-key` |
| 流式开关 | 请求体 `stream: true` | 请求体 `stream: true` | 路径 `:streamGenerateContent?alt=sse` |
| usage 位置（非流） | 顶层 `usage` | 顶层 `usage` | 顶层 `usageMetadata` |
| usage 位置（流） | `response.completed` / `response.incomplete` → `response.usage` | `message_delta.usage`（终值） | 每个带 `usageMetadata` 的 SSE 块（累计） |
| 费用注入点 | 非流 `usage.cost_yuan`；流终态事件 | 非流 `usage.cost_yuan`；`message_delta.usage.cost_yuan` | `usageMetadata.cost_yuan`（逐帧，末帧即终值） |
| 错误形状 | OpenAI `{"error":{type,code,message}}` | Anthropic `{"type":"error","error":{type,message,code}}` | Google `{"error":{code,message,status}}` |

新增一条协议 = 新增一个 `nativeFlavor` + 一条路由，不改治理与计量主链路。

### 5.2 为什么只改 `model`

上游不认识网关别名（注册表是两层语义：`model` 给调用方看，`upstream_model` 给上游用）。若网关插手中途字段，就会重新变成「翻译 IR」：每加一条协议要再写一遍映射，且任何字段丢失都会伪装成上游行为。因此：

- 用 `map[string]json.RawMessage` 承载值，数值精度与嵌套结构原样保留；JSON 对象本身无序，键序可能变化，上游按名字读取；
- 只改 `model`，其余字段（工具、思考、缓存控制、多模态）由调用方按上游协议自行构造；
- Gemini 的模型在路径上，改的是 URL 的 `models/{upstream_model}`，请求体一个字节不动。

### 5.3 usage 归一与费用

usage 归一以**线上形状优先**（`responses` / `messages` / `gemini`），形状未知时按 `provider_name` 分派；解析失败不 panic，返回 `Estimated=true` 的保守结果并保留原文 `Raw`。归一字段：

- `InputTokens` = **总输入**（含缓存命中与写入）；`CacheReadTokens` / `CacheWriteTokens` 分列，不并入输入重复计；
- Anthropic 的 `input_tokens` 是**残值**，总输入 = 未缓存 + 缓存读 + 缓存写；
- `OutputTokens` 含 reasoning / thinking，`ReasoningTokens` 单列；
- `NormalizedTokens()` 用于预算与限流计数。

费用只从一个口算（`costOfUsage` → `cost.CalculateCost`）：响应头、响应体 `cost_yuan`、计费日志三处同源同值。金额用 `core.Yuan6`（1 单位 = 0.000001 元）做定点累加，对外固定 6 位小数字符串；费率支持峰时倍率（DeepSeek：北京时间工作日 09:00–12:00、14:00–18:00，周末与法定节假日全天谷时）、阶梯价与长上下文档。

### 5.4 流式收口

- 每读一帧就 flush，保证调用方实时拿到增量；
- 旁路解码 usage：Responses / Messages 在带 usage 的事件上合并累计量；Gemini 的 `usageMetadata` 是累计值，逐帧覆盖式合并；
- 协议终态事件（`response.completed` / `response.incomplete` / `response.failed` / `message_stop`）到达即返回，**不依赖上游关流** —— 「发完终态但保持连接」的上游不会让请求挂到超时；
- 流内失败事件（`response.failed` / `error`）归为上游失败，span 记 failed，不记成功；
- 客户端断开后写失败 ⇒ 触发取消；延迟取消窗口内继续解码与计费、但不转发。

### 5.5 透传边界

- **不解析业务字段**：工具定义、思考签名、缓存控制、多模态部件都不做语义校验；
- **不缓存响应**：没有响应缓存层，重复请求照常打上游；
- **不改写状态码**：上游非 2xx 原状态与响应体透传（只剥逐跳头与调用方凭据头）；
- **只做上限保护**：请求体 32 MB（工具代理 1 MB）、非流响应体 64 MB，超限显式报错。

### 5.6 工具代理（POST /v1/tools/search|fetch）

- 独立路由表 `tools[]`（仅 `search` / `fetch`）：固定转发到 `{base_url}/tools/{name}`（DeepSeek 原始 JSON API），注入 `credential_ref` 指向的 FG 已有 DeepSeek 凭据；不新增独立 key，不转发调用方 header。
- 只做转发与按次成本回报：成功 HTTP 200 由 `toolBillable` 按官方口径判定（search `results` 非空 / fetch `content` 非空），写 `X-Gateway-Cost-CNY` 与 `X-Gateway-Cost-Source: estimated`；200 但未命中计费条件记 0 成本；响应体不改写，不写账本，不落请求/响应全文。
- 权限与治理：`scope.tools` 白名单**默认拒绝**（空 = 无工具权限；虚拟 key 由 introspection 可选 `scope.tools` 下发）；按请求限流（rpm）与并发位由调用方登记 + 工具端点限流组 + 全局过载闸承担；不消耗模型 token 预算 / token 桶。
- 失败语义：上游非 2xx 原状态与响应体透传（429 透传 `Retry-After`）；超时 504 `upstream_timeout`；200 响应形状不符 502 `tool_invalid_response`；缺工具费率 500 `tool_rate_missing` 且在消耗任何 limiter 之前 fail-closed。
- 运行时：工具端点限流组在 `New` 启动期装配；工具增删与 `rate_limit` / `concurrency_limit` / `limits_group` 变更需重启，费率 `tools` 随 `LoadRates` 热换。

## 六、路由、熔断与资源治理

### 6.1 注册表与路由

注册表加载时做确定性排序：`priority` 升序、同值按 `name` 升序；`byModel` 按同序追加候选。`Lookup(model)`：

- `strategy=priority` ⇒ 取候选第一个（priority 最小）；
- `strategy=round_robin` ⇒ 原子计数器轮转（跨请求不可复现）。

**没有降级链**：选中端点失败就原样返回，网关不会在同一次请求里换端点或换模型。理由：模型选择是调用方的决策（成本、能力、上下文），网关偷偷换模型会让「返回 200 但答案来自另一个模型」成为不可审计的事实。

### 6.2 多 key 令牌池

`credential_ref` 指向的环境变量可含多把 key（逗号 / 换行分隔，去重保序）。令牌池按 `credential_rate_limits` 建：

- `per_key`：每 key 一份双维桶；
- `shared`：全池共享一份（org / 项目级配额）；
- `key_limits`：逐 key 覆盖；
- `concurrency_per_key`：每 key 在途上限。

选 key 是「先探后扣」：桶余量与并发位都够才选中；选中 key 的上游 429 只冷却该 key（`Retry-After` 缺失时用 `--rate-limit-cooldown`），下一次尝试换下一把（Responses / Messages 路径；Gemini 入口当前只选一次键）；全部受限时最多等 `--max-token-wait`，超限 429 `token_pool_exhausted`。轮换上界 = 池大小，不会无限重打。

### 6.3 熔断三态

```mermaid
stateDiagram-v2
  [*] --> closed
  closed --> open: 连续可归因失败 ≥ failure_threshold
  open --> half_open: 冷却期满
  half_open --> closed: 探测成功
  half_open --> open: 探测失败（冷却重新计时）
```

- **可归因失败**：传输错误、超时、上游 429 / 5xx；
- **中性结果**：4xx（请求问题）、scope / 预算 / 护栏拒绝、取消 —— 不记失败；
- **探测**：半开只放 `probe` 个（默认 1），其余继续快速失败；
- **触发即拒绝**：`Allow` 返回 false ⇒ 502 `endpoint_cooling`，不打网络；
- **状态边界**：只在进程内，不跨实例、不走 Redis；状态变化逐次落日志，并可从 `/admin/health` 与 `/metrics` 读。

⚠️ 熔断按「请求是否到达上游并回 2xx」计；流内失败事件（`response.failed`）不会回写熔断器 —— 它已计入 span / 指标，但不改变端点健康状态。这是当前实现的边界，不是「流内失败等于健康」的判断。

### 6.4 治理闸

| 闸 | 锚点 | 计数单位 | 超限 |
| --- | --- | --- | --- |
| 过载闸 `--max-in-flight` | 网关自身容量 | 在途模型调用 | 429 `overloaded` |
| 端点契约桶 `rate_limit` | 上游套餐 | 归一化 token / 请求 | 429 `rate_limit` + `wait` |
| 端点并发位 `concurrency_limit` | 上游套餐 | 在途上游尝试 | 429 `waiting_for_concurrency` |
| 调用方并发位 `callers[].concurrency_limit` | 调用方登记 | 在途模型调用 | 429 `rate_limit`（`waiting_for_concurrency`） |
| 令牌池 | 上游多 key 配额 | 每 key token / 请求 / 并发 | 429 `token_pool_exhausted` |
| 调用方桶 / 预算 | 调用方登记 | token / 请求 / 累计 token | 429 `rate_limit` / `budget_exceeded`；scope 预算触顶 403 |
| 工具治理（`/v1/tools/*`） | 调用方 / 工具端点登记 | 请求（rpm）+ 在途并发；⛔ 不消耗 token | 429 `rate_limit` / `overloaded`；`scope.tools` 未授权 403 |

**锚点分离**：限流只认套餐契约（未登记 ⇒ 不限流，⛔ 不造默认值），过载保护只认实测容量。两套数字混用会造出「谁也不知道从哪来的隐藏吞吐天花板」。

### 6.5 过载背压

不排队、不静默丢弃：限流 / 并发 / 过载闸满立刻 429 + `Retry-After` + `error.wait`（预算触顶只回 429，无 `wait` / `Retry-After`）（`phase` / `retry_after_s`），让调用方能区分「在等」与「真失败」。等 1 秒是提示，不是承诺 —— 调用方应自行退避。

## 七、取消、超时与停机

### 7.1 取消来源

| 来源 | 触发 | 原因标签 | 行为 |
| --- | --- | --- | --- |
| 客户端断连 | `r.Context().Done()` + 轮询兜底 | `client_disconnect` | 立即或延迟取消（看窗口） |
| 显式取消 | `POST /v1/cancel` | `client_disconnect` + `explicit` | 立即收口，不等窗口 |
| 上游失败 | 传输错误 / 5xx / 429 | `upstream_error` | 收口并记失败 |
| 超时 | `timeout_s` 到点 | `timeout` | 收口，对外 504 |
| 进程关闭 | SIGINT / SIGTERM | `shutdown` | 立即取消全部在途 |

执行上下文**不挂在请求上下文下**：它是 `context.Background()` 派生 —— 否则客户端一断连就会连带取消上游，延迟取消窗口根本不存在。

### 7.2 延迟取消窗口

`--cancel-grace` > 0 时，断连先进入 `cancel_pending`：上游保持打开、继续解码与计费、**不向客户端转发**，窗口到期才真正取消。代价是断连后仍可能产生上游费用；收益是不把「客户端网络抖动」变成「上游半截调用」。窗口内每一帧都计数，取消后转发计数必须为 0。

### 7.3 两段式停机

`SIGINT/SIGTERM` → `BeginDrain`（readiness 转 503，摘流量）→ 等在途请求自然收口（`--drain-grace`，≤0 按 10s）→ 超时仍有在途 ⇒ 强制取消（`shutdown`）→ 关闭监听。顺序不能反：先停监听会让在途请求直接断在半路。

## 八、配置一致性与多实例

### 8.1 单快照原子替换

注册表与费率表打包成 `gatewayCfg` 一次 `atomic` 发布；每个请求读同一份快照，⛔ 不会出现「新注册表 + 旧费率表」的混合态。热加载 = 重读 → 校验 → 比较需重启项 → 原子替换；任一步失败都保留旧表。

### 8.2 热加载两态

| 类别 | 内容 | 处理 |
| --- | --- | --- |
| 可热更 | 费率表全量；端点 `base_url` / `upstream_model` / `provider_name` / `protocol` / `timeout_s` / `priority` / `context_window` / `max_output_tokens` / `capabilities` | 原子替换，新请求立即生效 |
| 需重启 | 端点增删、`rate_limit` / `concurrency_limit` / `limits_group` / `breaker` / `credential_rate_limits` / `callers` | 拒绝并返回 `restart_required` 列表 |
| 启动期装配 | `virtual_keys`（内省客户端 + 缓存） | 改后须重启，热加载不重接 |

**为什么按这个切分**：需重启项在启动时构造了运行时组件（令牌池、配额组、熔断器、调用方桶），热换会把桶余额、429 冷却与熔断状态一并洗掉，或产生「一半新一半旧」的半应用态。宁可显式拒绝，也不静默半生效。

### 8.3 多实例共享边界

| 计数 | 单实例 | 接 Redis 后 |
| --- | --- | --- |
| 端点 / 共享组 `rate_limit` | 进程内 | 跨实例共享 |
| 调用方 `rate_limit` | 进程内 | 跨实例共享 |
| 令牌池 `per_key` / `shared` / `key_limits` | 进程内 | 跨实例共享 |
| 调用方预算 | 进程内 | 跨实例共享 |
| 上游 429 冷却 | 进程内 | 跨实例共享 |
| 并发位（端点 / 每 key / 调用方） | 进程内 | **仍各自一份** |
| 熔断三态 | 进程内 | **仍各自一份** |
| `-C/-R` 全局桶、`-i` 过载闸 | 进程内 | **仍各自一份** |

Redis 只外置**计数**：Lua 原子扣减、`TIME` 统一时钟；故障 fail-open 放行 + 告警，恢复自动回归。共享键形如 `fg:rl:group:*` / `fg:rl:caller:*` / `fg:rl:pool:*` / `fg:budget:caller:*` / `fg:cool:*`。

## 九、安全边界

### 9.1 凭据流向

```text
调用方 --Authorization: Bearer <caller key>--> 网关
                                           │
                                           ├─ 只做 key_hash 比对 / 虚拟 key 内省
                                           │  （调用方 key ⛔ 不出网）
                                           │
供应商 <--Authorization / X-Api-Key / x-goog-api-key-- 网关
          （来自环境变量，按端点 credential_ref 读取）
```

- 注册表只存 `credential_ref`（变量名）；出现 `sk-` 形态明文 ⇒ 启动报错；
- 调用方凭据头（`Authorization` / `x-api-key` / `api-key` / `x-goog-api-key`）在转发前统一剥离；供应商 key 由出站传输层按请求上下文注入；
- 凭据随请求上下文走，请求结束即释放，⛔ 不层层传参、⛔ 不进日志。

### 9.2 出网校验

默认拒绝内网 / 环回目标；本地 Ollama 等用 `--allow-loopback` 显式放行。校验在**每次上游请求前**做，不只在启动时做 —— DNS 解析漂移不能成为绕过手段。

### 9.3 脱敏

错误消息、上游响应片段、日志统一遮蔽为 `[REDACTED:<类型>]`；遮蔽只在出口层做一次，⛔ 各模块各写一套。日志字段只记形状、token、耗时、状态，⛔ 不记 prompt / 响应全文。

### 9.4 监听面

| 面 | 默认 | 约束 |
| --- | --- | --- |
| 数据面 | `:8080` | 非环回 / 全接口 / 主机名必须启用 TLS（最低 1.2）；`--tls-client-ca` 启用 mTLS |
| 管理面 | 关闭 | 必须环回 / 私网 IP 字面量；强制 `GATEWAY_ADMIN_TOKEN` |
| pprof | 关闭 | 只允许环回 IP 字面量（无鉴权） |

外部身份类 header 一律剥离，身份只认网关自设的鉴权结果 —— 否则伪造 `X-User-Id` 就能绕过下游授权。

## 十、可观测性

### 10.1 指标（`GET /metrics`，Prometheus 文本格式 0.0.4）

| 指标 | 类型 | 标签 / 含义 |
| --- | --- | --- |
| `gateway_requests_total` | counter | `provider` / `model` / `result`（ok / failed / cancelled） |
| `gateway_cancelled_total` | counter | `reason`（四类取消原因） |
| `gateway_tokens_total` | counter | `direction`（input / output） |
| `gateway_cache_tokens_total` | counter | `phase`（read / write） |
| `gateway_cancel_detected_latency_seconds` | histogram | 断连检测到收口的延迟 |
| `gateway_ttft_seconds` | histogram | 首帧转发耗时 TTFT：`provider` / `model`（与 `gateway_requests_total` 同维度）。起点=请求到达网关，终点=第一帧成功写出并 flush；**仅流式且首帧转发成功才计样本**（非流式、首帧前失败/取消 ⇒ 无样本）。毫秒入、秒出 |
| `gateway_nonstream_duration_seconds` | histogram | **非流式**响应的端到端耗时：`provider` / `model`。起点=请求到达网关，终点=完整响应写出；走流式转发路径、或未走到执行收口（入口即拒）的请求不计。与 TTFT 分开命名、不混算。毫秒入、秒出 |
| `gateway_usage_missing_rate` | gauge | usage 缺失 / 估算比例（0–1） |
| `gateway_endpoint_breaker_state` | gauge | 每端点：closed=0 / half_open=1 / open=2 |

### 10.2 日志与 span

- `caller_decision`：`caller` / `route` / `decision` / `reason` / `correlation_id`（⛔ 无 key 与哈希）；
- `upstream 执行计费`：`client_request_id` / `upstream_model` / `cost_yuan` / `cost_source` / `usage_estimated`；
- `upstream span`：一次上游执行一个 CLIENT span，记 provider / 模型 / 形状 / 状态 / token / 取消四件套；
- 日志经有界队列异步批量落盘，溢出显式计数丢弃，⛔ 不静默丢。

### 10.3 管理面视图

- `GET /admin/endpoints`：注册表全量（只含 `credential_ref`，可安全输出）；
- `GET /admin/health`：端点熔断状态、巡检结果、取消在途数、usage 缺失率；
- `GET /admin/credential-pools`：每池共享桶 / 每 key 桶余量、冷却状态、槽序（⛔ 无令牌明文）；
- `POST /admin/reload`：热加载结果（`ok` / `restart_required` / `error`）。

## 十一、失败语义

| 场景 | 对外 | 调用方应做什么 |
| --- | --- | --- |
| 请求不合法 / 协议错配 | 400 `invalid_request` / `ingress_protocol_mismatch` | 修请求，不重试 |
| 模型不在注册表 | 404 `model_not_found` | 查 `/v1/models` |
| 上下文越界 | 400 `context_exceeded` | 缩短输入 / 输出上限 |
| 鉴权失败 | 401 `unauthorized` | 换 key |
| scope 拒绝 | 403 `scope_exceeded` | 找管理员扩 scope |
| 护栏命中 | 403 `content_policy` | 改内容 |
| 限流 / 并发 / 过载 | 429 + `Retry-After` + `wait` | 按提示等待后重试 |
| 预算触顶 | 429 `budget_exceeded` | 充值或等预算窗口 |
| 熔断冷却 | 502 `endpoint_cooling` | 换模型 / 换端点（调用方决策） |
| 上游非 2xx | 上游原状态 + 原响应体 | 按上游语义处理 |
| 上游超时 | 504 `timeout` | 重试或缩短任务 |
| 取消 | 响应未提交时 `cancelled`；流已提交则断流 | 以自身取消意图为准 |

**统一原则**：网关不重试、不静默降级；每个拒绝都有稳定 code；限流 / 并发 / 过载 / 令牌池 429 带 `Retry-After`，预算 429 只回状态码与 code。

## 十二、扩展指南

### 12.1 新增模型 / 端点

1. 在 `endpoints[]` 加一条：`name` / `base_url` / `model`（对外别名）/ `upstream_model` / `provider_name` / `protocol` / `context_window` / `max_output_tokens` / `capabilities` / `credential_ref` / `timeout_s` / `priority`；
2. 需要限流 / 熔断就加 `rate_limit` / `concurrency_limit` / `breaker`（数值来自套餐契约，⛔ 不拍脑袋）；
3. 同步 `callers[].scope.models` / `scope.endpoints`，否则调用方会被 403；
4. 若使用多 key，加 `credential_rate_limits` 并在环境里用逗号分隔多把 key；
5. 重启（端点增删属需重启项）。

### 12.2 新增供应商

1. `internal/core/resolve.go` 的 `ParseProvider` / `String` 加枚举与名字；
2. `internal/usage/normalize.go` 若该家有独特 usage 字段，加解析器；否则按其线上形状（responses / messages / gemini）走通用解析；
3. 注册表 `provider_name` 填新值，`protocol` 选它实际支持的协议；
4. 鉴权头若不属于三种既有形态，在 `nativeAuthScheme` / `geminiAuthScheme` 补一档。

### 12.3 新增入口协议

1. 定义 `nativeFlavor`：`protocol` / `shape` / `label` / `parse` / `rewrite` / `maxOut` / `urlOf` / `usageOf` / `costPath` / `errOut`；
2. `server.go` 注册路由（走 `s.callers.wrap`）；
3. `usage.Normalize` 增加对应 `APIShape`（若 usage 口径新）；
4. 补协议契约测试：只改 `model`、流式终态收口、费用注入点、错误形状。

### 12.4 新增治理维度

优先做成「闸」而不是散在入口里的 if：入参是 `est`（预估归一化 token）与请求元数据，出参是 `(ok, retryAfter)`。这样三条入口共用一份实现，新增入口不会漏接。
