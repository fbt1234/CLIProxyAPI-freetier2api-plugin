package admin

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/state"
)

// sweepVendor 是可计数的供应商桩：StaticModels 的返回值与延迟都由用例控制。
type sweepVendor struct {
	core.Meta
	delay  time.Duration
	models []pluginapi.ModelInfo
	err    error
	calls  atomic.Int32
}

func (v *sweepVendor) Match(string, string, map[string]any) bool { return false }
func (v *sweepVendor) Parse([]byte, string) (*core.Credential, error) {
	return &core.Credential{}, nil
}
func (v *sweepVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.calls.Add(1)
	if v.delay > 0 {
		time.Sleep(v.delay)
	}
	if v.err != nil {
		return nil, v.err
	}
	return append([]pluginapi.ModelInfo(nil), v.models...), nil
}
func (v *sweepVendor) Execute(context.Context, *core.Credential, *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	return nil, nil
}
func (v *sweepVendor) ExecuteStream(context.Context, *core.Credential, *core.ExecuteRequest, core.StreamSink) error {
	return nil
}

func newSweepCatalog(t *testing.T, vendors ...core.Vendor) *Catalog {
	t.Helper()
	store := state.NewStore()
	store.Configure(t.TempDir())
	if _, err := store.Load(); err != nil {
		t.Fatal(err)
	}
	registry := core.NewRegistry()
	for _, vendor := range vendors {
		if err := registry.Register(vendor); err != nil {
			t.Fatal(err)
		}
	}
	return NewCatalog(store, registry)
}

func modelsOf(prefix string, n int) []pluginapi.ModelInfo {
	out := make([]pluginapi.ModelInfo, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, pluginapi.ModelInfo{ID: prefix + "-" + string(rune('a'+i))})
	}
	return out
}

// 一轮探测必须并发：四家各 150ms，串行要 600ms 以上。
func TestProbeVendorsRunsConcurrently(t *testing.T) {
	vendors := make([]core.Vendor, 0, 4)
	for i := 0; i < 4; i++ {
		id := "v" + string(rune('a'+i))
		vendors = append(vendors, &sweepVendor{
			Meta:   core.Meta{VendorID: id, VendorName: id, VendorRegion: "cn"},
			delay:  150 * time.Millisecond,
			models: modelsOf(id, 2),
		})
	}
	catalog := newSweepCatalog(t, vendors...)

	start := time.Now()
	results, errs := catalog.probeVendors(context.Background(), vendors, true)
	elapsed := time.Since(start)

	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(results) != 4 {
		t.Fatalf("results = %d vendors, want 4", len(results))
	}
	// 并发 4 路时应接近单家耗时；留足调度余量，串行必然超过 600ms。
	if elapsed > 450*time.Millisecond {
		t.Fatalf("elapsed = %v, want < 450ms (probes must run concurrently)", elapsed)
	}
}

// TTL 内的第二次调用直接复用缓存，不再打上游。
func TestProbeVendorsReusesCacheWithinTTL(t *testing.T) {
	vendor := &sweepVendor{
		Meta:   core.Meta{VendorID: "cacheme", VendorName: "cacheme", VendorRegion: "cn"},
		models: modelsOf("m", 3),
	}
	catalog := newSweepCatalog(t, vendor)

	if _, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, false); len(errs) != 0 {
		t.Fatalf("first sweep errors: %v", errs)
	}
	results, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, false)
	if len(errs) != 0 {
		t.Fatalf("second sweep errors: %v", errs)
	}
	if got := vendor.calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (second sweep must reuse cache)", got)
	}
	if len(results["cacheme"]) != 3 {
		t.Fatalf("cached models = %d, want 3", len(results["cacheme"]))
	}
}

// force 必须绕过 TTL：手动「读取模型清单」不能读到旧缓存。
func TestProbeVendorsForceBypassesCache(t *testing.T) {
	vendor := &sweepVendor{
		Meta:   core.Meta{VendorID: "forceme", VendorName: "forceme", VendorRegion: "cn"},
		models: modelsOf("m", 2),
	}
	catalog := newSweepCatalog(t, vendor)

	if _, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, false); len(errs) != 0 {
		t.Fatalf("first sweep errors: %v", errs)
	}
	if _, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, true); len(errs) != 0 {
		t.Fatalf("forced sweep errors: %v", errs)
	}
	if got := vendor.calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (force must bypass TTL)", got)
	}
}

// 探测失败但有缓存时回落到缓存：上游一次抖动不能让整家供应商从列表里消失。
func TestProbeVendorsFallsBackToCacheOnError(t *testing.T) {
	vendor := &sweepVendor{
		Meta:   core.Meta{VendorID: "flaky", VendorName: "flaky", VendorRegion: "cn"},
		models: modelsOf("m", 2),
	}
	catalog := newSweepCatalog(t, vendor)

	if _, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, true); len(errs) != 0 {
		t.Fatalf("first sweep errors: %v", errs)
	}
	vendor.err = errors.New("upstream 429")
	results, errs := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, true)

	if errs["flaky"] == nil {
		t.Fatal("expected error recorded for flaky vendor")
	}
	if len(results["flaky"]) != 2 {
		t.Fatalf("fallback models = %d, want 2 (cached list must survive)", len(results["flaky"]))
	}
}

// 没有缓存的失败供应商不出现在结果里，也不影响其他供应商。
func TestProbeVendorsSkipsFailedVendorWithoutCache(t *testing.T) {
	broken := &sweepVendor{
		Meta: core.Meta{VendorID: "broken", VendorName: "broken", VendorRegion: "cn"},
		err:  errors.New("boom"),
	}
	healthy := &sweepVendor{
		Meta:   core.Meta{VendorID: "healthy", VendorName: "healthy", VendorRegion: "cn"},
		models: modelsOf("h", 1),
	}
	catalog := newSweepCatalog(t, broken, healthy)

	results, errs := catalog.probeVendors(context.Background(), []core.Vendor{broken, healthy}, true)
	if _, ok := results["broken"]; ok {
		t.Fatal("broken vendor must not appear in results")
	}
	if errs["broken"] == nil {
		t.Fatal("broken vendor error must be recorded")
	}
	if len(results["healthy"]) != 1 {
		t.Fatalf("healthy models = %d, want 1", len(results["healthy"]))
	}
}
