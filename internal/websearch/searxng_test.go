package websearch

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSearXNGSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil || request.Method != http.MethodPost || request.URL.Path != "/prefix/search" || request.URL.RawQuery != "" ||
			request.PostForm.Get("q") != "Go & MCP" || request.PostForm.Get("format") != "json" || request.PostForm.Get("categories") != "general" {
			t.Error("unexpected SearXNG request")
		}
		fmt.Fprint(writer, `{"results":[{"url":"javascript:bad"},{"title":"Reference","url":"https://example.test/","content":"Snippet"},{"url":"https://overflow.test/"}]}`)
	}))
	t.Cleanup(server.Close)
	provider, err := NewSearXNG(server.URL + "/prefix/")
	if err != nil {
		t.Fatal(err)
	}
	results, err := provider.Search(t.Context(), "Go & MCP", 1)
	want := Result{Title: "Reference", URL: "https://example.test/", Snippet: "Snippet"}
	if err != nil || len(results) != 1 || results[0] != want {
		t.Fatalf("Search = %v, %v; want %v", results, err, want)
	}
}

func TestSearXNGSearchResponses(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"empty", http.StatusOK, `{"results":[]}`, ""},
		{"forbidden", http.StatusForbidden, "private upstream details", "JSON output"},
		{"limited", http.StatusTooManyRequests, "private upstream details", "rate limit"},
		{"redirect", http.StatusTemporaryRedirect, "", "HTTP 307"},
		{"malformed", http.StatusOK, "{", "invalid SearXNG response"},
		{"missing results", http.StatusOK, `{}`, "invalid SearXNG response"},
		{"oversized", http.StatusOK, strings.Repeat(" ", maxBodyBytes+1), "exceeds size limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/search" {
					t.Error("followed upstream redirect")
				}
				writer.Header().Set("Location", "/redirect")
				writer.WriteHeader(test.status)
				fmt.Fprint(writer, test.body)
			}))
			t.Cleanup(server.Close)
			provider, err := NewSearXNG(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			results, err := provider.Search(t.Context(), "private query", 5)
			if test.want == "" {
				if err != nil || results == nil || len(results) != 0 {
					t.Fatalf("expected empty results, got %v, %v", results, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private") {
				t.Fatalf("Search error = %v; want %q without private details", err, test.want)
			}
		})
	}
}

func TestSearXNGTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil {
			return
		}
		select {
		case <-request.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	provider, err := NewSearXNG(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	provider.client.Timeout = 25 * time.Millisecond
	if _, err := provider.Search(t.Context(), "test query", 5); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout, got %v", err)
	}
}

func TestSearXNGInvalidBaseURL(t *testing.T) {
	for _, address := range []string{"", "/search", "ftp://example.test", "https://user@example.test", "http://example.test?q=test", "http://example.test#fragment"} {
		if _, err := NewSearXNG(address); err == nil {
			t.Errorf("accepted invalid base URL %q", address)
		}
	}
}
