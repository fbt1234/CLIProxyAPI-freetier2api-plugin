package codearts

// 模型目录：提供 CodeArts 的内置与福利模型列表。
// 接口形态以 /v1/model/builtin 的响应为准（见 builtinCatalog 的注释）。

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
	"freetier2api-plugin/internal/logger"
)

type Model struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	ContextWindow int    `json:"context_window"`
	MaxTokens     int    `json:"max_tokens"`
	SupportsTools bool   `json:"supports_tools"`
	// SupportsImages 来自内置目录的 supports_images（视觉模型才有这个位）。
	SupportsImages bool `json:"supports_images,omitempty"`
	// Credits 是上游 credit[].ratio_display 的基础档文案（形如 "0.7x"）。
	// 空串表示上游没给——不能当成 0（0 在控制台的含义是「免费」）。
	Credits string `json:"credits,omitempty"`
	// Benefit 标记该模型走每日免费福利额度（请求头 maas_type: benefit）。
	Benefit bool `json:"benefit,omitempty"`
}

// gatewayEnvelope 是福利网关接口的统一信封。
type gatewayEnvelope struct {
	ErrorCode string          `json:"error_code"`
	ErrorMsg  string          `json:"error_msg"`
	Result    json.RawMessage `json:"result"`
}

// FetchBenefitModels 拉取每日免费福利通道的模型清单。
//
// 上游把「每日免费额度」与「订阅积分」分成两条通道：同一个模型名在两条通道里
// 都可能出现，区别只在请求头 maas_type。哪些模型能用免费额度完全由这份清单决定
// （积分通道的模型不在本插件支持范围内）。
func FetchBenefitModels(ctx context.Context, cred *Credential) ([]Model, error) {
	if cred == nil || cred.AccessKeyID == "" {
		return nil, nil
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, BenefitHost+EpBenefitConfig, nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Agent-Type", "PromptCenter")
	signHuaweiRequest(req, nil, cred)

	client := hostbridge.Client(ctx, 20*time.Second)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("codearts benefit models failed: %w", errDo)
	}
	defer func() { _ = resp.Body.Close() }()

	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		// 半截 body 不能当完整响应交给解析层：网络问题会被误报成业务错误。
		return nil, fmt.Errorf("read benefit models response: %w", errRead)
	}
	if resp.StatusCode >= 400 {
		return nil, Classify(resp.StatusCode, string(body))
	}
	var envelope gatewayEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode benefit gateway config: %w", err)
	}
	if envelope.ErrorCode != "" && envelope.ErrorCode != "0000" {
		return nil, fmt.Errorf("benefit gateway %s: %s", envelope.ErrorCode, envelope.ErrorMsg)
	}
	var config struct {
		Models []struct {
			ModelID       string `json:"model_id"`
			ModelName     string `json:"model_name"`
			ContextWindow int    `json:"context_window"`
			MaxTokens     int    `json:"max_tokens"`
		} `json:"models"`
	}
	if err := json.Unmarshal(envelope.Result, &config); err != nil {
		return nil, fmt.Errorf("decode benefit model list: %w", err)
	}

	models := make([]Model, 0, len(config.Models))
	for _, item := range config.Models {
		id := strings.TrimSpace(item.ModelID)
		if id == "" {
			continue
		}
		contextWindow, maxTokens := item.ContextWindow, item.MaxTokens
		models = append(models, Model{
			ID:            id,
			Name:          core.FirstNonEmpty(item.ModelName, id),
			Description:   "CodeArts 每日免费福利额度模型",
			ContextWindow: contextWindow,
			MaxTokens:     capOutputTokens(maxTokens),
			SupportsTools: true,
			Benefit:       true,
		})
	}
	return models, nil
}

// maxOutputTokenCap 是 CodeArts 上游单次输出额度的硬顶。
//
// 实测：max_tokens 的**取值**参与上游预校验——65536 放行，65537 起整条请求
// 回 InferHub.001001005.400（与模型、提示词长度无关，是平台级校验）。目录里
// GLM-5.2 写 131072、deepseek-v4 写 393216，照抄进 /v1/models 客户端就会
// 整条请求被拒，所以目录与请求体两处都要夹。
const maxOutputTokenCap = 65536

// capOutputTokens 把目录自述的输出上限夹到上游硬顶；0 表示目录没给，原样保留。
func capOutputTokens(declared int) int {
	if declared > maxOutputTokenCap {
		return maxOutputTokenCap
	}
	return declared
}

// creditTier 是上游 credit[] 的一个计费档（按输入长度分段）。
type creditTier struct {
	InputFrom    *int   `json:"input_from"`
	Status       string `json:"status"`
	RatioDisplay string `json:"ratio_display"`
}

// baseCreditDisplay 取基础档的官方倍率文案。
//
// 上游按输入长度给多条档位（input_from 0 与 32001 各一条，-1 表示无上限），
// 而控制台的倍率列只有一格，取基础档与官网徽章一致。status 显式非 "0" 的档
// 跳过（缺字段当生效）；没有基础档时退回第一条可读档，而不是回空。文案原样
// 保留：ratio 与 ratio_display 不是一个量纲，不能彼此换算。
func baseCreditDisplay(tiers []creditTier) string {
	fallback := ""
	for _, tier := range tiers {
		if status := strings.TrimSpace(tier.Status); status != "" && status != "0" {
			continue
		}
		display := strings.TrimSpace(tier.RatioDisplay)
		if display == "" {
			continue
		}
		if tier.InputFrom == nil || *tier.InputFrom == 0 {
			return display
		}
		if fallback == "" {
			fallback = display
		}
	}
	return fallback
}

// builtinEntry 是 /v1/model/builtin 的 builtinModels[] 条目。
type builtinEntry struct {
	ModelID        string       `json:"model_id"`
	ModelName      string       `json:"model_name"`
	ModelDesc      string       `json:"model_desc"`
	Enable         *bool        `json:"enable"`
	SupportsImages bool         `json:"supports_images"`
	Credit         []creditTier `json:"credit"`
}

// builtinCatalog 兼容两代响应形态。
//
// 实测（2026-09-27）响应是 {"count":6,"builtinModels":[...]}。早期实现只认
// 顶层 models[]，于是每一轮都解析失败、静默回落内置清单——控制台长期显示
// 一份写死的旧目录。models[] 保留为兼容分支，不再作为主判据。
type builtinCatalog struct {
	BuiltinModels []builtinEntry `json:"builtinModels"`
	Models        []builtinEntry `json:"models"`
}

// cachedModels 返回上一次成功拉取的目录（无快照时为空）。
//
// 不保留编译期兜底：写死的 ID 在上游改名后会变成「客户端选得到、请求必报错」
// 的陷阱。落盘快照至少是上游自己下发过的清单。
func cachedModels() []Model {
	var models []Model
	if catalog.Load(catalogVendor, &models) {
		return models
	}
	return nil
}

// catalogVendor 是落盘快照的键。
const catalogVendor = "codearts"

// parseBuiltinModels 解析内置目录响应。
func parseBuiltinModels(body []byte) ([]Model, error) {
	var catalog builtinCatalog
	if err := json.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("decode builtin model catalog: %w", err)
	}
	entries := catalog.BuiltinModels
	if len(entries) == 0 {
		entries = catalog.Models
	}
	models := make([]Model, 0, len(entries))
	for _, entry := range entries {
		// enable 显式 false 才跳过（缺字段当可用）。
		if entry.Enable != nil && !*entry.Enable {
			continue
		}
		id := strings.TrimSpace(core.FirstNonEmpty(entry.ModelID, entry.ModelName))
		if id == "" {
			continue
		}
		// 内置目录不带上下文/输出上限，未知就留 0，由 core 层按默认值处理。
		contextWindow, maxTokens := 0, 0
		models = append(models, Model{
			ID:   id,
			Name: core.FirstNonEmpty(entry.ModelName, id),
			// 描述只认上游 model_desc：兜底清单也不编造文案，两条路径保持一致。
			Description:    entry.ModelDesc,
			ContextWindow:  contextWindow,
			MaxTokens:      capOutputTokens(maxTokens),
			SupportsTools:  true,
			SupportsImages: entry.SupportsImages,
			Credits:        baseCreditDisplay(entry.Credit),
		})
	}
	return models, nil
}

// FetchModels 尝试从上游拉取模型列表。
//
// 内置目录（/v1/model/builtin）是主判据：它给出模型名、展示名、图片能力与
// 官方计费倍率。它不带上限类数字，上下文与输出上限只能从兜底清单补位，
// 未知时不编造（保持 0，由 core 层决定兜底）。
func FetchModels(ctx context.Context, cred *Credential) ([]Model, error) {
	if cred == nil || cred.AccessKeyID == "" {
		return cachedModels(), nil
	}

	// 福利通道清单只在有凭证时拉取：它是「哪些模型能走每日免费额度」的唯一判据。
	benefitModels, errBenefit := FetchBenefitModels(ctx, cred)
	if errBenefit != nil {
		logger.Debug("codearts：拉取福利模型清单失败：%v", errBenefit)
		benefitModels = nil
	}

	body, errFetch := fetchBuiltinCatalog(ctx, cred)
	return modelsFromCatalog(body, errFetch, benefitModels), nil
}

// fetchBuiltinCatalog 拉内置目录的原始响应体。
func fetchBuiltinCatalog(ctx context.Context, cred *Credential) ([]byte, error) {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, SnapEngineApiHost+EpModelBuiltin, nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Agent-Type", "PromptCenter")
	signHuaweiRequest(req, nil, cred)

	client := hostbridge.Client(ctx, 15*time.Second)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &core.Failure{
			Status: resp.StatusCode,
			Kind:   core.ClassifyStatus(resp.StatusCode),
			Msg:    fmt.Sprintf("builtin catalog status %d", resp.StatusCode),
		}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// modelsFromCatalog 把目录响应落成模型清单：网络失败、非 200、解析失败、
// 空清单都回落落盘快照，但仍并入福利通道模型。
func modelsFromCatalog(body []byte, errFetch error, benefit []Model) []Model {
	fallback := func() []Model {
		// 凭证/权限类失败必须原样上报（返回空清单让宿主淘汰凭证），
		// 只有瞬时故障才拿落盘快照顶。
		if errFetch != nil && core.IsDefinitiveFailure(errFetch) {
			return nil
		}
		return mergeBenefitModels(cachedModels(), benefit)
	}
	if errFetch != nil {
		logger.Debug("codearts：拉取内置模型目录失败：%v", errFetch)
		return fallback()
	}
	models, errParse := parseBuiltinModels(body)
	if errParse != nil {
		logger.Debug("codearts：解析内置模型目录失败：%v", errParse)
		return fallback()
	}
	if len(models) == 0 {
		return fallback()
	}
	merged := mergeBenefitModels(models, benefit)
	// 成功的一轮落盘，供下一轮上游抖动时兜底。
	catalog.Save(catalogVendor, merged)
	return merged
}

// mergeBenefitModels 把福利通道模型并进清单，已存在的 ID 不重复添加。
//
// 比较按大小写归一：内置目录写 kimi-k2.6-VL、福利目录写 kimi-k2.6-vl，按字面
// 比较会把同一个模型注册成两条 ID——注销凭证只清掉一条，另一条停在 refcount 1
// 成为幽灵模型（issue #58）。保留先出现的写法（内置目录），注册前只在这里归一。
func mergeBenefitModels(base, benefit []Model) []Model {
	seen := make(map[string]bool, len(base))
	for _, model := range base {
		seen[strings.ToLower(model.ID)] = true
	}
	for _, model := range benefit {
		key := strings.ToLower(model.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		base = append(base, model)
	}
	return base
}
