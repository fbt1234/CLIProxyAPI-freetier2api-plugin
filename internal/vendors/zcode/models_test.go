package zcode

import (
	"testing"
)

func TestParseConfigModels(t *testing.T) {
	body := []byte(`{"code":0,"data":{"builtinModels":[
		{"modelId":"GLM-5.3","name":"GLM-5.3","contextWindow":1000000,"maxCompletionTokens":128000,
		 "reasoning":{"levels":{"low":{},"high":{}}}},
		{"modelId":"GLM-5.3-Flash","name":"GLM-5.3-Flash","contextWindow":1000000,"maxCompletionTokens":128000,
		 "capabilities":{"vision":true}}
	]}}`)
	models := parseConfigModels(body)
	if len(models) != 2 {
		t.Fatalf("models = %d, want 2", len(models))
	}
	if models[0].ID != "GLM-5.3" || !models[0].IsReasoning {
		t.Fatalf("unexpected first model: %+v", models[0])
	}
	if !models[1].SupportsImages {
		t.Fatalf("GLM-5.3-Flash 应支持图片: %+v", models[1])
	}
	if models[0].ContextWindow != 1000000 || models[0].MaxTokens != 128000 {
		t.Fatalf("元数据未解析: %+v", models[0])
	}
}

// TestMergeProviderModelsAddsNewIDs 锁定「两处清单取并集」：
// client/configs 没列的 ID 要从 CDN provider 配置里补进来。
func TestMergeProviderModelsAddsNewIDs(t *testing.T) {
	base := []Model{{ID: "GLM-5.3", Name: "GLM-5.3", ContextWindow: 1000000, MaxTokens: 128000, SupportsTools: true}}
	provider := []byte(`{"config":{
		"providerConfigRules":{
			"templateRules":[
				{"config":{"access":{"type":"zhipu-coding-plan-api-key"},"builtinModelIds":["GLM-5.4","GLM-5.3"]}},
				{"config":{"access":{"type":"api-key"},"builtinModelIds":["openai/gpt-6-astra"]}}
			],
			"providerRules":[{"config":{"access":{"type":"zhipu-coding-plan-api-key"},"builtinModelIds":["GLM-5.4","GLM-5.3-Flash"]}}]
		},
		"modelConfigRules":{"modelRules":[{"config":{
			"properties":{"contextWindow":1000000},
			"optionSpecs":{"maxOutputTokens":{"max":128000}}
		}}]}
	}}`)
	models := mergeProviderModels(base, provider)
	ids := map[string]Model{}
	for _, model := range models {
		ids[model.ID] = model
	}
	// 非本渠道套餐模板（api-key 那条）必须被跳过，否则会注册出调不通的模型。
	if len(models) != 3 {
		t.Fatalf("models = %+v, want 3（去重后、仅套餐模板）", models)
	}
	for _, model := range models {
		if model.ID == "openai/gpt-6-astra" {
			t.Fatalf("非套餐模板的模型不该并入: %+v", models)
		}
	}
	glm54, ok := ids["GLM-5.4"]
	if !ok {
		t.Fatalf("GLM-5.4 未并入: %+v", models)
	}
	if glm54.ContextWindow != 1000000 || glm54.MaxTokens != 128000 || !glm54.SupportsTools {
		t.Fatalf("通用规则元数据未应用: %+v", glm54)
	}
	// 已存在的条目保留 client/configs 的元数据，不被覆盖。
	if ids["GLM-5.3"].Name != "GLM-5.3" {
		t.Fatalf("已有条目被覆盖: %+v", ids["GLM-5.3"])
	}
}

// TestParseProviderConfigURL 验证能从 configs 里取出 provider 配置地址。
func TestParseProviderConfigURL(t *testing.T) {
	body := []byte(`{"data":{"configs":{"builtin_provider_config_json":"https://cdn.example/p.json"}}}`)
	if got := parseProviderConfigURL(body); got != "https://cdn.example/p.json" {
		t.Fatalf("url = %q", got)
	}
	if got := parseProviderConfigURL([]byte(`{}`)); got != "" {
		t.Fatalf("缺失时应为空，实际 %q", got)
	}
}
