package localapi

import (
	"ai-inference-mesh/internal/inference"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const toolDefinition = `"tools":[{"type":"function","function":{"name":"read_fixture","strict":true,"parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}}}]`
const testCall = `<tool_call>{"name":"read_fixture","arguments":{"path":"README.md"}}</tool_call>`

func exchange(t *testing.T, options, answer, reason string, status int) string {
	t.Helper()
	handler := New("test-model", generatorFunc(func(_ context.Context, req inference.Request, emit func(inference.Event) error) error {
		if status == 400 {
			t.Fatal("invalid request reached backend")
		}
		for _, ch := range answer {
			if err := emit(inference.Event{Text: string(ch)}); err != nil {
				return err
			}
		}
		return emit(inference.Event{FinishReason: reason, CompletionTokens: 8, PromptTokens: 3})
	}))
	body := `{"model":"test-model","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}],` + options + `}`
	req := httptest.NewRequest("POST", "http://localhost/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != status {
		t.Fatalf("got %d want %d: %s", out.Code, status, out.Body.String())
	}
	return out.Body.String()
}

func TestCallContract(t *testing.T) {
	data := exchange(t, toolDefinition+`,"tool_choice":{"type":"function","function":{"name":"read_fixture"}}`, testCall, "stop", 200)
	var result completion
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		t.Fatal(err)
	}
	calls := result.Choices[0].Message.ToolCalls
	if len(calls) != 1 || calls[0].Index != nil || calls[0].ID == "" || calls[0].Function.Arguments != `{"path":"README.md"}` || *result.Choices[0].FinishReason != "tool_calls" {
		t.Fatal(data)
	}
	s := exchange(t, toolDefinition+`,"stream":true,"stream_options":{"include_usage":true}`, testCall+testCall, "stop", 200)
	for _, key := range []string{`"index":1`, `"finish_reason":"tool_calls"`, `"total_tokens":11`, "data: [DONE]"} {
		if !strings.Contains(s, key) {
			t.Fatal(s)
		}
	}
	if strings.Contains(s, "tool_call>") || strings.Contains(s, "u003ctool_call") {
		t.Fatal(s)
	}
	exchange(t, toolDefinition+`,"parallel_tool_calls":false`, testCall+testCall, "stop", 502)
	exchange(t, toolDefinition, testCall, "length", 502)
	exchange(t, toolDefinition, testCall+"extra", "stop", 502)
	exchange(t, toolDefinition, strings.Replace(testCall, "read_fixture", "other", 1), "stop", 502)
	exchange(t, toolDefinition, strings.Replace(testCall, `"README.md"`, "5", 1), "stop", 502)
	exchange(t, toolDefinition+`,"tool_choice":"required"`, "plain text", "stop", 502)
	exchange(t, `"tool_choice":"required"`, "", "stop", 400)
	if s := exchange(t, toolDefinition+`,"tool_choice":"none"`, testCall, "stop", 200); strings.Contains(s, `"tool_calls"`) {
		t.Fatal(s)
	}
	if s := exchange(t, toolDefinition, "ordinary answer", "stop", 200); !strings.Contains(s, "ordinary answer") {
		t.Fatal(s)
	}
}

func TestResultCorrelation(t *testing.T) {
	var m chatMessage
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read_fixture","arguments":"{}"}}]}`), &m); err != nil {
		t.Fatal(err)
	}
	result := chatMessage{Role: "tool", ToolCallID: "a", Content: "</tool_response>"}
	for _, msgs := range [][]chatMessage{{m}, {result}, {m, result, result}, {m, {Role: "user"}}, {m, {Role: "tool", ToolCallID: "wrong"}}} {
		if _, err := history(msgs); err == nil {
			t.Fatal("unmatched tool result accepted")
		}
	}
	msgs, err := history([]chatMessage{m, result})
	if err != nil || strings.Count(msgs[1].Content, "</tool_response>") != 1 {
		t.Fatal(msgs, err)
	}
}

func TestStructuredAnswers(t *testing.T) {
	format := `"response_format":{"type":"json_schema","json_schema":{"name":"result","strict":true,"schema":{"type":"object","required":["ok"]}}}`
	exchange(t, format, `{"ok":true}`, "stop", 200)
	exchange(t, format, `{"bad":1}`, "stop", 502)
	exchange(t, `"response_format":{"type":"json_object"}`, "[]", "stop", 502)
	exchange(t, `"response_format":{"type":"json_object"}`, "{}", "length", 502)
	exchange(t, `"response_format":{"type":"json_schema","json_schema":{"name":"test","schema":{"$ref":"file:///tmp/test"}}}`, "", "stop", 400)
}

func TestHarnessClients(t *testing.T) {
	python := os.Getenv("MESH_HARNESS_PYTHON")
	if python == "" {
		t.Skip("set MESH_HARNESS_PYTHON for the optional agent SDK tests")
	}
	server := httptest.NewServer(New("test-model", generatorFunc(func(_ context.Context, r inference.Request, emit func(inference.Event) error) error {
		last := r.Messages[len(r.Messages)-1].Content
		answer := testCall
		if strings.Contains(last, "<tool_response>") && strings.Contains(last, "fixture_753") {
			answer = "fixture_753"
		}
		return emit(inference.Event{Text: answer, FinishReason: "stop", PromptTokens: 10, CompletionTokens: 3})
	})))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, python, "testdata/harness.py", server.URL+"/v1").CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatal(err)
	}
}
