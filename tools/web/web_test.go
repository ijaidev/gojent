package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/web"
)

func TestWebFetchTool_HTMLCleaning(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`
			<!DOCTYPE html>
			<html>
			<head>
				<title>Test Page</title>
				<style>body { font-size: 16px; }</style>
				<script>console.log("ignore me");</script>
			</head>
			<body>
				<h1>Welcome to Gojent</h1>
				<p>Autonomous AI agents in Go.</p>
			</body>
			</html>
		`))
	}))
	defer ts.Close()

	fetchTool, err := web.NewWebFetchTool()
	if err != nil {
		t.Fatalf("failed to create web_fetch tool: %v", err)
	}

	inputBytes, _ := json.Marshal(web.FetchInput{
		URL: ts.URL,
	})

	resAny, err := fetchTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}

	res := resAny.Data.(web.FetchOutput)
	if res.StatusCode != 200 {
		t.Errorf("expected 200, got %d", res.StatusCode)
	}
	if strings.Contains(res.Content, "console.log") {
		t.Errorf("expected script tags to be stripped, got: %s", res.Content)
	}
	if strings.Contains(res.Content, "font-size") {
		t.Errorf("expected style tags to be stripped, got: %s", res.Content)
	}
	if !strings.Contains(res.Content, "Welcome to Gojent") {
		t.Errorf("expected page title in content, got: %s", res.Content)
	}
}

func TestWebSearchTool_Mock(t *testing.T) {
	mock := &web.MockSearchProvider{
		Results: []web.SearchResult{
			{Title: "Gojent Docs", URL: "https://gojent.dev", Snippet: "Build AI agents in Go"},
			{Title: "Go Docs", URL: "https://go.dev", Snippet: "The Go Programming Language"},
		},
	}

	searchTool, err := web.NewWebSearchTool(mock)
	if err != nil {
		t.Fatalf("failed to create search tool: %v", err)
	}

	inputBytes, _ := json.Marshal(web.SearchInput{
		Query:      "gojent agent",
		MaxResults: 1,
	})

	resAny, err := searchTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}

	res := resAny.Data.(web.SearchOutput)
	if res.Total != 1 {
		t.Errorf("expected 1 result, got %d", res.Total)
	}
	if res.Results[0].Title != "Gojent Docs" {
		t.Errorf("unexpected first result: %+v", res.Results[0])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTavilySearch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body, wantErr string
	}{
		{"success", 200, `{"results":[{"title":"Go","url":"https://go.dev","content":"Docs"}]}`, ""},
		{"rate limit", 429, "", "status 429"},
		{"malformed", 200, "{", "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				if r.Method != http.MethodPost || r.URL.String() != "https://api.tavily.com/search" || r.Header.Get("Content-Type") != "application/json" {
					t.Fatalf("unexpected request %s %s, headers %v", r.Method, r.URL, r.Header)
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if payload["query"] != "Go" || payload["max_results"] != float64(5) || payload["api_key"] != "test" || payload["include_answer"] != false || payload["search_depth"] != "basic" {
					t.Errorf("unexpected payload %v", payload)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			search, err := web.NewWebSearchTool(&web.TavilySearchProvider{APIKey: "test", Client: client})
			if err != nil {
				t.Fatal(err)
			}
			result, err := search.Execute(t.Context(), tool.Call{Arguments: json.RawMessage(`{"query":"Go"}`)})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := result.Data.(web.SearchOutput)
			if got.Query != "Go" || got.Total != 1 || len(got.Results) != 1 || got.Results[0] != (web.SearchResult{Title: "Go", URL: "https://go.dev", Snippet: "Docs"}) {
				t.Fatalf("unexpected search output %+v", got)
			}
		})
	}
}

func TestFetchBoundsAndHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Source") != "demo" || r.Header.Get("Accept") != "text/plain" {
			t.Errorf("headers: %v", r.Header)
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "abcdefgh")
	}))
	defer server.Close()
	fetch, err := web.NewWebFetchTool(web.FetchConfig{Client: server.Client(), MaxBytes: 4, DefaultHeader: map[string]string{"X-Source": "demo", "Accept": "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(web.FetchInput{URL: server.URL, TimeoutSeconds: 5, Headers: map[string]string{"Accept": "text/plain"}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := fetch.Execute(t.Context(), tool.Call{Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	got := result.Data.(web.FetchOutput)
	if got.Content != "abcd" || got.StatusCode != http.StatusPartialContent || got.URL != server.URL {
		t.Errorf("unexpected response %+v", got)
	}
}

func TestWebTools_Annotations(t *testing.T) {
	fetchTool, err := web.NewWebFetchTool()
	if err != nil {
		t.Fatalf("NewWebFetchTool: %v", err)
	}
	searchTool, err := web.NewWebSearchTool(&web.MockSearchProvider{})
	if err != nil {
		t.Fatalf("NewWebSearchTool: %v", err)
	}

	want := tool.Annotations{ReadOnly: true, OpenWorld: true}
	for _, tc := range []struct {
		name string
		tool tool.Tool
	}{
		{name: "web_fetch", tool: fetchTool},
		{name: "web_search", tool: searchTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.tool.Spec()
			if spec.Name != tc.name {
				t.Errorf("tool name = %q, want %q", spec.Name, tc.name)
			}
			if spec.Annotations != want {
				t.Errorf("Annotations = %+v, want %+v", spec.Annotations, want)
			}
		})
	}
}

func TestWebFetchTool_RejectsInvalidInput(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	fetch, err := web.NewWebFetchTool(web.FetchConfig{Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		input web.FetchInput
	}{
		{name: "empty url", input: web.FetchInput{}},
		{name: "missing host", input: web.FetchInput{URL: "https://"}},
		{name: "port only host", input: web.FetchInput{URL: "http://:8080/"}},
		{name: "ftp scheme", input: web.FetchInput{URL: "ftp://example.com/file"}},
		{name: "file scheme", input: web.FetchInput{URL: "file:///etc/passwd"}},
		{name: "no scheme", input: web.FetchInput{URL: "example.com/page"}},
		{name: "negative timeout", input: web.FetchInput{URL: server.URL, TimeoutSeconds: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fetch.Execute(t.Context(), tool.Call{Arguments: args}); !errors.Is(err, tool.ErrInvalidInput) {
				t.Fatalf("expected tool.ErrInvalidInput, got %v", err)
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("invalid input issued %d HTTP requests, want 0", got)
	}
}

func TestWebFetchTool_DefaultHeaderIsCloned(t *testing.T) {
	got := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	headers := map[string]string{"X-Source": "original"}
	fetch, err := web.NewWebFetchTool(web.FetchConfig{Client: server.Client(), DefaultHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	headers["X-Source"] = "mutated"
	headers["X-Extra"] = "added later"

	args, err := json.Marshal(web.FetchInput{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.Execute(t.Context(), tool.Call{Arguments: args}); err != nil {
		t.Fatal(err)
	}
	header := <-got
	if header.Get("X-Source") != "original" {
		t.Fatalf("X-Source = %q, want the value at construction time", header.Get("X-Source"))
	}
	if header.Get("X-Extra") != "" {
		t.Fatalf("X-Extra = %q, want it absent (added after construction)", header.Get("X-Extra"))
	}
}

func TestWebFetchTool_OversizedTimeoutIsCapped(t *testing.T) {
	var deadline time.Time
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var ok bool
		deadline, ok = r.Context().Deadline()
		if !ok {
			t.Error("expected a context deadline on the request")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    r,
		}, nil
	})
	fetch, err := web.NewWebFetchTool(web.FetchConfig{Client: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(web.FetchInput{URL: "https://example.com", TimeoutSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if _, err := fetch.Execute(t.Context(), tool.Call{Arguments: args}); err != nil {
		t.Fatal(err)
	}
	if deadline.Before(before.Add(300*time.Second)) || deadline.After(time.Now().Add(300*time.Second)) {
		t.Fatalf("deadline %v, want the 300s cap from %v", deadline, before)
	}
}
