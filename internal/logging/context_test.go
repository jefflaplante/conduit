package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestWithRequestID(t *testing.T) {
	t.Run("with provided ID", func(t *testing.T) {
		ctx := WithRequestID(context.Background(), "test-id-123")
		id := RequestIDFromContext(ctx)
		if id != "test-id-123" {
			t.Errorf("expected 'test-id-123', got: %s", id)
		}
	})

	t.Run("with empty ID generates random", func(t *testing.T) {
		ctx := WithRequestID(context.Background(), "")
		id := RequestIDFromContext(ctx)
		if id == "" {
			t.Error("expected generated ID, got empty string")
		}
		if len(id) != 16 { // 8 bytes = 16 hex chars
			t.Errorf("expected 16 char ID, got %d chars: %s", len(id), id)
		}
	})

	t.Run("generates unique IDs", func(t *testing.T) {
		ctx1 := WithRequestID(context.Background(), "")
		ctx2 := WithRequestID(context.Background(), "")
		id1 := RequestIDFromContext(ctx1)
		id2 := RequestIDFromContext(ctx2)
		if id1 == id2 {
			t.Errorf("expected unique IDs, got same ID: %s", id1)
		}
	})
}

func TestRequestIDFromContext(t *testing.T) {
	t.Run("nil context returns empty", func(t *testing.T) {
		//lint:ignore SA1012 deliberately exercising the nil-context guard
		id := RequestIDFromContext(nil)
		if id != "" {
			t.Errorf("expected empty string for nil context, got: %s", id)
		}
	})

	t.Run("context without ID returns empty", func(t *testing.T) {
		id := RequestIDFromContext(context.Background())
		if id != "" {
			t.Errorf("expected empty string for context without ID, got: %s", id)
		}
	})

	t.Run("context with ID returns ID", func(t *testing.T) {
		ctx := WithRequestID(context.Background(), "my-request-id")
		id := RequestIDFromContext(ctx)
		if id != "my-request-id" {
			t.Errorf("expected 'my-request-id', got: %s", id)
		}
	})
}

func TestContextWithRequestID(t *testing.T) {
	t.Run("with provided ID", func(t *testing.T) {
		ctx, id := ContextWithRequestID(context.Background(), "provided-id")
		if id != "provided-id" {
			t.Errorf("expected returned ID 'provided-id', got: %s", id)
		}
		storedID := RequestIDFromContext(ctx)
		if storedID != "provided-id" {
			t.Errorf("expected stored ID 'provided-id', got: %s", storedID)
		}
	})

	t.Run("with empty ID generates random", func(t *testing.T) {
		ctx, id := ContextWithRequestID(context.Background(), "")
		if id == "" {
			t.Error("expected generated ID, got empty string")
		}
		if len(id) != 16 { // 8 bytes = 16 hex chars
			t.Errorf("expected 16 char ID, got %d chars: %s", len(id), id)
		}
		storedID := RequestIDFromContext(ctx)
		if storedID != id {
			t.Errorf("expected stored ID '%s', got: %s", id, storedID)
		}
	})
}

func TestTraceID_NewIsRandomAndOpaque(t *testing.T) {
	a, b := NewTraceID(), NewTraceID()
	if len(a) != 32 || len(b) != 32 || a == b {
		t.Fatalf("trace ids %q and %q: want two different 32-digit ids", a, b)
	}
	for _, r := range a {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Fatalf("trace id %q is not lower-case hex", a)
		}
	}
}

func TestTraceID_Context(t *testing.T) {
	if got := TraceIDFromContext(context.Background()); got != "" {
		t.Fatalf("a bare context has trace id %q", got)
	}
	ctx := WithTraceID(context.Background(), "abc123")
	if got := TraceIDFromContext(ctx); got != "abc123" {
		t.Fatalf("trace id = %q", got)
	}
	if WithTraceID(ctx, "") != ctx {
		t.Fatal("an empty trace id replaced the context")
	}
	// A context derived from the turn's keeps it.
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if TraceIDFromContext(child) != "abc123" {
		t.Fatal("a derived context lost the trace id")
	}
}

func TestWith_AddsTraceAndRequestID(t *testing.T) {
	var buf bytes.Buffer
	logger := NewWithWriter("info", "json", &buf)
	ctx := WithTraceID(WithRequestID(context.Background(), "req-1"), "trace-1")
	With(ctx, logger).Info("hello")
	With(context.Background(), logger).Info("bare")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	var first, second map[string]interface{}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first["trace_id"] != "trace-1" || first["request_id"] != "req-1" {
		t.Fatalf("annotated line = %v", first)
	}
	if _, has := second["trace_id"]; has {
		t.Fatalf("a context without a trace id logged one: %v", second)
	}
}

func TestFromContext_AddsTraceID(t *testing.T) {
	var buf bytes.Buffer
	prev := Default()
	SetDefault(NewWithWriter("info", "json", &buf))
	defer SetDefault(prev)
	FromContext(WithTraceID(context.Background(), "trace-2")).Info("hello")
	if !strings.Contains(buf.String(), `"trace_id":"trace-2"`) {
		t.Fatalf("log line = %s", buf.String())
	}
}
