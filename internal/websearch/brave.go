package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"julie.ai/internal/telemetry"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	braveEndpoint = "https://api.search.brave.com/res/v1/web/search"
	maxBodyBytes  = 1 << 20
)

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

type Brave struct {
	apiKey   string
	endpoint string
	client   *http.Client
}

func NewBrave(apiKey string) (*Brave, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("BRAVE_SEARCH_API_KEY is required")
	}
	return &Brave{
		apiKey: apiKey, endpoint: braveEndpoint,
		client: &http.Client{
			Timeout: 8 * time.Second,
			// Search URLs carry the user's query; record them without it.
			Transport: telemetry.RedactedTransport(nil),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (brave *Brave) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	params := url.Values{"q": {query}, "count": {strconv.Itoa(limit)}, "text_decorations": {"false"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, brave.endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("create Brave Search request")
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Subscription-Token", brave.apiKey)
	response, err := brave.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("Brave Search request failed or timed out")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("Brave Search rate limit or quota exceeded")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Brave Search returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Brave Search response")
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("Brave Search response exceeds size limit")
	}
	var payload struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid Brave Search response")
	}
	results := []Result{}
	for _, item := range payload.Web.Results {
		if len(results) >= limit {
			break
		}
		if result, ok := searchResult(item.Title, item.URL, item.Description); ok {
			results = append(results, result)
		}
	}
	return results, nil
}

func searchResult(title, address, snippet string) (Result, bool) {
	if len(address) > 2048 {
		return Result{}, false
	}
	link, err := url.Parse(address)
	if err != nil || link.Hostname() == "" || link.User != nil || (link.Scheme != "http" && link.Scheme != "https") {
		return Result{}, false
	}
	return Result{Title: truncate(title, 300), URL: address, Snippet: truncate(snippet, 1000)}, true
}

func truncate(value string, limit int) string {
	characters := []rune(value)
	if len(characters) > limit {
		return string(characters[:limit])
	}
	return value
}
