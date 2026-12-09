// 日期: 2026-11-14 11:33:06.951
// 作者: Zhai Wenjia

package core

import "fmt"

// Provider 是供应商枚举（统一 SDD 3.3）。
type Provider int

const (
	ProviderUnknown Provider = iota
	ProviderOpenAI
	ProviderAnthropic
	ProviderDeepSeek
	ProviderMoonshot // Kimi
	ProviderZhipu    // 智谱 GLM
	ProviderQwen     // DashScope
	ProviderMiniMax
	ProviderXiaomi // MiMo
	ProviderXAI    // Grok
	ProviderGemini
	ProviderOllama
)

// ParseProvider 按注册表 provider_name 解析供应商枚举（未知 ⇒ 显式报错，⛔ 不静默兜底）。
func ParseProvider(name string) (Provider, error) {
	switch name {
	case "openai":
		return ProviderOpenAI, nil
	case "anthropic":
		return ProviderAnthropic, nil
	case "deepseek":
		return ProviderDeepSeek, nil
	case "moonshot":
		return ProviderMoonshot, nil
	case "zhipu":
		return ProviderZhipu, nil
	case "qwen":
		return ProviderQwen, nil
	case "minimax":
		return ProviderMiniMax, nil
	case "xiaomi":
		return ProviderXiaomi, nil
	case "xai":
		return ProviderXAI, nil
	case "gemini":
		return ProviderGemini, nil
	case "ollama":
		return ProviderOllama, nil
	default:
		return ProviderUnknown, fmt.Errorf("core: 未知供应商 %q", name)
	}
}

// ParseAPIShape 按注册表 protocol 解析上游形状（responses / messages / gemini）。
func ParseAPIShape(protocol string) (APIShape, error) {
	switch protocol {
	case "responses":
		return APIShapeOpenAIResponses, nil
	case "messages":
		return APIShapeAnthropicMessages, nil
	case "gemini":
		return APIShapeGeminiNative, nil
	default:
		return APIShapeUnknown, fmt.Errorf("core: 未知上游协议 %q", protocol)
	}
}

// String 返回 provider 名（OTel gen_ai.provider.name 口径，统一 SDD 6.2）。
func (p Provider) String() string {
	switch p {
	case ProviderOpenAI:
		return "openai"
	case ProviderAnthropic:
		return "anthropic"
	case ProviderDeepSeek:
		return "deepseek"
	case ProviderMoonshot:
		return "moonshot"
	case ProviderZhipu:
		return "zhipu"
	case ProviderQwen:
		return "qwen"
	case ProviderMiniMax:
		return "minimax"
	case ProviderXiaomi:
		return "xiaomi"
	case ProviderXAI:
		return "xai"
	case ProviderGemini:
		return "gemini"
	case ProviderOllama:
		return "ollama"
	default:
		return "unknown"
	}
}

// APIShape 是上游 API 形状（统一 SDD 3.3 / 4.1）。
type APIShape int

const (
	APIShapeUnknown APIShape = iota
	APIShapeOpenAIChat
	APIShapeOpenAIResponses
	APIShapeAnthropicMessages
	APIShapeGeminiNative // generateContent / streamGenerateContent
)

// String 返回形状名（供 Trace gateway.shape 使用）。
func (s APIShape) String() string {
	switch s {
	case APIShapeOpenAIChat:
		return "openai_chat"
	case APIShapeOpenAIResponses:
		return "openai_responses"
	case APIShapeAnthropicMessages:
		return "anthropic_messages"
	case APIShapeGeminiNative:
		return "gemini_native"
	default:
		return "unknown"
	}
}

// DetectConfidence 是识别置信度（统一 SDD 3.3）：host 命中 = high，
// model 前缀命中 = medium，都不中 = fallback。
type DetectConfidence int

const (
	ConfidenceFallback DetectConfidence = iota
	ConfidenceMedium
	ConfidenceHigh
)

// String 返回置信度名（供 Trace gateway.detect_confidence 使用）。
func (c DetectConfidence) String() string {
	switch c {
	case ConfidenceHigh:
		return "high"
	case ConfidenceMedium:
		return "medium"
	default:
		return "fallback"
	}
}

// Resolution 是识别 / 路由决策结果（统一 SDD 3.3）。
// 同一输入 + 同一份注册表 + 同一份配置 ⇒ 同一个 Resolution（1.4.3 可复现）。
type Resolution struct {
	// Provider 是判定的供应商。
	Provider Provider
	// Shape 是要调用的上游 API 形状。
	Shape APIShape
	// BaseURL 是上游 base URL（来自端点注册表）。
	BaseURL string
	// Model 是实际发往上游的模型标识（Endpoint.UpstreamModel）。
	Model string
	// CredentialRef 只存来源引用（环境变量名 / 密钥别名），⛔ 不存明文。
	CredentialRef string
	// Confidence：host 命中 = high，前缀命中 = medium，都不中 = fallback。
	Confidence DetectConfidence
	// Fallback = true 表示走 OpenAI 兼容兜底。
	Fallback bool
	// SupportsPreviousResponseID 由 adapter 声明（⛔ 不靠运行时探测），统一 SDD 3.5。
	SupportsPreviousResponseID bool
}
