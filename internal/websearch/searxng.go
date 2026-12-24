package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"julie.ai/internal/telemetry"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type SearXNG struct {
	endpoint string
	client   *http.Client
}

func NewSearXNG(baseURL string) (*SearXNG, error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Hostname() == "" || (base.Scheme != "http" && base.Scheme != "https") ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, fmt.Errorf("SEARXNG_URL must be an HTTP(S) base URL without credentials, query, or fragment")
	}
	return &SearXNG{
		endpoint: base.JoinPath("search").String(),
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

func (searxng *SearXNG) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	form := url.Values{"q": {query}, "format": {"json"}, "categories": {"general"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, searxng.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("create SearXNG search request")
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := searxng.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("SearXNG request failed or timed out")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, fmt.Errorf("SearXNG returned HTTP 403; check that JSON output is enabled and access is allowed")
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("SearXNG returned HTTP 429; rate limit exceeded")
	default:
		return nil, fmt.Errorf("SearXNG returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read SearXNG response")
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("SearXNG response exceeds size limit")
	}
	var payload struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Results == nil {
		return nil, fmt.Errorf("invalid SearXNG response")
	}
	results := []Result{}
	for _, item := range payload.Results {
		if len(results) >= limit {
			break
		}
		if result, ok := searchResult(item.Title, item.URL, item.Content); ok {
			results = append(results, result)
		}
	}
	return results, nil
}
