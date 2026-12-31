package admin

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

// refreshingVendor 同时实现 StaticModels 与 ModelRefresher，用来验证
// 「强制刷新走 RefreshModels、常规探测走 StaticModels」这条分流。
//
// 计数用 atomic：探测在后台 goroutine 里跑（EnsureModels），测试在主 goroutine
// 读计数，普通 int 会被 -race 判成数据竞争（CI 的 race 门禁会挂）。
type refreshingVendor struct {
	fakeVendor
	models       []pluginapi.ModelInfo
	staticCalls  atomic.Int32
	refreshCalls atomic.Int32
}

func (v *refreshingVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.staticCalls.Add(1)
	return v.models, nil
}

func (v *refreshingVendor) RefreshModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.refreshCalls.Add(1)
	return v.models, nil
}

func TestProbeModelsForcePrefersRefresher(t *testing.T) {
	vendor := &refreshingVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		models:     []pluginapi.ModelInfo{{ID: "glm-5.4"}},
	}
	catalog := newTestCatalog(t)

	if _, err := catalog.probeModels(context.Background(), vendor, false); err != nil {
		t.Fatal(err)
	}
	if vendor.staticCalls.Load() != 1 || vendor.refreshCalls.Load() != 0 {
		t.Fatalf("非强制探测应走 StaticModels：static=%d refresh=%d", vendor.staticCalls.Load(), vendor.refreshCalls.Load())
	}

	if _, err := catalog.probeModels(context.Background(), vendor, true); err != nil {
		t.Fatal(err)
	}
	if vendor.refreshCalls.Load() != 1 {
		t.Fatalf("强制探测应走 RefreshModels：static=%d refresh=%d", vendor.staticCalls.Load(), vendor.refreshCalls.Load())
	}
}

// TestEnsureModelsRespectsFreshnessTTL verifies that the page reuses a fresh
// catalog and refreshes it once the cache has expired.
func TestEnsureModelsRespectsFreshnessTTL(t *testing.T) {
	vendor := &refreshingVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		models:     []pluginapi.ModelInfo{{ID: "hy4flash-free"}},
	}
	catalog := newTestCatalog(t)
	catalog.CacheProbedModels("workbuddycn", vendor.models)

	catalog.EnsureModels(vendor)
	if got := vendor.refreshCalls.Load(); got != 0 {
		t.Fatalf("fresh cache should not refresh upstream, got %d calls", got)
	}

	catalog.mu.Lock()
	entry := catalog.cached["workbuddycn"]
	entry.fetchedAt = time.Now().Add(-modelProbeStaleTTL - time.Minute)
	catalog.cached["workbuddycn"] = entry
	catalog.mu.Unlock()

	catalog.EnsureModels(vendor)
	deadline := time.Now().Add(2 * time.Second)
	for vendor.refreshCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if vendor.refreshCalls.Load() == 0 {
		t.Fatal("缓存过期后 EnsureModels 应触发 RefreshModels")
	}
	catalog.WaitProbes(time.Second)

	before := vendor.refreshCalls.Load()
	catalog.EnsureModels(vendor)
	if got := vendor.refreshCalls.Load(); got != before {
		t.Fatalf("fresh cache should reuse the last refresh, before=%d after=%d", before, got)
	}
}
