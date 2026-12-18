package websearch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBraveSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		if request.Method != http.MethodGet || request.Header.Get("X-Subscription-Token") != "api-key" ||
			query.Get("q") != "Go & MCP" || query.Get("count") != "1" || query.Get("text_decorations") != "false" {
			t.Error("unexpected Brave Search request")
		}
		fmt.Fprint(writer, `{"web":{"results":[{"url":"javascript:bad"},{"title":"Reference","url":"https://example.test/","description":"Snippet"},{"url":"https://overflow.test/"}]}}`)
	}))
	defer server.Close()
	brave, err := NewBrave("api-key")
	if err != nil {
		t.Fatal(err)
	}
	brave.endpoint = server.URL
	results, err := brave.Search(context.Background(), "Go & MCP", 1)
	want := Result{Title: "Reference", URL: "https://example.test/", Snippet: "Snippet"}
	if err != nil || len(results) != 1 || results[0] != want {
		t.Fatalf("Search = %v, %v; want %v", results, err, want)
	}
}

func TestBraveSearchFailures(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"quota", http.StatusTooManyRequests, "private upstream details", "quota exceeded"},
		{"upstream", http.StatusBadGateway, "private upstream details", "HTTP 502"},
		{"redirect", http.StatusFound, "", "HTTP 302"},
		{"invalid JSON", http.StatusOK, "{", "invalid Brave Search response"},
		{"huge response", http.StatusOK, strings.Repeat(" ", maxBodyBytes+1), "exceeds size limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/" {
					t.Error("followed upstream redirect")
				}
				writer.Header().Set("Location", "/redirect")
				writer.WriteHeader(test.status)
				fmt.Fprint(writer, test.body)
			}))
			defer server.Close()
			brave, err := NewBrave("api-key")
			if err != nil {
				t.Fatal(err)
			}
			brave.endpoint = server.URL
			_, err = brave.Search(context.Background(), "private query", 5)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private") {
				t.Fatalf("Search error = %v; want %q without private details", err, test.want)
			}
		})
	}
}
