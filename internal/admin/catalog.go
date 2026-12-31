// 本文件是模型目录（catalog）：静态清单缓存、别名、禁用集合、同名合并与刷新。
//
// 放在 admin 包内是因为它只服务于管理页与模型注册这条链：目录的写入全部
// 来自管理接口或注册回包，读写都要经过宿主 RPC 与 state.json，没有第二个
// 调用方。为此单开一个包只会让 admin 与它互相 import。
package admin

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"freetier2api-plugin/internal/logger"
	"freetier2api-plugin/internal/state"
)

// 模型目录（Catalog）管理模型的注册视图：禁用集合、别名、额外模型、
// 静态模型缓存与同名合并。
//
// 这些规则与传输层无关；管理接口只做请求解码与响应封装，规则全在这里。

// ModelSettings 是模型层关心的全局配置快照。
type ModelSettings struct {
	EnabledRealms  []string
	ExtraModels    []string
	DisabledModels []string
	// ContextWindowFor 返回额外模型的上下文窗口兜底（缺省 0 表示不填）。
	ContextWindowFor func(modelID string) int64
}

// Catalog 持有模型相关的进程级缓存。
type Catalog struct {
	store    *state.Store
	registry *core.Registry

	mu       sync.RWMutex
	settings ModelSettings
	disabled map[string]bool
	aliases  map[string]string
	// cached 是各供应商最近一次拿到的**官方 ID** 清单（控制台回读用）。
	cached map[string]cachedVendor

	// probing 记录正在进行中的按供应商探测（singleflight）。
	// probeMu 保护它；probeAt 是上次探测时间，用于 TTL 内不重复打上游。
	probeMu sync.Mutex
	probing map[string]chan struct{}
	probeAt map[string]time.Time

	// sweepMu protects shared catalog sweeps. Simultaneous callers with the
	// same vendor set and refresh mode wait for one result instead of duplicating
	// all upstream requests.
	sweepMu  sync.Mutex
	sweeps   map[string]*probeSweep
	probeSem chan struct{}
}

type probeSweep struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	complete bool
	results  map[string][]pluginapi.ModelInfo
	errs     map[string]error
}

// cachedVendor 是一个供应商的控制台回读缓存。
//
// 倍率（credits）与模型清单同属一次探测的结果，放在同一个条目里而不是
// 另开一张表：两者必须同进同退，分开存迟早出现「模型换了一批、倍率还是
// 上一批」的错配。
type cachedVendor struct {
	models []pluginapi.ModelInfo
	// credits 是官方模型 ID → 额度/费用倍率文案（如 "x0.05"、"免费"）。
	// 宿主契约 pluginapi.ModelInfo 没有这个字段，只能由供应商的
	// ConsoleModels 能力单独提供。
	credits map[string]string
	// fetchedAt 是这份清单的成功探测时刻。整轮注册/静态列表据此判断能否
	// 复用缓存：宿主启动时会连着调用 static 与 register，没有这层复用就是
	// 把同一批上游请求原样打两遍。
	fetchedAt time.Time
}

// New 创建 Catalog。
func NewCatalog(store *state.Store, registry *core.Registry) *Catalog {
	return &Catalog{
		store:    store,
		registry: registry,
		disabled: map[string]bool{},
		aliases:  map[string]string{},
		cached:   map[string]cachedVendor{},
		probing:  map[string]chan struct{}{},
		probeAt:  map[string]time.Time{},
		sweeps:   map[string]*probeSweep{},
		probeSem: make(chan struct{}, modelSweepConcurrency),
	}
}

// Configure 更新全局设置并重算禁用集合（配置声明 ∪ 状态记录）。
func (c *Catalog) Configure(settings ModelSettings) {
	snap := settings
	snap.ExtraModels = append([]string(nil), settings.ExtraModels...)
	snap.DisabledModels = append([]string(nil), settings.DisabledModels...)
	snap.EnabledRealms = append([]string(nil), settings.EnabledRealms...)
	c.mu.Lock()
	c.settings = snap
	c.mu.Unlock()
	c.reloadDisabled()
}

// ReloadFromState 用状态快照重算禁用集合与别名表。
func (c *Catalog) ReloadFromState(snapshot state.State) {
	c.mu.Lock()
	c.reloadAliasesLocked(snapshot.ModelAliases)
	c.mu.Unlock()
	c.reloadDisabledWith(snapshot.DisabledModels)
}

// RefreshFromState 直接读取存储快照并重算。
func (c *Catalog) RefreshFromState() {
	if c.store == nil {
		return
	}
	c.ReloadFromState(c.store.Snapshot())
}

func (c *Catalog) reloadDisabled() {
	if c.store == nil {
		c.reloadDisabledWith(nil)
		return
	}
	c.reloadDisabledWith(c.store.Snapshot().DisabledModels)
}

func (c *Catalog) reloadDisabledWith(stateDisabled []string) {
	c.mu.Lock()
	merged := make([]string, 0, len(c.settings.DisabledModels)+len(stateDisabled))
	merged = append(merged, c.settings.DisabledModels...)
	merged = append(merged, stateDisabled...)
	set := make(map[string]bool, len(merged)*2)
	for _, item := range merged {
		for _, key := range c.ExpandKeys(item) {
			if key != "" {
				set[key] = true
			}
		}
	}
	c.disabled = set
	c.mu.Unlock()
}

// RealmEnabled 报告区域是否启用（空区域视为启用）。
func (c *Catalog) RealmEnabled(region string) bool {
	c.mu.RLock()
	enabled := append([]string(nil), c.settings.EnabledRealms...)
	c.mu.RUnlock()
	return core.RealmEnabled(enabled, region)
}

// ExpandKeys 把模型标识展开成查询键。
//
//   - 裸名：原样返回（对所有供应商生效）；
//   - 供应商 ID / 拆分前的旧 ID 前缀：规范成它对应的实例 vendorKey；
//   - 区域别名：展开成该区域每家供应商的 vendorKey。
//
// 旧 ID 的展开是「拆实例后存量配置不失效」的关键：用户写的 zcode:GLM-5.3
// 会落到 zcodeglobal:GLM-5.3，无需手工迁移。
func (c *Catalog) ExpandKeys(modelID string) []string {
	trimmed := strings.TrimSpace(modelID)
	if trimmed == "" {
		return nil
	}
	prefix, bare := c.registry.SplitModelID(trimmed)
	if prefix == "" {
		return []string{bare}
	}
	ids := c.registry.VendorIDsForPrefix(prefix)
	if len(ids) == 0 {
		return []string{bare}
	}
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, c.registry.ModelKeyFor(id, bare))
	}
	return keys
}

// ExpandDisabledList 展开配置里的禁用项并稳定排序。
func (c *Catalog) ExpandDisabledList(items []string) []string {
	set := make(map[string]bool, len(items)*2)
	for _, item := range items {
		for _, key := range c.ExpandKeys(item) {
			if key != "" {
				set[key] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// IsDisabled 判断某供应商下的模型是否被禁用。
//
// **只对当前清单里存在的模型生效**：禁用键由某个官方 ID 派生（`vendor:id`），
// 供应商换掉对外 ID 后旧键就指向一个不存在的模型。若不加这一步，旧键会把
// 同名的新模型误判成已禁用——真实事故：Qoder 从上游 key 改为规范化 slug 后，
// 遗留的 `qodercn:dfmodel` 让新的 `deepseek-flash` 报「model is disabled」。
//
// 刻意**不删除**状态里的旧键：清单可能因为探测失败而暂时拿不到，删除会让
// 用户配置永久丢失。保留它们只让判定失效，清单恢复后自动重新生效。
func (c *Catalog) IsDisabled(vendorID, modelID string) bool {
	bare := strings.TrimSpace(modelID)
	if bare == "" {
		return false
	}
	if prefix, rest := c.registry.SplitModelID(bare); prefix != "" {
		if !c.prefixCoversVendor(prefix, vendorID) {
			return false
		}
		bare = rest
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.disabled[bare] && !c.disabled[c.registry.ModelKeyFor(vendorID, bare)] {
		return false
	}
	return c.registeredLocked(vendorID, bare)
}

// registeredLocked 报告某供应商的当前清单里是否还有这个官方 ID。
//
// 清单为空表示还没拉到（冷启动或探测失败），此时无从判定「模型已消失」，
// 按「存在」处理——一次网络抖动不能改变鉴权语义。调用方须持有读锁。
func (c *Catalog) registeredLocked(vendorID, modelID string) bool {
	models := c.cached[vendorID].models
	if len(models) == 0 {
		return true
	}
	for _, model := range models {
		if strings.EqualFold(strings.TrimSpace(model.ID), modelID) {
			return true
		}
	}
	return false
}

// prefixCoversVendor 报告限定前缀是否覆盖该供应商实例。
//
// 前缀可能写成区域别名（cn:model 对区域内每家都成立），因此不能用
// 「解析成唯一实例」判定，否则同区域除首家外的实例都会被漏判。
func (c *Catalog) prefixCoversVendor(prefix, vendorID string) bool {
	vendorID = strings.ToLower(strings.TrimSpace(vendorID))
	for _, id := range c.registry.VendorIDsForPrefix(prefix) {
		if id == vendorID {
			return true
		}
	}
	return false
}

// FilterForVendor 剔除某供应商下被禁用的模型。
func (c *Catalog) FilterForVendor(vendorID string, models []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	out := make([]pluginapi.ModelInfo, 0, len(models))
	for _, model := range models {
		if c.IsDisabled(vendorID, model.ID) {
			continue
		}
		out = append(out, model)
	}
	return out
}

// SetDisabled 批量设置禁用状态，落盘并返回归一后的清单。
func (c *Catalog) SetDisabled(targets []string, disabled bool) []string {
	normalized := make([]string, 0, len(targets))
	for _, target := range targets {
		normalized = append(normalized, c.ExpandKeys(target)...)
	}
	if c.store == nil {
		return normalized
	}
	var next []string
	c.store.Mutate(func(s *state.State) {
		current := make(map[string]bool, len(s.DisabledModels))
		for _, id := range s.DisabledModels {
			current[strings.TrimSpace(id)] = true
		}
		for _, key := range normalized {
			if key == "" {
				continue
			}
			if disabled {
				current[key] = true
			} else {
				delete(current, key)
			}
		}
		next = make([]string, 0, len(current))
		for id := range current {
			next = append(next, id)
		}
		sort.Strings(next)
		s.DisabledModels = next
		s.RestartPending = true
	})
	c.reloadDisabledWith(next)
	return next
}

// RestartPending 报告是否存在待宿主重载的模型变更。
func (c *Catalog) RestartPending() bool {
	if c.store == nil {
		return false
	}
	return c.store.Snapshot().RestartPending
}

// ClearRestartPending 在宿主重建模型注册表后清除待生效标记。
func (c *Catalog) ClearRestartPending() {
	if c.store == nil {
		return
	}
	if !c.store.Snapshot().RestartPending {
		return
	}
	c.store.Mutate(func(s *state.State) { s.RestartPending = false })
}

// CacheStatic 记录某供应商的官方模型清单（控制台回读用）。
//
// 允许写空清单：调用方用空值表达「显式清空」，`registeredLocked` 也依赖
// 「空清单 = 未知」的保守语义。**探测回包不要用它**，改用 CacheProbedModels。
//
// 倍率是探测产物，随清单一起清空：新的清单还没配到倍率时，留着上一批的
// 倍率只会张冠李戴。
func (c *Catalog) CacheStatic(vendorID string, models []pluginapi.ModelInfo) {
	c.mu.Lock()
	c.cached[vendorID] = cachedVendor{models: append([]pluginapi.ModelInfo(nil), models...)}
	c.mu.Unlock()
}

// CacheProbedModels 记录一次探测得到的官方清单（含倍率）并落盘。
//
// 探测失败（上游抖动、凭证暂不可用、免费层改名导致过滤后为空）与「模型真的
// 全部下线」在回包上无法区分，而前者远比后者常见：一次瞬时 401 让整家供应商
// 从控制台消失，是实际发生过的事故。因此空结果只记日志、不动缓存。
//
// 落盘后插件重载（宿主重启/重装）可由 LoadCachedState 回灌，控制台不必再等
// 一轮上游探测。批量探测（StaticModels / RefreshFromUpstream）改用 cacheProbed，
// 在整轮结束时统一落盘一次。
//
// 返回是否写入了缓存。
func (c *Catalog) CacheProbedModels(vendorID string, models []pluginapi.ModelInfo) bool {
	if !c.cacheProbed(vendorID, models) {
		return false
	}
	c.persistProbed()
	return true
}

// cacheProbed 只更新内存缓存，由调用方决定何时落盘。
//
// 倍率与清单在这里一起写：两者都是同一次探测的产物，共用一个条目就不会
// 出现「清单是新的、倍率还是上一批」的错配。
func (c *Catalog) cacheProbed(vendorID string, models []pluginapi.ModelInfo) bool {
	if len(models) == 0 {
		logger.Info("模型：%s 探测返回 0 个模型，保留已缓存的 %d 个",
			vendorID, len(c.Registered(vendorID)))
		return false
	}
	// 先取倍率再进临界区：ModelCredits 由供应商实现，持 Catalog 锁调用它
	// 等于把两把锁嵌套在一起，属于可避免的死锁风险。
	credits := c.creditsFromProvider(vendorID)
	c.mu.Lock()
	c.cached[vendorID] = cachedVendor{
		models:    append([]pluginapi.ModelInfo(nil), models...),
		credits:   credits,
		fetchedAt: time.Now(),
	}
	c.mu.Unlock()
	return true
}

// cacheFresh 报告某供应商的缓存是否在 ttl 内且非空。
//
// 只看成功探测的时间点：失败不刷新 fetchedAt，因此失败后下一次调用仍会重试，
// 不会被「刚失败过」的缓存挡住（失败冷却由 probeAt 单独负责）。
func (c *Catalog) cacheFresh(vendorID string, ttl time.Duration) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry := c.cached[vendorID]
	if len(entry.models) == 0 || entry.fetchedAt.IsZero() {
		return false
	}
	return time.Since(entry.fetchedAt) < ttl
}

// creditsFromProvider 读取供应商自报的倍率表（官方模型 ID → 文案）。
//
// 只有实现了 CreditsProvider 的供应商才有倍率；宿主契约里没有这个字段，
// 因此不能从 models 里推。空值不写入，避免把「没提供」当成「免费」。
// 倍率的归一化（FormatRate）由各供应商在自己那层完成，这里只做去空格，
// 不再二次格式化——否则「0」这类合法值会被反复改写。
// 调用方必须在 Catalog 写锁之外调用。
func (c *Catalog) creditsFromProvider(vendorID string) map[string]string {
	vendor, okVendor := c.registry.ByID(vendorID)
	if !okVendor {
		return nil
	}
	provider, okProvider := core.As[core.CreditsProvider](vendor)
	if !okProvider {
		return nil
	}
	credits := make(map[string]string)
	for id, value := range provider.ModelCredits() {
		id = strings.TrimSpace(id)
		value = strings.TrimSpace(value)
		if id != "" && value != "" {
			credits[id] = value
		}
	}
	if len(credits) == 0 {
		return nil
	}
	return credits
}

// persistProbed 把当前清单写入 state.json（内容未变则不写）。
//
// 宿主加载 N 个凭证会调 N 次 model.for_auth，无脑落盘会把一次启动放大成十几次
// state.json 写入。比较在锁外读完快照后完成，只在确实变化时才进 Mutate。
func (c *Catalog) persistProbed() {
	if c.store == nil {
		return
	}
	flat := c.CachedState()
	if len(flat) == 0 || equalCachedModels(c.store.Snapshot().Models, flat) {
		return
	}
	now := time.Now().Format(time.RFC3339)
	c.store.Mutate(func(s *state.State) {
		s.Models = flat
		s.ModelsFetchedAt = now
	})
}

// equalCachedModels 比较两份清单是否等价（忽略顺序）。
func equalCachedModels(a, b []core.CachedModel) bool {
	if len(a) != len(b) {
		return false
	}
	type key struct{ vendor, id string }
	index := make(map[key]core.CachedModel, len(a))
	for _, item := range a {
		index[key{item.VendorID, item.ID}] = item
	}
	for _, item := range b {
		prev, ok := index[key{item.VendorID, item.ID}]
		if !ok || prev.Name != item.Name || prev.Description != item.Description ||
			prev.Realm != item.Realm || prev.ContextLength != item.ContextLength ||
			prev.MaxOutputTokens != item.MaxOutputTokens ||
			!slices.Equal(prev.Efforts, item.Efforts) ||
			prev.DefaultEffort != item.DefaultEffort ||
			prev.DynamicAllowed != item.DynamicAllowed ||
			prev.SupportsImages != item.SupportsImages ||
			prev.SupportsTool != item.SupportsTool ||
			prev.CanDisableThink != item.CanDisableThink ||
			prev.OnlyReasoning != item.OnlyReasoning ||
			prev.Credits != item.Credits {
			return false
		}
	}
	return true
}

// Registered 返回某供应商最近一次的官方模型清单。
func (c *Catalog) Registered(vendorID string) []pluginapi.ModelInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]pluginapi.ModelInfo(nil), c.cached[vendorID].models...)
}

const (
	// modelCatalogTTL is the default age limit for a successful upstream model
	// catalog. Explicit user refreshes bypass it.
	modelCatalogTTL = 3 * time.Minute
	// modelProbeTTL 是补探测失败后的冷却时间：这段时间内不再重复打上游，
	// 避免页面反复刷新把一次失败放大成上游压力。成功不设冷却。
	modelProbeTTL = 30 * time.Second
	// modelProbeTimeout 是补探测自身的上游调用上限。
	modelProbeTimeout = 30 * time.Second
	// modelProbeStaleTTL shares the catalog freshness window. Manual refresh
	// bypasses this cache when an immediate upstream check is needed.
	modelProbeStaleTTL = modelCatalogTTL
)

// EnsureModels 在缓存为空时为某供应商触发一次补探测（不等待完成）。
//
// 为什么需要这一步：控制台清单只读这里的内存缓存，而它只在探测类路径写入。
// 宿主加载凭证走的是 model.for_auth，插件重启后若 static 探测还没跑完，页面
// 就会整家供应商缺模型——表现为「有时有、有时没有」。这里在缓存为空时主动补
// 一次，并用 singleflight + 冷却保证一次页面加载最多发起一次上游请求。
//
// 只启动不等待：调用方在收集完所有供应商后再统一 WaitProbes，避免逐个
// 串行等待把页面拖慢成 N 倍的上游延迟。
func (c *Catalog) EnsureModels(vendor core.Vendor) {
	vendorID := vendor.ID()
	// 缓存还在保鲜期内就不打扰上游；过期（包括「从 state.json 恢复、没有
	// fetchedAt」的条目）则重拉一次，避免活动模型下架后仍留在控制台。
	if c.cacheFresh(vendorID, modelProbeStaleTTL) {
		return
	}

	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	if c.probing[vendorID] != nil {
		return
	}
	if last, ok := c.probeAt[vendorID]; ok && time.Since(last) < modelProbeTTL {
		return
	}
	pending := make(chan struct{})
	c.probing[vendorID] = pending
	go c.probeVendor(vendor, pending, true)
}

// WaitProbes 等待所有进行中的补探测，最多等 timeout。
//
// 超时后探测仍在后台跑完并写缓存，下一次刷新即可看到。
func (c *Catalog) WaitProbes(timeout time.Duration) {
	c.probeMu.Lock()
	pending := make([]chan struct{}, 0, len(c.probing))
	for _, done := range c.probing {
		pending = append(pending, done)
	}
	c.probeMu.Unlock()
	if len(pending) == 0 {
		return
	}
	deadline := time.After(timeout)
	for _, done := range pending {
		select {
		case <-done:
		case <-deadline:
			return
		}
	}
}

// ProbesRunning 返回当前进行中的补探测数量。
func (c *Catalog) ProbesRunning() int {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	return len(c.probing)
}

// probeVendor 在后台拉一次供应商清单并写入控制台缓存。
//
// 用后台 context 而不是管理请求的 context：页面刷新会取消管理 RPC，
// 探测不该因此半途而废（同一类问题见额度查询）。
//
// 冷却只对失败打点：成功后再来一次补探测应当照常进行，否则一次成功会
// 把接下来 30 秒的补探测全部挡掉。
func (c *Catalog) probeVendor(vendor core.Vendor, done chan struct{}, force bool) {
	vendorID := vendor.ID()
	ctx, cancel := context.WithTimeout(context.Background(), modelProbeTimeout)
	var models []pluginapi.ModelInfo
	var errModels error
	select {
	case c.probeSem <- struct{}{}:
		models, errModels = c.probeModels(ctx, vendor, force)
		<-c.probeSem
	case <-ctx.Done():
		errModels = ctx.Err()
	}
	cancel()

	wrote := false
	if errModels != nil {
		logger.Info("模型：%s 控制台探测失败：%v", vendorID, errModels)
	} else {
		wrote = c.CacheProbedModels(vendorID, models)
		if wrote {
			logger.Info("模型：%s 控制台探测已缓存 %d 个模型", vendorID, len(models))
		}
	}

	c.probeMu.Lock()
	if c.probing[vendorID] == done {
		delete(c.probing, vendorID)
	}
	if wrote {
		delete(c.probeAt, vendorID)
	} else {
		c.probeAt[vendorID] = time.Now()
	}
	c.probeMu.Unlock()
	close(done)
}

// LoadCachedState 从 state.json 恢复全部供应商的模型缓存，并通知供应商预热。
//
// 已下线供应商的条目直接丢弃：缓存是按 vendor_id 落盘的，供应商被移除后
// 这些条目再也没有读取方，留着只会随 CachedState 一轮轮写回 state.json，
// 让控制台与配置里长期挂着一批不存在的模型。
func (c *Catalog) LoadCachedState(cached []core.CachedModel) {
	entries := map[string]cachedVendor{}
	for _, item := range cached {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		vendorID := cachedVendorID(item)
		if _, okVendor := c.registry.ByID(vendorID); !okVendor {
			continue
		}
		entry := entries[vendorID]
		// 复用注册转换，能力字段（图片、工具、参数）与实时探测保持同一来源；
		// 手工拼 ModelInfo 会漏掉 SupportedInputModalities / SupportedParameters，
		// 重启后到下一轮探测成功前，控制台会显示成「不支持」。
		model := core.ModelInfoToPluginAPI(vendorID, core.ModelDescriptor{
			ID:                 item.ID,
			Name:               item.Name,
			Description:        item.Description,
			ContextLength:      item.ContextLength,
			MaxOutputTokens:    item.MaxOutputTokens,
			DynamicAllowed:     item.DynamicAllowed,
			SupportsImages:     item.SupportsImages,
			SupportsTools:      item.SupportsTool,
			CanDisableThinking: item.CanDisableThink,
		})
		model.Thinking = thinkingFromCached(item)
		entry.models = append(entry.models, model)
		// 倍率在写入缓存前已由供应商归一化（cacheProbed → creditsFromProvider），
		// 这里原样还原即可；再格式化一次会把 0.00X 之类的合法值重新解释。
		if rate := strings.TrimSpace(item.Credits); rate != "" {
			if entry.credits == nil {
				entry.credits = map[string]string{}
			}
			entry.credits[item.ID] = rate
		}
		entries[vendorID] = entry
	}
	c.mu.Lock()
	for vendorID, entry := range entries {
		c.cached[vendorID] = entry
	}
	c.mu.Unlock()

	for _, vendor := range c.registry.Vendors() {
		loader, okLoader := core.As[core.ModelCacheLoader](vendor)
		if !okLoader {
			continue
		}
		loader.LoadModelCache(cachedForVendor(cached, vendor.ID()))
	}
}

// CachedState 把当前各供应商的模型缓存拍平成 state.json 结构。
func (c *Catalog) CachedState() []core.CachedModel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]core.CachedModel, 0, 64)
	for vendorID, entry := range c.cached {
		for _, model := range entry.models {
			cachedModel := core.CachedModel{
				VendorID: vendorID, ID: model.ID, Name: model.Name,
				Description: model.Description, ContextLength: model.ContextLength,
				MaxOutputTokens: model.MaxCompletionTokens,
				Credits:         entry.credits[model.ID],
			}
			if vendor, okVendor := c.registry.ByID(vendorID); okVendor {
				cachedModel.Realm = vendor.Region()
			}
			if model.Thinking != nil {
				cachedModel.Efforts = append([]string(nil), model.Thinking.Levels...)
				cachedModel.DynamicAllowed = model.Thinking.DynamicAllowed
				cachedModel.CanDisableThink = model.Thinking.ZeroAllowed
				if len(model.Thinking.Levels) > 0 {
					cachedModel.DefaultEffort = model.Thinking.Levels[0]
				}
			}
			cachedModel.SupportsImages = core.ModelSupportsImages(model)
			cachedModel.SupportsTool = core.ModelSupportsTools(model)
			out = append(out, cachedModel)
		}
	}
	return out
}

// CreditsFor 返回某供应商某官方模型的倍率文案；未知时返回空串。
func (c *Catalog) CreditsFor(vendorID, modelID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cached[vendorID].credits[strings.TrimSpace(modelID)]
}

// cachedVendorID 解析缓存条目的归属供应商。
//
// 旧状态没有 vendor_id：当时只有 WorkBuddy 写模型缓存，按 realm 回填。
func cachedVendorID(item core.CachedModel) string {
	if vendorID := strings.TrimSpace(item.VendorID); vendorID != "" {
		return vendorID
	}
	if item.Realm == "global" {
		return "workbuddyglobal"
	}
	return "workbuddycn"
}

func cachedForVendor(cached []core.CachedModel, vendorID string) []core.CachedModel {
	out := make([]core.CachedModel, 0, len(cached))
	for _, item := range cached {
		id := item.VendorID
		if id == "" {
			switch item.Realm {
			case "global":
				id = "workbuddyglobal"
			default:
				id = "workbuddycn"
			}
		}
		if id == vendorID {
			out = append(out, item)
		}
	}
	return out
}

func thinkingFromCached(item core.CachedModel) *pluginapi.ThinkingSupport {
	if len(item.Efforts) == 0 && item.DefaultEffort == "" && !item.DynamicAllowed && !item.CanDisableThink {
		return nil
	}
	return &pluginapi.ThinkingSupport{
		Levels:         append([]string(nil), item.Efforts...),
		DynamicAllowed: item.DynamicAllowed || item.DefaultEffort != "",
		ZeroAllowed:    item.CanDisableThink,
	}
}

// aliasScopedKey 是别名表的键：<vendorID>:<官方模型 ID>。
func aliasScopedKey(vendorID, modelID string) string {
	return strings.ToLower(strings.TrimSpace(vendorID)) + ":" + strings.TrimSpace(modelID)
}

// canonicalAliasKey 把别名键里的旧前缀改写成现役实例 ID。
//
// 拆实例后旧 vendorID 从注册表消失，存量别名键 <旧ID>:<模型> 若不改写，
// AliasFor / ResolveOutboundModel 按现役 ID 索引就永远读不到（用户设置
// 静默失效），SetAlias 也清不掉它。区域别名对应多个实例、无法归一，原样保留。
func (c *Catalog) canonicalAliasKey(key string) string {
	key = strings.TrimSpace(key)
	prefix, bare := c.registry.SplitModelID(key)
	if prefix == "" {
		return key
	}
	ids := c.registry.VendorIDsForPrefix(prefix)
	if len(ids) != 1 {
		return key
	}
	return aliasScopedKey(ids[0], bare)
}

func (c *Catalog) reloadAliasesLocked(aliases map[string]string) {
	next := make(map[string]string, len(aliases))
	for key, alias := range aliases {
		trimmedKey := c.canonicalAliasKey(key)
		trimmedAlias := strings.TrimSpace(alias)
		if trimmedKey == "" || trimmedAlias == "" {
			continue
		}
		next[trimmedKey] = trimmedAlias
	}
	c.aliases = next
}

// AliasFor 返回某供应商某模型设置的别名；未设置时返回空串。
func (c *Catalog) AliasFor(vendorID, modelID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.aliases[aliasScopedKey(vendorID, modelID)]
}

// ApplyAliases 给某供应商的模型清单换上别名（对外 ID）。
func (c *Catalog) ApplyAliases(vendorID string, models []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(models) == 0 {
		return models
	}
	prefix := strings.ToLower(strings.TrimSpace(vendorID)) + ":"
	// 撞车判定用**本次入参清单**构造的 ID 集合：registeredLocked 对缓存为空
	// 的供应商会把任何名字判成「已存在」，导致标识被整体放弃——同一份清单
	// 里有的带标识、有的不带，恰好复活本特性要消除的歧义。
	present := make(map[string]bool, len(models))
	for _, model := range models {
		present[strings.ToLower(strings.TrimSpace(model.ID))] = true
	}
	out := make([]pluginapi.ModelInfo, 0, len(models))
	for _, model := range models {
		bare := strings.TrimSpace(model.ID)
		manual := c.aliases[prefix+bare]
		tagged := c.taggedModelID(vendorID, bare)
		switch {
		// 手动别名与同渠道**其它模型**的官方 ID 撞车时放弃改名（第二分支）：
		// 保存时已经拦过一次，这里兜的是「别名先存、清单后变」——上游新增了
		// 一个与旧别名同名的模型。宁可这个模型暂时没别名，也不能让它把另一个
		// 模型的路由挤掉。
		case manual != "" && (strings.EqualFold(manual, bare) || !present[strings.ToLower(manual)]):
			model.ID = manual
			model.Name = manual
			model.DisplayName = manual
		case manual != "":
			logger.Info("模型：%s 的别名 %q 与同渠道其它模型 ID 撞车，本次不生效", bare, manual)
		case tagged != "" && !present[strings.ToLower(tagged)]:
			// 自动渠道标识不覆盖：手动别名优先；tag 后的名字撞上**同供应商
			// 清单里的其他模型**时放弃标识（防路由歧义；跨供应商本就不合并）。
			model.ID = tagged
			model.Name = tagged
			model.DisplayName = tagged
		}
		out = append(out, model)
	}
	return out
}

// taggedModelID 给模型 ID 加固定的渠道前缀。
//
// 前缀写死为「供应商-模型」，不可配置：同名模型在不同渠道下必须天然可区分，
// 否则客户端最终命中哪个渠道取决于清单顺序。标识统一按**供应商**生成
// （不同账号之间不区分）：zcode 的 GLM-5.3 无论几个账号对外都是 zcode-GLM-5.3。
func (c *Catalog) taggedModelID(vendorID, modelID string) string {
	vendorID = strings.TrimSpace(vendorID)
	modelID = strings.TrimSpace(modelID)
	if vendorID == "" || modelID == "" {
		return ""
	}
	return vendorID + "-" + modelID
}

// ResolveOutboundModel 把客户端请求的模型名还原成上游的官方 ID。
//
// 只有**指向当前注册模型**的别名才生效。供应商换掉对外 ID 后（Qoder 从上游
// key 改为规范化 slug），旧别名会指向一个不存在的 ID；照样还原会让后续的
// 禁用判定与出站都落在那个陈旧 ID 上，表现为「列表里启用、调用却报已禁用」。
//
// 与 IsDisabled 同理，这里不删除旧别名：清单可能因为探测失败而暂时拿不到，
// 删掉会让用户配置永久丢失。忽略它即可，清单恢复后自动生效。
func (c *Catalog) ResolveOutboundModel(vendorID, model string) string {
	requested := strings.TrimSpace(model)
	if requested == "" {
		return model
	}
	prefix := strings.ToLower(strings.TrimSpace(vendorID)) + ":"
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key, alias := range c.aliases {
		if !strings.EqualFold(alias, requested) || !strings.HasPrefix(key, prefix) {
			continue
		}
		bare := strings.TrimPrefix(key, prefix)
		if c.registeredLocked(vendorID, bare) {
			return bare
		}
		logger.Debug("模型：忽略别名 %q → %q（%s 已不再注册该模型）", alias, bare, vendorID)
	}
	// 自动渠道标识的还原：prefix / suffix **两种形态都试**（不依赖当前模式）。
	// 模式切换后（如 prefix→off/suffix）宿主注册表仍是旧名字，客户端手里的
	// 旧标识请求必须仍能还原，否则带标识的名字会直通上游报 invalid model。
	for _, bare := range c.untagModelID(vendorID, requested) {
		if c.registeredLocked(vendorID, bare) {
			return bare
		}
	}
	return model
}

// untagModelID 尝试把带渠道标识的模型 ID 还原成官方 ID，返回全部候选
// （prefix 剥离与 suffix 剥离各一个；都不匹配返回空）。
func (c *Catalog) untagModelID(vendorID, requested string) []string {
	vendorLower := strings.ToLower(strings.TrimSpace(vendorID))
	requestedLower := strings.ToLower(requested)
	var out []string
	if lead := vendorLower + "-"; strings.HasPrefix(requestedLower, lead) && len(requested) > len(lead) {
		out = append(out, requested[len(lead):])
	}
	if tail := "-" + vendorLower; strings.HasSuffix(requestedLower, tail) && len(requested) > len(tail) {
		out = append(out, requested[:len(requested)-len(tail)])
	}
	return out
}

// SetAlias 设置或清除某模型的别名。
//
// 同一供应商内别名唯一：写入时清掉占用同名别名的旧模型，否则反查会命中两条。
// 落盘时顺带把旧前缀键改写成现役键，旧配置自然迁移，不会留下清不掉的残留。
// AliasConflicts 报告 alias 是否与**同渠道其它模型**的对外 ID 撞车，返回撞上的那个 ID。
//
// 为什么必须拦：别名在 ApplyAliases 里是**无条件覆盖** model.ID 的，而
// ResolveOutboundModel 解析请求时又先查别名表、命中就直接还原成 bare。于是
// 「把 A 的别名设成 B 的官方 ID」会让客户端请求 B 时被转发到 A 的上游模型，
// B 在清单里还挂着却永远不可达——正是渠道标识要消除的那种歧义。
//
// 比对范围含两类对外 ID：
//   - 其它模型的官方 ID（cached 里存的就是未过滤、未换别名的原始清单）；
//   - 其它模型自动渠道标识后的名字（vendor-model）。
//
// 目标模型自身（bare 及其当前别名）不算冲突，否则重复保存同一个别名会被自己挡住。
func (c *Catalog) AliasConflicts(vendorID, bare, alias string) string {
	vendorID = strings.TrimSpace(vendorID)
	bare = strings.TrimSpace(bare)
	alias = strings.TrimSpace(alias)
	if vendorID == "" || bare == "" || alias == "" {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	currentAlias := strings.TrimSpace(c.aliases[aliasScopedKey(vendorID, bare)])
	for _, model := range c.cached[vendorID].models {
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		// 目标模型自己：官方 ID 与它现在的别名都跳过。
		if strings.EqualFold(id, bare) || (currentAlias != "" && strings.EqualFold(id, currentAlias)) {
			continue
		}
		if strings.EqualFold(id, alias) || strings.EqualFold(c.taggedModelID(vendorID, id), alias) {
			return id
		}
	}
	return ""
}

func (c *Catalog) SetAlias(vendorID, bare, alias string) {
	if c.store == nil {
		return
	}
	scoped := aliasScopedKey(vendorID, bare)
	alias = strings.TrimSpace(alias)
	var next map[string]string
	c.store.Mutate(func(s *state.State) {
		next = make(map[string]string, len(s.ModelAliases)+1)
		for key, value := range s.ModelAliases {
			next[c.canonicalAliasKey(key)] = value
		}
		s.RestartPending = true
		if alias == "" {
			delete(next, scoped)
		} else {
			prefix := strings.ToLower(strings.TrimSpace(vendorID)) + ":"
			for existing, existingAlias := range next {
				if existing != scoped && strings.EqualFold(existingAlias, alias) && strings.HasPrefix(existing, prefix) {
					delete(next, existing)
				}
			}
			next[scoped] = alias
		}
		s.ModelAliases = next
	})
	c.mu.Lock()
	c.reloadAliasesLocked(next)
	c.mu.Unlock()
}

// VendorForAliasScope 解析 <vendor>:<model> 形式，供管理接口校验。
//
// 返回的是**现役实例 ID**（旧前缀唯一对应一个实例时归一）：别名键必须与
// AliasFor / ResolveOutboundModel 的索引键一致，否则出现「设置成功却读不回
// 来」。区域别名对应多家供应商、无法归一，返回空由接口拒绝。
func (c *Catalog) VendorForAliasScope(scope string) (string, string) {
	prefix, bare := c.registry.SplitModelID(strings.TrimSpace(scope))
	ids := c.registry.VendorIDsForPrefix(prefix)
	if len(ids) != 1 {
		return "", ""
	}
	return ids[0], bare
}

// 整轮探测的并发与复用参数。
const (
	// modelSweepConcurrency 是一轮里同时在跑的供应商探测数。
	//
	// 串行探测的耗时是各供应商延迟之和：八家 × 每家一两秒，宿主注册就要卡
	// 十几秒，控制台「读取模型清单」看起来像卡死。并发四路把总耗时压到最慢
	// 那家的量级，又不至于同时把上游打满。
	modelSweepConcurrency = 4
	// modelSweepVendorTimeout 是单家供应商在一轮探测里的上限。
	//
	// 一家挂住不能拖垮整轮：超时按探测失败处理，有缓存就回落缓存。
	modelSweepVendorTimeout = 20 * time.Second
	// modelSweepTTL 是成功清单的复用窗口。
	//
	// 宿主启动时会先 static 再 register，控制台刷新也读同一份数据；没有这个
	// 窗口，一次启动就把全部供应商的上游请求原样打两遍。窗口内直接复用缓存，
	// 手动「读取模型清单」与后台强制刷新走 force 绕过。
	modelSweepTTL = modelCatalogTTL
)

// probeModels 调用供应商的模型探测。
//
// force 时优先走 ModelRefresher：供应商自己的目录缓存（WorkBuddy 1 小时、
// Trae 10 分钟）会把「用户点了读取清单」变成一次缓存回读，上游下架的模型
// 因此永远不消失。没有实现该接口的供应商本来就没有缓存，StaticModels 等价。
func (c *Catalog) probeModels(ctx context.Context, vendor core.Vendor, force bool) ([]pluginapi.ModelInfo, error) {
	if force {
		if refresher, okRefresher := core.As[core.ModelRefresher](vendor); okRefresher {
			return refresher.RefreshModels(ctx)
		}
	}
	return vendor.StaticModels(ctx)
}

// probeVendors 并发探测一批供应商，返回 vendorID → 官方清单。
//
// 约定：
//   - 失败不丢缓存：探测报错时若已有缓存就回落到缓存，errs 里仍记下原因；
//   - TTL 内且缓存非空的供应商直接复用，不打上游（force 时忽略）；
//   - 缓存写入在并发段内完成，因为 cacheProbed 要向供应商取倍率表。
func (c *Catalog) probeVendors(ctx context.Context, vendors []core.Vendor, force bool) (map[string][]pluginapi.ModelInfo, map[string]error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key := probeSweepKey(vendors, force, hostbridge.CallbackID(ctx))

	c.sweepMu.Lock()
	flight := c.sweeps[key]
	if flight == nil {
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &probeSweep{done: make(chan struct{}), cancel: cancel}
		c.sweeps[key] = flight
		go c.runProbeSweep(runCtx, key, flight, vendors, force)
	}
	flight.waiters++
	c.sweepMu.Unlock()

	select {
	case <-flight.done:
		c.sweepMu.Lock()
		flight.waiters--
		c.sweepMu.Unlock()
		return flight.results, flight.errs
	case <-ctx.Done():
		c.sweepMu.Lock()
		flight.waiters--
		if flight.waiters == 0 && !flight.complete {
			flight.cancel()
		}
		c.sweepMu.Unlock()
		errs := make(map[string]error, len(vendors))
		for _, vendor := range vendors {
			errs[vendor.ID()] = ctx.Err()
		}
		return nil, errs
	}
}

func probeSweepKey(vendors []core.Vendor, force bool, callbackID string) string {
	ids := make([]string, 0, len(vendors))
	for _, vendor := range vendors {
		ids = append(ids, vendor.ID())
	}
	sort.Strings(ids)
	mode := "cached:"
	if force {
		mode = "forced:"
	}
	return mode + callbackID + "\x00" + strings.Join(ids, "\x00")
}

func (c *Catalog) runProbeSweep(ctx context.Context, key string, flight *probeSweep, vendors []core.Vendor, force bool) {
	results, errs := c.probeVendorsUnshared(ctx, vendors, force)
	c.sweepMu.Lock()
	flight.results = results
	flight.errs = errs
	flight.complete = true
	if c.sweeps[key] == flight {
		delete(c.sweeps, key)
	}
	close(flight.done)
	c.sweepMu.Unlock()
	flight.cancel()
}

func (c *Catalog) probeVendorsUnshared(ctx context.Context, vendors []core.Vendor, force bool) (map[string][]pluginapi.ModelInfo, map[string]error) {
	results := make(map[string][]pluginapi.ModelInfo, len(vendors))
	errs := make(map[string]error)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, vendor := range vendors {
		vendor := vendor
		vendorID := vendor.ID()
		if !force && c.cacheFresh(vendorID, modelSweepTTL) {
			mu.Lock()
			results[vendorID] = c.Registered(vendorID)
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var models []pluginapi.ModelInfo
			var errModels error
			select {
			case c.probeSem <- struct{}{}:
				probeCtx, cancel := context.WithTimeout(ctx, modelSweepVendorTimeout)
				models, errModels = c.probeModels(probeCtx, vendor, force)
				cancel()
				<-c.probeSem
			case <-ctx.Done():
				errModels = ctx.Err()
			}

			mu.Lock()
			if errModels != nil {
				errs[vendorID] = errModels
				if cached := c.Registered(vendorID); len(cached) > 0 {
					results[vendorID] = cached
				}
				mu.Unlock()
				return
			}
			results[vendorID] = models
			mu.Unlock()

			c.cacheProbed(vendorID, models)
		}()
	}
	wg.Wait()
	return results, errs
}

// sweepVendors 选出参与整轮探测的供应商（区域启用 + 宿主有可用凭证）。
//
// 诊断日志留在这里而不是两个调用方各写一遍：某家供应商没出现在清单里时，
// 原因必须能从日志读出来（区域未启用 / 没有可用凭证）。
func (c *Catalog) sweepVendors(ctx context.Context) []core.Vendor {
	// 管理请求的 context 里带着回调 ID，跟随它能让宿主把凭证列表关联回
	// 当前请求；后台任务（空 ID）仍然可用。
	active := hostbridge.ActiveVendorSet(ctx, hostbridge.CallbackID(ctx), c.registry)
	vendors := make([]core.Vendor, 0, len(active))
	for _, vendor := range c.registry.Vendors() {
		if !c.RealmEnabled(vendor.Region()) {
			logger.Debug("模型：跳过 %s（区域 %q 未启用）", vendor.ID(), vendor.Region())
			continue
		}
		if !active[vendor.ID()] {
			logger.Debug("模型：跳过 %s（无可用凭证）", vendor.ID())
			continue
		}
		vendors = append(vendors, vendor)
	}
	return vendors
}

// StaticModels 返回所有启用且有凭证的供应商的模型并集（同名合并）。
//
// 诊断约定：某供应商没出现在结果里时，这里必须留下可读的原因（域未启用 /
// 没有可用凭证 / 探测失败）。否则用户只看到「模型列表是空的」，无从下手。
func (c *Catalog) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	vendors := c.sweepVendors(ctx)
	results, errs := c.probeVendors(ctx, vendors, false)
	// 整轮探测结束统一落盘：逐个供应商写会把一次注册放大成 N 次磁盘写入。
	c.persistProbed()

	var all []pluginapi.ModelInfo
	var firstErr error
	for _, vendor := range vendors {
		vendorID := vendor.ID()
		if errModels, failed := errs[vendorID]; failed {
			logger.Info("模型：%s 探测失败：%v", vendorID, errModels)
			if firstErr == nil {
				firstErr = errModels
			}
		}
		models, okModels := results[vendorID]
		if !okModels {
			continue
		}
		if _, failed := errs[vendorID]; !failed {
			logger.Info("模型：%s 已注册 %d 个模型", vendorID, len(models))
		}
		// 缓存官方 ID 清单供管理页回读（注册路径随后会换成别名）。
		all = append(all, c.ApplyAliases(vendorID, c.FilterForVendor(vendorID, models))...)
	}
	if len(all) == 0 && firstErr != nil {
		return nil, firstErr
	}
	for _, extra := range c.ExtraModels() {
		all = append(all, c.ApplyAliases(extra.OwnedBy, []pluginapi.ModelInfo{extra})...)
	}
	return MergeSameNameModels(all), nil
}

// RefreshFromUpstream 主动刷新所有启用且有凭证的供应商模型清单，返回条目数。
//
// 与 StaticModels 共用同一套并发探测，区别只在 force：手动刷新必须真的打上游，
// 不能被 TTL 缓存挡住。
func (c *Catalog) RefreshFromUpstream(ctx context.Context) (int, error) {
	vendors := c.sweepVendors(ctx)
	results, errs := c.probeVendors(ctx, vendors, true)
	c.persistProbed()

	total := 0
	var firstErr error
	for _, vendor := range vendors {
		vendorID := vendor.ID()
		if errModels, failed := errs[vendorID]; failed {
			logger.Info("模型：刷新 %s 失败：%v", vendorID, errModels)
			if firstErr == nil {
				firstErr = errModels
			}
			continue
		}
		models, okModels := results[vendorID]
		if !okModels {
			continue
		}
		logger.Info("模型：刷新 %s 得到 %d 个模型", vendorID, len(models))
		total += len(models)
	}
	if total == 0 && firstErr != nil {
		return 0, firstErr
	}
	return total, nil
}

// ExtraModels 把配置里的额外模型名转成模型条目。
func (c *Catalog) ExtraModels() []pluginapi.ModelInfo {
	c.mu.RLock()
	settings := c.settings
	c.mu.RUnlock()
	out := make([]pluginapi.ModelInfo, 0, len(settings.ExtraModels))
	for _, name := range settings.ExtraModels {
		bare := strings.TrimSpace(name)
		if bare == "" {
			continue
		}
		if prefix, bareModel := c.registry.SplitModelID(bare); prefix != "" {
			for _, vendorID := range c.registry.VendorIDsForPrefix(prefix) {
				vendor, okVendor := c.registry.ByID(vendorID)
				if !okVendor || !c.RealmEnabled(vendor.Region()) || c.IsDisabled(vendorID, bareModel) {
					continue
				}
				out = append(out, c.extraModelInfo(vendorID, bareModel, settings))
			}
			continue
		}
		for _, vendor := range c.registry.Vendors() {
			if !c.RealmEnabled(vendor.Region()) || c.IsDisabled(vendor.ID(), bare) {
				continue
			}
			out = append(out, c.extraModelInfo(vendor.ID(), bare, settings))
		}
	}
	return out
}

func (c *Catalog) extraModelInfo(vendorID, bareModel string, settings ModelSettings) pluginapi.ModelInfo {
	var contextLength int64
	if settings.ContextWindowFor != nil {
		contextLength = settings.ContextWindowFor(bareModel)
	}
	return core.ModelInfoToPluginAPI(vendorID, core.ModelDescriptor{
		ID:            bareModel,
		Name:          bareModel,
		ContextLength: contextLength,
	})
}

// MergeSameNameModels 按裸模型名合并同名条目，参数取并集最优。
//
// 宿主按 EqualsFold 匹配模型 ID，同名条目在它眼里就是同一个模型；
// 不合并会让 /v1/models 列出重复项。窗口/输出取大，能力取或，档位取并集。
func MergeSameNameModels(models []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	merged := make([]pluginapi.ModelInfo, 0, len(models))
	seen := make(map[string]int, len(models))
	for _, model := range models {
		bare := strings.TrimSpace(model.ID)
		if bare == "" {
			continue
		}
		key := strings.ToLower(bare)
		index, okSeen := seen[key]
		if !okSeen {
			seen[key] = len(merged)
			merged = append(merged, model)
			continue
		}
		target := &merged[index]
		if model.ContextLength > target.ContextLength {
			target.ContextLength = model.ContextLength
			target.InputTokenLimit = model.InputTokenLimit
		}
		if model.MaxCompletionTokens > target.MaxCompletionTokens {
			target.MaxCompletionTokens = model.MaxCompletionTokens
			target.OutputTokenLimit = model.OutputTokenLimit
		}
		if target.Description == "" {
			target.Description = model.Description
		}
		if core.ModelSupportsImages(model) {
			target.SupportedInputModalities = appendUnique(target.SupportedInputModalities, "image")
		}
		// 能力取或：任一条目支持工具调用，合并结果就要同时声明方法和参数。
		// 只并 tool_calls 会留下「方法有、参数没有」的矛盾组合，客户端据此
		// 隐藏工具开关，实际支持工具的模型反而丢了能力。
		if core.ModelSupportsTools(*target) || core.ModelSupportsTools(model) {
			target.SupportedGenerationMethods = appendUnique(target.SupportedGenerationMethods, "tool_calls")
			for _, param := range core.ToolParameters() {
				target.SupportedParameters = appendUnique(target.SupportedParameters, param)
			}
		}
		target.Thinking = mergeThinking(target.Thinking, model.Thinking)
	}
	return merged
}

func mergeThinking(a, b *pluginapi.ThinkingSupport) *pluginapi.ThinkingSupport {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	levels := append([]string(nil), a.Levels...)
	for _, level := range b.Levels {
		levels = appendUnique(levels, level)
	}
	return &pluginapi.ThinkingSupport{
		Levels:         levels,
		DynamicAllowed: a.DynamicAllowed || b.DynamicAllowed,
		ZeroAllowed:    a.ZeroAllowed || b.ZeroAllowed,
	}
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
