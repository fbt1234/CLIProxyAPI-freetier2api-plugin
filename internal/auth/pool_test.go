package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

func TestPoolLoadUsesBoundedConcurrencyAndPreservesOrder(t *testing.T) {
	const accountCount = 8
	entries := make([]core.HostAuth, accountCount)
	for index := range entries {
		entries[index] = core.HostAuth{
			Name:      fmt.Sprintf("vendor-%02d.json", index),
			AuthIndex: fmt.Sprintf("auth-%02d", index),
			Provider:  core.ProviderKey,
		}
	}

	started := make(chan struct{}, accountCount)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequests := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRequests)
	t.Cleanup(func() { hostbridge.Configure(nil) })

	var active, peak atomic.Int32
	hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(entries)
		case pluginabi.MethodHostAuthGet:
			raw, errMarshal := json.Marshal(payload)
			if errMarshal != nil {
				return nil, errMarshal
			}
			var request pluginapi.HostAuthGetRequest
			if errUnmarshal := json.Unmarshal(raw, &request); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			current := active.Add(1)
			for previous := peak.Load(); current > previous && !peak.CompareAndSwap(previous, current); previous = peak.Load() {
			}
			defer active.Add(-1)
			started <- struct{}{}
			<-release
			return json.Marshal(pluginapi.HostAuthGetResponse{
				AuthIndex: request.AuthIndex,
				JSON:      json.RawMessage(`{"vendor":"test"}`),
			})
		default:
			return nil, fmt.Errorf("unexpected host method %q", method)
		}
	})

	vendor := &poolTestVendor{Meta: core.Meta{VendorID: "test", VendorName: "Test", VendorRegion: "cn"}}
	pool := NewPool(core.NewRegistry(), func(context.Context, string, []byte, string, map[string]string) (*core.Credential, core.Vendor, error) {
		return &core.Credential{VendorID: vendor.ID()}, vendor, nil
	})
	type loadResult struct {
		accounts []Account
		failures []Failure
	}
	done := make(chan loadResult, 1)
	go func() {
		accounts, failures := pool.Load(context.Background(), "", Options{})
		done <- loadResult{accounts: accounts, failures: failures}
	}()

	for range poolLoadConcurrency {
		select {
		case <-started:
		case <-time.After(time.Second):
			releaseRequests()
			t.Fatalf("expected %d account reads to run concurrently", poolLoadConcurrency)
		}
	}
	select {
	case <-started:
		releaseRequests()
		t.Fatal("account loading exceeded its concurrency limit")
	case <-time.After(20 * time.Millisecond):
	}
	releaseRequests()

	select {
	case result := <-done:
		if len(result.failures) != 0 || len(result.accounts) != accountCount {
			t.Fatalf("Load returned %d accounts and %d failures", len(result.accounts), len(result.failures))
		}
		for index, account := range result.accounts {
			if got, want := account.Entry.AuthIndex, entries[index].AuthIndex; got != want {
				t.Fatalf("account %d = %q, want %q", index, got, want)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("Load did not finish after releasing account reads")
	}
	if got := peak.Load(); got != poolLoadConcurrency {
		t.Fatalf("peak concurrent auth reads = %d, want %d", got, poolLoadConcurrency)
	}
}

type poolTestVendor struct{ core.Meta }

func (*poolTestVendor) Match(string, string, map[string]any) bool { return false }
func (*poolTestVendor) Parse([]byte, string) (*core.Credential, error) {
	return &core.Credential{}, nil
}
func (*poolTestVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) { return nil, nil }
func (*poolTestVendor) Execute(context.Context, *core.Credential, *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	return nil, nil
}
func (*poolTestVendor) ExecuteStream(context.Context, *core.Credential, *core.ExecuteRequest, core.StreamSink) error {
	return nil
}
