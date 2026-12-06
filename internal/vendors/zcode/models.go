package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"freetier2api-plugin/internal/catalog"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

// 模型目录。
//
// 上游有两处清单，且会互相滞后：
//  1. client/configs 的 data.builtinModels —— 免鉴权公开端点，字段最全
//     （contextWindow / maxCompletionTokens / capabilities），但更新慢，
//     实测长期停在 GLM-5.3 与 GLM-5.3-Flash。
//  2. configs.builtin_provider_config_json 指向的 CDN provider 配置 —— 官方
//     客户端真正加载的那份，模板与账号规则里的 builtinModelIds 已经带上了
//     GLM-5.4，而 (1) 里还没有。
//
// 所以两处取并集：字段以 (1) 为准，(1) 没列到的 ID 从 (2) 里**本渠道套餐
// 模板**（access.type = zhipu-coding-plan-api-key）补，元数据取 modelRules
// 的通用规则（1M 上下文 / 128K 输出 / 支持工具）。拉取失败时
// 只回退上一次成功落盘的快照（internal/catalog），不再有编译期清单——
// 写死的 ID 只会在下一轮改名里变成「选得到但必报 3006」的陷阱。

// Model 是一个可用模型的元数据。
type Model struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	ContextWindow  int    `json:"context_window"`
	MaxTokens      int    `json:"max_tokens"`
	SupportsTools  bool   `json:"supports_tools"`
	SupportsImages bool   `json:"supports_images"`
	IsReasoning    bool   `json:"is_reasoning"`
}

// 通用模型规则的兜底元数据：provider 配置里 modelRules 的 ".*" 规则给出的
// 就是这两个数（contextWindow 1000000 / maxOutputTokens.max 128000）。
const (
	fallbackContextWindow = 1_000_000
	fallbackMaxTokens     = 128_000
)

// FetchModels 拉取当前模型清单：client/configs 为主，provider 配置补新 ID。
//
// 失败链：上游 → 落盘快照 → 空清单 + 错误。没有第三层编译期常量。
func FetchModels(ctx context.Context) ([]Model, error) {
	models, errFetch := fetchUpstream(ctx)
	if errFetch == nil && len(models) > 0 {
		catalog.Save(catalogVendor, models)
		return models, nil
	}
	// 凭证/权限类失败必须原样上报，不能拿旧清单掩盖。
	if errFetch != nil && core.IsDefinitiveFailure(errFetch) {
		return nil, errFetch
	}
	var cached []Model
	if catalog.Load(catalogVendor, &cached) && len(cached) > 0 {
		return cached, nil
	}
	if errFetch != nil {
		return nil, errFetch
	}
	return nil, fmt.Errorf("上游模型清单为空")
}

// catalogVendor 是落盘快照的键。
const catalogVendor = "zcode"

// fetchUpstream 打两跳：client/configs，以及它指向的 provider 配置。
func fetchUpstream(ctx context.Context) ([]Model, error) {
	body, errConfigs := getUpstream(ctx, ZCodeOrigin+PathClientConfigs+"?app_version="+ClientAppVersion)
	if errConfigs != nil {
		return nil, errConfigs
	}
	models := parseConfigModels(body)
	providerURL := parseProviderConfigURL(body)
	if providerURL == "" {
		return models, nil
	}
	providerBody, errProvider := getUpstream(ctx, providerURL)
	if errProvider != nil {
		// 第二跳失败不该让整轮清单失败：client/configs 已经给出可用子集。
		return models, nil
	}
	return mergeProviderModels(models, providerBody), nil
}

// getUpstream 发一次带 UA 的 GET，返回响应体。
func getUpstream(ctx context.Context, url string) ([]byte, error) {
	req, errNew := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if errNew != nil {
		return nil, errNew
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, errDo := hostbridge.Client(ctx, 15*time.Second).Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode >= 400 {
		return nil, Classify(resp.StatusCode, string(body))
	}
	return body, nil
}

// parseProviderConfigURL 取出 configs.builtin_provider_config_json。
func parseProviderConfigURL(body []byte) string {
	var payload struct {
		Data struct {
			Configs struct {
				ProviderConfigURL string `json:"builtin_provider_config_json"`
			} `json:"configs"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return ""
	}
	return strings.TrimSpace(payload.Data.Configs.ProviderConfigURL)
}

// providerConfig 只取用得到的部分：模板规则与账号规则里的 builtinModelIds，
// 以及通用模型规则给出的上下文与输出上限。
type providerConfig struct {
	Config struct {
		ProviderConfigRules struct {
			TemplateRules []providerRule `json:"templateRules"`
			ProviderRules []providerRule `json:"providerRules"`
		} `json:"providerConfigRules"`
		ModelConfigRules struct {
			ModelRules []struct {
				Config struct {
					Properties struct {
						ContextWindow int `json:"contextWindow"`
					} `json:"properties"`
					OptionSpecs struct {
						MaxOutputTokens struct {
							Max int `json:"max"`
						} `json:"maxOutputTokens"`
					} `json:"optionSpecs"`
				} `json:"config"`
			} `json:"modelRules"`
		} `json:"modelConfigRules"`
	} `json:"config"`
}

type providerRule struct {
	Config struct {
		BuiltinModelIDs []string `json:"builtinModelIds"`
		Access          struct {
			Type string `json:"type"`
		} `json:"access"`
	} `json:"config"`
}

// planAccessType 是 ZCode 自家套餐模板的鉴权类型。
//
// 同一份 provider 配置里还有 34 个模板（OpenRouter、Anthropic、OpenAI…），
// 把它们的模型并进来会注册出两百多个本渠道调不通的名字——那比清单过期更糟。
// 只取 ZCode 套餐模板：access.type 为 zhipu-coding-plan-api-key。
const planAccessType = "zhipu-coding-plan-api-key"

// mergeProviderModels 把 provider 配置里出现、而 client/configs 没列的 ID 补进来。
//
// 只补不覆盖：client/configs 的条目带完整元数据，provider 配置只给 ID。
func mergeProviderModels(models []Model, providerBody []byte) []Model {
	var cfg providerConfig
	if errUnmarshal := json.Unmarshal(providerBody, &cfg); errUnmarshal != nil {
		return models
	}
	contextWindow := fallbackContextWindow
	maxTokens := fallbackMaxTokens
	if rules := cfg.Config.ModelConfigRules.ModelRules; len(rules) > 0 {
		if v := rules[0].Config.Properties.ContextWindow; v > 0 {
			contextWindow = v
		}
		if v := rules[0].Config.OptionSpecs.MaxOutputTokens.Max; v > 0 {
			maxTokens = v
		}
	}

	seen := make(map[string]bool, len(models))
	for _, model := range models {
		seen[strings.ToLower(model.ID)] = true
	}
	rules := append([]providerRule{}, cfg.Config.ProviderConfigRules.TemplateRules...)
	rules = append(rules, cfg.Config.ProviderConfigRules.ProviderRules...)
	for _, rule := range rules {
		if !strings.EqualFold(strings.TrimSpace(rule.Config.Access.Type), planAccessType) {
			continue
		}
		for _, id := range rule.Config.BuiltinModelIDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[strings.ToLower(id)] {
				continue
			}
			seen[strings.ToLower(id)] = true
			models = append(models, Model{
				ID:            id,
				Name:          id,
				ContextWindow: contextWindow,
				MaxTokens:     maxTokens,
				SupportsTools: true,
			})
		}
	}
	return models
}

// parseConfigModels 从 client/configs 响应里提取 builtinModels。
func parseConfigModels(body []byte) []Model {
	var payload struct {
		Data struct {
			BuiltinModels []struct {
				ModelID             string `json:"modelId"`
				Name                string `json:"name"`
				Description         string `json:"description"`
				ContextWindow       int    `json:"contextWindow"`
				MaxCompletionTokens int    `json:"maxCompletionTokens"`
				Capabilities        struct {
					Vision bool `json:"vision"`
				} `json:"capabilities"`
				Reasoning struct {
					Levels map[string]any `json:"levels"`
				} `json:"reasoning"`
			} `json:"builtinModels"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return nil
	}

	models := make([]Model, 0, len(payload.Data.BuiltinModels))
	for _, item := range payload.Data.BuiltinModels {
		id := strings.TrimSpace(item.ModelID)
		if id == "" {
			continue
		}
		models = append(models, Model{
			ID:             id,
			Name:           core.FirstNonEmpty(item.Name, id),
			Description:    item.Description,
			ContextWindow:  item.ContextWindow,
			MaxTokens:      item.MaxCompletionTokens,
			SupportsTools:  true,
			SupportsImages: item.Capabilities.Vision,
			IsReasoning:    len(item.Reasoning.Levels) > 0,
		})
	}
	return models
}

// NormalizeModelName 归一化模型名大小写（上游对模型名大小写敏感）。
//
// 客户端常传小写别名，这里映射回官方写法；未知名字原样返回，让上游给出
// 明确的「模型不存在」而不是被静默改写。
func NormalizeModelName(model string) string {
	trimmed := strings.TrimSpace(model)
	switch strings.ToLower(trimmed) {
	case "glm-5.4":
		return "GLM-5.4"
	case "glm-5.3", "glm-5.3-pro":
		return "GLM-5.3"
	case "glm-5.3-flash":
		return "GLM-5.3-Flash"
	default:
		return trimmed
	}
}
