# FlyingGateway API

> 本文是接口使用说明：请求字段、响应形状、错误码与示例。
> 架构与机制见 [ARCHITECTURE.md](ARCHITECTURE.md)，能力清单与部署见 [README.md](README.md)。

## 一、通用约定

### 1.1 地址与鉴权

- 数据面默认 `http://127.0.0.1:8080`；管理面是**独立监听**（`--admin-listen`），默认关闭。
- 所有 `/v1/*` 与 `/v1beta/*` 入口**默认强制**：

```http
Authorization: Bearer <caller key>
```

  缺失 / 无效 / 过期统一 401 `unauthorized`（三态同形，防枚举）；`callers` 为空且未启用 `virtual_keys` 时，启动阶段就拒绝（`--allow-open` 才放开）。
- 网关的调用方鉴权**只读 `Authorization`**。SDK 默认使用 `x-api-key` / `x-goog-api-key` 的（Anthropic / Gemini），必须在 SDK 的默认头里补 `Authorization: Bearer <caller key>`；这些凭据头在转发前会被剥离，不会出网。
- `GET /health` 与 `GET /health/readiness` 不鉴权。

### 1.2 请求头

| 头 | 方向 | 说明 |
| --- | --- | --- |
| `Authorization: Bearer <key>` | 请求 | 调用方 key（必带） |
| `Content-Type: application/json` | 请求 | 请求体为 JSON |
| `X-Client-Request-Id` | 请求 | 可选。本轮唯一标识（不传则网关生成 `gw-…`）；用于 `/v1/cancel` 与冲突判定 |
| `X-Gateway-Endpoint` | 响应 | 实际命中的端点名（成功与上游错误响应） |
| `X-Gateway-Cost-CNY` | 响应 | **非流式对话与工具成功响应（HTTP 200）**：本次费用（元，6 位小数字符串） |
| `X-Gateway-Cost-Source` | 响应 | 同上：`estimated` / `provider_reported` / `unknown` |
| `Retry-After` | 响应 | 限流 / 过载 / 并发类 429 带（秒）；令牌池 429 通常带最短等待；预算 429 不带 |

### 1.3 请求体与响应体上限

- 入站请求体：对话 / embedding **32 MB**，工具代理 **1 MB**；超出 413 `request_too_large`；
- 非流式上游响应体：**64 MB**，超出 502 `upstream_response_too_large`（embedding / 工具同样 64 MB）；
- 流式不设总上限：边读边转。

### 1.4 模型标识

请求里的 `model` 是**注册表别名**（如 `DeepSeek/DeepSeek-V4.1-Flash`），不是上游真实模型名。别名 → `upstream_model` 的映射只在注册表；列表外模型 404 `model_not_found`。`GET /v1/models` 可查全部别名。

### 1.5 SSE 与流式

- 流式请求按上游协议声明：Responses / Messages 用请求体 `"stream": true`；Gemini 用路径 `:streamGenerateContent?alt=sse`；
- 网关逐行转发 SSE 帧（每帧 flush），⛔ 不额外造帧、不加 `[DONE]`；
- Responses / Messages 收到协议终态事件即收口（`response.completed` / `response.incomplete` / `response.failed` / `message_stop`）；Gemini 以流结束（EOF）为收口；
- 取消或断连后不再向客户端转发；延迟取消窗口内继续解码与计费。

### 1.6 错误对象

网关生成的错误是 JSON；三种入口的形状不同（见 10.3）。**429 是例外**：三条入口的限流 / 过载 / 令牌池拒绝统一返回 OpenAI 形（预算 429 除外：走入口协议形状，无 `wait` / `Retry-After`） `{"error":{...,"wait":{...}}}` + `Retry-After`，便于调用方用同一套逻辑解析背压。

## 二、端点一览

| 方法与路径 | 用途 | 鉴权 |
| --- | --- | --- |
| `POST /v1/responses` | OpenAI Responses 原生透传 | ✅ |
| `POST /v1/messages` | Anthropic Messages 原生透传 | ✅ |
| `POST /v1beta/models/{model}:generateContent` | Gemini 原生（非流式） | ✅ |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | Gemini 原生（流式） | ✅ |
| `POST /v1/embeddings` | OpenAI 兼容 embedding | ✅ |
| `POST /v1/tools/search` | DeepSeek Search 代理（独立 `tools[]` 路由表） | ✅ |
| `POST /v1/tools/fetch` | DeepSeek Fetch 代理（独立 `tools[]` 路由表） | ✅ |
| `GET /v1/models` | 模型别名与能力 | ✅ |
| `GET /v1/rates` | 费率快照 | ✅ |
| `GET /v1/limits` | 按模型的并发口径 | ✅ |
| `POST /v1/cancel` | 取消在途执行 | ✅ |
| `GET /health` | 存活探针 | 否 |
| `GET /health/readiness` | 就绪探针 | 否 |
| `GET /admin/endpoints` | 注册表视图 | 管理面 token |
| `GET /admin/health` | 熔断 / 巡检 / 取消视图 | 管理面 token |
| `GET /admin/credential-pools` | 令牌池桶状态 | 管理面 token |
| `GET /metrics` | Prometheus 指标 | 管理面 token |
| `POST /admin/reload` | 热加载 | 管理面 token |

## 三、POST /v1/responses

OpenAI Responses 原生透传。只接受注册表 `protocol: "responses"` 的端点。

### 3.1 请求

网关只读三个字段，其余**逐字转发**：

| 字段 | 类型 | 网关用途 |
| --- | --- | --- |
| `model` | string，必填非空 | 查注册表、改写为 `upstream_model` |
| `stream` | bool，可选 | 决定流式 / 非流式与费用注入点 |
| `max_output_tokens` | int，可选 | 参与上下文越界判定；缺省用端点 `max_output_tokens` |

请求体的其它字段（`input` / `instructions` / `tools` / `tool_choice` / `reasoning` / `previous_response_id` / `prompt_cache_key` 等）由调用方按上游协议构造，网关不校验、不改写。`model` 缺失或非字符串 ⇒ 400 `invalid_request`。

```bash
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "DeepSeek/DeepSeek-V4.1-Flash",
    "input": "用一句话解释令牌桶",
    "max_output_tokens": 256,
    "stream": false
  }'
```

### 3.2 非流式响应

上游响应体逐字返回，唯一注入是 `usage.cost_yuan`（费率表已加载且响应带 usage 时）：

```json
{
  "id": "resp_xxx",
  "object": "response",
  "status": "completed",
  "model": "DeepSeek-V4.1-Flash",
  "output": [{"type": "message", "role": "assistant",
              "content": [{"type": "output_text", "text": "令牌桶以固定速率补充令牌……"}]}],
  "usage": {
    "input_tokens": 18,
    "output_tokens": 64,
    "total_tokens": 82,
    "input_tokens_details": {"cached_tokens": 0},
    "output_tokens_details": {"reasoning_tokens": 0},
    "cost_yuan": "0.000412"
  }
}
```

- `usage.cost_yuan` 是**字符串**，单位元，固定 6 位小数；
- 同一值出现在 `X-Gateway-Cost-CNY` 响应头；
- 上游未返回 usage / 费率表未加载 ⇒ 不注入，也没有费用头；
- `Content-Length` 会按注入后的 body 重设。

### 3.3 流式响应

请求体 `"stream": true`。网关逐帧转发上游事件：

```text
event: response.created
data: {"type":"response.created","response":{...}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"令牌桶"}

...

event: response.completed
data: {"type":"response.completed","response":{"usage":{"input_tokens":18,"output_tokens":64,"total_tokens":82,"cost_yuan":"0.000412"}}}
```

- 费用只写在**最后一个携带 usage 的事件**（`response.completed` / `response.incomplete`）的 `response.usage.cost_yuan`；
- `response.failed` 是上游失败事件：原样转发，网关记 failed，不记成功；
- 收到终态事件即收口，不依赖上游关流。

### 3.4 错误

网关生成的错误是 OpenAI 形（见 10.3.1）；上游非 2xx 原状态码与响应体透传。429 见 10.4。

## 四、POST /v1/messages

Anthropic Messages 原生透传。只接受注册表 `protocol: "messages"` 的端点。

### 4.1 请求

| 字段 | 类型 | 网关用途 |
| --- | --- | --- |
| `model` | string，必填非空 | 查注册表、改写为 `upstream_model` |
| `stream` | bool，可选 | 决定流式 / 非流式与费用注入点 |
| `max_tokens` | int，可选 | 参与上下文越界判定；缺省用端点 `max_output_tokens`（上游通常要求该字段，网关不补默认值） |

`messages` / `system` / `tools` / `tool_choice` / `thinking` / `cache_control` 等全部按 Anthropic 协议原样转发；网关不校验、不改写。

```bash
curl http://127.0.0.1:8080/v1/messages \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "<注册表里 protocol=messages 的别名>",
    "max_tokens": 256,
    "messages": [{"role": "user", "content": "你好"}]
  }'
```

> 当前 `config/gateway.json` 共 17 个端点（responses 11 个、messages 3 个、gemini 3 个）；Messages / Gemini 入口分别使用已登记的 `protocol: "messages"` / `protocol: "gemini"` 端点。

### 4.2 非流式响应

Anthropic Messages 响应体逐字返回，费用注入顶层 `usage.cost_yuan`：

```json
{
  "id": "msg_xxx",
  "type": "message",
  "role": "assistant",
  "model": "claude-...",
  "content": [{"type": "text", "text": "你好"}],
  "stop_reason": "end_turn",
  "usage": {
    "input_tokens": 9,
    "output_tokens": 12,
    "cache_creation_input_tokens": 0,
    "cache_read_input_tokens": 0,
    "cost_yuan": "0.000230"
  }
}
```

### 4.3 流式响应

`"stream": true`。事件序列由上游决定（`message_start` → `content_block_*` → `message_delta` → `message_stop`），网关逐帧转发。费用写在 `message_delta` 的 `usage.cost_yuan`（该帧带输出侧终值）：

```text
event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12,"cost_yuan":"0.000230"}}
```

`message_start` 的 usage 只有输入侧，**不写费用**（避免先发 0 再改口）。

### 4.4 错误

网关生成的错误是 Anthropic 形（见 10.3.2）；上游非 2xx 原状态与响应体透传。⚠️ 429 例外：限流 / 过载 / 令牌池拒绝返回 OpenAI 形 + `wait`（见 10.4）。

## 五、Gemini 原生入口

```text
POST /v1beta/models/{model}:generateContent
POST /v1beta/models/{model}:streamGenerateContent?alt=sse
```

- `{model}` 是**注册表别名**（可带 `models/` 前缀，网关会剥掉）；动作只接受 `generateContent` / `streamGenerateContent`；
- `?alt=sse` 原样保留；`?key=` 被剥离（调用方凭据不随 URL 出网）；
- 请求体是 Gemini 原生体，**没有 `model` 字段**；网关改写上游 URL 的 `models/{upstream_model}`，body 一个字节不动；
- 只接受注册表 `protocol: "gemini"` 的端点；
- 鉴权同样是 `Authorization: Bearer`（⚠️ 不是 `x-goog-api-key`）。

### 5.1 请求

网关只读 `generationConfig.maxOutputTokens`（参与上下文判定），其余字段原样转发。

```bash
curl "http://127.0.0.1:8080/v1beta/models/<注册表里 protocol=gemini 的别名>:generateContent" \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [{"role": "user", "parts": [{"text": "你好"}]}],
    "generationConfig": {"maxOutputTokens": 256}
  }'
```

### 5.2 非流式响应

Gemini 原生响应逐字返回，费用注入 `usageMetadata.cost_yuan`：

```json
{
  "candidates": [{"content": {"role": "model", "parts": [{"text": "你好"}]}, "finishReason": "STOP"}],
  "usageMetadata": {
    "promptTokenCount": 5,
    "candidatesTokenCount": 2,
    "totalTokenCount": 7,
    "cost_yuan": "0.000081"
  }
}
```

### 5.3 流式响应

`:streamGenerateContent?alt=sse`。`usageMetadata` 是**累计值**：每个带它的 SSE 块都会写入「当前累计量算出的费用」，末帧即终值（与非流式同值）。流以 EOF 收口。

### 5.4 错误

网关侧拒绝用 Google 形（见 10.3.3）；上游非 2xx 原状态与响应体透传。⚠️ 429 例外同 10.4。

## 六、POST /v1/embeddings

OpenAI 兼容 embedding。使用**独立**的 `embeddings[]` 路由表，与对话端点互不影响。

### 6.1 请求

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `model` | string | ✅ | embedding 别名（`embeddings[].model`） |
| `input` | string 或 string[] | ✅ | 只接受字符串 / 字符串数组；token 数组（`[]int` / `[][]int`）显式 400 |
| `encoding_format` | string | — | 透传给上游；缺省网关补 `float` |
| `dimensions` | int | — | 透传给上游 |
| `user` | string | — | 透传给上游 |

⚠️ 请求体按**严格模式**解析：出现上述之外的字段 ⇒ 400 `invalid_request`。

```bash
curl http://127.0.0.1:8080/v1/embeddings \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "qwen3-embedding", "input": ["会话到期判断", "token 格式"]}'
```

### 6.2 响应

上游响应体逐字返回（OpenAI embedding 形）。网关只做三项校验：向量条数 = 输入条数、每条向量非空、同批维度一致；不解析向量语义、不缓存、⛔ 不注入费用字段。

### 6.3 错误

| HTTP | code | 场景 |
| --- | --- | --- |
| 400 | `invalid_request` | 请求体解析失败 / 未知字段 / `input` 为空或类型不支持 |
| 413 | `request_too_large` | 请求体超 32 MB |
| 404 | `model_not_found` | 别名不在 `embeddings[]` |
| 500 | `credential_missing` | `credential_ref` 环境变量为空 |
| 500 | `embedding_lookup_failed` / `embedding_encode_failed` / `embedding_request_failed` | 内部构造失败 |
| 502 | `embedding_invalid_response` | 上游 JSON 非法 / 条数不符 / 向量为空或维度不一致 |
| 上游原状态 | `embedding_upstream_error` | 上游非 2xx；保留 `Retry-After`，错误片段截断 512 字符并脱敏 |

### 6.4 与对话入口的差异

Embedding 走鉴权、路由、凭据注入与调用方 usage 记账，但**不经过**对话治理链（scope / 限流 / 预算 / 护栏）与费用注入；它没有 `cost_yuan`，也不在 `/v1/models` 里出现。

## 七、发现端点

### 7.1 GET /v1/models

返回注册表里的对话模型（⛔ 不含 embedding）：

```json
{
  "object": "list",
  "data": [
    {
      "id": "DeepSeek/DeepSeek-V4.1-Flash",
      "object": "model",
      "owned_by": "deepseek",
      "context_window": 1048576,
      "max_output_tokens": 393216,
      "capabilities": {"tools": true, "stream": true, "vision": true}
    }
  ]
}
```

⚠️ `capabilities` 的键是 `tools` / `stream` / `vision`（不是注册表里的 `supports_*`）；`id` 是对外别名，`upstream_model` 不出现在响应里。

### 7.2 GET /v1/rates

```json
{
  "object": "list",
  "snapshot_date": "2026-11-13",
  "models": [
    {
      "model": "deepseek-flash",
      "input_cny_per_mtok": 1.0,
      "output_cny_per_mtok": 4.0,
      "cache_read_cny_per_mtok": 0.02,
      "peak_multiplier": 2.0,
      "context_window": 1048576
    }
  ],
  "tools": [
    {
      "tool": "search",
      "provider": "deepseek",
      "unit": "per_1000_success_requests",
      "price_cny_per_1000": 5.0,
      "cost_cny_per_success": "0.005000",
      "currency": "CNY",
      "price_source": "OfficialCNY",
      "snapshot_date": "2026-12-27"
    }
  ]
}
```

- `models` 的单价单位：**元 / 1M tokens**；`cache_read_cny_per_mtok` 取显式 / 隐式两档中较高者（预扣要保守）；
- `model` 是费率表里的上游模型名；下游用它反查自己的别名时以 `/v1/models` + 注册表为准；
- 工具按次费率在 additive 的 `tools[]` 中：单位固定 `per_1000_success_requests`，`cost_cny_per_success` 为 6 位小数字符串（5 元/千次 ⇒ `0.005000`）；
- 费率表未装载 ⇒ 200 + 空 `models` / `tools`（不是 500）。

### 7.3 GET /v1/limits

按**模型**分组的并发口径，供下游定 worker 数：

```json
{
  "object": "list",
  "models": [
    {
      "model": "DeepSeek/DeepSeek-V4.1-Flash",
      "endpoint_concurrency_limit": 64,
      "key_concurrency_total": 16,
      "concurrency_limit": 16,
      "pools": [
        {
          "credential_ref": "DEEPSEEK_API_KEY",
          "key_concurrency_total": 16,
          "keys": [
            {"index": 0, "concurrency_limit": 8},
            {"index": 1, "concurrency_limit": 8}
          ]
        }
      ]
    }
  ]
}
```

- `concurrency_limit` = `min(endpoint_concurrency_limit, key_concurrency_total)`（某侧 0 表示该侧不限，取另一侧；两侧都 0 ⇒ 0 = 未知）；
- 同一模型下不同模型的 key 不能互相顶替，因此**不提供跨模型全局合计**；同一 `credential_ref` 只计一次；
- ⛔ 不含任何令牌片段，只有槽下标。

## 八、取消：POST /v1/cancel

```bash
curl http://127.0.0.1:8080/v1/cancel \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"client_request_id": "req-123"}'
```

响应：

```json
{"cancelled": true}
```

- 请求体必须是 `{"client_request_id":"..."}` 且非空，否则 400 `invalid_request`；
- fire-and-forget：查不到 / 已收口 ⇒ `{"cancelled": false}`，不报错；
- 显式取消立即收口（不等延迟取消窗口）；
- 同一个 `client_request_id`：在途再来 ⇒ 409 `request_in_flight`；已进取消终态（保留期内）⇒ 409 `request_cancelled`；
- 取消不触发重试或换端点。

## 九、健康检查

```bash
curl http://127.0.0.1:8080/health
# {"status":"ok"}
curl http://127.0.0.1:8080/health/readiness
# {"status":"ready"}；停机排空中为 503 {"status":"shutting_down"}
```

- `/health` 只证明进程活着；
- `/health/readiness` 只回答「能不能接流量」，不因上游不健康而 503（上游健康由熔断器逐端点管理）。

## 十、错误参考

### 10.1 分类（type）与状态码

| type | HTTP | 含义 | 可重试 |
| --- | --- | --- | --- |
| `invalid_request` | 400 | 请求不合法 / 字段缺失 / 协议错配 | 否 |
| `context_exceeded` | 400 | 估算输入 + 输出上限超出 `context_window` | 否 |
| `content_policy` | 403 | 护栏命中 | 否 |
| `auth` | 401 | 鉴权失败 | 否（换 key） |
| `scope_exceeded` | 403 | 超调用方 scope（模型 / 端点 / 预算） | 否（扩 scope） |
| `rate_limit` | 429 | 限流 / 并发 / 过载 / 令牌池受限 | 是（按 `Retry-After`） |
| `budget_exceeded` | 429 | 全局 token 预算触顶 | 是（充值 / 等窗口） |
| `timeout` | 504 | 单次上游调用超时 | 是 |
| `upstream_error` | 502 | 网关生成的上游失败（熔断 / 读失败 / 响应过大） | 视情况 |
| `cancelled` | 502 | 取消收口（响应未提交时） | 否 |

### 10.2 具体错误码

| HTTP | code | 触发 |
| --- | --- | --- |
| 400 | `invalid_request` | 请求体读取 / JSON 解析失败、`model` 缺失或非字符串、改写失败、embedding 字段非法 |
| 400 | `ingress_protocol_mismatch` | 入口协议与端点 `protocol` 不一致 |
| 400 | `context_exceeded` | 估算输入 + 输出上限 > `context_window` |
| 400 | `request_build_failed` | 构造上游请求失败（URL / 头 / body） |
| 401 | `unauthorized` | 调用方 key 缺失 / 无效 / 过期 / 虚拟 key 被拒 |
| 403 | `scope_exceeded` | 模型集 / 端点集 / 调用方预算超限 |
| 403 | `content_policy` | 护栏正则 / Webhook 命中 |
| 404 | `model_not_found` | 别名不在注册表（对话或 embedding） |
| 404 | `tool_not_found` | 工具不在注册表 `tools[]`（仅 `/v1/tools/*`） |
| 409 | `request_in_flight` | 同 `client_request_id` 已有执行在途 |
| 409 | `request_cancelled` | 同 id 已进取消终态（保留期内） |
| 413 | `request_too_large` | 请求体超过上限（对话 32 MB；工具 1 MB） |
| 429 | `overloaded` | `--max-in-flight` 满 |
| 429 | `rate_limit` | 全局桶 / 调用方桶 / 端点契约桶 / 端点或调用方并发位 |
| 429 | `token_pool_exhausted` | 全部自有令牌受限，最短等待 > `--max-token-wait` |
| 429 | `budget_exceeded` | 全局 `--budget-tokens` 触顶 |
| 500 | `credential_unresolved` | `credential_ref` 解析失败 |
| 500 | `auth_scheme_missing` | 适配器未声明鉴权头（配置错误） |
| 500 | `internal` | 网关内部错误 |
| 500 | `tool_rate_missing` | 工具费率未配置（`/v1/tools/*` fail-closed） |
| 500 | `credential_missing` | 工具 / embedding 的 `credential_ref` 环境变量为空 |
| 502 | `endpoint_cooling` | 端点熔断冷却中 |
| 502 | `egress_denied` | 出网目标被拒（内网 / 环回未放行） |
| 502 | `upstream_read_failed` / `upstream_response_too_large` / `upstream_stream_failed` | 读上游失败 / 超限 / 流内失败事件 |
| 502 | `tool_invalid_response` / `tool_upstream_error` | 工具上游 200 响应形状不符 / 工具上游调用失败 |
| 504 | `timeout` | `timeout_s` 到点 |
| 504 | `upstream_timeout` | 工具上游调用超时（`/v1/tools/*`） |

### 10.3 三种 error 形状

**10.3.1 OpenAI 形（Responses、限流 / 过载 / 令牌池 429、取消端点、健康检查以外的通用错误）**

```json
{
  "error": {
    "message": "模型 "x" 不在注册表（⛔ 不透传任意模型名）",
    "type": "invalid_request",
    "code": "model_not_found"
  }
}
```

429 额外带 `wait`：

```json
{
  "error": {
    "message": "端点 "primary" 的契约配额超限……",
    "type": "rate_limit",
    "code": "rate_limit",
    "wait": {"phase": "rate_limited", "retry_after_s": 2}
  }
}
```

**10.3.2 Anthropic 形（Messages 入口的网关侧拒绝）**

```json
{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "message": "……",
    "code": "ingress_protocol_mismatch"
  }
}
```

状态码 → `error.type`：401 `authentication_error`、403 `permission_error`、404 `not_found_error`、413 `request_too_large`、429 `rate_limit_error`、5xx `api_error`，其余 `invalid_request_error`。

**10.3.3 Google 形（Gemini 入口的网关侧拒绝）**

```json
{
  "error": {
    "code": 404,
    "message": "……",
    "status": "NOT_FOUND"
  }
}
```

常见 `status`：`INVALID_ARGUMENT`（400）、`OUT_OF_RANGE`（413 / 上下文越界）、`NOT_FOUND`（404）、`ABORTED` / `CANCELLED`（409）。scope / 预算 / 护栏拒绝时 `status` 承载网关 code（`scope_exceeded` / `budget_exceeded` / `content_policy`）。

### 10.4 429 与 `wait`

三条入口的**限流 / 过载 / 并发 / 令牌池** 429 统一为 OpenAI 形（这是跨协议唯一的例外）；**预算 429 例外**：走入口协议形状，无 `wait`、无 `Retry-After`。

| 场景 | code | `wait.phase` | `Retry-After` |
| --- | --- | --- | --- |
| 过载闸满 | `overloaded` | `overloaded` | 1s |
| 全局限流桶 / 调用方桶 | `rate_limit` | `rate_limited` | 桶给出的等待 |
| 端点契约桶 | `rate_limit` | `rate_limited` | 桶给出的等待 |
| 端点并发位满 | `rate_limit` | `waiting_for_concurrency` | 估计等待 |
| 调用方并发位满 | `rate_limit` | `waiting_for_concurrency` | 1s |
| 令牌池全部受限 | `token_pool_exhausted` | `rate_limited` | 最短等待 |
| 全局预算触顶 | `budget_exceeded` | 无 `wait`（走入口协议形状） | 无 |

调用方并发位只覆盖 Responses / Messages / Gemini 三个模型调用入口；Embeddings 与只读端点不占位。

`retry_after_s` 与 `Retry-After` 同值（向上取整，最小 1 秒）。

### 10.5 上游非 2xx 与重试

- 原生入口把上游状态码与响应体**逐字透传**（只剥离逐跳头与调用方凭据头，`Retry-After` 保留）；网关不把上游 4xx/5xx 改写成自己的错误形状；
- 网关**不做模型调用重试**：失败原样返回；429 / 502 / 504 可重试，其余 4xx 不建议重试；
- 端点熔断期间直接 502 `endpoint_cooling`，⛔ 不偷偷换端点 / 模型。

## 十一、管理面 API

管理面是**独立监听**（`--admin-listen` + `GATEWAY_ADMIN_TOKEN`），默认关闭，只允许环回 / 私网 IP 字面量。所有请求带：

```http
Authorization: Bearer <GATEWAY_ADMIN_TOKEN>
```

缺失 / 不匹配 ⇒ 401 `{"error":{"message":"管理面需要有效 Bearer token","type":"auth","code":"unauthorized"}}`。

### 11.1 GET /admin/endpoints

注册表全量视图（只含凭据来源引用，可安全输出）：

```json
{
  "endpoints": [
    {
      "name": "primary",
      "base_url": "https://api.deepseek.com/v1",
      "model": "DeepSeek/DeepSeek-V4.1-Flash",
      "upstream_model": "deepseek-flash",
      "provider_name": "deepseek",
      "context_window": 1048576,
      "max_output_tokens": 393216,
      "capabilities": {"supports_tools": true, "supports_stream": true, "supports_vision": true},
      "credential_ref": "DEEPSEEK_API_KEY",
      "timeout_s": 600,
      "priority": 0
    }
  ]
}
```

⚠️ 该视图**不含** `protocol` / `rate_limit` / `concurrency_limit` / `limits_group` / `breaker`；这些以注册表文件为准。

### 11.2 GET /admin/health

```json
{
  "status": "ok",
  "endpoints": 10,
  "strategy": "priority",
  "cancel_pending": 0,
  "usage_missing_rate": 0,
  "breakers": {"primary": "closed", "backup": "half_open"},
  "probes": "disabled"
}
```

- `breakers`：`closed` / `half_open` / `open`；
- `probes`：未启用巡检时为 `"disabled"`，启用后为各端点探测结果；
- `usage_missing_rate`：usage 缺失 / 估算比例（0–1）。

### 11.3 GET /admin/credential-pools

```json
{
  "pools": [
    {
      "credential_ref": "DEEPSEEK_API_KEY",
      "key_count": 2,
      "shared_tokens": {"remaining": 1000000, "capacity": 2000000, "refill_per_sec": 16666.67},
      "keys": [
        {"slot": 0, "cooling": false,
         "contract_tokens": {"remaining": 500000, "capacity": 1000000, "refill_per_sec": 8333.33}},
        {"slot": 1, "cooling": true, "cooling_remaining_ms": 12000}
      ]
    }
  ]
}
```

- 只含桶状态、冷却与槽序，⛔ 无任何令牌明文；
- 池是**惰性构建**的：尚未用过的凭据池不在视图里。

### 11.4 GET /metrics

Prometheus 文本暴露格式 0.0.4：

```text
Content-Type: text/plain; version=0.0.4; charset=utf-8
```

指标：`gateway_requests_total`、`gateway_cancelled_total`、`gateway_tokens_total`、`gateway_cache_tokens_total`、`gateway_cancel_detected_latency_seconds`、`gateway_ttft_seconds`、`gateway_nonstream_duration_seconds`、`gateway_usage_missing_rate`、`gateway_endpoint_breaker_state`。标签与含义见 [ARCHITECTURE.md](ARCHITECTURE.md) 10.1。

两条延迟直方图都以 `provider` / `model` 为标签，**分开命名、不混算**：

- `gateway_ttft_seconds`：首帧转发耗时（TTFT）。起点为请求到达网关、终点为第一帧成功
  写出并 flush，**只有流式且首帧确实转发成功的请求**才产生样本（非流式与首帧前失败 /
  取消的请求不计入）。对应 span 属性 `gateway.ttft_ms`（毫秒）。
- `gateway_nonstream_duration_seconds`：**非流式**响应的端到端耗时。起点为请求到达网关、
  终点为完整响应写出；走流式转发路径的请求、以及未走到执行收口的请求（如入口即拒的 404）
  不产生样本。

口径与业界对照见 `docs/20261214-TTFT观测-调研-业界记录口径.md`。

### 11.5 POST /admin/reload

空请求体。三种结果：

| HTTP | 响应 | 含义 |
| --- | --- | --- |
| 200 | `{"ok":true}` | 已原子替换 |
| 400 | `{"ok":false,"error":"…"}` | 校验 / 读取失败，旧表继续生效 |
| 409 | `{"ok":false,"restart_required":["端点 x 的 rate_limit", …]}` | 变更项需重启，旧表继续生效 |

非 POST ⇒ 405 `method_not_allowed`。

## 十二、调用示例

### 12.1 OpenAI Python SDK（Responses）

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="<caller key>")

resp = client.responses.create(
    model="DeepSeek/DeepSeek-V4.1-Flash",
    input="用一句话解释令牌桶",
)
print(resp.output_text)
print(resp.model_dump()["usage"]["cost_yuan"])  # 元，6 位小数字符串
```

### 12.2 Anthropic Python SDK（Messages）

Anthropic SDK 默认用 `x-api-key`，网关只认 `Authorization` ⇒ 必须补默认头：

```python
from anthropic import Anthropic

client = Anthropic(
    base_url="http://127.0.0.1:8080",
    api_key="<caller key>",
    default_headers={"Authorization": "Bearer <caller key>"},
)

msg = client.messages.create(
    model="<注册表里 protocol=messages 的别名>",
    max_tokens=256,
    messages=[{"role": "user", "content": "你好"}],
)
print(msg.content[0].text)
```

### 12.3 Gemini（curl）

```bash
curl "http://127.0.0.1:8080/v1beta/models/<protocol=gemini 的别名>:streamGenerateContent?alt=sse" \
  -H "Authorization: Bearer $FG_CALLER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"contents":[{"role":"user","parts":[{"text":"你好"}]}]}'
```

google-genai 一类 SDK 需要把 `Authorization: Bearer <caller key>` 放进 HTTP 选项的自定义头（字段名随语言 / 版本不同），否则默认的 `x-goog-api-key` 会被网关剥离并返回 401。

### 12.4 流式（OpenAI Python SDK）

```python
with client.responses.stream(
    model="DeepSeek/DeepSeek-V4.1-Flash",
    input="写一段 200 字的说明",
) as stream:
    for event in stream:
        if event.type == "response.output_text.delta":
            print(event.delta, end="", flush=True)
```

### 12.5 取消

```python
import httpx

httpx.post(
    "http://127.0.0.1:8080/v1/cancel",
    headers={"Authorization": "Bearer <caller key>"},
    json={"client_request_id": "req-123"},
)
```

## 十三、兼容性说明

- 响应字段以上游协议为准；网关不承诺「跨协议字段对齐」（例如不把 Responses 的 `status` 翻译成 Messages 的 `stop_reason`）；
- 唯一新增字段是 `cost_yuan`（非流式在 `usage` / `usageMetadata`，流式在对应 usage 事件里）；老客户端忽略未知字段即可；
- 未知请求字段的处理：对话入口透传（由上游决定是否接受）；embedding 入口**严格拒绝**（400）。

## 十四、工具代理（POST /v1/tools/search、POST /v1/tools/fetch）

DeepSeek Search / Fetch 原始 JSON API 的薄代理（SDD 003）：网关转发请求并注入 FG 已有 DeepSeek 凭据（注册表 `tools[].credential_ref`），按 FG 费率表工具单价回报成本；不写账本、不缓存、不改写成功响应体。

### 14.1 配置与权限

注册表顶层 `tools[]`（独立路由表）：

```json
{
  "tools": [
    {"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30},
    {"name":"fetch","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":60}
  ]
}
```

- `name` 只允许 `search` / `fetch`；上游地址固定为 `{base_url}/tools/{name}`；`rate_limit`（必须登记 `rpm`）/ `concurrency_limit` / `limits_group` 可选；
- 调用方需在 `scope.tools` 白名单显式授权：`"tools": ["search","fetch"]`。**空 / 缺省 = 默认拒绝**（403 `scope_exceeded`），与 `models` / `endpoints` 的「按轴判空 = 不限制」不同；虚拟 key 通过 introspection 响应中的可选 `scope.tools` 获得工具权限（未返回 ⇒ 拒绝）；
- 工具按请求治理：调用方并发位、调用方 `rate_limit` 的 rpm 维、工具端点限流组、全局 `max-in-flight`、护栏检查；**不消耗模型 token 预算与 token 桶**。

### 14.2 请求与响应

- 请求体必须是 JSON 对象，上限 **1 MB**（超出 413 `request_too_large`）；原样转发，不解析/改写字段；
- 超时由注册表 `tools[].timeout_s` 决定（上线配置 Search 30s / Fetch 60s）；
- 网关不转发调用方任何请求头（尤其 `Authorization`、`Accept-Encoding`）；上游请求只带 `Content-Type: application/json`、`Accept: application/json` 与 `Authorization: Bearer <DEEPSEEK_API_KEY>`；
- 上游非 2xx：原状态码与响应体透传；429 透传 `Retry-After`；不写成本头；
- HTTP 200：成功判定与 DeepSeek 官方计费口径一致：
  - `search`：响应 JSON 的 `results` 为数组且非空 ⇒ 计费；`results: []` ⇒ 成功但成本 0；
  - `fetch`：响应 JSON 的 `content` 为字符串且去空白后非空 ⇒ 计费；空 / 纯空白 ⇒ 成功但成本 0；
  - `results` / `content` 缺失、null、类型不符或响应非 JSON ⇒ 502 `tool_invalid_response`，不写成本头；
- 成功 200 响应头：`X-Gateway-Cost-CNY`（元，6 位小数字符串；5 元/千次 ⇒ `0.005000`；成功但不计费 ⇒ `0.000000`）、`X-Gateway-Cost-Source: estimated`、`X-Gateway-Endpoint: search|fetch`。响应体不改写；
- 缺工具费率（`GET /v1/rates` 的 `tools` 或 `config/rates.json` 中无对应 `provider/tool`）⇒ 500 `tool_rate_missing`，不调用上游、不消耗任何限流桶 / 并发位。

```bash
curl -i http://127.0.0.1:8080/v1/tools/search \
  -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" \
  -d '{"query":"DeepSeek","count":3}'

curl -i http://127.0.0.1:8080/v1/tools/fetch \
  -H "Authorization: Bearer $FG_CALLER_KEY" -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/"}'
```

### 14.3 错误码

| HTTP | code | 场景 |
| --- | --- | --- |
| 400 | `invalid_request` | 请求体非 JSON 对象 / 读取失败 |
| 401 | `unauthorized` | 调用方 key 缺失 / 无效 / 过期 |
| 403 | `scope_exceeded` | `scope.tools` 未授权该工具 |
| 403 | `content_policy` | 护栏命中 |
| 403 | `egress_denied` | 上游目标被出网校验拒绝 |
| 404 | `tool_not_found` | 工具未在注册表 `tools[]` 登记 |
| 413 | `request_too_large` | 请求体超过 1 MB |
| 429 | `rate_limit` / `overloaded` | 调用方 / 工具端点限流并发 / 全局过载（带 `Retry-After` 与 `wait`） |
| 500 | `tool_rate_missing` / `credential_missing` | 工具费率未配置 / `credential_ref` 环境变量为空 |
| 502 | `tool_invalid_response` | 上游 200 响应 JSON 形状不符合约定 |
| 502 | `tool_upstream_error` / `egress_dns_failed` / `upstream_response_too_large` | 上游网络失败 / DNS 解析失败 / 响应超 64 MB |
| 504 | `upstream_timeout` | 工具上游调用超时 |

### 14.4 费率与热加载

`config/rates.json` 顶层 `tools[]` 行：`{tool, provider, unit:"per_1000_success_requests", price_cny_per_1000, currency, price_source, snapshot_date}`；`GET /v1/rates` 额外返回 `tools[]`（含 `cost_cny_per_success` 字符串），供下游按次预扣 / 对账。

热加载：费率 `tools` 与模型费率一起热换；`tools` 的 `base_url` / `provider_name` / `credential_ref` / `timeout_s` 可热更；新增 / 删除工具、变更 `rate_limit` / `concurrency_limit` / `limits_group` 需重启（`POST /admin/reload` 返回 409 + `restart_required`）。
