// 日期: 2026-11-14 14:13:45.765
// 作者: Zhai Wenjia

// Package registry 实现端点注册表（统一 SDD 9.1 / 9.2）：注册表是路由的唯一真源 ——
// 列表名 model（客户端别名）映射到 upstream_model + 端点；GET /v1/models 由注册表生成；
// 请求的 model 必须是列表内名称，列表外 ⇒ 显式报错 404 model_not_found，⛔ 不透传任意模型名。
//
// 加载口径（统一 SDD 9.2）：未知字段拒绝（DisallowUnknownFields）；upstream_model /
// capabilities / credential_ref 缺失 ⇒ 启动报错，⛔ 不用默认值静默补齐；凭据只存来源
// 引用（环境变量名 / 密钥别名），⛔ 不存明文。
package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// 路由策略取值（统一 SDD 9.2：strategy ∈ {priority, round_robin}）。
const (
	StrategyPriority   = "priority"
	StrategyRoundRobin = "round_robin"
)

// 上游协议取值（注册表直接声明，Lookup 一次给出，⛔ 不从 base_url 推断）。
const (
	ProtocolResponses = "responses"
	ProtocolMessages  = "messages"
	ProtocolGemini    = "gemini"
)

// 工具端点名（仅这两个；/v1/tools/{name} 入口与上游 path 固定对应）。
const (
	ToolSearch = "search"
	ToolFetch  = "fetch"
)

// Capabilities 是端点能力标记（统一 SDD 9.1：tools / stream / vision 三项）。
type Capabilities struct {
	SupportsTools  bool `json:"supports_tools"`
	SupportsStream bool `json:"supports_stream"`
	SupportsVision bool `json:"supports_vision"`
}

// Endpoint 是端点注册表的一行（统一 SDD 9.1 Endpoint schema，字段语义逐条见该节）。
type Endpoint struct {
	// Name 是端点名称，全局唯一。
	Name string `json:"name"`
	// BaseURL 是上游 base URL（识别层按 host 规则表判定供应商）。
	BaseURL string `json:"base_url"`
	// Model 是客户端请求的模型名（别名）——调用方看到的模型标识。
	Model string `json:"model"`
	// UpstreamModel 是实际上游模型标识（别名与真实上游模型分离，统一 SDD 9.1 两层语义）。
	UpstreamModel string `json:"upstream_model"`
	// ProviderName 是 OTel gen_ai.provider.name 取值（可观测字段与实际配置逐字一致）。
	ProviderName string `json:"provider_name"`
	// Protocol 是上游 API 协议（responses / messages / gemini）。
	// 由注册表直接声明；Lookup(model) 一次给出 (provider, protocol)，
	// ⛔ 不再从 base_url 的 host/path 推断（模型在请求发出时已确定）。
	Protocol string `json:"protocol"`
	// ContextWindow 是上下文长度上限（token）；越界判定与 /v1/models 输出都用它。
	ContextWindow int `json:"context_window"`
	// MaxOutputTokens 是输出上限（token）；越界判定用「估算输入 + max_output_tokens > context_window」。
	MaxOutputTokens int `json:"max_output_tokens"`
	// Capabilities 是能力标记（tools / stream / vision 三项）。
	// 指针承载「capabilities 键是否出现」的判定（统一 SDD 9.2：缺失 ⇒ 启动报错，
	// ⛔ 不用默认值静默补齐；显式全 false 是合法的「无能力」声明）；Load 校验后恒非空。
	Capabilities *Capabilities `json:"capabilities"`
	// CredentialRef 是凭据来源引用（环境变量名 / 密钥别名），⛔ 不存明文。
	CredentialRef string `json:"credential_ref"`
	// TimeoutS 是单次上游尝试的墙钟超时（秒）——从 StreamStart 到帧循环收口，
	// **含流式输出全程**（不只是连接建立），到点取消 attemptCtx（execute.go）。
	//
	// ⭐ 2026-11-25 实测教训（铁律 3，配600 的依据）：
	// 【现象】此前活配置两 endpoint 均为 60 —— NGAS 侧 model_calls 实测
	//   3819 次调用里 306 次（8.0%）落在 59-62s，且 **306 次全部**
	//   `response.choices[0].message.content` 为空（100% 残缺）；对应 agent
	//   轨迹表现为「连续多轮只有 reasoning、无正文」⇒ 空轮循环 ⇒ 收尾兜底
	//   把工具摘录当答案交出（GAIA 全量第一轮 3 题实测）。
	// 【根因】推理型模型（mimo/glm/deepseek 等）对难题的思考时长可超 60s；
	//   60s 到点掐断上游流后，chat 形状按 codec 契约**静默终止流、不发错误帧**
	//   （execute.go 收口分支）⇒ 客户端收到 HTTP 200 + 空 content，无从区分
	//   「模型没说话」与「流被掐」⇒ 不重试、原样喂回 ⇒ 反复被掐。
	// 【为什么改配置而不是只改客户端】客户端永远无法可靠识别静默断流
	//   （200 + 空 body 与合法空响应不可分）；把超时提到覆盖长推理的量级
	//   才是从源头消除。600 有本仓实测依据：next_gen_agent_system 仓
	//   src/llm/client.py 注释记录「timeout 提到 600 后同一份输入一次就成功」。
	//   故障上游仍由 probe 探针（3s）与 breaker（failure_threshold/cooldown）
	//   负责剔除，attempt 超时不是唯一防线 ⇒ 拉长到 600 不拖累故障转移。
	// 【不修会怎样】任何需要 >60s 的任务（长推理、长输出、大上下文）被系统性
	//   掐断，8% 调用空返回且**症状与「模型偷懒」完全一样**，极难归因。
	TimeoutS float64 `json:"timeout_s"`
	// Priority 是优先级，数值越小越优先。
	Priority int `json:"priority"`
	// RateLimit 是该端点的上游套餐配额（限流锚点，统一 SDD 7.2 锚点分离）。
	// 未配置（缺键）⇒ 该端点不限流 —— 配额数字只来自套餐契约，⛔ 不造默认值
	//（无锚点的全局默认桶实测会造出隐藏吞吐天花板，见 policy.RateLimitBuckets 注释）。
	RateLimit *RateLimit `json:"rate_limit,omitempty"`
	// ConcurrencyLimit 是该端点（或其共享组）的在途上游请求数上限（0 = 不限）。
	// 并发是一等限流维（DeepSeek 类供应商只限并发；流式长调用占位到流收口），
	// 计量单位 = 在途上游尝试（发起 +1 / 收口 −1），⛔ 不按 TCP 连接数计
	//（HTTP/2 多路复用下连接数不约束并发，调研见 docs/20261114-多供应商并发-调研-*.md）。
	ConcurrencyLimit int64 `json:"concurrency_limit,omitempty"`
	// LimitsGroup 是配额共享组名（可选）：同组端点共享同一份 rate_limit / concurrency_limit
	// 计数（同供应商多模型 / 多 key / 多部署共享一个配额池的情形，如项目级配额）。
	// 缺省（空）⇒ 该端点自成一组。同组各端点的配额声明必须逐字一致，否则启动报错。
	LimitsGroup string `json:"limits_group,omitempty"`
	// Breaker 是端点熔断配置（统一 SDD 7.3；缺键 ⇒ 默认 5 / 30s / 1）。
	Breaker *BreakerConfig `json:"breaker,omitempty"`
}

// BreakerConfig 是端点熔断三态配置（统一 SDD 7.3）：连续可归因失败达阈值 ⇒ 熔断打开、
// 冷却期满转半开放行探测、探测成功闭合 / 失败重新计冷却。零值字段取默认
// （FailureThreshold=5、CooldownS=30、Probe=1）；负数 ⇒ 加载报错（⛔ 不静默按默认处理）。
type BreakerConfig struct {
	FailureThreshold int     `json:"failure_threshold"` // 连续可归因失败阈值（默认 5）
	CooldownS        float64 `json:"cooldown_s"`        // 熔断打开时长秒（默认 30）
	Probe            int     `json:"probe"`             // 半开同时放行的探测请求数（默认 1）
}

// RateLimit 是端点的上游套餐配额（tokens/min、requests/min 与突发桶深）。
type RateLimit struct {
	// TPM 是每分钟归一化 token 配额（<= 0 ⇒ token 维不限）。
	TPM float64 `json:"tpm"`
	// RPM 是每分钟请求数配额（<= 0 ⇒ 请求维不限）。
	RPM float64 `json:"rpm"`
	// BurstS 是桶深折算秒数（桶深 = 速率/60 × burst_s；突发上限来自真实客户端扇出形态，⛔ 不猜）。
	BurstS float64 `json:"burst_s"`
}

// VirtualKeys 是「用户专属虚拟 key」的 introspection 配置（REQ-20261205-008）。
//
// ⚠️ 两家独立：FG 只经 HTTP 问 NGAS，⛔ 不访问它的数据库（老宅 2026-12-05）。
// Enabled=false（默认）⇒ 行为与改造前逐位一致（只走静态 callers）。
type VirtualKeys struct {
	Enabled       bool   `json:"enabled"`
	IntrospectURL string `json:"introspect_url"`
	TokenEnv      string `json:"token_env"`
	CacheTTL      string `json:"cache_ttl"`
	NegCacheTTL   string `json:"neg_cache_ttl"`
	Timeout       string `json:"timeout"`
	FailMode      string `json:"fail_mode"`
}

// CallerKey 是调用方 key 的登记：SHA-256 哈希 + 过期时刻（R-43 / F-36：哈希存储、
// 可轮换、有过期；⛔ 明文不入配置 —— key_hash 只收 64 位小写 hex，非此形状 = 明文
// 混入，启动报错）。ExpiresAt 必填且必须是未来时刻（⛔ 永不过期；过期登记 = 配置
// 错误，轮换后请同步清理）。
type CallerKey struct {
	KeyHash   string    `json:"key_hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

// CallerScope 是 per-caller scope（R-43：允许的模型集 / 端点集 / 工具集 / token 预算）。
// 模型集与端点集显式非空且引用已登记对象（⛔ 不设默认全集）；TokenBudget ≥ 0
// （0 = 不限，超预算按 AC-36 归「超 scope」⇒ 403）。
// ⚠️ Tools 轴刻意与 Models/Endpoints 的「按轴判空 = 不限制」不同：工具是新增、
// 按次产生上游费用的能力，空/缺省 = 默认拒绝（fail-closed），非空才按白名单放行。
type CallerScope struct {
	Models      []string `json:"models"`
	Endpoints   []string `json:"endpoints"`
	Tools       []string `json:"tools,omitempty"`
	TokenBudget int64    `json:"token_budget,omitempty"`
}

// Caller 是调用方登记（registry callers 单源）：身份 + 密钥（哈希 + 过期）+ scope +
// 配额合一登记 —— 替代明文 GATEWAY_CALLER_KEYS 白名单 + caller_rate_limits 双机制。
// 调用方 key 只做调用方鉴权与限流 / 计费口径，⛔ 永不发给上游。Keys 1–2 把
// （双 key 平滑轮换窗口，新旧并存、⛔ 堆历史 key）；RateLimit 省略 ⇒ 不限流
// （⛔ 不套默认值，统一 SDD 7.2 锚点分离）。
type Caller struct {
	Name      string      `json:"name"`
	Keys      []CallerKey `json:"keys"`
	Scope     CallerScope `json:"scope"`
	RateLimit *RateLimit  `json:"rate_limit,omitempty"`
	// ConcurrencyLimit 是该调用方的在途请求上限（0 = 不限）。
	// ⭐ 2026-11-26（老宅架构定界：并发/配额/流量归 FG，上游框架只做
	// 认证/鉴权/上下文装配后直发）：端点级 concurrency_limit 管「上游套餐
	// 并发」，本字段管「调用方身份的并发」——多调用方形态下单个调用方
	// 打满不应挤占其他调用方的在途位；语义与端点级一致（0 = 不限，
	// 拒绝给 429 + Retry-After，⛔ 不静默排队）。
	ConcurrencyLimit int64 `json:"concurrency_limit,omitempty"`
}

// CredentialRateLimit 是上游自有令牌池的契约配额登记（同供应商多 key 场景，统一 SDD 7.2
// 锚点分离）。⚠️ 与调用方令牌两域解耦：调用方 key 由外部项目签发（只管理本系统的消费额度，
// 见 callers.rate_limit / scope.token_budget），⛔ 永不发给供应商；本登记只管**上游自有令牌**的套餐配额。
// KeyRef 与端点 credential_ref 同名的环境变量（池内多 key 逗号/换行分隔）；
// 未登记 ⇒ 该池不限流（⛔ 不造默认值）。三层语义（可组合，任一不足即拒）：
//   - PerKey：每个 key 一份桶（N 个 key = N 份套餐容量，业界多 key 池化的共识模型）；
//   - Shared：全池共享一份桶（org/项目级配额池：多 key 共享一个配额的场景）；
//   - KeyLimits：逐 key 覆盖（按池内 key 顺序对应，缺省用 PerKey —— 不同订阅档混池）。
type CredentialRateLimit struct {
	KeyRef string `json:"key_ref"`
	// ConcurrencyPerKey 是**每把 key** 的在途并发上限（0 = 不限；负值 ⇒ 启动报错）。
	// ⭐ 2026-11-30（SDD specs/002-quota-visibility）：与端点的 ConcurrencyLimit 是两层 ——
	// 那个管「整端点/共享组」的总在途，这个管「单把 key」；多 key 各自一份、可叠加
	//（调研：Mistral 文档「两把 key 对同一 API ⇒ 两倍额度」）。
	ConcurrencyPerKey int64        `json:"concurrency_per_key,omitempty"`
	PerKey            *RateLimit   `json:"per_key,omitempty"`
	Shared            *RateLimit   `json:"shared,omitempty"`
	KeyLimits         []*RateLimit `json:"key_limits,omitempty"`
}

// Registry 是端点注册表（统一 SDD 9.1 / 9.2）。
type Registry struct {
	// Strategy 是路由策略：priority（按 Priority 选）/ round_robin（轮转）。
	Strategy string
	// Callers 是调用方登记（registry callers 单源：哈希 key + 过期 + scope + 配额合一）。
	Callers []Caller
	// CredentialRateLimits 是上游令牌池的契约配额登记（多 key：per_key / shared / key_limits）。
	CredentialRateLimits []CredentialRateLimit
	// VirtualKeys 是虚拟 key introspection 配置（Enabled=false ⇒ 不启用）。
	VirtualKeys VirtualKeys

	endpoints   []Endpoint             // 确定性排序后的全量端点
	byModel     map[string][]*Endpoint // model 别名 → 候选端点（同 endpoints 排序）
	embeddings  []EmbeddingEndpoint
	byEmbedding map[string]*EmbeddingEndpoint
	tools       []ToolEndpoint
	byTool      map[string]*ToolEndpoint
	rrCounter   atomic.Uint64 // round_robin 轮转计数（显式计数器驱动，⛔ 不掺随机 / 时间）
}

// fileWire 是配置文件顶层结构（统一 SDD 9.2）。
type fileWire struct {
	Strategy             string                `json:"strategy"`
	Endpoints            []Endpoint            `json:"endpoints"`
	Embeddings           []EmbeddingEndpoint   `json:"embeddings"`
	Tools                []ToolEndpoint        `json:"tools"`
	Callers              []Caller              `json:"callers"`
	CredentialRateLimits []CredentialRateLimit `json:"credential_rate_limits"`
	VirtualKeys          *VirtualKeys          `json:"virtual_keys,omitempty"`
}

// EmbeddingEndpoint 是 /v1/embeddings 的独立路由表（2026-11-30）：
// 对话端点与 embedding 端点能力不同，混在 endpoints 里会让「capabilities 三件」
// 与上下文窗口校验被迫造假；独立表只收 embedding 需要的字段。
type EmbeddingEndpoint struct {
	Name          string  `json:"name"`
	BaseURL       string  `json:"base_url"`
	Model         string  `json:"model"`
	UpstreamModel string  `json:"upstream_model"`
	CredentialRef string  `json:"credential_ref"`
	TimeoutS      float64 `json:"timeout_s"`
}

// ToolEndpoint 是 /v1/tools/search|fetch 的独立路由表（DeepSeek Search/Fetch 代理）：
// base_url 作为前缀，handler 固定拼 /tools/{name}；key 只存来源引用；
// rate_limit 按请求维度（必须登记 rpm）；concurrency_limit / limits_group 与端点同口径。
type ToolEndpoint struct {
	Name             string     `json:"name"`
	BaseURL          string     `json:"base_url"`
	ProviderName     string     `json:"provider_name"`
	CredentialRef    string     `json:"credential_ref"`
	TimeoutS         float64    `json:"timeout_s"`
	RateLimit        *RateLimit `json:"rate_limit,omitempty"`
	ConcurrencyLimit int64      `json:"concurrency_limit,omitempty"`
	LimitsGroup      string     `json:"limits_group,omitempty"`
}

// ErrModelNotFound 是「模型不在注册表内」的哨兵错误（可 errors.Is 判定）。
var ErrModelNotFound = errors.New("registry: 模型不在注册表内")

// ModelNotFoundError 是列表外模型的类型化错误（统一 SDD 9.1：上层映射 404 model_not_found）。
type ModelNotFoundError struct {
	Model string
}

func (e *ModelNotFoundError) Error() string {
	return fmt.Sprintf("model_not_found: 模型 %q 不在注册表（⛔ 不透传任意模型名）", e.Model)
}

// Unwrap 让 errors.Is 命中 ErrModelNotFound。
func (e *ModelNotFoundError) Unwrap() error { return ErrModelNotFound }

// ToolNotFoundError 是工具不在注册表内的类型化错误（上层映射 404 tool_not_found）。
type ToolNotFoundError struct {
	Name string
}

func (e *ToolNotFoundError) Error() string {
	return fmt.Sprintf("tool_not_found: 工具 %q 不在注册表", e.Name)
}

// Load 加载端点注册表并做启动期自检（统一 SDD 9.2 结构与校验规则）：
//   - 未知字段拒绝（顶层 / 端点 / capabilities 三层，DisallowUnknownFields）；
//   - strategy ∈ {priority, round_robin}，缺失或未知 ⇒ 报错；
//   - 必备字段完整：name / base_url / model / upstream_model / provider_name /
//     credential_ref 非空、capabilities 键出现，缺失 ⇒ 启动报错（⛔ 不用默认值静默补齐）；
//   - credential_ref 是来源引用，明文密钥形态（sk- 开头）⇒ 报错（⛔ 不存明文）；
//   - name 全局唯一（9.1）；context_window > 0（与 routing.CheckContext 契约一致）；
//     timeout_s > 0、max_output_tokens ≥ 0（负数 / 零超时无语义）；
//   - fallback_chains（可选）：键 = 七类失败类型之一，值 = 有序端点名数组，
//     引用不存在端点或空数组 ⇒ 报错。
func Load(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("registry: 读配置 %s 失败: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // 未知字段拒绝（统一 SDD 2.3 域①约束 / 9.2）
	var doc fileWire
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("registry: 解析配置 %s 失败（未知字段一并拒绝）: %w", path, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("registry: 配置 %s 尾部有多余内容", path)
	}
	if doc.Strategy != StrategyPriority && doc.Strategy != StrategyRoundRobin {
		return nil, fmt.Errorf("registry: 配置 %s 自检失败：strategy = %q，只允许 %s / %s",
			path, doc.Strategy, StrategyPriority, StrategyRoundRobin)
	}
	if len(doc.Endpoints) == 0 {
		return nil, fmt.Errorf("registry: 配置 %s 自检失败：endpoints 为空（注册表至少一条端点）", path)
	}

	r := &Registry{
		Strategy:    doc.Strategy,
		endpoints:   make([]Endpoint, 0, len(doc.Endpoints)),
		byModel:     make(map[string][]*Endpoint, len(doc.Endpoints)),
		embeddings:  make([]EmbeddingEndpoint, 0, len(doc.Embeddings)),
		byEmbedding: make(map[string]*EmbeddingEndpoint, len(doc.Embeddings)),
		tools:       make([]ToolEndpoint, 0, len(doc.Tools)),
		byTool:      make(map[string]*ToolEndpoint, len(doc.Tools)),
	}

	if doc.VirtualKeys != nil {
		if err := validateVirtualKeys(path, *doc.VirtualKeys); err != nil {
			return nil, err
		}
		r.VirtualKeys = *doc.VirtualKeys
	}

	seen := make(map[string]bool, len(doc.Endpoints))
	for i := range doc.Endpoints {
		ep := doc.Endpoints[i]
		if err := validateEndpoint(path, i+1, ep); err != nil {
			return nil, err
		}
		if seen[ep.Name] {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：端点名 %q 重复（Name 全局唯一，统一 SDD 9.1）", path, ep.Name)
		}
		seen[ep.Name] = true
		r.endpoints = append(r.endpoints, ep)
	}

	seenEmb := make(map[string]bool, len(doc.Embeddings))
	for i := range doc.Embeddings {
		ep := doc.Embeddings[i]
		if err := validateEmbeddingEndpoint(path, i+1, ep); err != nil {
			return nil, err
		}
		if seenEmb[ep.Name] {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：embedding 端点名 %q 重复", path, ep.Name)
		}
		if _, dup := r.byEmbedding[ep.Model]; dup {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：embedding 模型别名 %q 重复", path, ep.Model)
		}
		seenEmb[ep.Name] = true
		r.embeddings = append(r.embeddings, ep)
		epCopy := ep
		r.byEmbedding[ep.Model] = &epCopy
	}

	// 工具路由表（可选）：name 仅 search / fetch 且唯一；确定性按 name 排序。
	toolSet := make(map[string]bool, len(doc.Tools))
	for i := range doc.Tools {
		tp := doc.Tools[i]
		if err := validateToolEndpoint(path, i+1, tp); err != nil {
			return nil, err
		}
		if toolSet[tp.Name] {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：工具名 %q 重复", path, tp.Name)
		}
		toolSet[tp.Name] = true
		r.tools = append(r.tools, tp)
	}
	sort.Slice(r.tools, func(i, j int) bool { return r.tools[i].Name < r.tools[j].Name })
	for i := range r.tools {
		cp := r.tools[i]
		r.byTool[cp.Name] = &cp
	}
	// 工具 limits_group 一致性（同组共享一份计数 ⇒ 声明必须逐字一致）
	type toolLimitDecl struct {
		rl  *RateLimit
		con int64
	}
	toolGroupDecl := make(map[string]toolLimitDecl, len(doc.Tools))
	for _, tp := range doc.Tools {
		key := tp.LimitsGroup
		if key == "" {
			continue
		}
		d := toolLimitDecl{rl: tp.RateLimit, con: tp.ConcurrencyLimit}
		if prev, ok := toolGroupDecl[key]; ok {
			sameRL := (prev.rl == nil && d.rl == nil) ||
				(prev.rl != nil && d.rl != nil && *prev.rl == *d.rl)
			if !sameRL || prev.con != d.con {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：工具 limits_group %q 内配额声明不一致（工具 %q 与先前声明不同；同组共享一份计数，声明必须逐字一致）", path, key, tp.Name)
			}
			continue
		}
		toolGroupDecl[key] = d
	}

	// 配额共享组一致性：同组（limits_group 相同）各端点的配额声明必须逐字一致 ——
	// 共享一个计数器的组里出现两份不同声明，要么超发要么欠发，都是隐性错误 ⇒ 启动报错。
	type limitDecl struct {
		rl  *RateLimit
		con int64
	}
	groupDecl := make(map[string]limitDecl, len(doc.Endpoints))
	for _, ep := range doc.Endpoints {
		key := ep.LimitsGroup
		if key == "" {
			continue // 自成一组，无一致性问题
		}
		d := limitDecl{rl: ep.RateLimit, con: ep.ConcurrencyLimit}
		if prev, ok := groupDecl[key]; ok {
			sameRL := (prev.rl == nil && d.rl == nil) ||
				(prev.rl != nil && d.rl != nil && *prev.rl == *d.rl)
			if !sameRL || prev.con != d.con {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：limits_group %q 内配额声明不一致（端点 %q 与先前声明不同；同组共享一份计数，声明必须逐字一致）", path, key, ep.Name)
			}
			continue
		}
		groupDecl[key] = d
	}

	// 调用方登记（可选；registry callers 单源 —— 哈希 key + 过期 + scope + 配额合一，
	// R-43 / F-36 / Q-23）：⛔ 明文 key（key_hash 只收 64 位小写 hex）、⛔ 永不过期
	//（expires_at 必填且必须未来）、scope 显式（模型集 / 端点集非空且引用已登记）、
	// 轮换窗口双 key（1–2 把，⛔ 堆历史 key）、key_hash 全局唯一。
	if len(doc.Callers) > 0 {
		modelSet := make(map[string]bool, len(doc.Endpoints))
		for _, ep := range doc.Endpoints {
			modelSet[ep.Model] = true
		}
		seenName := make(map[string]bool, len(doc.Callers))
		seenHash := make(map[string]bool)
		for i, cl := range doc.Callers {
			who := fmt.Sprintf("第 %d 条 callers", i+1)
			if cl.Name == "" {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s：name 缺失或为空（审计 / 预算 / 限流按 name 归并）", path, who)
			}
			if seenName[cl.Name] {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s：name %q 重复（全局唯一）", path, who, cl.Name)
			}
			seenName[cl.Name] = true
			if len(cl.Keys) < 1 || len(cl.Keys) > 2 {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：keys 数量 = %d，须 1–2 把（双 key 平滑轮换窗口，⛔ 堆历史 key）", path, who, cl.Name, len(cl.Keys))
			}
			for j, k := range cl.Keys {
				// 存储形态检查（AC-36）：key_hash 只收 64 位小写 hex —— 明文 / 非 SHA-256 形态
				// 一律拒（⛔ 配置里出现可直接使用的凭据）。
				decoded, err := hex.DecodeString(k.KeyHash)
				if err != nil || len(decoded) != sha256.Size || k.KeyHash != strings.ToLower(k.KeyHash) {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）的 keys[%d].key_hash 非 64 位小写 hex（疑似明文 key？⛔ 只存 SHA-256 哈希）", path, who, cl.Name, j)
				}
				if seenHash[k.KeyHash] {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）的 keys[%d].key_hash 与已有登记重复（全局唯一）", path, who, cl.Name, j)
				}
				seenHash[k.KeyHash] = true
				if k.ExpiresAt.IsZero() {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）的 keys[%d].expires_at 缺失（⛔ 永不过期，F-36）", path, who, cl.Name, j)
				}
				if !k.ExpiresAt.After(time.Now()) {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）的 keys[%d].expires_at = %s 已过期（轮换后请同步清理过期 key）", path, who, cl.Name, j, k.ExpiresAt.Format(time.RFC3339))
				}
			}
			if len(cl.Scope.Models) == 0 || len(cl.Scope.Endpoints) == 0 {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：scope.models / scope.endpoints 必须显式非空（⛔ 不设默认全集）", path, who, cl.Name)
			}
			if cl.ConcurrencyLimit < 0 {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：concurrency_limit = %d 不得为负（0 = 不限）", path, who, cl.Name, cl.ConcurrencyLimit)
			}
			if cl.Scope.TokenBudget < 0 {
				return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：scope.token_budget = %d 不得为负（0 = 不限）", path, who, cl.Name, cl.Scope.TokenBudget)
			}
			for _, m := range cl.Scope.Models {
				if !modelSet[m] {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：scope.models 引用不存在的模型 %q", path, who, cl.Name, m)
				}
			}
			for _, n := range cl.Scope.Endpoints {
				if !seen[n] {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：scope.endpoints 引用不存在的端点 %q", path, who, cl.Name, n)
				}
			}
			for _, t := range cl.Scope.Tools {
				if !toolSet[t] {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s（%s）：scope.tools 引用不存在的工具 %q", path, who, cl.Name, t)
				}
			}
			if cl.RateLimit != nil {
				if err := validateRateLimitShape(path, fmt.Sprintf("%s（%s）的 rate_limit", who, cl.Name),
					cl.RateLimit.TPM, cl.RateLimit.RPM, cl.RateLimit.BurstS); err != nil {
					return nil, err
				}
			}
		}
	}
	r.Callers = doc.Callers

	// 上游令牌池契约配额（可选）：三层至少登记一层，各层形状与 rate_limit 同口径。
	for i, crl := range doc.CredentialRateLimits {
		who := fmt.Sprintf("第 %d 条 credential_rate_limits", i+1)
		if crl.ConcurrencyPerKey < 0 {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：credential_rate_limits 的 concurrency_per_key = %d 不得为负（0 = 不限）", path, crl.ConcurrencyPerKey)
		}
		if crl.KeyRef == "" {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s：key_ref 缺失或为空（只存来源引用，⛔ 不存明文 key）", path, who)
		}
		// 2026-11-30：`concurrency_per_key` 单独登记也是合法的 —— 「只限并发、不限速率」
		// 正是 DeepSeek 类供应商的形态（规格见 specs/002-quota-visibility）。
		if crl.PerKey == nil && crl.Shared == nil && len(crl.KeyLimits) == 0 && crl.ConcurrencyPerKey == 0 {
			return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s：per_key / shared / key_limits / concurrency_per_key 至少登记一项（全空 = 不限，请省略该登记）", path, who)
		}
		for _, lvl := range []struct {
			name string
			rl   *RateLimit
		}{{"per_key", crl.PerKey}, {"shared", crl.Shared}} {
			if lvl.rl == nil {
				continue
			}
			if err := validateRateLimitShape(path, fmt.Sprintf("%s 的 %s", who, lvl.name),
				lvl.rl.TPM, lvl.rl.RPM, lvl.rl.BurstS); err != nil {
				return nil, err
			}
		}
		for j, kl := range crl.KeyLimits {
			if kl == nil {
				// null = 该 key 用 per_key 缺省（混池只覆盖部分 key 的简写）；无 per_key 兜底则是空壳。
				if crl.PerKey == nil {
					return nil, fmt.Errorf("registry: 配置 %s 自检失败：%s：key_limits[%d] 为 null 且无 per_key 兜底（null 语义 = 该 key 用 per_key 缺省）", path, who, j)
				}
				continue
			}
			if err := validateRateLimitShape(path, fmt.Sprintf("%s 的 key_limits[%d]", who, j),
				kl.TPM, kl.RPM, kl.BurstS); err != nil {
				return nil, err
			}
		}
	}
	r.CredentialRateLimits = doc.CredentialRateLimits

	// 确定性排序：Priority 升序（数值越小越优先），同值按 Name 升序
	//（⛔ 不依赖配置文件顺序 / map 遍历顺序，统一 SDD 1.4.3 路由决策可复现）。
	sort.Slice(r.endpoints, func(a, b int) bool {
		if r.endpoints[a].Priority != r.endpoints[b].Priority {
			return r.endpoints[a].Priority < r.endpoints[b].Priority
		}
		return r.endpoints[a].Name < r.endpoints[b].Name
	})
	for i := range r.endpoints {
		ep := &r.endpoints[i]
		r.byModel[ep.Model] = append(r.byModel[ep.Model], ep)
	}

	return r, nil
}

// validateEndpoint 做单端点字段自检（统一 SDD 9.1 字段语义 / 9.2 必备字段完整性）。
func validateEndpoint(path string, ordinal int, ep Endpoint) error {
	prefix := fmt.Sprintf("registry: 配置 %s 自检失败：第 %d 个端点", path, ordinal)
	for _, f := range []struct {
		name, value string
	}{
		{"name", ep.Name}, {"base_url", ep.BaseURL}, {"model", ep.Model},
		{"upstream_model", ep.UpstreamModel}, {"provider_name", ep.ProviderName},
		{"protocol", ep.Protocol}, {"credential_ref", ep.CredentialRef},
	} {
		if f.value == "" {
			return fmt.Errorf("%s：%s 缺失或为空（⛔ 不用默认值静默补齐，统一 SDD 9.2）", prefix, f.name)
		}
	}
	switch ep.Protocol {
	case ProtocolResponses, ProtocolMessages, ProtocolGemini:
	default:
		return fmt.Errorf("%s：%q 的 protocol = %q 非法（只允许 responses / messages / gemini）", prefix, ep.Name, ep.Protocol)
	}
	if ep.Capabilities == nil {
		return fmt.Errorf("%s：capabilities 缺失（⛔ 不用默认值静默补齐，统一 SDD 9.2）", prefix)
	}
	// 明文密钥形态拒绝：credential_ref 只能是来源引用（环境变量名 / 密钥别名），
	// sk- 开头是典型明文密钥形态（统一 SDD 8.1 凭据隔离三步：⛔ 不存明文）。
	if strings.HasPrefix(ep.CredentialRef, "sk-") {
		return fmt.Errorf("%s：credential_ref %q 疑似明文密钥（sk- 开头）⇒ 启动报错（⛔ 注册表只存来源引用）",
			prefix, ep.CredentialRef)
	}
	if ep.ContextWindow <= 0 {
		return fmt.Errorf("%s：%q 的 context_window = %d 必须为正（越界判定依赖它）", prefix, ep.Name, ep.ContextWindow)
	}
	if ep.MaxOutputTokens < 0 {
		return fmt.Errorf("%s：%q 的 max_output_tokens = %d 不得为负", prefix, ep.Name, ep.MaxOutputTokens)
	}
	if ep.TimeoutS <= 0 {
		return fmt.Errorf("%s：%q 的 timeout_s = %v 必须为正（默认超时无零值语义）", prefix, ep.Name, ep.TimeoutS)
	}
	if ep.ConcurrencyLimit < 0 {
		return fmt.Errorf("%s：%q 的 concurrency_limit = %d 不得为负（0 = 不限）", prefix, ep.Name, ep.ConcurrencyLimit)
	}
	if ep.BaseURL != "" {
		if !strings.Contains(ep.BaseURL, "://") {
			return fmt.Errorf("%s：%q 的 base_url %q 须形如 scheme://host[/path]", prefix, ep.Name, ep.BaseURL)
		}
	}
	if ep.RateLimit != nil {
		if err := validateRateLimitShape(path, fmt.Sprintf("端点 %q 的 rate_limit", ep.Name),
			ep.RateLimit.TPM, ep.RateLimit.RPM, ep.RateLimit.BurstS); err != nil {
			return err
		}
	}
	if ep.Breaker != nil {
		if ep.Breaker.FailureThreshold < 0 {
			return fmt.Errorf("%s：%q 的 breaker.failure_threshold = %d 不得为负（0 = 默认 5）", prefix, ep.Name, ep.Breaker.FailureThreshold)
		}
		if ep.Breaker.CooldownS < 0 {
			return fmt.Errorf("%s：%q 的 breaker.cooldown_s = %v 不得为负（0 = 默认 30）", prefix, ep.Name, ep.Breaker.CooldownS)
		}
		if ep.Breaker.Probe < 0 {
			return fmt.Errorf("%s：%q 的 breaker.probe = %d 不得为负（0 = 默认 1）", prefix, ep.Name, ep.Breaker.Probe)
		}
	}
	return nil
}

// validateRateLimitShape 校验配额登记形状（端点 rate_limit / callers.rate_limit / credential_rate_limits 共用）：
// burst_s 必须为正（桶深 = 速率/60 × burst_s，突发上限由部署方按真实扇出登记，⛔ 不猜）；
// tpm / rpm 不得为负且至少一维为正（两维全 0 = 不限流 ⇒ 请直接省略该登记，别写空壳）。
func validateRateLimitShape(path, who string, tpm, rpm, burstS float64) error {
	prefix := fmt.Sprintf("registry: 配置 %s 自检失败：%s", path, who)
	if tpm < 0 || rpm < 0 {
		return fmt.Errorf("%s：tpm=%v / rpm=%v 不得为负", prefix, tpm, rpm)
	}
	if tpm == 0 && rpm == 0 {
		return fmt.Errorf("%s：tpm 与 rpm 同时为 0 等于不限流（请省略该登记，⛔ 不写空壳）", prefix)
	}
	if burstS <= 0 {
		return fmt.Errorf("%s：burst_s = %v 必须为正（桶深折算秒数，突发上限按真实客户端扇出登记）", prefix, burstS)
	}
	return nil
}

// Lookup 按模型别名选端点（统一 SDD 9.1 模型映射）：
// 列表外 ⇒ *ModelNotFoundError（上层映射 404 model_not_found）。
// 列表内多端点同别名（模型组）时按 strategy 调度：
//   - priority：取 Priority 最小者（同值按 Name 升序，显式排序、可复现）；
//   - round_robin：在确定性排序的候选里显式计数轮转（⛔ 不掺随机 / 时间）。
//
// 返回副本指针，调用方修改不影响注册表。
func (r *Registry) Lookup(model string) (*Endpoint, error) {
	cands := r.byModel[model]
	if len(cands) == 0 {
		return nil, &ModelNotFoundError{Model: model}
	}
	var chosen *Endpoint
	if r.Strategy == StrategyRoundRobin {
		n := r.rrCounter.Add(1)
		chosen = cands[(n-1)%uint64(len(cands))]
	} else {
		chosen = cands[0]
	}
	ep := *chosen
	return &ep, nil
}

// List 返回全量端点，确定性排序：Priority 升序（数值越小越优先），同值按 Name 升序。
// 返回副本，调用方修改不影响注册表。
func (r *Registry) List() []Endpoint {
	out := make([]Endpoint, len(r.endpoints))
	copy(out, r.endpoints)
	return out
}

// validateEmbeddingEndpoint 校验 embedding 路由表的一行。
func validateEmbeddingEndpoint(path string, ordinal int, ep EmbeddingEndpoint) error {
	prefix := fmt.Sprintf("registry: 配置 %s 自检失败：第 %d 个 embedding 端点", path, ordinal)
	for _, f := range []struct {
		name, value string
	}{
		{"name", ep.Name}, {"base_url", ep.BaseURL}, {"model", ep.Model},
		{"upstream_model", ep.UpstreamModel}, {"credential_ref", ep.CredentialRef},
	} {
		if f.value == "" {
			return fmt.Errorf("%s：%s 缺失或为空（⛔ 不用默认值静默补齐）", prefix, f.name)
		}
	}
	if strings.HasPrefix(ep.CredentialRef, "sk-") {
		return fmt.Errorf("%s：credential_ref 疑似明文密钥（⛔ 只存来源引用）", prefix)
	}
	if !strings.Contains(ep.BaseURL, "://") {
		return fmt.Errorf("%s：base_url %q 须形如 scheme://host[/path]", prefix, ep.BaseURL)
	}
	if ep.TimeoutS <= 0 {
		return fmt.Errorf("%s：timeout_s = %v 必须为正", prefix, ep.TimeoutS)
	}
	return nil
}

// LookupEmbedding 按 embedding 模型别名取路由（列表外 ⇒ *ModelNotFoundError）。
func (r *Registry) LookupEmbedding(model string) (*EmbeddingEndpoint, error) {
	ep, ok := r.byEmbedding[model]
	if !ok {
		return nil, &ModelNotFoundError{Model: model}
	}
	out := *ep
	return &out, nil
}

// ListEmbeddings 返回 embedding 路由表全量（确定性按 name 排序）。
func (r *Registry) ListEmbeddings() []EmbeddingEndpoint {
	out := make([]EmbeddingEndpoint, len(r.embeddings))
	copy(out, r.embeddings)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// validateToolEndpoint 校验工具路由表的一行（search / fetch）。
func validateToolEndpoint(path string, ordinal int, tp ToolEndpoint) error {
	prefix := fmt.Sprintf("registry: 配置 %s 自检失败：第 %d 个工具端点", path, ordinal)
	for _, f := range []struct {
		name, value string
	}{
		{"name", tp.Name}, {"base_url", tp.BaseURL}, {"provider_name", tp.ProviderName},
		{"credential_ref", tp.CredentialRef},
	} {
		if f.value == "" {
			return fmt.Errorf("%s：%s 缺失或为空（⛔ 不用默认值静默补齐）", prefix, f.name)
		}
	}
	if tp.Name != ToolSearch && tp.Name != ToolFetch {
		return fmt.Errorf("%s：工具 name = %q 非法（只允许 %s / %s）", prefix, tp.Name, ToolSearch, ToolFetch)
	}
	if strings.HasPrefix(tp.CredentialRef, "sk-") {
		return fmt.Errorf("%s：credential_ref 疑似明文密钥（⛔ 只存来源引用）", prefix)
	}
	if !strings.Contains(tp.BaseURL, "://") {
		return fmt.Errorf("%s：base_url %q 须形如 scheme://host[/path]", prefix, tp.BaseURL)
	}
	if tp.TimeoutS <= 0 {
		return fmt.Errorf("%s：%s 的 timeout_s = %v 必须为正", prefix, tp.Name, tp.TimeoutS)
	}
	if tp.ConcurrencyLimit < 0 {
		return fmt.Errorf("%s：%s 的 concurrency_limit = %d 不得为负（0 = 不限）", prefix, tp.Name, tp.ConcurrencyLimit)
	}
	if tp.RateLimit != nil {
		if err := validateRateLimitShape(path, fmt.Sprintf("工具 %q 的 rate_limit", tp.Name),
			tp.RateLimit.TPM, tp.RateLimit.RPM, tp.RateLimit.BurstS); err != nil {
			return err
		}
		if tp.RateLimit.RPM <= 0 {
			return fmt.Errorf("%s：%s 的 rate_limit.rpm = %v 必须为正（按请求工具不消耗 token 维，⛔ 不静默接受无效登记）", prefix, tp.Name, tp.RateLimit.RPM)
		}
	}
	return nil
}

// LookupTool 按工具名取路由（未登记 ⇒ *ToolNotFoundError）。返回副本。
func (r *Registry) LookupTool(name string) (*ToolEndpoint, error) {
	tp, ok := r.byTool[name]
	if !ok {
		return nil, &ToolNotFoundError{Name: name}
	}
	out := *tp
	return &out, nil
}

// ListTools 返回工具路由表全量（确定性按 name 升序副本）。
func (r *Registry) ListTools() []ToolEndpoint {
	out := make([]ToolEndpoint, len(r.tools))
	copy(out, r.tools)
	return out
}

// validateVirtualKeys 校验虚拟 key 配置（enabled=true 时各字段必须可用）。
func validateVirtualKeys(path string, vk VirtualKeys) error {
	if !vk.Enabled {
		return nil
	}
	if vk.IntrospectURL == "" {
		return fmt.Errorf("registry: 配置 %s 自检失败：virtual_keys.enabled 但 introspect_url 为空", path)
	}
	if !strings.HasPrefix(vk.IntrospectURL, "http://") && !strings.HasPrefix(vk.IntrospectURL, "https://") {
		return fmt.Errorf("registry: 配置 %s 自检失败：introspect_url 必须是 http(s) 地址: %q", path, vk.IntrospectURL)
	}
	if vk.TokenEnv == "" {
		return fmt.Errorf("registry: 配置 %s 自检失败：virtual_keys.enabled 但 token_env 为空（服务令牌从环境读）", path)
	}
	for name, raw := range map[string]string{
		"cache_ttl": vk.CacheTTL, "neg_cache_ttl": vk.NegCacheTTL, "timeout": vk.Timeout,
	} {
		if raw == "" {
			continue
		}
		if _, err := time.ParseDuration(raw); err != nil {
			return fmt.Errorf("registry: 配置 %s 自检失败：virtual_keys.%s 不是合法时长 %q: %w", path, name, raw, err)
		}
	}
	// ⚠️ 2026-12-05 老宅否决 `open`：NGAS 不可达时放行 = 任意 `ngk_*` 都能白嫖网关，
	// 且绕开「每用户 key + 余额/权限归因」的目标 ⇒ 只允许 fail-closed。
	// `open` 写进配置会在**加载期**直接报错，不给线上留「以为开了降级」的错觉。
	switch vk.FailMode {
	case "", "closed":
	default:
		return fmt.Errorf("registry: 配置 %s 自检失败：virtual_keys.fail_mode = %q（只允许 closed；open 会放行未验证调用方，已禁用）", path, vk.FailMode)
	}
	return nil
}
