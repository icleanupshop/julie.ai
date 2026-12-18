package websearch

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"julie.ai/internal/agent"
)

func TestWebSearchThroughMCPGateway(t *testing.T) {
	for _, provider := range []string{"brave", "searxng"} {
		t.Run(provider, func(t *testing.T) { testWebSearchThroughMCPGateway(t, provider) })
	}
}

func testWebSearchThroughMCPGateway(t *testing.T, provider string) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if provider == "searxng" {
			if err := request.ParseForm(); err != nil || request.URL.Path != "/search" || request.PostForm.Get("q") != "Go release notes" || request.PostForm.Get("format") != "json" {
				t.Error("unexpected upstream SearXNG request")
			}
			fmt.Fprint(writer, `{"results":[{"title":"Release notes","url":"https://go.dev/doc/devel/release","content":"Go releases"}]}`)
			return
		}
		if request.URL.Query().Get("q") != "Go release notes" || request.URL.Query().Get("count") != "5" || request.Header.Get("X-Subscription-Token") != "brave-key" {
			t.Error("unexpected upstream search request")
		}
		fmt.Fprint(writer, `{"web":{"results":[{"title":"Release notes","url":"https://go.dev/doc/devel/release","description":"Go releases"}]}}`)
	}))
	t.Cleanup(upstream.Close)
	var searcher Searcher
	var err error
	if provider == "searxng" {
		searcher, err = NewSearXNG(upstream.URL)
	} else {
		var brave *Brave
		brave, err = NewBrave("brave-key")
		if err == nil {
			brave.endpoint = upstream.URL
			searcher = brave
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	client := connectThroughGateway(t, searcher)
	for _, arguments := range []string{`{}`, `{"query":"   "}`, `{"query":"public","limit":0}`, `{"query":"public","limit":11}`, `{"query":"public","other":true}`} {
		if _, err := client.Call(t.Context(), agent.FunctionCall{Name: "web_search", Arguments: arguments}); err == nil {
			t.Errorf("invalid arguments accepted: %s", arguments)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid arguments reached upstream")
	}
	want := Result{Title: "Release notes", URL: "https://go.dev/doc/devel/release", Snippet: "Go releases"}
	answer := "See the Go release notes at " + want.URL
	modelServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Tools    []agent.Tool    `json:"tools"`
			Messages []agent.Message `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Messages) == 0 {
			t.Errorf("invalid model request: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != "web_search" {
			t.Errorf("model received tools %v; want web_search", payload.Tools)
		}
		last := payload.Messages[len(payload.Messages)-1]
		switch last.Role {
		case "user":
			fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"search-1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"  Go release notes  \"}"}}]}}]}`)
		case "tool":
			var results []Result
			if err := json.Unmarshal([]byte(last.Content), &results); err != nil || last.ToolCallID != "search-1" || len(results) != 1 || results[0] != want {
				t.Errorf("model received tool message %+v; want %v", last, want)
			}
			fmt.Fprintf(writer, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, answer)
		default:
			t.Errorf("unexpected last message role %q", last.Role)
			writer.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(modelServer.Close)
	julie := agent.New(agent.NewClient(agent.Config{}, agent.Model{ID: "test", URL: modelServer.URL, ToolCalling: true}), nil, 3)
	julie.MCPTools = client
	got, err := julie.Ask(t.Context(), "Search the web for Go release notes and cite the source")
	if err != nil || got != answer || calls.Load() != 1 {
		t.Fatalf("Ask = %q, %v in %d upstream calls; want %q in one call", got, err, calls.Load(), answer)
	}
}

func TestLiveBraveSearchThroughMCPGateway(t *testing.T) {
	apiKey := os.Getenv("BRAVE_SEARCH_API_KEY")
	if os.Getenv("JULIE_TEST_LIVE_SEARCH") != "1" || strings.TrimSpace(apiKey) == "" {
		t.Skip("set JULIE_TEST_LIVE_SEARCH=1 and BRAVE_SEARCH_API_KEY to run the live smoke test")
	}
	brave, err := NewBrave(apiKey)
	if err != nil {
		t.Fatal(err)
	}
	results := callSearch(t, connectThroughGateway(t, brave), `{"query":"Go programming language official release notes","limit":2}`)
	if len(results) == 0 || len(results) > 2 || results[0].Title == "" {
		t.Fatal("expected one or two titled results from Brave Search")
	}
}

func TestLiveSearXNGSearchThroughMCPGateway(t *testing.T) {
	baseURL := os.Getenv("SEARXNG_URL")
	if os.Getenv("JULIE_TEST_LIVE_SEARCH") != "1" || strings.TrimSpace(baseURL) == "" {
		t.Skip("set JULIE_TEST_LIVE_SEARCH=1 and SEARXNG_URL to run the live smoke test")
	}
	searcher, err := NewSearXNG(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	results := callSearch(t, connectThroughGateway(t, searcher), `{"query":"go.dev/doc/devel/release Go release history","limit":10}`)
	if len(results) == 0 || len(results) > 10 {
		t.Fatal("expected one to ten results from SearXNG")
	}
	for _, result := range results {
		link, err := url.Parse(result.URL)
		if err == nil && (link.Hostname() == "go.dev" || link.Hostname() == "golang.org") && link.Path == "/doc/devel/release" && result.Title != "" {
			return
		}
	}
	t.Fatal("expected a titled official Go release notes source in the SearXNG results")
}

func connectThroughGateway(t *testing.T, searcher Searcher) *agent.MCPToolClient {
	t.Helper()
	handler, err := MCPHandler(searcher, "search-token")
	if err != nil {
		t.Fatal(err)
	}
	service := httptest.NewServer(handler)
	t.Cleanup(service.Close)
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated search service returned HTTP %d", unauthorized.Code)
	}
	remote, err := agent.NewMCPToolClient(t.Context(), service.URL+"/mcp", "search-token")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { remote.Close() })
	gateway, err := agent.NewMCPServer(nil, nil, remote)
	if err != nil {
		t.Fatal(err)
	}
	gatewayHandler, err := agent.NewMCPHTTPHandler(gateway, "gateway-token")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gatewayHandler)
	t.Cleanup(server.Close)
	client, err := agent.NewMCPToolClient(t.Context(), server.URL+"/mcp", "gateway-token")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	tools, err := client.Tools(t.Context())
	if err != nil || len(tools) != 1 || tools[0].Function.Name != "web_search" {
		t.Fatalf("discovered tools = %v, %v; want web_search", tools, err)
	}
	return client
}

func callSearch(t *testing.T, client *agent.MCPToolClient, arguments string) []Result {
	t.Helper()
	output, err := client.Call(t.Context(), agent.FunctionCall{Name: "web_search", Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	var results []Result
	if err := json.Unmarshal([]byte(output), &results); err != nil {
		t.Fatal(err)
	}
	return results
}
