// 日期: 2026-11-14 15:34:46.250
// 作者: Zhai Wenjia

package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/introspect"
	"github.com/zhaiwenjia/FlyingGateway/internal/policy"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/share"
)

// 本文件承载调用方校验面（R-43 / AC-36，registry callers 单源）：
//   - 鉴权：Authorization: Bearer <key>；key 以 SHA-256 哈希登记（⛔ 明文不落配置），
//     比对走常量时间；密钥可轮换（双 key 窗口）、必有过期（⛔ 永不过期，F-36）；
//   - scope 三闸：允许的模型集 / 端点集 / token 预算，超 scope ⇒ 403 scope_exceeded；
//   - 入口剥离外部身份类 header（⛔ 公网 header 直通，F-37），身份一律以 key 鉴权
//     结果为准（网关自设）；
//   - 审计四元组：caller / route / decision / correlation-id，⛔ 无密钥（R-46）；
//   - 调用方 key 与上游自有令牌**解耦** —— ⛔ 调用方凭据永不发给上游。

// callerIdentityKey 是 ctx 上的调用方登记键（*callerEntry）。
type callerIdentityKey struct{}

// AnonymousCaller 是未启用调用方鉴权时的统一身份（预算 / 限流按此归并）。
const AnonymousCaller = "anonymous"

// identityHeaders 是入口剥离的外部身份类 header。与 FH 侧 gateway/policy.ts 的
// IDENTITY_HEADERS 是同一份清单（两仓口径必须一致）：伪造身份 header 直通即绕过
// 全部下游授权（F-37）⇒ 一律剥离，身份只认网关自设（key 鉴权结果）。
var identityHeaders = []string{"X-User-Id", "X-Org-Id", "X-Role", "X-Tenant-Id", "X-Forwarded-User"}

// callerKey 是运行面的密钥登记（key_hash 在构造时解码一次，⛔ 每请求不重复解码）。
type callerKey struct {
	hash      []byte
	expiresAt time.Time
}

// callerEntry 是 registry.Caller 的运行面（限流桶 / 预算器随登记构造）。
type callerEntry struct {
	name   string
	keys   []callerKey
	scope  registry.CallerScope
	rl     *policy.RateLimitBuckets // nil ⇒ 不限流（rate_limit 省略，⛔ 不套默认值）
	budget *policy.Budget           // nil ⇒ token 预算不限（token_budget = 0）
	// 调用方在途并发位（⭐ 2026-11-26 老宅架构定界，见 registry.Caller.ConcurrencyLimit）。
	// maxInFlight = 0 ⇒ 不限（与端点级 concurrency_limit 同语义）。
	maxInFlight int64
	inFlight    atomic.Int64
}

// tryAcquire 占一个调用方在途位（满 ⇒ false，调用方给 429+Retry-After）。
// 语义与 limitGroup.acquire 的并发位一致：先占位、收口 defer release 恰好一次。
func (e *callerEntry) tryAcquire() bool {
	if e.maxInFlight <= 0 {
		return true
	}
	// ⚠️ 超限必须回退位（与 limitGroup.acquire 同款）：Add(1) 超上限时
	// 位已自增 ⇒ 不回退就泄漏 —— 单元钉 TestCallerConcurrencyGateUnit
	// 「拒绝不泄漏位」实测抓到过这个 bug（inFlight 卡在 3/2）。
	if e.inFlight.Add(1) > e.maxInFlight {
		e.inFlight.Add(-1)
		return false
	}
	return true
}

// release 归还一个调用方在途位（幂等由调用方 defer 保证；不限时 no-op）。
func (e *callerEntry) release() {
	if e.maxInFlight > 0 {
		e.inFlight.Add(-1)
	}
}

// acquireCallerConcurrency 为已鉴权调用方占用一个在途位（未登记 / limit=0 ⇒ no-op）。
// 超限 ⇒ 429 + Retry-After + wait.phase=waiting_for_concurrency（与端点并发位同口径）。
//
// ⚠️ 2026-12-10：tryAcquire / release 此前只有单元测试，数据面没有调用点 ⇒
// 注册表登记 concurrency_limit 也完全不生效（配置被静默忽略比没有更危险：
// 部署方以为单个调用方打不满）。接线放在限流 / 预算扣减之前、上游执行之前：
//   - 被并发拒绝的请求不消耗限流桶 / 预算（否则拒绝本身会白扣配额）；
//   - 被 scope / 护栏拒绝的请求只短暂占位，defer 立即归还；
//   - defer 覆盖流式、取消、错误与断连四类出口，保证恰好归还一次。
//
// 【不修会怎样】一个调用方可以把端点容量打满，其他调用方全部饿死；
// 而 /admin 与日志里看不到任何拒绝，容量规划建立在一个不存在的闸上。
func acquireCallerConcurrency(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	ce := callerEntryOf(r)
	if ce == nil {
		return func() {}, true
	}
	if !ce.tryAcquire() {
		writeRetryAfterWait(w, time.Second, string(core.ErrRateLimit), "rate_limit",
			fmt.Sprintf("调用方 %q 的在途并发已达上限 %d（concurrency_limit），请稍后重试", ce.name, ce.maxInFlight),
			"waiting_for_concurrency")
		return nil, false
	}
	return ce.release, true
}

// callerAuth 是调用方鉴权 + scope 三闸 + 审计（registry callers 单源）。
type callerAuth struct {
	entries []*callerEntry
	logger  *slog.Logger
	// intro 是 NGAS 虚拟 key 的 introspection 客户端（nil = 未启用）。
	// ⚠️ 两家独立：FG 只经 HTTP 问 NGAS，⛔ 不访问它的数据库。
	intro introspector
	// allowAnonymous 是**显式**开放模式（--allow-open）：只有运维明确承认
	// 「这台机器不鉴权」时才为 true。
	//
	// ⚠️⚠️ 2026-12-10（老宅：「这是漏洞，需要修补：没有 token 不能通过校验」）：
	// 【现象】`config/gateway.json` 没有 callers 节时，`GET /v1/models` 不带
	//   Authorization 也返回 200、带一个错 key 同样 200 —— 任何本机进程都能
	//   用网关自己的上游凭据调用模型，而日志里只有正常请求行。
	// 【根因】旧实现用「entries 为空 && intro==nil」**推断**开放模式：配置
	//   漏登记 callers（或根本没写这一节）被当成「我要开放」，而不是「我配错了」
	//   ⇒ 默认值恰好是放行。posture.go 只在**非环回**拦住它，真实部署绑
	//   127.0.0.1 时静默开放。
	// 【为什么这个修法】开放模式改为**显式开关**：默认 false ⇒ callers 为空也
	//   强制鉴权（无 key ⇒ 401），要开放必须 `--allow-open` 并由启动日志告警。
	//   备选「callers 为空就拒绝启动」会把测试与本地临时实例全挡死；显式开关
	//   保留单机形态，但把代价摆到明面上。
	// 【不修会怎样】任何拿到端口的人（本机任意用户 / 开了 --allow-open 的整张网）
	//   都能无偿消耗上游额度，且审计里看不出异常。
	allowAnonymous bool
}

// newCallerAuth 从注册表 callers 构造鉴权面；allowAnonymous 只在运维显式
// `--allow-open` 时为 true（默认强制鉴权，callers 为空也不例外）。
// 限流桶 / 预算器按登记构造（store 非 nil ⇒ 跨实例共享一份配额）。
func newCallerAuth(callers []registry.Caller, logger *slog.Logger, store share.Store, onShareError func(error), allowAnonymous bool) *callerAuth {
	if logger == nil {
		logger = slog.Default()
	}
	c := &callerAuth{logger: logger, allowAnonymous: allowAnonymous}
	for _, cl := range callers {
		e := &callerEntry{name: cl.Name, scope: cl.Scope, maxInFlight: cl.ConcurrencyLimit}
		for _, k := range cl.Keys {
			// 注册表已验 key_hash 形状（64 位小写 hex），此处解码不会失败。
			raw, _ := hex.DecodeString(k.KeyHash)
			e.keys = append(e.keys, callerKey{hash: raw, expiresAt: k.ExpiresAt})
		}
		if cl.RateLimit != nil {
			if store != nil {
				e.rl = policy.NewSharedRateLimitBuckets(store, "fg:rl:caller:"+cl.Name, onShareError,
					cl.RateLimit.TPM, cl.RateLimit.RPM, cl.RateLimit.BurstS)
			} else {
				e.rl = policy.NewRateLimitBuckets(cl.RateLimit.TPM, cl.RateLimit.RPM, cl.RateLimit.BurstS)
			}
		}
		if cl.Scope.TokenBudget > 0 {
			if store != nil {
				e.budget = policy.NewSharedBudget(store, "fg:budget:caller:", onShareError, cl.Scope.TokenBudget)
			} else {
				e.budget = policy.NewBudget(cl.Scope.TokenBudget)
			}
		}
		c.entries = append(c.entries, e)
	}
	return c
}

// enabled 返回是否启用调用方鉴权。
// ⚠️ 2026-12-10：只有**显式**开放模式（--allow-open）且**没有登记**（entries 与
// intro 都为空）时才返回 false。旧实现是「callers 为空 ⇒ 不鉴权」，那让配置遗漏
// 变成了默认放行（漏洞根因）。
// ⚠️ 登记了 callers 时 --allow-open 不生效：开放开关不该成为绕过已登记身份的捷径。
func (c *callerAuth) enabled() bool {
	return !(c.allowAnonymous && len(c.entries) == 0 && c.intro == nil)
}

// introspector 是 Client / Cache 共有的最小接口（都实现 Lookup）。
type introspector interface {
	Lookup(ctx context.Context, key string) (introspect.Result, error)
}

// SetIntrospector 启用虚拟 key 校验（nil = 关闭，行为与改造前逐位一致）。
func (c *callerAuth) SetIntrospector(x introspector) { c.intro = x }

// authenticate 校验 Bearer key：SHA-256 哈希 + 常量时间比对 + 过期判定。
// 返回 (entry, denyReason)；denyReason 非空 = 拒，仅供审计与内部归因 ——
// ⛔ 响应恒为通用 401（缺失 / 无效 / 过期不区分，防枚举）。
// 比对恒扫全部登记（不提前返回，观测到的差异只剩登记数量）；除常量时间比较外
// ⛔ 不做任何按命中分支的花活。
func (c *callerAuth) authenticate(r *http.Request) (*callerEntry, string) {
	auth := r.Header.Get("Authorization")
	key, ok := strings.CutPrefix(auth, "Bearer ")
	key = strings.TrimSpace(key)
	if !ok || key == "" {
		return nil, "missing_key"
	}
	sum := sha256.Sum256([]byte(key))
	now := time.Now()
	var matched *callerEntry
	matchedExpired := false
	for _, e := range c.entries {
		for _, k := range e.keys {
			if subtle.ConstantTimeCompare(sum[:], k.hash) != 1 {
				continue
			}
			if k.expiresAt.After(now) {
				matched = e
			} else {
				matchedExpired = true
			}
		}
	}
	if matched == nil {
		if matchedExpired {
			return nil, "expired_key"
		}
		entry, deny := c.introspectVirtual(r.Context(), key)
		if entry != nil {
			return entry, ""
		}
		if deny != "" {
			return nil, deny
		}
		return nil, "invalid_key"
	}
	return matched, ""
}

// introspectVirtual 在静态登记未命中时问 NGAS（AC-7）。
// 返回 (entry, "") 表示命中；(nil, "") 表示确定无效（NGAS 说 active=false）；
// (nil, reason) 表示依赖不可用或服务令牌错（由 wrap 记为 deny）。
func (c *callerAuth) introspectVirtual(ctx context.Context, key string) (*callerEntry, string) {
	if c.intro == nil {
		return nil, ""
	}
	res, err := c.intro.Lookup(ctx, key)
	if err != nil {
		if errors.Is(err, introspect.ErrUnauthorized) {
			return nil, "introspect_token_rejected"
		}
		return nil, "introspect_unavailable"
	}
	if !res.Active {
		return nil, ""
	}
	return &callerEntry{
		name:  "user:" + res.UserID,
		scope: registry.CallerScope{Models: res.Scope.Models, Tools: res.Scope.Tools},
	}, ""
}

// audit 记校验判定四元组（R-43 / R-46）：caller / route / decision / correlation-id。
// ⛔ 明文 key 与哈希都不入日志（审计只见身份名，不见凭据材料）。
func (c *callerAuth) audit(caller, route, decision, reason, corr string) {
	c.logger.Info("caller_decision",
		"caller", caller,
		"route", route,
		"decision", decision,
		"reason", reason,
		"correlation_id", corr)
}

// wrap 是 /v1/* 的强制鉴权中间件：
//   - 入口先剥离外部身份类 header（F-37，开放模式同样剥离）；
//   - 开放模式直通**只**在显式 --allow-open 时成立（⛔ 不再由空 callers 推断）；
//   - 鉴权失败 ⇒ 401 通用错误（8.1 语义）+ 审计 deny（⛔ 拒绝静默）；
//   - 鉴权成功 ⇒ 审计 allow，登记与关联号入 ctx（身份 = 网关自设）。
func (c *callerAuth) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, h := range identityHeaders {
			r.Header.Del(h)
		}
		if !c.enabled() {
			next(w, r)
			return
		}
		entry, deny := c.authenticate(r)
		corr := clientRequestID(r)
		route := r.Method + " " + r.URL.Path
		if deny != "" {
			c.audit(AnonymousCaller, route, "deny", deny, corr)
			writeError(w, http.StatusUnauthorized, string(core.ErrAuth), "unauthorized",
				"缺少或无效的调用方 API key（Authorization: Bearer <key>）")
			return
		}
		c.audit(entry.name, route, "allow", "authenticated", corr)
		ctx := context.WithValue(r.Context(), callerIdentityKey{}, entry)
		ctx = context.WithValue(ctx, clientRequestIDKey{}, corr)
		next(w, r.WithContext(ctx))
	}
}

// scopeCheck 是 scope 三闸（R-43）：允许的模型集 / 端点集 / token 预算。
// 返回拒绝原因（空 = 全过）；token 预算按调用方累计（Allow 预占、finalizeExec 记实际）。
func (e *callerEntry) scopeCheck(model, endpoint string, est int64) string {
	// ⚠️ 2026-12-05 复核 P0 + P2：**按轴判空** —— 某轴为空 = 该轴不限制
	//（虚拟 caller 的占位语义，SDD「空=全放行」）；非空才按白名单拒。
	// 不能要求两轴同时为空：将来只填 `scope.models` 时，空 `Endpoints` 会把
	// 所有端点闸全拒（复核 P2-2 实测的坑）。
	if len(e.scope.Models) > 0 && !slices.Contains(e.scope.Models, model) {
		// 带出允许列表：审计与 403 body 都能直接看出「该用户能用什么」。
		// ⚠️ 只回给 caller 自己的权限，不泄露其他调用方。
		return fmt.Sprintf(
			"model out of scope: %s (allowed: %s)", model, strings.Join(e.scope.Models, ","),
		)
	}
	if len(e.scope.Endpoints) > 0 && !slices.Contains(e.scope.Endpoints, endpoint) {
		return fmt.Sprintf("endpoint out of scope: %s", endpoint)
	}
	if e.budget != nil {
		if err := e.budget.Allow(e.name, est); err != nil {
			return fmt.Sprintf("token budget exceeded: %s", err.Error())
		}
	}
	return ""
}

// scopeCheckTool 是工具权限闸（/v1/tools/search|fetch）：
// scope.tools 白名单严格匹配，空/缺省 ⇒ 默认拒绝（fail-closed）——与 models/endpoints
// 的「按轴判空 = 不限制」刻意不同：工具是新增、按次产生上游费用的能力，配置遗漏不得自动开放。
// 工具不消耗模型 token 预算，故此处不调用 e.budget。
func (e *callerEntry) scopeCheckTool(tool string) string {
	if !slices.Contains(e.scope.Tools, tool) {
		if len(e.scope.Tools) == 0 {
			return fmt.Sprintf("tool out of scope: %s (allowed: none)", tool)
		}
		return fmt.Sprintf("tool out of scope: %s (allowed: %s)", tool, strings.Join(e.scope.Tools, ", "))
	}
	return ""
}

// recordUsage 记实际消耗（scope token 预算累计；无预算 / 未登记 ⇒ 无操作）。
func (c *callerAuth) recordUsage(caller string, tokens int64) {
	for _, e := range c.entries {
		if e.name == caller {
			if e.budget != nil {
				e.budget.Record(caller, tokens)
			}
			return
		}
	}
}

// callerIdentityOf 取请求的调用方身份名（中间件放入 ctx；未放 ⇒ anonymous）。
func callerIdentityOf(r *http.Request) string {
	if e := callerEntryOf(r); e != nil {
		return e.name
	}
	return AnonymousCaller
}

// callerEntryOf 取请求的调用方登记（scope / 限流 / 预算用；开放模式 ⇒ nil）。
func callerEntryOf(r *http.Request) *callerEntry {
	e, _ := r.Context().Value(callerIdentityKey{}).(*callerEntry)
	return e
}
