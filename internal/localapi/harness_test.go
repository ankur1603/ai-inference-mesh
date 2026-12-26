package localapi

import (
	"ai-inference-mesh/internal/inference"
	"context"
	"encoding/json"
	"fmt"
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
	exchange(t, toolDefinition, strings.Replace(testCall, "read_fixture", "other", 1), "stop", 422)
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

func TestBenchmarkToolReplies(t *testing.T) {
	raw, err := os.ReadFile("testdata/benchmark_tool_replies.json")
	if err != nil {
		t.Fatal(err)
	}
	var replies map[string]string
	if err := json.Unmarshal(raw, &replies); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		fixture, tool, path string
		count               int
	}{
		{"opencode-fix", "edit", "clean.py", 1},
		{"opencode-feature", "read", "filters.py", 2},
		{"pydantic-fix", "replace_text", "clean.py", 1},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			definitions := `"tools":[{"type":"function","function":{"name":"` + tc.tool + `"}}]`
			data := exchange(t, definitions, replies[tc.fixture], "stop", 200)
			var result completion
			if err := json.Unmarshal([]byte(data), &result); err != nil {
				t.Fatal(err)
			}
			choice := result.Choices[0]
			if *choice.FinishReason != "tool_calls" || choice.Message.Content != "" || len(choice.Message.ToolCalls) != tc.count ||
				choice.Message.ToolCalls[0].Function.Name != tc.tool ||
				!strings.Contains(choice.Message.ToolCalls[0].Function.Arguments, tc.path) {
				t.Fatal(data)
			}
			sse := exchange(t, definitions+`,"stream":true`, replies[tc.fixture], "stop", 200)
			if !strings.Contains(sse, `"finish_reason":"tool_calls"`) || !strings.Contains(sse, `"index":0`) ||
				strings.Contains(sse, `\u003ctool_call`) || strings.Count(sse, `"type":"function"`) != tc.count {
				t.Fatal(sse)
			}
		})
	}
}

func TestToolTurnStreamsProseBeforeFinish(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, finish string
		tagged               bool
	}{
		{"ordinary text", " Then explain the result.", "stop", true},
		{"split tool marker", "\n" + testCall, "tool_calls", false},
		{"literal fenced example", "\n" + "```xml\n" + testCall + "\n```", "stop", true},
		{"tool marker in a text-only answer", "\n" + testCall, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prose = "I'll inspect the fixture."
			out := httptest.NewRecorder()
			attempts := 0
			api := New("test-model", generatorFunc(func(_ context.Context, _ inference.Request, emit func(inference.Event) error) error {
				attempts++
				if tc.tagged {
					for _, piece := range []string{"  <mesh_", "answer>\n"} {
						if err := emit(inference.Event{Text: piece}); err != nil {
							return err
						}
						if out.Flushed {
							t.Fatal("private answer marker was streamed")
						}
					}
				}
				if err := emit(inference.Event{Text: prose}); err != nil {
					return err
				}
				if out.Flushed != tc.tagged {
					t.Fatalf("unexpected flush state for tagged=%v", tc.tagged)
				}
				for _, ch := range tc.suffix {
					if err := emit(inference.Event{Text: string(ch)}); err != nil {
						return err
					}
				}
				return emit(inference.Event{FinishReason: "stop", PromptTokens: 10, CompletionTokens: 20})
			}))
			body := `{"model":"test-model","messages":[{"role":"user","content":"read"}],"stream":true,` + toolDefinition + `}`
			req := httptest.NewRequest("POST", "http://localhost/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			api.ServeHTTP(out, req)
			sse := out.Body.String()
			if attempts != 1 || strings.Contains(sse, "mesh_answer") ||
				strings.Contains(sse, prose) != tc.tagged {
				t.Fatalf("attempts=%d: %s", attempts, sse)
			}
			if tc.finish == "" {
				if !strings.Contains(sse, `"code":"generation_failed"`) || strings.Contains(sse, "[DONE]") {
					t.Fatal(sse)
				}
			} else if !strings.Contains(sse, `"finish_reason":"`+tc.finish+`"`) || !strings.Contains(sse, "[DONE]") {
				t.Fatal(sse)
			}
			if tc.finish != "stop" && strings.Contains(sse, `\u003ctool_call`) {
				t.Fatal(sse)
			}
		})
	}
}

func TestToolExamplesStayText(t *testing.T) {
	for _, answer := range []string{
		"An inline example is `" + testCall + "`.",
		"An example:\n\n```xml\n" + testCall + "\n```",
		"An example:\n\n~~~~xml\n~~~\n" + testCall + "\n~~~~",
		"An example:\n\n> " + testCall,
		"An example:\n\n    " + testCall,
		"An example:\n\n" + testCall + "\n\nThis illustrates the syntax.",
	} {
		data := exchange(t, toolDefinition, answer, "stop", 200)
		var result completion
		if err := json.Unmarshal([]byte(data), &result); err != nil {
			t.Fatal(err)
		}
		choice := result.Choices[0]
		if *choice.FinishReason != "stop" || string(choice.Message.Content) != answer || len(choice.Message.ToolCalls) != 0 {
			t.Fatal(data)
		}
	}
	preamble := "I'll inspect the fixture.\n\n"
	exchange(t, toolDefinition, preamble+strings.Replace(testCall, "read_fixture", "other", 1), "stop", 422)
	exchange(t, toolDefinition, preamble+strings.Replace(testCall, `"read_fixture"`, "read_fixture", 1), "stop", 502)
	exchange(t, toolDefinition, preamble+strings.Replace(testCall, `"README.md"`, "5", 1), "stop", 502)
	exchange(t, toolDefinition, preamble+testCall, "length", 502)
	exchange(t, toolDefinition+`,"parallel_tool_calls":false`, preamble+testCall+"\n"+testCall, "stop", 502)
}

func TestUnavailableToolRetry(t *testing.T) {
	for _, tc := range []struct {
		name, unknown, second, finish string
		status                        int
		stream                        bool
	}{
		{"stream valid call", strings.Replace(testCall, "read_fixture", "glob", 1), testCall, "tool_calls", 200, true},
		{"native call then final answer", "<tool_call>\n<function=glob>\n</function>\n</tool_call>", "The file has already been updated.", "stop", 200, false},
		{"discard invalid batch", testCall + strings.Replace(testCall, "read_fixture", "glob", 1), "The file has already been updated.", "stop", 200, true},
		{"unknown again", strings.Replace(testCall, "read_fixture", "glob", 1), strings.Replace(testCall, "read_fixture", "other", 1), "", 422, true},
		{"invalid arguments on retry", strings.Replace(testCall, "read_fixture", "glob", 1), strings.Replace(testCall, `"README.md"`, "5", 1), "", 422, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompts []string
			handler := New("test-model", generatorFunc(func(_ context.Context, r inference.Request, emit func(inference.Event) error) error {
				prompts = append(prompts, r.Messages[0].Content)
				answer := "Uncommitted first attempt.\n\n" + tc.unknown
				if len(prompts) > 1 {
					answer = tc.second
				}
				return emit(inference.Event{Text: answer, FinishReason: "stop"})
			}))
			body := fmt.Sprintf(`{"model":"test-model","messages":[{"role":"user","content":"test"}],"stream":%t,%s}`, tc.stream, toolDefinition)
			r := httptest.NewRequest("POST", "http://localhost/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			response := w.Body.String()
			if len(prompts) != 2 || strings.Contains(prompts[0], "previous reply") ||
				!strings.Contains(prompts[1], `called "glob"`) || !strings.Contains(prompts[1], "are: read_fixture.") ||
				w.Code != tc.status || strings.Contains(response, "Uncommitted") {
				t.Fatalf("attempts=%d HTTP %d: %s", len(prompts), w.Code, response)
			}
			if tc.status == 422 {
				if !strings.Contains(response, `"code":"tool_retry_exhausted"`) || w.Flushed {
					t.Fatal(response)
				}
			} else if !strings.Contains(response, `"finish_reason":"`+tc.finish+`"`) ||
				(tc.finish == "stop" && strings.Contains(response, `"tool_calls"`)) {
				t.Fatal(response)
			}
		})
	}
}

func TestQwenNativeToolCall(t *testing.T) {
	definitions := `"tools":[{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"},"text":{"type":"string"},"line":{"type":"integer"},"flags":{"type":"array","items":{"type":"boolean"}}},"required":["path","text","line","flags"],"additionalProperties":false}}}]`
	block := "I'll edit the fixture.\n\n<tool_call>\n<function=edit>\n" +
		"<parameter=path>\n123\n</parameter>\n" +
		"<parameter=text>\n    first\n    second\n</parameter>\n" +
		"<parameter=line>\n3\n</parameter>\n" +
		"<parameter=flags>\n[true, false]\n</parameter>\n</function>\n</tool_call>"
	data := exchange(t, definitions, block, "stop", 200)
	var result completion
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		t.Fatal(err)
	}
	calls := result.Choices[0].Message.ToolCalls
	const want = `{"flags":[true,false],"line":3,"path":"123","text":"    first\n    second"}`
	if len(calls) != 1 || calls[0].Function.Arguments != want {
		t.Fatal(data)
	}
	exchange(t, definitions, strings.Replace(block, "<parameter=line>\n3", "<parameter=line>\nno", 1), "stop", 502)
	exchange(t, definitions, strings.Replace(block, "</function>", "<parameter=line>\n4\n</parameter>\n</function>", 1), "stop", 502)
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
		answer := "I'll inspect the fixture.\n\n" + testCall
		if strings.Contains(last, "<tool_response>") && strings.Contains(last, "fixture_753") {
			if strings.Contains(r.Messages[0].Content, answerMarker) {
				if err := emit(inference.Event{Text: openAnswer + "fixture_"}); err != nil {
					return err
				}
				answer = "753"
			} else {
				answer = "fixture_753"
			}
		} else if !strings.Contains(r.Messages[0].Content, `called "glob"`) {
			answer = strings.Replace(testCall, "read_fixture", "glob", 1)
		} else {
			prose, call, _ := strings.Cut(answer, openCall)
			if err := emit(inference.Event{Text: prose}); err != nil {
				return err
			}
			answer = openCall + call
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
