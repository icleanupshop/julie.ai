package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func textToolTestTools() []Tool {
	return []Tool{
		{Type: "function", Function: ToolFunction{Name: webSearchTool, Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer"},
			},
		}}},
		{Type: "function", Function: ToolFunction{Name: "search_knowledge", Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"score": map[string]any{"type": "number"},
			},
		}}},
	}
}

func TestParseTextToolCalls(t *testing.T) {
	type want struct{ name, arguments string }
	tools := textToolTestTools()
	tooMany := strings.TrimSuffix(strings.Repeat(`{"name":"web_search","parameters":{"query":"q"}};`, maxTextToolCalls+1), ";")
	for _, test := range []struct {
		name    string
		content string
		tools   []Tool
		want    []want
	}{
		{"reported Telegram reply", `{"type": "function", "name": "web_search", "parameters": {"query": "Telegram status", "limit": "5"}}`, tools,
			[]want{{webSearchTool, `{"limit":5,"query":"Telegram status"}`}}},
		{"integer stays integer", `{"type": "function", "name": "web_search", "parameters": {"query": "Telegram status today", "limit": 1}}`, tools,
			[]want{{webSearchTool, `{"limit":1,"query":"Telegram status today"}`}}},
		{"arguments key", `{"name":"web_search","arguments":{"query":"go"}}`, tools, []want{{webSearchTool, `{"query":"go"}`}}},
		{"arguments as string", `{"name":"web_search","arguments":"{\"query\":\"go\",\"limit\":\"3\"}"}`, tools, []want{{webSearchTool, `{"limit":3,"query":"go"}`}}},
		{"python tag prefix", "<|python_tag|>{\"name\":\"web_search\",\"parameters\":{\"query\":\"go\"}}", tools, []want{{webSearchTool, `{"query":"go"}`}}},
		{"json code fence", "```json\n{\"name\":\"web_search\",\"parameters\":{\"query\":\"go\"}}\n```", tools, []want{{webSearchTool, `{"query":"go"}`}}},
		{"bare code fence", "  ```\n{\"name\":\"web_search\",\"parameters\":{\"query\":\"go\"}}\n```  ", tools, []want{{webSearchTool, `{"query":"go"}`}}},
		{"array of two", `[{"name":"web_search","parameters":{"query":"a"}},{"type":"function","name":"search_knowledge","parameters":{"query":"b","score":"0.5"}}]`, tools,
			[]want{{webSearchTool, `{"query":"a"}`}, {"search_knowledge", `{"query":"b","score":0.5}`}}},
		{"semicolon separated", `{"name":"web_search","parameters":{"query":"a;b"}}; {"name":"search_knowledge","parameters":{"query":"c"}}`, tools,
			[]want{{webSearchTool, `{"query":"a;b"}`}, {"search_knowledge", `{"query":"c"}`}}},
		{"no parameters", `{"name":"web_search"}`, tools, []want{{webSearchTool, `{}`}}},
		{"non-numeric string kept for tool to reject", `{"name":"web_search","parameters":{"query":"go","limit":"five"}}`, tools, []want{{webSearchTool, `{"limit":"five","query":"go"}`}}},
		{"string param not coerced", `{"name":"web_search","parameters":{"query":"42"}}`, tools, []want{{webSearchTool, `{"query":"42"}`}}},
		{"NaN not coerced", `{"name":"search_knowledge","parameters":{"query":"q","score":"NaN"}}`, tools, []want{{"search_knowledge", `{"query":"q","score":"NaN"}`}}},

		{"tool not offered", `{"type":"function","name":"run_shell","parameters":{"cmd":"ls"}}`, tools, nil},
		{"no tools offered", `{"type":"function","name":"web_search","parameters":{"query":"go"}}`, nil, nil},
		{"one of two not offered", `[{"name":"web_search","parameters":{"query":"a"}},{"name":"run_shell","parameters":{}}]`, tools, nil},
		{"prose with embedded JSON", `Here is the call: {"name":"web_search","parameters":{"query":"go"}}`, tools, nil},
		{"JSON plus trailing prose", `{"name":"web_search","parameters":{"query":"go"}} I will search now.`, tools, nil},
		{"invalid JSON", `{"name":"web_search","parameters":{"query":"go"}`, tools, nil},
		{"non-object parameters", `{"name":"web_search","parameters":["go"]}`, tools, nil},
		{"null parameters", `{"name":"web_search","parameters":null}`, tools, nil},
		{"string parameters not an object", `{"name":"web_search","parameters":"go"}`, tools, nil},
		{"both parameters and arguments", `{"name":"web_search","parameters":{"query":"a"},"arguments":{"query":"b"}}`, tools, nil},
		{"wrong type", `{"type":"retrieval","name":"web_search","parameters":{"query":"go"}}`, tools, nil},
		{"unknown field", `{"name":"web_search","parameters":{"query":"go"},"confidence":1}`, tools, nil},
		{"ordinary JSON answer", `{"status":"ok","name":"web_search"}`, tools, nil},
		{"too many calls", tooMany, tools, nil},
		{"too many in array", "[" + strings.ReplaceAll(tooMany, ";", ",") + "]", tools, nil},
		{"empty array", `[]`, tools, nil},
		{"empty content", "  ", tools, nil},
		{"plain answer", "Telegram is up.", tools, nil},
		{"fence with other language", "```python\n{\"name\":\"web_search\",\"parameters\":{\"query\":\"go\"}}\n```", tools, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls, ok := parseTextToolCalls(test.content, test.tools)
			if ok != (test.want != nil) {
				t.Fatalf("ok=%t calls=%+v, want %d calls", ok, calls, len(test.want))
			}
			if !ok {
				if calls != nil {
					t.Fatalf("rejected content returned calls: %+v", calls)
				}
				return
			}
			got := make([]want, len(calls))
			for index, call := range calls {
				if call.Type != "function" || call.ID != "text_call_"+string(rune('0'+index)) {
					t.Fatalf("call %d has type %q and id %q", index, call.Type, call.ID)
				}
				got[index] = want{call.Function.Name, call.Function.Arguments}
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("calls=%+v, want %+v", got, test.want)
			}
		})
	}
}

func TestCompleteRecoversTextToolCall(t *testing.T) {
	const content = `{"type": "function", "name": "web_search", "parameters": {"query": "Telegram status", "limit": "5"}}`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": content},
		}}})
	}))
	defer server.Close()
	messages := []Message{{Role: "user", Content: "Telegram status?"}}

	client := NewClient(Config{}, Model{ID: "test", URL: server.URL, ToolCalling: true})
	message, err := client.Complete(context.Background(), messages, textToolTestTools())
	if err != nil {
		t.Fatal(err)
	}
	if message.Content != "" || len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Name != webSearchTool || message.ToolCalls[0].Function.Arguments != `{"limit":5,"query":"Telegram status"}` {
		t.Fatalf("text tool call was not recovered: %+v", message)
	}

	// Without tools on the request (tools disabled for the model, or a
	// synthesis-only step) the content must be returned untouched.
	for name, client := range map[string]*Client{
		"tool calling disabled": NewClient(Config{}, Model{ID: "test", URL: server.URL}),
		"no tools":              NewClient(Config{}, Model{ID: "test", URL: server.URL, ToolCalling: true}),
	} {
		tools := textToolTestTools()
		if name == "no tools" {
			tools = nil
		}
		message, err := client.Complete(context.Background(), messages, tools)
		if err != nil || message.Content != content || len(message.ToolCalls) != 0 {
			t.Fatalf("%s: message=%+v err=%v", name, message, err)
		}
	}
}

func TestAgentRunsTextToolCall(t *testing.T) {
	provider := &textToolProvider{}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		message := map[string]any{"role": "assistant"}
		switch requests {
		case 1:
			message["content"] = `{"type": "function", "name": "web_search", "parameters": {"query": "Telegram status", "limit": "5"}}`
		case 2:
			if len(payload.Messages) != 4 {
				t.Errorf("expected 4 messages, got %d", len(payload.Messages))
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			call, result := payload.Messages[2], payload.Messages[3]
			if call.Role != "assistant" || call.Content != "" || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "text_call_0" {
				t.Errorf("assistant tool call not replayed as structured call: %+v", call)
			}
			if result.Role != "tool" || result.ToolCallID != "text_call_0" || !strings.Contains(result.Content, "no current problems") {
				t.Errorf("tool result not passed back: %+v", result)
			}
			message["content"] = "Telegram has no current problems."
		default:
			t.Error("unexpected request")
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"choices": []any{map[string]any{"message": message}}})
	}))
	defer server.Close()
	julie := New(NewClient(Config{}, Model{ID: "test", URL: server.URL, ToolCalling: true}), nil, 4)
	julie.MCPTools = provider
	answer, err := julie.Ask(context.Background(), "Julie, what's the Telegram status?")
	if err != nil || answer != "Telegram has no current problems." {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	if len(provider.calls) != 1 || provider.calls[0] != (FunctionCall{Name: webSearchTool, Arguments: `{"limit":5,"query":"Telegram status"}`}) {
		t.Fatalf("unexpected tool calls: %+v", provider.calls)
	}
	if strings.Contains(julie.history[len(julie.history)-1].Content, `"type": "function"`) {
		t.Fatal("raw tool call JSON leaked into the conversation history")
	}
}

type textToolProvider struct{ calls []FunctionCall }

func (provider *textToolProvider) Tools(context.Context) ([]Tool, error) {
	return textToolTestTools()[:1], nil
}

func (provider *textToolProvider) Call(_ context.Context, call FunctionCall) (string, error) {
	provider.calls = append(provider.calls, call)
	return `[{"snippet":"no current problems"}]`, nil
}

func (*textToolProvider) Close() error { return nil }
