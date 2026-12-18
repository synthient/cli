package feed

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/synthient/synthient-go"
)

const (
	// RawReadBufferSize is the size of the buffered reader used for raw
	// NDJSON streams. Lines up to this size are returned without copying.
	RawReadBufferSize = 64 << 10
	// MaxEventSize is the largest NDJSON line accepted from a stream. It
	// matches the limit used by synthient-go.
	MaxEventSize = 16 << 20

	rawUserAgent      = "synthient-cli"
	rawMaxRetries     = 2
	rawMaxErrorSize   = 64 << 10
	rawMaxBackoff     = 30 * time.Second
	rawMaxRetryAfter  = time.Minute
	rawResponseHeader = time.Minute
)

// ErrEventTooLarge is returned when a stream line exceeds MaxEventSize.
var ErrEventTooLarge = fmt.Errorf("feed: stream event exceeds %d bytes", MaxEventSize)

// StreamPath returns the API path of the stream's NDJSON endpoint, such as
// "/feeds/helio/https/stream".
func (s Stream) StreamPath() string {
	return "/" + strings.Join(s.Path, "/") + "/stream"
}

// ResolveBaseURL returns the configured API base URL, or
// synthient.DefaultBaseURL when none is configured.
func ResolveBaseURL(u *url.URL) string {
	if u == nil {
		return synthient.DefaultBaseURL
	}
	return u.String()
}

// RawClient opens feed streams and returns their NDJSON bodies without
// decoding them. It is safe for concurrent use.
type RawClient struct {
	baseURL    string
	apiKey     string
	http       *http.Client
	maxRetries int
	wait       func(ctx context.Context, d time.Duration) error
}

var (
	rawHTTPOnce   sync.Once
	rawHTTPClient *http.Client
)

// defaultRawHTTPClient is shared so connections are reused across streams.
// It sets no overall Timeout, which would kill long-lived streams; only the
// wait for response headers is bounded, as in synthient-go.
func defaultRawHTTPClient() *http.Client {
	rawHTTPOnce.Do(func() {
		var transport http.RoundTripper = http.DefaultTransport
		if t, ok := http.DefaultTransport.(*http.Transport); ok {
			t = t.Clone()
			t.ResponseHeaderTimeout = rawResponseHeader
			transport = t
		}
		rawHTTPClient = &http.Client{
			Transport: transport,
			// Never follow redirects: X-Api-Key is a custom header that
			// net/http would forward to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	})
	return rawHTTPClient
}

// NewRawClient returns a client for baseURL, or synthient.DefaultBaseURL if
// baseURL is empty, that authenticates with apiKey.
func NewRawClient(baseURL string, apiKey string) (*RawClient, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, synthient.ErrMissingAPIKey
	}
	if baseURL == "" {
		baseURL = synthient.DefaultBaseURL
	}
	u, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("feed: invalid base URL: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("feed: invalid base URL %q", baseURL)
	}
	return &RawClient{
		baseURL:    u.String(),
		apiKey:     apiKey,
		http:       defaultRawHTTPClient(),
		maxRetries: rawMaxRetries,
		wait:       sleep,
	}, nil
}

// OpenRawStream opens stream and returns its NDJSON body. See RawClient.Open.
func OpenRawStream(ctx context.Context, baseURL string, apiKey string, stream Stream) (io.ReadCloser, error) {
	client, err := NewRawClient(baseURL, apiKey)
	if err != nil {
		return nil, err
	}
	return client.Open(ctx, stream)
}

// Open opens stream and returns its NDJSON body, which the caller must close.
// A non-200 response returns a *synthient.APIError. Transport errors, 5xx
// responses, and rate limits with a short Retry-After are retried like
// synthient-go does. Cancelling ctx aborts the request and any body read.
func (c *RawClient) Open(ctx context.Context, stream Stream) (io.ReadCloser, error) {
	if len(stream.Path) == 0 {
		return nil, fmt.Errorf("feed: stream %q has no path", stream.Name)
	}
	target := c.baseURL + stream.StreamPath()

	for attempt := 0; ; attempt++ {
		canRetry := attempt < c.maxRetries

		resp, err := c.attempt(ctx, target)
		if err != nil {
			var certErr *tls.CertificateVerificationError
			permanent := errors.As(err, &certErr) || errors.Is(err, http.ErrSchemeMismatch)
			if !canRetry || permanent || ctx.Err() != nil {
				return nil, err
			}
			err = c.wait(ctx, backoff(attempt))
			if err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			return resp.Body, nil
		}

		if canRetry && retryable(resp) {
			retryAfter := parseRetryAfter(resp.Header)
			delay := max(backoff(attempt), retryAfter)
			deadline, ok := ctx.Deadline()
			pastDeadline := ok && time.Until(deadline) <= delay
			if retryAfter <= rawMaxRetryAfter && !pastDeadline {
				drainAndClose(resp)
				err = c.wait(ctx, delay)
				if err != nil {
					return nil, err
				}
				continue
			}
		}

		apiErr := newAPIError(resp)
		drainAndClose(resp)
		return nil, apiErr
	}
}

func (c *RawClient) attempt(ctx context.Context, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("feed: build request: %w", err)
	}
	req.Header.Set("Accept", "application/x-ndjson")
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("User-Agent", rawUserAgent)
	return c.http.Do(req)
}

func retryable(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		// Only the rate limiter sets Retry-After. Other 429s are not transient.
		return resp.Header.Get("Retry-After") != ""
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func backoff(attempt int) time.Duration {
	d := min(time.Second<<min(attempt, 5), rawMaxBackoff)
	jitter := 0.75 + rand.Float64()/2 //nolint:gosec // retry jitter does not need a secure random source
	return time.Duration(float64(d) * jitter)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func drainAndClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, rawMaxErrorSize))
	_ = resp.Body.Close()
}

func parseRetryAfter(h http.Header) time.Duration {
	value := strings.TrimSpace(h.Get("Retry-After"))
	if value == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err == nil {
		return time.Duration(min(max(seconds, 0), 1<<31)) * time.Second
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return max(time.Until(at), 0)
}

type problem struct {
	Type     string          `json:"type"`
	Title    string          `json:"title"`
	Detail   string          `json:"detail"`
	Instance string          `json:"instance"`
	Errors   json.RawMessage `json:"errors"`
}

// newAPIError mirrors synthient-go's error decoding so callers can inspect
// raw-stream failures with errors.AsType[*synthient.APIError].
func newAPIError(resp *http.Response) *synthient.APIError {
	e := &synthient.APIError{
		StatusCode: resp.StatusCode,
		RequestID:  resp.Header.Get("X-Request-ID"),
		RetryAfter: parseRetryAfter(resp.Header),
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, rawMaxErrorSize))
	if err != nil {
		return e
	}
	var p problem
	err = json.Unmarshal(body, &p)
	if err != nil {
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if mediaType == "text/plain" {
			e.Detail = strings.TrimSpace(string(body))
		}
		return e
	}
	e.Type = p.Type
	e.Title = p.Title
	e.Detail = p.Detail
	if e.RequestID == "" {
		e.RequestID = p.Instance
	}
	if len(p.Errors) > 0 {
		_ = json.Unmarshal(p.Errors, &e.Errors)
	}
	return e
}

// LineReader reads NDJSON lines from a stream without decoding them. Lines
// that fit in the read buffer are returned without copying; longer lines, up
// to MaxEventSize, are assembled in a reused buffer.
type LineReader struct {
	br   *bufio.Reader
	long []byte
	max  int
}

// NewLineReader returns a LineReader over r with a RawReadBufferSize buffer.
func NewLineReader(r io.Reader) *LineReader {
	return &LineReader{br: bufio.NewReaderSize(r, RawReadBufferSize), max: MaxEventSize}
}

// Buffered returns the number of bytes that can be read without blocking on
// the underlying reader. Zero means the next Next call may block, so callers
// should flush pending output first.
func (lr *LineReader) Buffered() int {
	return lr.br.Buffered()
}

// Next returns the next non-blank line with surrounding whitespace removed.
// The slice is only valid until the next call. It returns io.EOF after the
// last line, ErrEventTooLarge for a line over MaxEventSize, and any other
// read error as is.
func (lr *LineReader) Next() ([]byte, error) {
	for {
		line, err := lr.readLine()
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				// A final line without a trailing newline is still an event;
				// the error, usually io.EOF, is returned on the next call.
				return trimmed, nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
}

func (lr *LineReader) readLine() ([]byte, error) {
	line, err := lr.br.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, err
	}
	lr.long = append(lr.long[:0], line...)
	for {
		line, err = lr.br.ReadSlice('\n')
		if len(lr.long)+len(line) > lr.max {
			lr.discardLine(err)
			return nil, ErrEventTooLarge
		}
		lr.long = append(lr.long, line...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return lr.long, err
		}
	}
}

// discardLine skips the rest of an oversized line so the reader is left at
// the start of the next one.
func (lr *LineReader) discardLine(err error) {
	for errors.Is(err, bufio.ErrBufferFull) {
		_, err = lr.br.ReadSlice('\n')
	}
}

// RawEvents iterates over the non-blank NDJSON lines of body. Each yielded
// slice is only valid until the next iteration. A read error is yielded once
// and ends the iteration; if ctx is done, its error is yielded instead.
// Reaching the end of body ends the iteration without an error.
func RawEvents(ctx context.Context, body io.Reader) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		lr := NewLineReader(body)
		for {
			line, err := lr.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				yield(nil, fmt.Errorf("feed: read stream: %w", err))
				return
			}
			if !yield(line, nil) {
				return
			}
		}
	}
}
