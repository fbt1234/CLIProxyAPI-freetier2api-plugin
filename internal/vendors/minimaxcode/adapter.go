package minimaxcode

// 本文件把 MiniMax Code（国内版/国际版）适配成 core.Vendor。

import (
	"context"
	"strings"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

// adapter 是 core.Vendor 在 MiniMax Code 上的实现（每个区域一个实例）。
type adapter struct {
	*core.NativeAdapter[*Credential]
	region  Region
	baseURL string
	// workspace 是账号工作区模型目录缓存。挂在实例上而不是包级变量：
	// 同进程的多个 App 实例各自独立，缓存生命周期跟着实例走。
	workspace workspaceCache
}

// Instances 构造两个区域实例。
func Instances(env core.Env) []core.Vendor {
	return []core.Vendor{newInstance(env, RegionCN), newInstance(env, RegionGlobal)}
}

func newInstance(env core.Env, region Region) core.Vendor {
	inst := &adapter{region: region}
	inst.NativeAdapter = core.NewNativeAdapter(core.NativeSpec[*Credential]{
		Meta: core.Meta{VendorID: VendorIDFor(region), VendorName: VendorNameFor(region), VendorRegion: string(region)},
		Env:  env,
		Extract: func(c *core.Credential) (*Credential, bool) {
			native, ok := c.Native.(*Credential)
			return native, ok
		},
		ParseSeed: func(raw []byte, fileName string) (core.CredentialSeed, *Credential, error) {
			native, errParse := ParseCredential(raw, region)
			if errParse != nil {
				return core.CredentialSeed{}, nil, errParse
			}
			label := native.Label
			if label == "" {
				if native.Email != "" {
					label = native.Email
				} else if native.UserID != "" {
					label = VendorNameFor(region) + "-" + native.UserID
				} else {
					label = fileName
				}
			}
			uid := native.UserID
			if uid == "" {
				uid = core.FirstNonEmpty(native.Email, fileName)
			}
			return core.CredentialSeed{
				VendorID: VendorIDFor(region), Region: string(region), Label: label,
				FileID: core.FileIDFromFileName(fileName), UID: uid,
				Token: native.AccessToken, RefreshToken: native.RefreshToken,
				ExpiresAt: native.ExpiresAt, AuthMode: native.AuthMode,
			}, native, nil
		},
		RefreshNative: func(ctx context.Context, native *Credential) (core.NativeRefresh[*Credential], error) {
			updated, refreshed, errRefresh := RefreshCredential(ctx, native, inst.baseURL)
			if errRefresh != nil {
				return core.NativeRefresh[*Credential]{}, errRefresh
			}
			return core.NativeRefresh[*Credential]{
				Native: updated, Token: updated.AccessToken, RefreshToken: updated.RefreshToken,
				ExpiresAt: updated.ExpiresAt, Changed: refreshed,
			}, nil
		},
		MergeNative: func(original []byte, native *Credential) ([]byte, error) {
			return MergeStorageJSON(original, native)
		},
	})
	return inst
}

// Configure 解析供应商专属配置。
func (v *adapter) Configure(_ core.Settings, raw map[string]string) {
	if v.region == RegionGlobal {
		v.baseURL = strings.TrimSpace(raw["minimaxcode_global_base_url"])
		return
	}
	v.baseURL = strings.TrimSpace(raw["minimaxcode_cn_base_url"])
}

// Match 判断一份凭证是否属于本区域。
func (v *adapter) Match(fileName, provider string, raw map[string]any) bool {
	return LooksLikeCredential(raw, fileName, provider, v.region)
}

// ---- 模型 ----

// ModelsForAuth 返回当前账号上游工作区实时提供的模型清单。
func (v *adapter) ModelsForAuth(ctx context.Context, cred *core.Credential) ([]pluginapi.ModelInfo, error) {
	native, errNative := v.Native(cred)
	if errNative != nil {
		return nil, errNative
	}
	workspace, errFetch := fetchWorkspaceModels(ctx, native, v.baseURL)
	if errFetch != nil {
		return nil, errFetch
	}
	if len(workspace) == 0 {
		return nil, core.NewPluginError("minimax_config_empty", "upstream returned no MiniMax Code models", 502)
	}
	v.workspace.replace(native, v.baseURL, workspace)
	return mergeWorkspaceModels(nil, workspace), nil
}

// RefreshModels fetches the current account workspace directly from upstream.
func (v *adapter) RefreshModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	native, okNative := core.ProbeNativeCredential(v.Env, v.ID(), func(credential *core.Credential) (*Credential, bool) {
		native, errNative := v.Native(credential)
		return native, errNative == nil
	})
	if !okNative || native == nil {
		return nil, core.NewPluginError("minimax_credential_missing", "no usable MiniMax Code credential is available for model refresh", 404)
	}

	workspace, errFetch := fetchWorkspaceModels(ctx, native, v.baseURL)
	if errFetch != nil {
		return nil, errFetch
	}
	if len(workspace) == 0 {
		return nil, core.NewPluginError("minimax_config_empty", "upstream returned no MiniMax Code models", 502)
	}

	refreshed := mergeWorkspaceModels(nil, workspace)
	v.workspace.replace(native, v.baseURL, workspace)
	return refreshed, nil
}

// StaticModels uses an available account to fetch the current upstream catalog.
func (v *adapter) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	return v.RefreshModels(ctx)
}

// ---- 执行 ----

// Execute 执行一次非流式对话。
func (v *adapter) Execute(ctx context.Context, cred *core.Credential, req *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	native, errNative := v.Native(cred)
	if errNative != nil {
		return nil, errNative
	}
	payload, errChat := chat(ctx, native, req, v.baseURL, &v.workspace)
	if errChat != nil {
		return nil, errChat
	}
	return &pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: map[string][]string{"Content-Type": {core.ContentTypeJSON}},
	}, nil
}

// ExecuteStream 执行一次流式对话。
func (v *adapter) ExecuteStream(ctx context.Context, cred *core.Credential, req *core.ExecuteRequest, sink core.StreamSink) error {
	native, errNative := v.Native(cred)
	if errNative != nil {
		return errNative
	}
	errStream := chatStream(ctx, native, req, v.baseURL, func(chunk []byte) error {
		return sink.Emit(chunk)
	}, &v.workspace)
	if errStream != nil {
		return errStream
	}
	return nil
}

// ---- 额度与签到 ----

// Quota 查询账号额度。
func (v *adapter) Quota(ctx context.Context, cred *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
	native, errNative := v.Native(cred)
	if errNative != nil {
		return nil, errNative
	}
	return FetchQuota(ctx, native, v.baseURL)
}

// Checkin 执行一次签到。
func (v *adapter) Checkin(ctx context.Context, cred *core.Credential) (*core.CheckinResult, error) {
	native, errNative := v.Native(cred)
	if errNative != nil {
		return nil, errNative
	}
	return Checkin(ctx, native, v.baseURL)
}

// ---- 登录与续期 ----

// LoginStart 发起一次登录。
func (v *adapter) LoginStart(ctx context.Context, _ map[string]any) (*pluginapi.AuthLoginStartResponse, error) {
	return LoginStart(ctx, v.Env.Logins, v.region)
}

// LoginPoll 轮询一次登录状态。
func (v *adapter) LoginPoll(ctx context.Context, state string) (*pluginapi.AuthLoginPollResponse, error) {
	return LoginPoll(ctx, v.Env.Logins, state, v.baseURL)
}

func (v *adapter) SupportsCheckin() bool { return v.region == RegionGlobal }

// RunAllTasks 执行一键任务。minimaxcode 的活动福利只有签到这一条链路
// （每日签到 + 登录活跃上报都在 Checkin 里），因此一键任务只产出签到那一行。
func (v *adapter) RunAllTasks(ctx context.Context, cred *core.Credential) []core.AutoTaskResult {
	results := make([]core.AutoTaskResult, 0, 1)
	if row := core.CheckinAutoTask(ctx, v, cred); row != nil {
		results = append(results, *row)
	}
	return results
}

// RunTask 执行单条任务。
func (v *adapter) RunTask(ctx context.Context, cred *core.Credential, code string) (core.TaskRunResult, error) {
	if strings.TrimSpace(code) != core.AutoTaskCodeCheckin {
		return core.TaskRunResult{Status: "skipped", Message: "该供应商没有这条任务"}, nil
	}
	row := core.CheckinAutoTask(ctx, v, cred)
	if row == nil {
		return core.TaskRunResult{Status: "skipped", Message: "该账号不支持签到"}, nil
	}
	return core.TaskRunResult{Status: row.Status, Message: row.Message, Credit: row.Credit, Energy: row.Energy}, nil
}

// 编译期断言：适配器实际具备的供应商能力。
var (
	_ core.Vendor          = (*adapter)(nil)
	_ core.CheckinProvider = (*adapter)(nil)
	_ core.Configurable    = (*adapter)(nil)
	_ core.LoginProvider   = (*adapter)(nil)
	_ core.QuotaProvider   = (*adapter)(nil)
	_ core.ModelsProvider  = (*adapter)(nil)
	_ core.ModelRefresher  = (*adapter)(nil)
	_ core.TaskRunner      = (*adapter)(nil)
)
