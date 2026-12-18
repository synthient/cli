package feed

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/synthient/synthient-go"
)

func TestStreamPath(t *testing.T) {
	want := map[string]string{
		"proxies":        "/feeds/proxies/stream",
		"anonymizers":    "/feeds/anonymizers/stream",
		"torrents":       "/feeds/torrents/stream",
		"ja4t":           "/feeds/ja4t/stream",
		"honeypot_http":  "/feeds/helio/http/stream",
		"honeypot_https": "/feeds/helio/https/stream",
		"honeypot_dns":   "/feeds/helio/dns/stream",
		"honeypot_adb":   "/feeds/helio/adb/stream",
	}
	for _, stream := range Streams {
		if got := stream.StreamPath(); got != want[stream.Name] {
			t.Errorf("%s: StreamPath() = %q, want %q", stream.Name, got, want[stream.Name])
		}
	}
}

func TestResolveBaseURL(t *testing.T) {
	if got := ResolveBaseURL(nil); got != synthient.DefaultBaseURL {
		t.Errorf("ResolveBaseURL(nil) = %q, want %q", got, synthient.DefaultBaseURL)
	}
	u, _ := url.Parse("http://localhost:8080/api/v4")
	if got := ResolveBaseURL(u); got != "http://localhost:8080/api/v4" {
		t.Errorf("ResolveBaseURL = %q", got)
	}
}

func TestNewRawClientValidation(t *testing.T) {
	_, err := NewRawClient("", "  ")
	if !errors.Is(err, synthient.ErrMissingAPIKey) {
		t.Errorf("empty key: err = %v, want ErrMissingAPIKey", err)
	}
	for _, bad := range []string{"ftp://example.com", "example.com", "https://example.com?x=1", "https://example.com#f"} {
		_, err = NewRawClient(bad, "key")
		if err == nil {
			t.Errorf("NewRawClient(%q) returned no error", bad)
		}
	}
	client, err := NewRawClient("", "key")
	if err != nil {
		t.Fatalf("default base URL: %v", err)
	}
	if client.baseURL != synthient.DefaultBaseURL {
		t.Errorf("baseURL = %q, want default", client.baseURL)
	}
	client, err = NewRawClient("https://example.com/api/v4/", "key")
	if err != nil {
		t.Fatalf("trailing slash: %v", err)
	}
	if client.baseURL != "https://example.com/api/v4" {
		t.Errorf("baseURL = %q, want trailing slash trimmed", client.baseURL)
	}
}

func testClient(t *testing.T, server *httptest.Server) *RawClient {
	t.Helper()
	client, err := NewRawClient(server.URL+"/api/v4", "test-key")
	if err != nil {
		t.Fatalf("NewRawClient: %v", err)
	}
	client.wait = func(context.Context, time.Duration) error { return nil }
	return client
}

func collect(t *testing.T, ctx context.Context, body io.Reader) ([]string, error) {
	t.Helper()
	var lines []string
	for line, err := range RawEvents(ctx, body) {
		if err != nil {
			return lines, err
		}
		lines = append(lines, string(line))
	}
	return lines, nil
}

func TestOpenSendsStreamRequest(t *testing.T) {
	stream, _ := Find("honeypot_https")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		if r.URL.Path != "/api/v4/feeds/helio/https/stream" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Accept"); got != "application/x-ndjson" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "test-key" {
			t.Errorf("X-Api-Key = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "synthient-cli" {
			t.Errorf("User-Agent = %q", got)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, "{\"tunnel_id\":12345678901234567890}\n\n  {\"a\":1}\r\n{\"b\":2}")
	}))
	defer server.Close()

	body, err := testClient(t, server).Open(context.Background(), stream)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = body.Close() }()
	lines, err := collect(t, context.Background(), body)
	if err != nil {
		t.Fatalf("RawEvents: %v", err)
	}
	want := []string{`{"tunnel_id":12345678901234567890}`, `{"a":1}`, `{"b":2}`}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

func TestOpenRawStreamConvenience(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{}\n")
	}))
	defer server.Close()
	stream, _ := Find("proxies")
	body, err := OpenRawStream(context.Background(), server.URL, "key", stream)
	if err != nil {
		t.Fatalf("OpenRawStream: %v", err)
	}
	_ = body.Close()
}

func TestOpenMapsErrorStatus(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantTitle   string
		wantDetail  string
		wantRequest string
	}{
		{
			name:        "problem json",
			status:      http.StatusPaymentRequired,
			contentType: "application/problem+json",
			body:        `{"type":"https://docs.synthient.com/errors/scope","title":"Missing scope","detail":"needs PROXY_STREAM","instance":"req-1"}`,
			wantTitle:   "Missing scope",
			wantDetail:  "needs PROXY_STREAM",
			wantRequest: "req-1",
		},
		{
			name:        "plain text",
			status:      http.StatusUnauthorized,
			contentType: "text/plain; charset=utf-8",
			body:        "invalid api key\n",
			wantDetail:  "invalid api key",
		},
		{
			name:   "not found",
			status: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			stream, _ := Find("proxies")
			_, err := testClient(t, server).Open(context.Background(), stream)
			apiErr, ok := errors.AsType[*synthient.APIError](err)
			if !ok {
				t.Fatalf("err = %v, want *synthient.APIError", err)
			}
			if apiErr.StatusCode != tt.status || apiErr.Title != tt.wantTitle || apiErr.Detail != tt.wantDetail || apiErr.RequestID != tt.wantRequest {
				t.Errorf("APIError = %+v", apiErr)
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want 1 (no retry)", calls.Load())
			}
		})
	}
}

func TestOpenRetriesTransientErrors(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "{\"ok\":true}\n")
	}))
	defer server.Close()

	stream, _ := Find("proxies")
	body, err := testClient(t, server).Open(context.Background(), stream)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = body.Close()
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestOpenGivesUpAfterRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	stream, _ := Find("proxies")
	_, err := testClient(t, server).Open(context.Background(), stream)
	apiErr, ok := errors.AsType[*synthient.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != time.Second {
		t.Fatalf("err = %#v, want 429 APIError with RetryAfter", err)
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestOpenDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer server.Close()

	stream, _ := Find("proxies")
	_, err := testClient(t, server).Open(context.Background(), stream)
	apiErr, ok := errors.AsType[*synthient.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusFound {
		t.Fatalf("err = %v, want 302 APIError", err)
	}
	if leaked.Load() {
		t.Error("redirect was followed, leaking X-Api-Key")
	}
}

func TestRawEventsStopsOnContextCancel(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{\"n\":1}\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, _ := Find("proxies")
	body, err := testClient(t, server).Open(ctx, stream)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = body.Close() }()

	var got []string
	var streamErr error
	for line, err := range RawEvents(ctx, body) {
		if err != nil {
			streamErr = err
			break
		}
		got = append(got, string(line))
		cancel()
	}
	if len(got) != 1 || got[0] != `{"n":1}` {
		t.Errorf("events = %q", got)
	}
	if !errors.Is(streamErr, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", streamErr)
	}
}

func TestOpenRespectsCancelledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream, _ := Find("proxies")
	_, err := testClient(t, server).Open(ctx, stream)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestLineReaderLongLines(t *testing.T) {
	long := `{"pad":"` + strings.Repeat("x", 3*RawReadBufferSize+17) + `"}`
	longer := `{"pad":"` + strings.Repeat("y", 1<<20) + `"}`
	input := "{\"a\":1}\n" + long + "\n\n" + longer + "\r\n" + "{\"b\":2}"

	lr := NewLineReader(strings.NewReader(input))
	want := []string{`{"a":1}`, long, longer, `{"b":2}`}
	for i, w := range want {
		line, err := lr.Next()
		if err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if string(line) != w {
			t.Fatalf("line %d: got %d bytes, want %d", i, len(line), len(w))
		}
	}
	if _, err := lr.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("final err = %v, want io.EOF", err)
	}
}

func TestLineReaderTooLarge(t *testing.T) {
	tooLong := strings.Repeat("z", 5*RawReadBufferSize)
	input := "{\"a\":1}\n" + tooLong + "\n{\"b\":2}\n"
	lr := NewLineReader(strings.NewReader(input))
	lr.max = 2 * RawReadBufferSize

	line, err := lr.Next()
	if err != nil || string(line) != `{"a":1}` {
		t.Fatalf("first line = %q, %v", line, err)
	}
	if _, err = lr.Next(); !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("err = %v, want ErrEventTooLarge", err)
	}
	line, err = lr.Next()
	if err != nil || string(line) != `{"b":2}` {
		t.Fatalf("line after oversized = %q, %v", line, err)
	}
}

func TestRawEventsYieldsReadErrors(t *testing.T) {
	boom := errors.New("boom")
	r := io.MultiReader(strings.NewReader("{\"a\":1}\n"), &errReader{err: boom})
	lines, err := collect(t, context.Background(), r)
	if len(lines) != 1 || !errors.Is(err, boom) {
		t.Errorf("lines = %q, err = %v", lines, err)
	}
}

type errReader struct{ err error }

func (r *errReader) Read([]byte) (int, error) { return 0, r.err }

func TestLineReaderZeroAllocs(t *testing.T) {
	line := []byte(`{"ip":"1.2.3.4","provider":"BRIGHTDATA","type":"RESIDENTIAL","country_code":"US","asn":7922,"timestamp":1760000000}` + "\n")
	input := bytes.Repeat(line, 1000)
	r := bytes.NewReader(input)
	lr := NewLineReader(r)
	allocs := testing.AllocsPerRun(10, func() {
		r.Reset(input)
		lr.br.Reset(r)
		for {
			_, err := lr.Next()
			if err != nil {
				break
			}
		}
	})
	if allocs != 0 {
		t.Errorf("allocs per 1000 lines = %v, want 0", allocs)
	}
}

func BenchmarkLineReader(b *testing.B) {
	line := []byte(`{"timestamp":1760000000000,"tunnel_id":12345678901234567890,"domain":"example.com","port":443,"protocol":"https","meta":{"proxy_ip":"1.2.3.4","server":"s1","pool_id":"p","provider":"BRIGHTDATA"}}` + "\n")
	input := bytes.Repeat(line, 1000)
	r := bytes.NewReader(input)
	lr := NewLineReader(r)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		r.Reset(input)
		lr.br.Reset(r)
		for {
			_, err := lr.Next()
			if err != nil {
				break
			}
		}
	}
}
