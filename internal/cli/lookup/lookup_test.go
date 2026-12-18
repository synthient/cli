package lookup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/synthient/cli/internal/output"
	"github.com/synthient/cli/internal/utils"
	"github.com/synthient/synthient-go"
)

// fakeAPI is an httptest stand-in for the lookup endpoints. Batch requests
// echo each address back as a result.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	// delay, if set, is how long the batch request whose first address is
	// first waits before answering.
	delay func(first netip.Addr) time.Duration
	// fail, if set, makes a batch request containing it fail with HTTP 500.
	fail netip.Addr
	// blockOthers makes every batch request without fail wait until the
	// client gives up on it.
	blockOthers bool

	singles     atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	mu         sync.Mutex
	batchSizes []int
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	api := &fakeAPI{t: t}
	api.srv = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	return api
}

func (api *fakeAPI) client() *synthient.Client {
	api.t.Helper()
	c, err := synthient.NewClient("test-key",
		synthient.WithBaseURL(api.srv.URL+"/api/v4"),
		synthient.WithHTTPClient(api.srv.Client()),
		synthient.WithMaxRetries(0),
	)
	if err != nil {
		api.t.Fatalf("NewClient: %v", err)
	}
	return c
}

func (api *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if ip, ok := strings.CutPrefix(r.URL.Path, "/api/v4/lookup/ip/"); ok && r.Method == http.MethodGet {
		api.singles.Add(1)
		writeJSON(w, http.StatusOK, map[string]string{"ip": ip})
		return
	}
	if r.URL.Path != "/api/v4/lookup/ips" || r.Method != http.MethodPost {
		api.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}

	n := api.inFlight.Add(1)
	defer api.inFlight.Add(-1)
	for {
		m := api.maxInFlight.Load()
		if n <= m || api.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}

	var body struct {
		IPs []netip.Addr `json:"ips"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		// A client that cancels a batch may hang up mid-body; only the
		// cancellation test does that on purpose.
		if !api.blockOthers {
			api.t.Errorf("decode batch body: %v", err)
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	api.mu.Lock()
	api.batchSizes = append(api.batchSizes, len(body.IPs))
	api.mu.Unlock()

	if api.fail.IsValid() && slices.Contains(body.IPs, api.fail) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "boom"})
		return
	}
	if api.blockOthers {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			api.t.Error("blocked batch was never cancelled")
		}
		return
	}
	if api.delay != nil && len(body.IPs) > 0 {
		time.Sleep(api.delay(body.IPs[0]))
	}

	results := make([]synthient.IPInfo, len(body.IPs))
	for i, ip := range body.IPs {
		results[i] = synthient.IPInfo{IP: ip}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (api *fakeAPI) sizes() []int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return slices.Sorted(slices.Values(api.batchSizes))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// testAddrs returns n distinct public-looking addresses, in order.
func testAddrs(n int) []netip.Addr {
	out := make([]netip.Addr, n)
	for i := range n {
		out[i] = netip.AddrFrom4([4]byte{11, byte(i >> 16), byte(i >> 8), byte(i)})
	}
	return out
}

func resultIPs(ips []synthient.IPInfo) []netip.Addr {
	out := make([]netip.Addr, len(ips))
	for i, ip := range ips {
		out[i] = ip.IP
	}
	return out
}

func TestLookupIPsSingle(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(1)

	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err != nil {
		t.Fatalf("lookupIPs: %v", err)
	}
	if !slices.Equal(resultIPs(ips), addrs) {
		t.Errorf("results = %v, want %v", resultIPs(ips), addrs)
	}
	if api.singles.Load() != 1 || len(api.sizes()) != 0 {
		t.Errorf("made %d single and %d batch requests, want 1 and 0", api.singles.Load(), len(api.sizes()))
	}
}

func TestLookupIPsOneBatch(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(50)

	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err != nil {
		t.Fatalf("lookupIPs: %v", err)
	}
	if !slices.Equal(resultIPs(ips), addrs) {
		t.Errorf("results out of order or incomplete: got %d results", len(ips))
	}
	if got := api.sizes(); !slices.Equal(got, []int{50}) || api.singles.Load() != 0 {
		t.Errorf("batch sizes = %v, singles = %d, want [50] and 0", got, api.singles.Load())
	}
}

func TestLookupIPsExactlyOneFullBatch(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(batchSize)

	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err != nil {
		t.Fatalf("lookupIPs: %v", err)
	}
	if len(ips) != batchSize {
		t.Errorf("got %d results, want %d", len(ips), batchSize)
	}
	if got := api.sizes(); !slices.Equal(got, []int{batchSize}) {
		t.Errorf("batch sizes = %v, want [%d]", got, batchSize)
	}
}

func TestLookupIPsChunked(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(2500)
	// The first batch answers last, so results arrive out of order.
	api.delay = func(first netip.Addr) time.Duration {
		switch first {
		case addrs[0]:
			return 150 * time.Millisecond
		case addrs[1000]:
			return 75 * time.Millisecond
		}
		return 0
	}

	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err != nil {
		t.Fatalf("lookupIPs: %v", err)
	}
	if !slices.Equal(resultIPs(ips), addrs) {
		t.Errorf("results out of order or incomplete: got %d results, want %d", len(ips), len(addrs))
	}
	if got := api.sizes(); !slices.Equal(got, []int{500, 1000, 1000}) {
		t.Errorf("batch sizes = %v, want [500 1000 1000]", got)
	}
	if got := api.maxInFlight.Load(); got < 2 || got > batchConcurrency {
		t.Errorf("max concurrent batches = %d, want between 2 and %d", got, batchConcurrency)
	}
}

func TestLookupIPsConcurrencyCap(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(10*batchSize + 1)
	api.delay = func(netip.Addr) time.Duration { return 25 * time.Millisecond }

	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err != nil {
		t.Fatalf("lookupIPs: %v", err)
	}
	if !slices.Equal(resultIPs(ips), addrs) {
		t.Errorf("results out of order or incomplete: got %d results", len(ips))
	}
	if got := len(api.sizes()); got != 11 {
		t.Errorf("made %d batch requests, want 11", got)
	}
	if got := api.maxInFlight.Load(); got > batchConcurrency {
		t.Errorf("max concurrent batches = %d, want at most %d", got, batchConcurrency)
	}
}

func TestLookupIPsErrorCancelsBatches(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t)
	addrs := testAddrs(10 * batchSize)
	api.fail = addrs[batchSize+7] // in batch 2
	api.blockOthers = true

	start := time.Now()
	ips, err := lookupIPs(t.Context(), api.client(), addrs)
	if err == nil {
		t.Fatalf("lookupIPs succeeded with %d results", len(ips))
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("lookupIPs took %v; in-flight batches were not cancelled", elapsed)
	}
	if ips != nil {
		t.Errorf("lookupIPs returned %d results alongside an error", len(ips))
	}
	apiErr, ok := errors.AsType[*synthient.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("err = %v, want a wrapped *synthient.APIError with status 500", err)
	}
	if !strings.Contains(err.Error(), "batch 2 of 10") {
		t.Errorf("err = %q, want it to name batch 2 of 10", err)
	}
	if got := len(api.sizes()); got >= 10 {
		t.Errorf("made %d batch requests after a failure, want fewer than 10", got)
	}
}

func TestLookupBatchesParentCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	var calls atomic.Int32
	lookup := func(ctx context.Context, batch []netip.Addr) ([]synthient.IPInfo, error) {
		if calls.Add(1) == 1 {
			cancel()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	_, err := lookupBatches(ctx, testAddrs(100), 10, 2, lookup)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got > 3 {
		t.Errorf("lookup called %d times after cancellation, want at most 3", got)
	}
}

func TestLookupBatchesOrder(t *testing.T) {
	t.Parallel()
	addrs := testAddrs(97)
	lookup := func(_ context.Context, batch []netip.Addr) ([]synthient.IPInfo, error) {
		// Later batches answer first.
		time.Sleep(time.Duration(255-int(batch[0].As4()[3])) * 50 * time.Microsecond)
		out := make([]synthient.IPInfo, len(batch))
		for i, ip := range batch {
			out[i] = synthient.IPInfo{IP: ip}
		}
		return out, nil
	}
	ips, err := lookupBatches(t.Context(), addrs, 10, 3, lookup)
	if err != nil {
		t.Fatalf("lookupBatches: %v", err)
	}
	if !slices.Equal(resultIPs(ips), addrs) {
		t.Errorf("results = %v, want %v", resultIPs(ips), addrs)
	}
}

func populatedIPInfo() synthient.IPInfo {
	return synthient.IPInfo{
		IP: netip.MustParseAddr("2001:db8::1"),
		Network: &synthient.Network{
			ASN:        13335,
			ISP:        `Cloudflare, "Inc."`,
			Org:        "Cloudflare\nWARP",
			Domain:     "cloudflare.com",
			Type:       synthient.NetworkTypeDatacenter,
			AbuseEmail: "abuse@cloudflare.com",
			AbusePhone: "+1-650-319-8930",
		},
		Location: &synthient.Location{
			Country:   "AU",
			State:     "New South Wales",
			City:      "Sydney",
			Timezone:  "Australia/Sydney",
			Latitude:  -33.8688,
			Longitude: 151.2093,
			GeoHash:   "r3gx2f",
		},
		Intelligence: &synthient.Intelligence{
			RiskScore:  87,
			Categories: []string{"DATACENTER", "VPN"},
			Behavior:   []string{"SCANNER", "BRUTE_FORCE"},
			Providers: []synthient.Provider{
				{Name: "CLOUDFLARE_WARP", Type: "VPN", LastSeen: 1714780800},
				{Name: "<script>&", Type: "PROXY", LastSeen: 1714780801},
			},
			Devices: []synthient.Device{{OS: synthient.OSLinux, Version: "6.1", LastSeen: 1714780800}},
		},
	}
}

func csvFixtures() map[string]synthient.IPInfo {
	return map[string]synthient.IPInfo{
		"populated": populatedIPInfo(),
		"empty slices": {
			IP:       netip.MustParseAddr("1.1.1.1"),
			Network:  &synthient.Network{},
			Location: &synthient.Location{},
			Intelligence: &synthient.Intelligence{
				Categories: []string{},
				Behavior:   []string{},
				Providers:  []synthient.Provider{},
				Devices:    []synthient.Device{},
			},
		},
		"nil slices": {
			IP:           netip.MustParseAddr("8.8.8.8"),
			Intelligence: &synthient.Intelligence{RiskScore: 3},
		},
		"nil pointers": {IP: netip.MustParseAddr("9.9.9.9")},
		"zero value":   {},
	}
}

func TestWriteIPCSVRowMatchesIpCSV(t *testing.T) {
	t.Parallel()
	for name, ip := range csvFixtures() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var want bytes.Buffer
			output.IpCSV(ip, csv.NewWriter(&want))

			var got bytes.Buffer
			writer := csv.NewWriter(&got)
			var row [len(ipCSVHeader)]string
			err := writeIPCSVRow(writer, &row, &ip)
			if err != nil {
				t.Fatalf("writeIPCSVRow: %v", err)
			}
			writer.Flush()
			if err := writer.Error(); err != nil {
				t.Fatalf("flush: %v", err)
			}
			if got.String() != want.String() {
				t.Errorf("row mismatch\n got: %q\nwant: %q", got.String(), want.String())
			}
		})
	}
}

func TestWriteIPCSVRowReusesRow(t *testing.T) {
	t.Parallel()
	fixtures := csvFixtures()
	records := []synthient.IPInfo{fixtures["populated"], fixtures["nil pointers"], fixtures["empty slices"], fixtures["populated"]}

	var want bytes.Buffer
	for _, ip := range records {
		output.IpCSV(ip, csv.NewWriter(&want))
	}

	var got bytes.Buffer
	writer := csv.NewWriter(&got)
	var row [len(ipCSVHeader)]string
	for i := range records {
		err := writeIPCSVRow(writer, &row, &records[i])
		if err != nil {
			t.Fatalf("writeIPCSVRow: %v", err)
		}
	}
	writer.Flush()
	if got.String() != want.String() {
		t.Errorf("rows mismatch\n got: %q\nwant: %q", got.String(), want.String())
	}
}

func TestIPCSVHeaderWidth(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	output.IpCSV(populatedIPInfo(), csv.NewWriter(&buf))
	record, err := csv.NewReader(&buf).Read()
	if err != nil {
		t.Fatalf("read IpCSV row: %v", err)
	}
	if len(record) != len(ipCSVHeader) {
		t.Errorf("IpCSV writes %d columns, header has %d", len(record), len(ipCSVHeader))
	}
}

func benchmarkRecords(n int) []synthient.IPInfo {
	fixtures := csvFixtures()
	kinds := []synthient.IPInfo{fixtures["populated"], fixtures["nil pointers"], fixtures["empty slices"], fixtures["nil slices"]}
	records := make([]synthient.IPInfo, n)
	for i := range records {
		records[i] = kinds[i%len(kinds)]
		records[i].IP = netip.AddrFrom4([4]byte{11, 0, byte(i >> 8), byte(i)})
	}
	return records
}

// BenchmarkCSV1000Rows compares output.IpCSV, which flushes every row, with
// the buffered writer used by runIPs. Output goes to the null device, so each
// flush is a real write syscall as it is on stdout or a file.
func BenchmarkCSV1000Rows(b *testing.B) {
	records := benchmarkRecords(1000)
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = devNull.Close() })

	b.Run("IpCSVFlushPerRow", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			writer := csv.NewWriter(devNull)
			_ = writer.Write(ipCSVHeader[:])
			for _, ip := range records {
				output.IpCSV(ip, writer)
			}
		}
	})

	b.Run("BufferedWriteIPCSVRow", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			buffered := bufio.NewWriterSize(devNull, csvBufferSize)
			writer := csv.NewWriter(buffered)
			_ = writer.Write(ipCSVHeader[:])
			var row [len(ipCSVHeader)]string
			for i := range records {
				if err := writeIPCSVRow(writer, &row, &records[i]); err != nil {
					b.Fatal(err)
				}
			}
			writer.Flush()
			if err := writer.Error(); err != nil {
				b.Fatal(err)
			}
			if err := buffered.Flush(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkLookupIPs10kDuplicateHeavy measures the request side: 10,000
// addresses drawn from 500 distinct ones, sent as-is (which the old code
// could not do above 1,000) versus deduplicated first.
func BenchmarkLookupIPs10kDuplicateHeavy(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IPs []netip.Addr `json:"ips"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		results := make([]synthient.IPInfo, len(body.IPs))
		for i, ip := range body.IPs {
			results[i] = synthient.IPInfo{IP: ip}
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	}))
	b.Cleanup(srv.Close)
	client, err := synthient.NewClient("test-key", synthient.WithBaseURL(srv.URL+"/api/v4"), synthient.WithHTTPClient(srv.Client()))
	if err != nil {
		b.Fatal(err)
	}

	unique := testAddrs(500)
	raw := make([]netip.Addr, 10_000)
	for i := range raw {
		raw[i] = unique[i*7919%len(unique)]
	}

	b.Run("ChunkedNoDedupe", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := lookupIPs(b.Context(), client, raw); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Dedupe", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ips, err := lookupIPs(b.Context(), client, utils.DedupeIPs(raw))
			if err != nil || len(ips) != 500 {
				b.Fatalf("lookupIPs = %d, %v", len(ips), err)
			}
		}
	})
}
