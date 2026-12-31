package pluginapi

import (
	"encoding/json"
	"testing"
)

func TestLatestCPARequestAndModelFields(t *testing.T) {
	var route ModelRouteRequest
	if err := json.Unmarshal([]byte(`{"alt":"responses/compact"}`), &route); err != nil {
		t.Fatal(err)
	}
	if route.Alt != "responses/compact" {
		t.Fatalf("route alt = %q", route.Alt)
	}

	var executor ExecutorRequest
	if err := json.Unmarshal([]byte(`{"Alt":"responses/compact"}`), &executor); err != nil {
		t.Fatal(err)
	}
	if executor.Alt != "responses/compact" {
		t.Fatalf("executor alt = %q", executor.Alt)
	}

	model := ModelInfo{SupportsDecisions: true}
	raw, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	if !model.GetSupportsDecisions() {
		t.Fatalf("decisions capability missing: %s", raw)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["supports_decisions"] != true {
		t.Fatalf("supports_decisions = %#v", decoded["supports_decisions"])
	}
}

func TestSchedulerPickResponseLatestRejectionFields(t *testing.T) {
	var response SchedulerPickResponse
	err := json.Unmarshal([]byte(`{
		"reject":true,
		"reject_http_status":429,
		"reject_retry_after_seconds":12,
		"reject_body":{"error":{"code":"busy"}}
	}`), &response)
	if err != nil {
		t.Fatal(err)
	}
	if response.RejectHTTPStatus != 429 || response.RejectRetryAfterSeconds != 12 {
		t.Fatalf("rejection values = status %d, retry %d", response.RejectHTTPStatus, response.RejectRetryAfterSeconds)
	}
	if !json.Valid(response.RejectBody) || string(response.RejectBody) != `{"error":{"code":"busy"}}` {
		t.Fatalf("reject body = %s", response.RejectBody)
	}

	var invalidBody SchedulerPickResponse
	if err := json.Unmarshal([]byte(`{"RejectBody":[]}`), &invalidBody); err != nil {
		t.Fatal(err)
	}
	if invalidBody.RejectBody != nil {
		t.Fatalf("non-object reject body should be omitted, got %s", invalidBody.RejectBody)
	}
}

func TestUsageMeasurementsAreDeepCopied(t *testing.T) {
	value := 1.25
	source := []UsageMeasurement{{Name: "credits", Value: &value}}
	cloned := CloneUsageMeasurements(source)
	if len(cloned) != 1 || cloned[0].Value == source[0].Value {
		t.Fatal("measurement clone did not copy the numeric value")
	}
	*cloned[0].Value = 2.5
	if *source[0].Value != 1.25 {
		t.Fatalf("source measurement changed through clone: %v", *source[0].Value)
	}
}
