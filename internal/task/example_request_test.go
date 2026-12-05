package task

import (
	"encoding/json"
	"testing"
)

func TestNewExampleTaskWithRequestIDCarriesID(t *testing.T) {
	tk, err := NewExampleTaskWithRequestID("demo", "req-xyz-1", "trace-1")
	if err != nil {
		t.Fatalf("NewExampleTaskWithRequestID: %v", err)
	}
	if tk.Type() != TypeExampleTask {
		t.Fatalf("Type = %q, want %q", tk.Type(), TypeExampleTask)
	}
	var p ExamplePayload
	if err := json.Unmarshal(tk.Payload(), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.RequestID != "req-xyz-1" {
		t.Fatalf("RequestID = %q, want req-xyz-1", p.RequestID)
	}
	if p.Name != "demo" || p.TraceID != "trace-1" {
		t.Fatalf("payload = %+v", p)
	}
}

func TestNewExampleTaskWithRequestIDTrimsBlank(t *testing.T) {
	tk, err := NewExampleTaskWithRequestID("demo", "  ", "  ")
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	var p ExamplePayload
	if err := json.Unmarshal(tk.Payload(), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.RequestID != "" || p.TraceID != "" {
		t.Fatalf("blank optional fields should trim to empty, got %+v", p)
	}
}

func TestExamplePayloadIncludesRequestIDWhenSet(t *testing.T) {
	raw, err := json.Marshal(ExamplePayload{Name: "demo", RequestID: "rid-1"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["request_id"] != "rid-1" {
		t.Fatalf("request_id not serialized: %s", raw)
	}
}
