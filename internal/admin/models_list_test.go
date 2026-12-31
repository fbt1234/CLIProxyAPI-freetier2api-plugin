package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

type stalledModelsVendor struct {
	fakeVendor
	started chan struct{}
	release chan struct{}
}

func (v *stalledModelsVendor) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	close(v.started)
	select {
	case <-v.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestModelListReturnsCachedStateWhileProbeRuns(t *testing.T) {
	deps := newStubDeps(t)
	vendor := &stalledModelsVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	if err := deps.registry.Register(vendor); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(vendor.release)
		deps.manager.WaitProbes(time.Second)
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })
	hostbridge.Configure(func(_ string, method string, _ any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal([]core.HostAuth{{
				Name:      "workbuddycn-test.json",
				AuthIndex: "auth-1",
				Provider:  core.ProviderKey,
			}})
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(pluginapi.HostAuthGetResponse{
				AuthIndex: "auth-1",
				JSON:      json.RawMessage(`{"vendor":"workbuddycn"}`),
			})
		default:
			return nil, fmt.Errorf("unexpected host method %q", method)
		}
	})

	service := newServiceWithDeps(t, deps)
	response := make(chan pluginapi.ManagementResponse, 1)
	go func() {
		response <- service.handleModelsList(pluginapi.ManagementRequest{})
	}()

	select {
	case <-vendor.started:
	case <-time.After(time.Second):
		t.Fatal("model probe did not start")
	}

	select {
	case result := <-response:
		var payload struct {
			Models        []json.RawMessage `json:"models"`
			PendingProbes int               `json:"pending_probes"`
		}
		if err := json.Unmarshal(result.Body, &payload); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if result.StatusCode != 200 || len(payload.Models) != 0 || payload.PendingProbes != 1 {
			t.Fatalf("response = status %d, models %d, pending %d; want immediate empty list with one pending probe",
				result.StatusCode, len(payload.Models), payload.PendingProbes)
		}
	case <-time.After(time.Second):
		t.Fatal("model-list request waited for a stalled upstream probe")
	}
}
