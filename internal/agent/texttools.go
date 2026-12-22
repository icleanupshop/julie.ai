package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
)

// maxTextToolCalls matches the agent loop's per-step tool call limit.
const maxTextToolCalls = 16

// parseTextToolCalls recognises tool calls that a model wrote as plain message
// content instead of structured tool_calls. Llama models behind some
// OpenAI-compatible proxies emit calls such as
//
//	{"type": "function", "name": "web_search", "parameters": {"query": "..."}}
//
// It only succeeds when the entire content is one or more such calls (a single
// object, a JSON array, or ';'-separated objects, optionally prefixed with
// <|python_tag|> or wrapped in one code fence) and every call names a tool that
// was offered on this request. Anything else is left for the caller to treat as
// an ordinary answer.
func parseTextToolCalls(content string, tools []Tool) ([]ToolCall, bool) {
	offered := make(map[string]Tool, len(tools))
	for _, tool := range tools {
		if tool.Function.Name != "" {
			offered[tool.Function.Name] = tool
		}
	}
	if len(offered) == 0 {
		return nil, false
	}
	text := strings.TrimSpace(content)
	text = strings.TrimSpace(strings.TrimPrefix(text, "<|python_tag|>"))
	text, ok := stripCodeFence(text)
	if !ok || text == "" {
		return nil, false
	}
	objects, ok := splitToolCallJSON(text)
	if !ok || len(objects) == 0 || len(objects) > maxTextToolCalls {
		return nil, false
	}
	calls := make([]ToolCall, 0, len(objects))
	for index, object := range objects {
		call, ok := parseTextToolCall(object, offered)
		if !ok {
			return nil, false
		}
		call.ID = "text_call_" + strconv.Itoa(index)
		calls = append(calls, call)
	}
	return calls, true
}

// stripCodeFence removes a single Markdown code fence that wraps the whole
// text. Text without a fence is returned unchanged.
func stripCodeFence(text string) (string, bool) {
	if !strings.HasPrefix(text, "```") {
		return text, true
	}
	newline := strings.IndexByte(text, '\n')
	if newline < 0 || !strings.HasSuffix(text, "```") {
		return "", false
	}
	if language := strings.TrimSpace(text[3:newline]); language != "" && language != "json" {
		return "", false
	}
	inner := text[newline+1 : len(text)-3]
	if strings.Contains(inner, "```") {
		return "", false
	}
	return strings.TrimSpace(inner), true
}

// splitToolCallJSON returns the JSON objects that make up the text, requiring
// that nothing but whitespace and ';' separators surround them.
func splitToolCallJSON(text string) ([]json.RawMessage, bool) {
	if strings.HasPrefix(text, "[") {
		decoder := json.NewDecoder(strings.NewReader(text))
		var objects []json.RawMessage
		if err := decoder.Decode(&objects); err != nil {
			return nil, false
		}
		if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
			return nil, false
		}
		return objects, true
	}
	var objects []json.RawMessage
	for text != "" {
		if !strings.HasPrefix(text, "{") || len(objects) >= maxTextToolCalls {
			return nil, false
		}
		decoder := json.NewDecoder(strings.NewReader(text))
		var object json.RawMessage
		if err := decoder.Decode(&object); err != nil {
			return nil, false
		}
		objects = append(objects, object)
		rest := strings.TrimSpace(text[decoder.InputOffset():])
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ";") {
			return nil, false
		}
		text = strings.TrimSpace(rest[1:])
	}
	return objects, true
}

func parseTextToolCall(object json.RawMessage, offered map[string]Tool) (ToolCall, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil || fields == nil {
		return ToolCall{}, false
	}
	for key := range fields {
		switch key {
		case "type", "name", "parameters", "arguments":
		default:
			return ToolCall{}, false
		}
	}
	if raw, ok := fields["type"]; ok {
		var callType string
		if err := json.Unmarshal(raw, &callType); err != nil || callType != "function" {
			return ToolCall{}, false
		}
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil {
		return ToolCall{}, false
	}
	tool, ok := offered[name]
	if !ok {
		return ToolCall{}, false
	}
	rawArguments, hasParameters := fields["parameters"]
	if extra, hasArguments := fields["arguments"]; hasArguments {
		if hasParameters {
			return ToolCall{}, false
		}
		rawArguments = extra
	}
	arguments := map[string]any{}
	if rawArguments != nil {
		arguments, ok = decodeTextToolArguments(rawArguments)
		if !ok {
			return ToolCall{}, false
		}
	}
	coerceNumericArguments(arguments, tool.Function.Parameters)
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return ToolCall{}, false
	}
	return ToolCall{Type: "function", Function: FunctionCall{Name: name, Arguments: string(encoded)}}, true
}

// decodeTextToolArguments accepts a JSON object, or a string holding a JSON
// object, and rejects everything else.
func decodeTextToolArguments(raw json.RawMessage) (map[string]any, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return nil, false
		}
		raw = []byte(strings.TrimSpace(encoded))
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var arguments map[string]any
	if err := decoder.Decode(&arguments); err != nil || arguments == nil {
		return nil, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, false
	}
	return arguments, true
}

// coerceNumericArguments converts numeric strings (for example "limit": "5")
// into numbers, but only for top-level parameters that the tool's JSON schema
// declares as integer or number. Other values are left for the tool to
// validate.
func coerceNumericArguments(arguments map[string]any, schema map[string]any) {
	properties, _ := schema["properties"].(map[string]any)
	for key, value := range arguments {
		text, ok := value.(string)
		if !ok {
			continue
		}
		property, _ := properties[key].(map[string]any)
		text = strings.TrimSpace(text)
		switch property["type"] {
		case "integer":
			if _, err := strconv.ParseInt(text, 10, 64); err == nil {
				arguments[key] = json.Number(text)
			}
		case "number":
			if number, err := strconv.ParseFloat(text, 64); err == nil && !math.IsNaN(number) && !math.IsInf(number, 0) {
				arguments[key] = json.Number(strconv.FormatFloat(number, 'f', -1, 64))
			}
		}
	}
}
