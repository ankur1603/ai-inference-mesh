package localapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mlx-inference-mesh/internal/inference"
)

type generatorFunc func(context.Context, inference.Request, func(inference.Event) error) error

func (f generatorFunc) Generate(ctx context.Context, req inference.Request, handle func(inference.Event) error) error {
	return f(ctx, req, handle)
}

func TestStreamingEmitsFinalTextAndUsage(t *testing.T) {
	handler := New("test-model", generatorFunc(func(_ context.Context, req inference.Request, emit func(inference.Event) error) error {
		if req.MaxTokens != 4 || len(req.Messages) != 1 {
			t.Fatalf("unexpected generation request: %+v", req)
		}
		if err := emit(inference.Event{Text: "Par"}); err != nil {
			return err
		}
		return emit(inference.Event{Text: "is", FinishReason: "stop", PromptTokens: 10, CompletionTokens: 2})
	}))

	req := httptest.NewRequest(http.MethodPost, "http://localhost/v1/chat/completions", strings.NewReader(
		`{"model":"test-model","messages":[{"role":"user","content":"Capital of France?"}],"max_completion_tokens":4,"stream":true,"stream_options":{"include_usage":true}}`,
	))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)

	if out.Code != http.StatusOK || out.Header().Get("Content-Type") != "text/event-stream" || !out.Flushed {
		t.Fatalf("expected a flushed SSE stream, got %d %v", out.Code, out.Header())
	}
	events := strings.Split(strings.TrimSpace(out.Body.String()), "\n\n")
	if len(events) != 6 ||
		!strings.Contains(events[0], `"role":"assistant"`) ||
		!strings.Contains(events[1], `"content":"Par"`) ||
		!strings.Contains(events[2], `"content":"is"`) ||
		!strings.Contains(events[3], `"finish_reason":"stop"`) ||
		!strings.Contains(events[4], `"total_tokens":12`) ||
		events[5] != "data: [DONE]" {
		t.Fatalf("unexpected SSE events: %v", events)
	}
}
