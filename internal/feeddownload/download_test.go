package feeddownload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/synthient/cli/internal/feed"
	"github.com/synthient/cli/internal/output"
	"github.com/synthient/synthient-go"
)

const testSnapshot = "2026-05-03"

// fakeAPI serves a snapshot's metadata, the export redirect, and the storage
// download for the proxies feed.
type fakeAPI struct {
	payload  []byte
	checksum string
	// latency is added to every request, to model a network round trip.
	latency time.Duration
	// metaStatus and downloadStatus override the response status when set.
	metaStatus     int
	downloadStatus int
	// hangStorage makes storage send part of the body and then wait for the
	// client to go away.
	hangStorage bool

	requests     atomic.Int64
	metaRequests atomic.Int64
}

func newFakeAPI(tb testing.TB, payload []byte) *fakeAPI {
	tb.Helper()
	sum := sha256.Sum256(payload)
	return &fakeAPI{payload: payload, checksum: hex.EncodeToString(sum[:])}
}

func (f *fakeAPI) start(tb testing.TB) *synthient.Client {
	tb.Helper()
	exportPath := "/api/v4/feeds/proxies/export/" + testSnapshot
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if f.latency > 0 {
			time.Sleep(f.latency)
		}
		switch r.URL.Path {
		case exportPath + "/meta":
			f.metaRequests.Add(1)
			if f.metaStatus != 0 {
				writeProblem(w, f.metaStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(
				w,
				`{"id":%q,"stream":"proxies","kind":"daily","format":"parquet","size":%d,"checksum":%q}`,
				testSnapshot, len(f.payload), f.checksum,
			)
		case exportPath:
			if f.downloadStatus != 0 {
				writeProblem(w, f.downloadStatus)
				return
			}
			http.Redirect(w, r, srv.URL+"/storage/proxies.parquet", http.StatusTemporaryRedirect)
		case "/storage/proxies.parquet":
			w.Header().Set("Content-Type", "application/octet-stream")
			if f.hangStorage {
				w.Header().Set("Content-Length", strconv.Itoa(len(f.payload)))
				_, _ = w.Write(f.payload[:len(f.payload)/2])
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(f.payload)))
			_, _ = w.Write(f.payload)
		default:
			http.NotFound(w, r)
		}
	}))
	tb.Cleanup(srv.Close)

	client, err := synthient.NewClient(
		"test-key",
		synthient.WithBaseURL(srv.URL+"/api/v4"),
		synthient.WithHTTPClient(srv.Client()),
		synthient.WithMaxRetries(0),
	)
	if err != nil {
		tb.Fatalf("NewClient: %v", err)
	}
	return client
}

func writeProblem(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"status":%d,"title":%q}`, status, http.StatusText(status))
}

func proxies(tb testing.TB) feed.Stream {
	tb.Helper()
	stream, ok := feed.Find("proxies")
	if !ok {
		tb.Fatal(`feed.Find("proxies") did not find stream`)
	}
	return stream
}

func randomPayload(n int) []byte {
	payload := make([]byte, n)
	rng := rand.NewChaCha8([32]byte{1})
	_, _ = rng.Read(payload)
	return payload
}

func testOptions(t *testing.T, client *synthient.Client, filename string) Options {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	return Options{
		Client:   client,
		Stream:   proxies(t),
		Snapshot: testSnapshot,
		Filename: filename,
		Out:      out,
	}
}

func assertNoPart(t *testing.T, filename string) {
	t.Helper()
	_, err := os.Stat(filename + ".part")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s.part still exists (stat error %v)", filename, err)
	}
}

func assertFile(t *testing.T, filename string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("reading %s: %v", filename, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s has %d bytes that differ from the expected %d bytes", filename, len(got), len(want))
	}
}

func TestRunWithoutVerify(t *testing.T) {
	payload := randomPayload(3<<20 + 123)
	api := newFakeAPI(t, payload)
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")

	opts := testOptions(t, client, filename)
	result, err := Run(opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Size != int64(len(payload)) {
		t.Errorf("Size = %d, want %d", result.Size, len(payload))
	}
	if result.Checksum != "" {
		t.Errorf("Checksum = %q, want empty without --verify", result.Checksum)
	}
	if n := api.metaRequests.Load(); n != 0 {
		t.Errorf("made %d metadata requests without --verify or a terminal, want 0", n)
	}
	assertFile(t, filename, payload)
	assertNoPart(t, filename)

	written, err := os.ReadFile(opts.Out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), "Downloaded "+filename) {
		t.Errorf("output %q does not report the download", written)
	}
}

func TestRunWithVerify(t *testing.T) {
	payload := randomPayload(2<<20 + 7)
	api := newFakeAPI(t, payload)
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")

	opts := testOptions(t, client, filename)
	opts.Verify = true
	opts.Quiet = true
	result, err := Run(opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Checksum != api.checksum {
		t.Errorf("Checksum = %q, want %q", result.Checksum, api.checksum)
	}
	if result.Meta.Checksum != api.checksum || result.Meta.Size != int64(len(payload)) {
		t.Errorf("Meta = %+v, want the served metadata", result.Meta)
	}
	if n := api.metaRequests.Load(); n != 1 {
		t.Errorf("made %d metadata requests, want 1", n)
	}
	assertFile(t, filename, payload)
	assertNoPart(t, filename)
}

func TestRunForceReplacesExistingFile(t *testing.T) {
	payload := randomPayload(64 << 10)
	api := newFakeAPI(t, payload)
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")
	if err := os.WriteFile(filename, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := testOptions(t, client, filename)
	opts.Force = true
	opts.Verify = true
	opts.Quiet = true
	_, err := Run(opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	assertFile(t, filename, payload)
	assertNoPart(t, filename)
}

func TestRunChecksumMismatchKeepsExistingFile(t *testing.T) {
	payload := randomPayload(1 << 20)
	api := newFakeAPI(t, payload)
	api.checksum = strings.Repeat("0", 64)
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")
	original := []byte("the previous, good snapshot")
	if err := os.WriteFile(filename, original, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := testOptions(t, client, filename)
	opts.Force = true
	opts.Verify = true
	opts.Quiet = true
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "checksum verification failed") {
		t.Fatalf("Run error = %v, want a checksum verification failure", err)
	}
	assertFile(t, filename, original)
	assertNoPart(t, filename)
}

func TestRunChecksumMismatchCreatesNoFile(t *testing.T) {
	payload := randomPayload(1 << 20)
	api := newFakeAPI(t, payload)
	api.checksum = strings.Repeat("f", 64)
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")

	opts := testOptions(t, client, filename)
	opts.Verify = true
	opts.Quiet = true
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "checksum verification failed") {
		t.Fatalf("Run error = %v, want a checksum verification failure", err)
	}
	if _, statErr := os.Stat(filename); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("%s exists after a checksum mismatch (stat error %v)", filename, statErr)
	}
	assertNoPart(t, filename)
}

func TestRunRejectsNonParquetBeforeRequests(t *testing.T) {
	api := newFakeAPI(t, []byte("data"))
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.csv")

	opts := testOptions(t, client, filename)
	opts.Verify = true
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), ".parquet extension") {
		t.Fatalf("Run error = %v, want a .parquet extension error", err)
	}
	if n := api.requests.Load(); n != 0 {
		t.Errorf("made %d requests, want 0", n)
	}
}

func TestRunRejectsExistingFileBeforeRequests(t *testing.T) {
	api := newFakeAPI(t, []byte("data"))
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")
	original := []byte("keep me")
	if err := os.WriteFile(filename, original, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := testOptions(t, client, filename)
	opts.Verify = true
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "file exists already") {
		t.Fatalf("Run error = %v, want a file exists error", err)
	}
	if n := api.requests.Load(); n != 0 {
		t.Errorf("made %d requests, want 0", n)
	}
	assertFile(t, filename, original)
}

func TestRunReturnsAPIError(t *testing.T) {
	api := newFakeAPI(t, []byte("data"))
	api.downloadStatus = http.StatusForbidden
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")

	opts := testOptions(t, client, filename)
	opts.Quiet = true
	_, err := Run(opts)
	apiErr, ok := errors.AsType[*synthient.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("Run error = %v, want a 403 *synthient.APIError", err)
	}
	if _, statErr := os.Stat(filename); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("%s exists after a failed download", filename)
	}
	assertNoPart(t, filename)
}

func TestRunMetaFailureCancelsVerifiedDownload(t *testing.T) {
	api := newFakeAPI(t, randomPayload(1<<20))
	api.metaStatus = http.StatusInternalServerError
	api.hangStorage = true
	client := api.start(t)
	filename := filepath.Join(t.TempDir(), "proxies.parquet")

	opts := testOptions(t, client, filename)
	opts.Verify = true
	opts.Quiet = true
	start := time.Now()
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "getting feed snapshot metadata") {
		t.Fatalf("Run error = %v, want a metadata error", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Run took %s; the failed metadata request did not cancel the download", elapsed)
	}
	assertNoPart(t, filename)
}

// writeCounter counts Write calls.
type writeCounter struct {
	bytes.Buffer
	writes int
}

func (w *writeCounter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

func (w *writeCounter) WriteString(s string) (int, error) {
	w.writes++
	return w.Buffer.WriteString(s)
}

func TestProgressRendererWritesOncePerFrame(t *testing.T) {
	opts := Options{Stream: proxies(t), Snapshot: testSnapshot, Filename: "proxies.parquet", Out: os.Stdout}
	meta := &metaFetch{done: make(chan struct{})}
	var progress atomic.Int64
	r := newProgressRenderer(opts, output.NewStyles(os.Stdout), meta, &progress, time.Now())
	out := &writeCounter{}
	r.out = out

	r.render(512, 1024, 0)
	if out.writes != 1 {
		t.Fatalf("first frame made %d writes, want 1", out.writes)
	}
	first := out.String()
	if !strings.HasPrefix(first, "\n") || strings.Contains(first, "\033[1A") {
		t.Errorf("first frame should start on a new line without clearing: %q", first)
	}
	// A leading newline, then a newline after every line but the last.
	if strings.Count(first, "\n") != frameLines {
		t.Errorf("first frame has %d newlines, want %d", strings.Count(first, "\n"), frameLines)
	}
	for _, want := range []string{`Downloading "proxies.parquet"`, "proxies", testSnapshot, "512 B", "1.0 kB/s"} {
		if !strings.Contains(first, want) {
			t.Errorf("frame %q does not contain %q", first, want)
		}
	}
	if strings.Contains(first, "%") {
		t.Errorf("frame shows a percentage before the size is known: %q", first)
	}

	meta.size.Store(1024)
	out.Reset()
	r.render(512, 1024, 1)
	if out.writes != 2 {
		t.Fatalf("second frame made %d writes in total, want 2", out.writes)
	}
	second := out.String()
	if !strings.HasPrefix(second, clearFrame) {
		t.Errorf("second frame does not clear the first: %q", second)
	}
	if !strings.Contains(second, "50.0%") || !strings.Contains(second, "512 B / 1.0 kB") {
		t.Errorf("frame %q does not show progress against the known size", second)
	}

	out.Reset()
	r.clear()
	if out.writes != 3 || out.String() != clearFrame {
		t.Errorf("clear made %d writes in total with %q, want one write of the clear sequence", out.writes, out.String())
	}
}

// screen is a minimal terminal: it understands \r, \n, erase line, and
// cursor up, which is all the renderer moves with, and drops other escape
// sequences.
type screen struct {
	lines []string
	row   int
}

func (s *screen) write(text string) {
	for len(text) > 0 {
		switch {
		case strings.HasPrefix(text, "\033[2K"):
			s.lines[s.row] = ""
			text = text[len("\033[2K"):]
		case strings.HasPrefix(text, "\033[1A"):
			s.row = max(0, s.row-1)
			text = text[len("\033[1A"):]
		case strings.HasPrefix(text, "\033["):
			// Styling: skip to the final byte of the sequence.
			end := strings.IndexFunc(text[2:], func(r rune) bool { return r >= '@' && r <= '~' })
			if end < 0 {
				text = ""
			} else {
				text = text[2+end+1:]
			}
		case text[0] == '\033':
			text = text[1:]
		case text[0] == '\r':
			text = text[1:]
		case text[0] == '\n':
			s.row++
			if s.row == len(s.lines) {
				s.lines = append(s.lines, "")
			}
			text = text[1:]
		default:
			end := strings.IndexAny(text, "\r\n\033")
			if end < 0 {
				end = len(text)
			}
			s.lines[s.row] += text[:end]
			text = text[end:]
		}
	}
}

func TestProgressRendererKeepsEarlierOutput(t *testing.T) {
	opts := Options{Stream: proxies(t), Snapshot: testSnapshot, Filename: "proxies.parquet", Out: os.Stdout}
	var progress atomic.Int64
	r := newProgressRenderer(opts, output.NewStyles(os.Stdout), nil, &progress, time.Now())
	out := &writeCounter{}
	r.out = out

	// The shell leaves the cursor at the start of the line after the command.
	term := &screen{lines: []string{"$ synthient download proxies proxies.parquet", ""}, row: 1}
	for i := range 20 {
		out.Reset()
		r.render(int64(i), 0, i)
		term.write(out.String())
	}
	if term.lines[0] != "$ synthient download proxies proxies.parquet" {
		t.Errorf("rendering erased the line above the frame: %q", term.lines)
	}
	if len(term.lines) != frameLines+2 {
		t.Errorf("screen has %d lines after 20 frames, want %d: %q", len(term.lines), frameLines+2, term.lines)
	}
	if !strings.Contains(term.lines[2], "Downloading") {
		t.Errorf("frame moved: line 2 is %q", term.lines[2])
	}

	out.Reset()
	r.clear()
	term.write(out.String())
	if term.row != 2 || term.lines[0] == "" {
		t.Errorf("clear left the cursor on row %d with screen %q", term.row, term.lines)
	}
	for _, line := range term.lines[1:] {
		if line != "" {
			t.Errorf("clear left %q on screen", line)
		}
	}
}

func benchmarkRun(b *testing.B, size int, latency time.Duration, verify bool) {
	payload := randomPayload(size)
	api := newFakeAPI(b, payload)
	api.latency = latency
	client := api.start(b)
	dir := b.TempDir()
	out, err := os.Create(filepath.Join(dir, "out.txt"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = out.Close() })

	opts := Options{
		Client:   client,
		Stream:   proxies(b),
		Snapshot: testSnapshot,
		Filename: filepath.Join(dir, "proxies.parquet"),
		Force:    true,
		Verify:   verify,
		Quiet:    true,
		Out:      out,
	}
	b.SetBytes(int64(size))
	b.ResetTimer()
	for b.Loop() {
		_, err := Run(opts)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRun1MB30msRTT models a small snapshot over a 30 ms round trip,
// where the metadata request overlaps the download instead of preceding it.
func BenchmarkRun1MB30msRTT(b *testing.B) {
	b.Run("verify", func(b *testing.B) { benchmarkRun(b, 1<<20, 30*time.Millisecond, true) })
	b.Run("noverify", func(b *testing.B) { benchmarkRun(b, 1<<20, 30*time.Millisecond, false) })
}

// BenchmarkRun32MBInlineVerify measures hashing while writing a 32 MiB
// snapshot, with no re-read of the file afterwards.
func BenchmarkRun32MBInlineVerify(b *testing.B) {
	benchmarkRun(b, 32<<20, 0, true)
}
