package access

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/synthient/cli/internal/feed"
	"github.com/synthient/synthient-go"
)

func TestEveryStreamHasScopes(t *testing.T) {
	for _, stream := range feed.Streams {
		if Required(stream, "feed") == "" {
			t.Errorf("stream %q has no feed scope", stream.Name)
		}
		if Required(stream, "stream") == "" {
			t.Errorf("stream %q has no stream scope", stream.Name)
		}
	}
}

func TestRequiredJA4TScopes(t *testing.T) {
	stream, ok := feed.Find("ja4t")
	if !ok {
		t.Fatal("feed.Find(\"ja4t\") did not find stream")
	}
	if got := Required(stream, "feed"); got != synthient.ScopeJA4TFeed {
		t.Errorf("Required(ja4t, feed) = %q, want %q", got, synthient.ScopeJA4TFeed)
	}
	if got := Required(stream, "stream"); got != synthient.ScopeJA4TStream {
		t.Errorf("Required(ja4t, stream) = %q, want %q", got, synthient.ScopeJA4TStream)
	}
}

func newAccountServer(t *testing.T, status int, scopes ...synthient.Scope) (*synthient.Client, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v4/account/me" {
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		quoted := make([]string, 0, len(scopes))
		for _, scope := range scopes {
			quoted = append(quoted, fmt.Sprintf("%q", scope))
		}
		_, _ = fmt.Fprintf(w, `{"email":"user@example.com","scopes":[%s]}`, strings.Join(quoted, ","))
	}))
	t.Cleanup(srv.Close)
	client, err := synthient.NewClient("test-key", synthient.WithBaseURL(srv.URL+"/api/v4"), synthient.WithMaxRetries(0))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, &calls
}

func TestDiagnoseErrorPassesThroughWithoutRequests(t *testing.T) {
	client, calls := newAccountServer(t, http.StatusOK)
	plain := errors.New("boom")
	tests := map[string]error{
		"nil":     nil,
		"plain":   plain,
		"wrapped": fmt.Errorf("download: %w", plain),
		"401":     &synthient.APIError{StatusCode: http.StatusUnauthorized},
		"404":     &synthient.APIError{StatusCode: http.StatusNotFound},
		"500":     fmt.Errorf("wrapped: %w", &synthient.APIError{StatusCode: http.StatusInternalServerError}),
		"429":     &synthient.APIError{StatusCode: http.StatusTooManyRequests},
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			got := DiagnoseError(t.Context(), client, in, synthient.ScopeProxyFeeds)
			if got != in {
				t.Errorf("DiagnoseError(%v) = %v, want the original error", in, got)
			}
		})
	}
	forbidden := &synthient.APIError{StatusCode: http.StatusForbidden}
	if got := DiagnoseError(t.Context(), client, forbidden, ""); got != error(forbidden) {
		t.Errorf("DiagnoseError with empty scope = %v, want original error", got)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("made %d HTTP requests, want 0", n)
	}
}

func TestDiagnoseErrorForbiddenMissingScope(t *testing.T) {
	client, calls := newAccountServer(t, http.StatusOK, synthient.ScopeBasic, synthient.ScopeTorrentsFeed)
	in := fmt.Errorf("download: %w", &synthient.APIError{StatusCode: http.StatusForbidden})
	got := DiagnoseError(t.Context(), client, in, synthient.ScopeProxyFeeds)
	var missing MissingScopeError
	if !errors.As(got, &missing) {
		t.Fatalf("DiagnoseError = %v, want MissingScopeError", got)
	}
	if missing.Scope != synthient.ScopeProxyFeeds {
		t.Errorf("MissingScopeError.Scope = %q, want %q", missing.Scope, synthient.ScopeProxyFeeds)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("made %d HTTP requests, want 1", n)
	}
}

func TestDiagnoseErrorForbiddenScopePresent(t *testing.T) {
	client, calls := newAccountServer(t, http.StatusOK, synthient.ScopeBasic, synthient.ScopeProxyFeeds)
	in := &synthient.APIError{StatusCode: http.StatusForbidden}
	got := DiagnoseError(t.Context(), client, in, synthient.ScopeProxyFeeds)
	if got != error(in) {
		t.Errorf("DiagnoseError = %v, want the original error", got)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("made %d HTTP requests, want 1", n)
	}
}

func TestDiagnoseErrorAccountLookupFails(t *testing.T) {
	client, _ := newAccountServer(t, http.StatusForbidden)
	in := &synthient.APIError{StatusCode: http.StatusForbidden}
	got := DiagnoseError(t.Context(), client, in, synthient.ScopeProxyFeeds)
	if got != error(in) {
		t.Errorf("DiagnoseError = %v, want the original error", got)
	}
}
