package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"julie.ai/internal/knowledge"
	"julie.ai/internal/telemetry"
)

type Model struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	APIType     string `json:"apiType"`
	ToolCalling bool   `json:"toolCalling"`
}

type Config struct {
	APIKey          string                      `json:"apiKey"`
	APIType         string                      `json:"apiType"`
	Models          []Model                     `json:"models"`
	Embeddings      knowledge.EmbeddingConfig   `json:"embeddings"`
	VectorStore     knowledge.VectorStoreConfig `json:"vectorStore"`
	EmbeddingAPIKey string                      `json:"-"`
}

func LoadConfig(path, modelID string) (Config, Model, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, Model{}, fmt.Errorf("read model config: %w", err)
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return Config{}, Model{}, fmt.Errorf("decode model config: %w", err)
	}
	if key, ok := os.LookupEnv("JULIE_API_KEY"); ok {
		config.APIKey = key
	}
	if key, ok := os.LookupEnv("JULIE_EMBEDDING_API_KEY"); ok {
		config.EmbeddingAPIKey = key
	}
	for _, model := range config.Models {
		if modelID != "" && model.ID != modelID {
			continue
		}
		apiType := model.APIType
		if apiType == "" {
			apiType = config.APIType
		}
		if apiType != "chat-completions" {
			return Config{}, Model{}, fmt.Errorf("unsupported API type %q", apiType)
		}
		endpoint, err := url.Parse(model.URL)
		if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.User != nil {
			return Config{}, Model{}, fmt.Errorf("invalid model endpoint")
		}
		if model.ID == "" {
			return Config{}, Model{}, fmt.Errorf("model ID must not be empty")
		}
		return config, model, nil
	}
	return Config{}, Model{}, fmt.Errorf("no matching model in config (requested %q)", modelID)
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type completionRequest struct {
	Model      string    `json:"model"`
	Messages   []Message `json:"messages"`
	Tools      []Tool    `json:"tools,omitempty"`
	ToolChoice string    `json:"tool_choice,omitempty"`
	Stream     bool      `json:"stream"`
}

type Client struct {
	Model  Model
	APIKey string
	HTTP   *http.Client
}

func NewClient(config Config, model Model) *Client {
	return &Client{Model: model, APIKey: config.APIKey, HTTP: &http.Client{
		Timeout:   120 * time.Second,
		Transport: telemetry.Transport(nil),
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Complete sends one chat completion request inside a GenAI "chat" span and
// records token usage, latency, and (when enabled) the response content.
func (client *Client) Complete(ctx context.Context, messages []Message, tools []Tool) (Message, error) {
	attrs := append([]attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.provider.name", genAIProvider()),
		attribute.String("gen_ai.request.model", client.Model.ID),
		attribute.Int("julie.request.messages", len(messages)),
		attribute.Int("julie.request.tools", len(tools)),
	}, serverAttributes(client.Model.URL)...)
	ctx, span := tracer.Start(ctx, "chat "+client.Model.ID, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	defer span.End()
	start := time.Now()
	message, info, err := client.complete(ctx, messages, tools)
	recordChat(ctx, span, client.Model.ID, info, time.Since(start), err)
	if err == nil {
		span.SetAttributes(attribute.Int("julie.response.tool_calls", len(message.ToolCalls)))
		if telemetry.CaptureContent() {
			fields := []any{"gen_ai.request.model", client.Model.ID, "gen_ai.response.id", info.ID,
				"gen_ai.response.finish_reason", info.FinishReason}
			fields = append(fields, telemetry.ContentAttrs("gen_ai.output.messages", messagesJSON([]Message{message}))...)
			telemetry.LogContent(ctx, "gen_ai.choice", fields...)
		}
	}
	return message, err
}

func (client *Client) complete(ctx context.Context, messages []Message, tools []Tool) (Message, responseInfo, error) {
	var info responseInfo
	payload := completionRequest{Model: client.Model.ID, Messages: messages}
	if client.Model.ToolCalling && len(tools) > 0 {
		payload.Tools = tools
		payload.ToolChoice = "auto"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return Message{}, info, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.Model.URL, bytes.NewReader(data))
	if err != nil {
		return Message{}, info, err
	}
	request.Header.Set("Content-Type", "application/json")
	if client.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+client.APIKey)
	}
	response, err := client.HTTP.Do(request)
	if err != nil {
		return Message{}, info, fmt.Errorf("call model: %w", err)
	}
	defer response.Body.Close()
	const maxResponseBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return Message{}, info, fmt.Errorf("read model response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return Message{}, info, fmt.Errorf("model response exceeds 4 MiB")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return Message{}, info, fmt.Errorf("model returned HTTP %d", response.StatusCode)
	}
	var result struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return Message{}, info, fmt.Errorf("decode model response: %w", err)
	}
	if len(result.Choices) == 0 {
		return Message{}, info, fmt.Errorf("model returned no choices")
	}
	info = responseInfo{ID: result.ID, Model: result.Model, FinishReason: result.Choices[0].FinishReason,
		InputTokens: result.Usage.PromptTokens, OutputTokens: result.Usage.CompletionTokens}
	message := result.Choices[0].Message
	if message.Role != "assistant" || (strings.TrimSpace(message.Content) == "" && len(message.ToolCalls) == 0) {
		return Message{}, info, fmt.Errorf("model returned an invalid assistant message")
	}
	if len(message.ToolCalls) == 0 && len(payload.Tools) > 0 {
		// Some proxies return a Llama model's tool call as plain text content
		// instead of structured tool_calls; recover it so the tool actually runs.
		if calls, ok := parseTextToolCalls(message.Content, payload.Tools); ok {
			message.ToolCalls = calls
			message.Content = ""
		}
	}
	return message, info, nil
}
