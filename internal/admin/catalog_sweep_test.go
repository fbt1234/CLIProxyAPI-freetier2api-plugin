package admin

import (
	"context"
	"errors"
	"sync"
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
	delay   time.Duration
	models  []pluginapi.ModelInfo
	err     error
	calls   atomic.Int32
	tracker *sweepTracker
	started chan<- string
	release <-chan struct{}
}

func (v *sweepVendor) Match(string, string, map[string]any) bool { return false }
func (v *sweepVendor) Parse([]byte, string) (*core.Credential, error) {
	return &core.Credential{}, nil
}
func (v *sweepVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.calls.Add(1)
	if v.tracker != nil {
		defer v.tracker.leave(v.tracker.enter())
	}
	if v.started != nil {
		v.started <- v.ID()
	}
	if v.release != nil {
		<-v.release
	}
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

type sweepTracker struct {
	active atomic.Int32
	max    atomic.Int32
}

func (t *sweepTracker) enter() int32 {
	active := t.active.Add(1)
	for {
		max := t.max.Load()
		if active <= max || t.max.CompareAndSwap(max, active) {
			return active
		}
	}
}

func (t *sweepTracker) leave(int32) {
	t.active.Add(-1)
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

func TestProbeVendorsCoalescesConcurrentForcedSweeps(t *testing.T) {
	const callers = 8
	release := make(chan struct{})
	started := make(chan string, callers)
	vendor := &sweepVendor{
		Meta:    core.Meta{VendorID: "coalesce", VendorName: "coalesce", VendorRegion: "cn"},
		models:  modelsOf("m", 1),
		started: started,
		release: release,
	}
	catalog := newSweepCatalog(t, vendor)
	vendors := []core.Vendor{vendor}
	key := probeSweepKey(vendors, true, "")

	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, probeErrs := catalog.probeVendors(context.Background(), vendors, true)
			if len(probeErrs) != 0 || len(results["coalesce"]) != 1 {
				errs <- errors.New("coalesced sweep returned an incomplete result")
			}
		}()
	}

	waitForSweepWaiters(t, catalog, key, callers)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := vendor.calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestProbeSweepCancellationDoesNotCancelOtherWaiters(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 1)
	vendor := &sweepVendor{
		Meta:    core.Meta{VendorID: "shared", VendorName: "shared", VendorRegion: "cn"},
		models:  modelsOf("m", 1),
		started: started,
		release: release,
	}
	catalog := newSweepCatalog(t, vendor)
	vendors := []core.Vendor{vendor}
	key := probeSweepKey(vendors, true, "")

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, errs := catalog.probeVendors(firstCtx, vendors, true)
		firstDone <- errs["shared"]
	}()
	waitForSweepWaiters(t, catalog, key, 1)

	secondDone := make(chan error, 1)
	go func() {
		results, errs := catalog.probeVendors(context.Background(), vendors, true)
		if len(results["shared"]) != 1 {
			secondDone <- errors.New("shared refresh result missing")
			return
		}
		secondDone <- errs["shared"]
	}()
	waitForSweepWaiters(t, catalog, key, 2)

	cancelFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-secondDone; err != nil {
		t.Fatalf("remaining waiter failed: %v", err)
	}
	if got := vendor.calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestProbeConcurrencyLimitIsSharedAcrossSweeps(t *testing.T) {
	const perSweep = 4
	release := make(chan struct{})
	started := make(chan string, 2*perSweep)
	tracker := &sweepTracker{}
	cachedVendors := make([]core.Vendor, 0, perSweep)
	for i := 0; i < perSweep; i++ {
		id := "cached-" + string(rune('a'+i))
		cachedVendors = append(cachedVendors, &sweepVendor{
			Meta:    core.Meta{VendorID: id, VendorName: id, VendorRegion: "cn"},
			models:  modelsOf(id, 1),
			tracker: tracker,
			started: started,
			release: release,
		})
	}
	forcedVendors := make([]core.Vendor, 0, perSweep)
	for i := 0; i < perSweep; i++ {
		id := "forced-" + string(rune('a'+i))
		forcedVendors = append(forcedVendors, &sweepVendor{
			Meta:    core.Meta{VendorID: id, VendorName: id, VendorRegion: "cn"},
			models:  modelsOf(id, 1),
			tracker: tracker,
			started: started,
			release: release,
		})
	}
	catalog := newSweepCatalog(t, append(cachedVendors, forcedVendors...)...)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		catalog.probeVendors(context.Background(), cachedVendors, false)
	}()
	go func() {
		defer wg.Done()
		catalog.probeVendors(context.Background(), forcedVendors, true)
	}()

	for i := 0; i < modelSweepConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			wg.Wait()
			t.Fatal("timed out waiting for the global probe slots to fill")
		}
	}
	select {
	case vendorID := <-started:
		close(release)
		wg.Wait()
		t.Fatalf("vendor %s exceeded the shared concurrency limit of %d", vendorID, modelSweepConcurrency)
	case <-time.After(25 * time.Millisecond):
	}
	if got := tracker.max.Load(); got != modelSweepConcurrency {
		close(release)
		wg.Wait()
		t.Fatalf("maximum in-flight probes = %d, want %d", got, modelSweepConcurrency)
	}
	close(release)
	wg.Wait()
}

func waitForSweepWaiters(t *testing.T, catalog *Catalog, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		catalog.sweepMu.Lock()
		flight := catalog.sweeps[key]
		waiters := 0
		if flight != nil {
			waiters = flight.waiters
		}
		catalog.sweepMu.Unlock()
		if waiters == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("sweep waiters did not reach %d", want)
}
