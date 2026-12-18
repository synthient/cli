package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synthient/synthient-go"
)

const (
	proxyEvent  = `{"ip":"1.2.3.4","provider":"BRIGHTDATA","type":"RESIDENTIAL","country_code":"US","asn":7922,"timestamp":1760000000}`
	heliosEvent = `{"timestamp":1760000000000,"tunnel_id":12345678901234567890,"domain":"example.com","port":443,"protocol":"https","meta":{"proxy_ip":"5.6.7.8","server":"sensor-1","pool_id":"pool-a","provider":"BRIGHTDATA"},"details":null,"raw":""}`
)

func run(t *testing.T, input string, opts streamOptions) (string, streamResult) {
	t.Helper()
	var out bytes.Buffer
	result := processRawStream(context.Background(), strings.NewReader(input), &out, opts)
	return out.String(), result
}

func filters(raw ...string) []compiledFilter {
	return compileFilters(raw)
}

func TestProcessUnfilteredPassThrough(t *testing.T) {
	input := proxyEvent + "\n\n   \n  " + heliosEvent + "  \r\n" + `{"last":true}`
	out, result := run(t, input, streamOptions{})
	want := proxyEvent + "\n" + heliosEvent + "\n" + `{"last":true}` + "\n"
	if out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	if result.Count != 3 || result.Done || result.Err != nil {
		t.Errorf("result = %+v", result)
	}
}

func TestProcessUnfilteredDoesNotParse(t *testing.T) {
	// The fast path copies bytes through without decoding them.
	input := "not json\n{\"a\":1}\n"
	out, result := run(t, input, streamOptions{})
	if out != input || result.Err != nil || result.Count != 2 {
		t.Errorf("output = %q, result = %+v", out, result)
	}
}

func TestProcessMaxEvents(t *testing.T) {
	input := strings.Repeat(proxyEvent+"\n", 10)
	out, result := run(t, input, streamOptions{maxEvents: 3})
	if out != strings.Repeat(proxyEvent+"\n", 3) {
		t.Errorf("output = %q", out)
	}
	if result.Count != 3 || !result.Done || result.Err != nil {
		t.Errorf("result = %+v", result)
	}

	input = `{"x":1}` + "\n" + `{"x":2}` + "\n" + `{"x":1}` + "\n" + `{"x":1}` + "\n"
	out, result = run(t, input, streamOptions{maxEvents: 2, filters: filters("x=1")})
	if out != `{"x":1}`+"\n"+`{"x":1}`+"\n" || result.Count != 2 || !result.Done {
		t.Errorf("filtered max events: output = %q, result = %+v", out, result)
	}
}

func TestProcessFilters(t *testing.T) {
	events := []string{
		proxyEvent,
		heliosEvent,
		`{"ip":"9.9.9.9","provider":"OXYLABS","type":"DATACENTER","asn":16509}`,
		`{"name":"tab\tand \"quote\" \u00e9","path":"a\/b"}`,
		`{"score":1.0,"ratio":0.25,"big":1e21,"neg":-0,"flag":true,"off":false,"gone":null}`,
		`{"list":[1,"two",{"three":3}],"obj":{"b":2,"a":"x"}}`,
		`{"dup":"first","dup":"second"}`,
		`{"meta":{"provider":"A"},"meta":{"server":"s"}}`,
		`{"meta":"BRIGHTDATA"}`,
		`{"caf\u00e9":"yes","é":"raw"}`,
	}
	input := strings.Join(events, "\n") + "\n"

	tests := []struct {
		filters []string
		want    []int
	}{
		{[]string{"provider=BRIGHTDATA"}, []int{0}},
		{[]string{"provider=BRIGHTDATA", "asn=7922"}, []int{0}},
		{[]string{"provider=BRIGHTDATA", "asn=1"}, nil},
		{[]string{"asn=16509"}, []int{2}},
		{[]string{"meta.provider=BRIGHTDATA"}, []int{1}},
		{[]string{"meta.provider=A"}, nil},
		{[]string{"meta.server=s"}, []int{7}},
		{[]string{"tunnel_id=12345678901234567890"}, []int{1}},
		{[]string{"tunnel_id=12345678901234567000"}, nil},
		{[]string{"port=443", "protocol=https"}, []int{1}},
		{[]string{"name=tab\tand \"quote\" é"}, []int{3}},
		{[]string{"path=a/b"}, []int{3}},
		{[]string{"score=1"}, []int{4}},
		{[]string{"score=1.0"}, nil},
		{[]string{"ratio=0.25"}, []int{4}},
		{[]string{"big=1e+21"}, []int{4}},
		{[]string{"neg=0"}, []int{4}},
		{[]string{"flag=true", "off=false"}, []int{4}},
		{[]string{"gone=<nil>"}, []int{4}},
		{[]string{"details=<nil>"}, []int{1}},
		{[]string{"list=[1 two map[three:3]]"}, []int{5}},
		{[]string{"obj=map[a:x b:2]"}, []int{5}},
		{[]string{"obj.a=x"}, []int{5}},
		{[]string{"list.0=1"}, nil},
		{[]string{"dup=second"}, []int{6}},
		{[]string{"dup=first"}, nil},
		{[]string{"meta.provider.x=1"}, nil},
		{[]string{"café=yes"}, []int{9}},
		{[]string{"é=raw"}, []int{9}},
		{[]string{"missing=1"}, nil},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.filters, ","), func(t *testing.T) {
			out, result := run(t, input, streamOptions{filters: filters(tt.filters...)})
			if result.Err != nil {
				t.Fatalf("err = %v", result.Err)
			}
			var want strings.Builder
			for _, i := range tt.want {
				want.WriteString(events[i] + "\n")
			}
			if out != want.String() {
				t.Errorf("output = %q, want %q", out, want.String())
			}
			if result.Count != len(tt.want) {
				t.Errorf("count = %d, want %d", result.Count, len(tt.want))
			}
		})
	}
}

// legacyMatches is the filter implementation this package used before raw
// streaming: decode into map[string]any and compare fmt.Sprint of the value.
func legacyMatches(line string, raw []string) (bool, error) {
	var event map[string]any
	err := json.Unmarshal([]byte(line), &event)
	if err != nil {
		return false, err
	}
	return legacyMatchEvent(event, raw), nil
}

func legacyMatchEvent(event map[string]any, raw []string) bool {
	for _, filter := range raw {
		field, expected, _ := strings.Cut(filter, "=")
		var current any = event
		ok := true
		for _, part := range strings.Split(field, ".") {
			data, isMap := current.(map[string]any)
			if !isMap {
				ok = false
				break
			}
			current, ok = data[part]
			if !ok {
				break
			}
		}
		if !ok {
			return false
		}
		if v, isFloat := current.(float64); isFloat && v == float64(int64(v)) {
			current = strconv.FormatInt(int64(v), 10)
		}
		if fmt.Sprint(current) != expected {
			return false
		}
	}
	return true
}

// TestFiltersMatchLegacy checks the byte scanner against the decoding
// implementation on values where float64 decoding is exact.
func TestFiltersMatchLegacy(t *testing.T) {
	events := []string{
		proxyEvent,
		`{"a":{"b":{"c":"deep"}},"n":42,"f":-3.5,"e":2.5e3,"s":"x\\y","u":"\u0041","bad":"` + "\xff" + `","esc\u0061pe":"k"}`,
		`{"a":{"b":[1,2]},"a":{"b":"later"}}`,
		`{"a":null,"t":true,"z":0,"neg":-17,"tiny":1e-7,"o":{}}`,
		`{ "spaced" : { "k" : "v" } , "arr" : [ ] }`,
		`null`,
		`{}`,
	}
	filterSets := [][]string{
		{"a.b.c=deep"}, {"a.b.c=x"}, {"n=42"}, {"f=-3.5"}, {"e=2500"}, {`s=x\y`},
		{"u=A"}, {"bad=\uFFFD"}, {"bad=\xff"}, {"bad=\uFFFDx"}, {"escape=k"}, {"a.b=later"}, {"a.b=[1 2]"},
		{"a=<nil>"}, {"t=true"}, {"z=0"}, {"neg=-17"}, {"tiny=1e-07"}, {"o=map[]"},
		{"spaced.k=v"}, {"arr=[]"}, {"ip=1.2.3.4", "asn=7922"}, {"timestamp=1760000000"},
		{"a.b=map[c:deep]"}, {"missing=x"}, {"a.b.c.d=1"},
	}
	for _, event := range events {
		for _, raw := range filterSets {
			want, err := legacyMatches(event, raw)
			if err != nil {
				t.Fatalf("legacy %s: %v", event, err)
			}
			got, err := matchFilters([]byte(event), compileFilters(raw))
			if err != nil {
				t.Fatalf("matchFilters(%s, %q): %v", event, raw, err)
			}
			if got != want {
				t.Errorf("matchFilters(%s, %q) = %v, legacy = %v", event, raw, got, want)
			}
		}
	}
}

func TestFiltersUint64Precision(t *testing.T) {
	event := []byte(heliosEvent)
	// The legacy decoder rounded tunnel_id through float64 and never matched.
	legacy, _ := legacyMatches(heliosEvent, []string{"tunnel_id=12345678901234567890"})
	if legacy {
		t.Fatal("legacy matcher unexpectedly kept uint64 precision")
	}
	ok, err := matchFilters(event, filters("tunnel_id=12345678901234567890"))
	if err != nil || !ok {
		t.Errorf("uint64 filter = %v, %v; want match", ok, err)
	}
	ok, _ = matchFilters(event, filters("tunnel_id=12345678901234567891"))
	if ok {
		t.Error("off-by-one uint64 matched")
	}
}

func TestFiltersRejectInvalidJSON(t *testing.T) {
	for _, event := range []string{`[1,2]`, `{"a":`, `{"a" 1}`, `{"a":1,}`, `{"a":1}x`, `"str"`, `{"a":tru}`, `{"a":"unterminated}`} {
		_, err := matchFilters([]byte(event), filters("a=1"))
		if err == nil {
			t.Errorf("matchFilters(%s) returned no error", event)
		}
	}
	_, result := run(t, `{"a":`+"\n", streamOptions{filters: filters("a=1")})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "parsing stream event") {
		t.Errorf("result = %+v, want parse error", result)
	}
}

func TestFiltersZeroAllocs(t *testing.T) {
	event := []byte(heliosEvent)
	compiled := filters("meta.provider=BRIGHTDATA", "tunnel_id=12345678901234567890", "port=443")
	allocs := testing.AllocsPerRun(100, func() {
		ok, err := matchFilters(event, compiled)
		if !ok || err != nil {
			t.Fatal("no match")
		}
	})
	if allocs != 0 {
		t.Errorf("allocs = %v, want 0", allocs)
	}
}

func TestProcessPretty(t *testing.T) {
	out, result := run(t, heliosEvent+"\n", streamOptions{pretty: true})
	if result.Err != nil || result.Count != 1 {
		t.Fatalf("result = %+v", result)
	}
	var want bytes.Buffer
	_ = json.Indent(&want, []byte(heliosEvent), "", "  ")
	want.WriteByte('\n')
	if out != want.String() {
		t.Errorf("output = %q, want %q", out, want.String())
	}
	if !strings.Contains(out, `"tunnel_id": 12345678901234567890`) {
		t.Error("pretty output lost uint64 precision")
	}
	if strings.Index(out, `"timestamp"`) > strings.Index(out, `"tunnel_id"`) {
		t.Error("pretty output reordered keys")
	}

	out, result = run(t, proxyEvent+"\n"+heliosEvent+"\n", streamOptions{pretty: true, filters: filters("meta.provider=BRIGHTDATA")})
	if result.Count != 1 || !strings.Contains(out, `"tunnel_id"`) || strings.Contains(out, `"asn"`) {
		t.Errorf("pretty filtered output = %q", out)
	}

	_, result = run(t, "{broken\n", streamOptions{pretty: true})
	if result.Err == nil {
		t.Error("pretty with invalid JSON returned no error")
	}
}

func TestProcessLongLines(t *testing.T) {
	long := `{"provider":"BRIGHTDATA","pad":"` + strings.Repeat("x", 200<<10) + `"}`
	input := proxyEvent + "\n" + long + "\n" + proxyEvent + "\n"
	out, result := run(t, input, streamOptions{})
	if out != input || result.Count != 3 {
		t.Errorf("unfiltered long line: %d bytes out, result = %+v", len(out), result)
	}
	out, result = run(t, input, streamOptions{filters: filters("pad=" + strings.Repeat("x", 200<<10))})
	if out != long+"\n" || result.Count != 1 {
		t.Errorf("filtered long line: %d bytes out, result = %+v", len(out), result)
	}
}

func TestProcessReadErrorAndCancel(t *testing.T) {
	boom := errors.New("connection reset")
	r := io.MultiReader(strings.NewReader(proxyEvent+"\n"), errReader{boom})
	var out bytes.Buffer
	result := processRawStream(context.Background(), r, &out, streamOptions{})
	if !errors.Is(result.Err, boom) || result.Count != 1 || out.String() != proxyEvent+"\n" {
		t.Errorf("read error: result = %+v, out = %q", result, out.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out.Reset()
	r = io.MultiReader(strings.NewReader(proxyEvent+"\n"), errReader{context.Canceled})
	result = processRawStream(ctx, r, &out, streamOptions{})
	if !result.Done || result.Err != nil || out.String() != proxyEvent+"\n" {
		t.Errorf("cancelled: result = %+v, out = %q", result, out.String())
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestProcessWriteErrorIsPermanent(t *testing.T) {
	full := errors.New("no space left on device")
	result := processRawStream(context.Background(), strings.NewReader(proxyEvent+"\n"), failingWriter{full}, streamOptions{})
	if !errors.Is(result.Err, full) {
		t.Fatalf("err = %v, want write error", result.Err)
	}
	if !permanent(result.Err) {
		t.Error("write error is not permanent; --reconnect would loop forever")
	}
}

func TestPermanent(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadRequest:          true,
		http.StatusUnauthorized:        true,
		http.StatusPaymentRequired:     true,
		http.StatusTooManyRequests:     false,
		http.StatusInternalServerError: false,
	} {
		err := fmt.Errorf("wrapped: %w", &synthient.APIError{StatusCode: status})
		if got := permanent(err); got != want {
			t.Errorf("permanent(%d) = %v, want %v", status, got, want)
		}
	}
	if permanent(errors.New("eof")) {
		t.Error("plain error is permanent")
	}
}

// syncBuffer is a bytes.Buffer safe for one writer and one reader.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestProcessFlushesWhenInputIdle checks that buffering adds no latency: an
// event is written out while the stream is still open and idle.
func TestProcessFlushesWhenInputIdle(t *testing.T) {
	pr, pw := io.Pipe()
	out := &syncBuffer{}
	done := make(chan streamResult, 1)
	go func() {
		done <- processRawStream(context.Background(), pr, out, streamOptions{})
	}()

	for i, event := range []string{proxyEvent, heliosEvent} {
		_, err := io.WriteString(pw, event+"\n")
		if err != nil {
			t.Fatalf("write: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for strings.Count(out.String(), "\n") < i+1 {
			if time.Now().After(deadline) {
				t.Fatalf("event %d not flushed while stream idle; output = %q", i, out.String())
			}
			time.Sleep(time.Millisecond)
		}
	}
	_ = pw.Close()
	result := <-done
	if result.Count != 2 || result.Err != nil {
		t.Errorf("result = %+v", result)
	}
}

func TestProcessZeroAllocsPerEvent(t *testing.T) {
	perEvent := func(opts streamOptions) float64 {
		measure := func(n int) float64 {
			input := []byte(strings.Repeat(heliosEvent+"\n", n))
			r := bytes.NewReader(input)
			return testing.AllocsPerRun(5, func() {
				r.Reset(input)
				processRawStream(context.Background(), r, io.Discard, opts)
			})
		}
		return (measure(2000) - measure(10)) / 1990
	}
	tests := []struct {
		name string
		opts streamOptions
		max  float64
	}{
		{"unfiltered", streamOptions{}, 0.01},
		{"filtered", streamOptions{filters: filters("meta.provider=BRIGHTDATA", "tunnel_id=12345678901234567890")}, 0.01},
		// json.Indent borrows its scanner from a sync.Pool, which the race
		// detector randomly drains; without -race this is also 0.
		{"pretty", streamOptions{pretty: true}, 1},
	}
	for _, tt := range tests {
		if allocs := perEvent(tt.opts); allocs >= tt.max {
			t.Errorf("%s: %.3f allocs per event, want 0", tt.name, allocs)
		}
	}
}

func TestCompileFilters(t *testing.T) {
	got := compileFilters([]string{"meta.provider=A=B", "ip=1.2.3.4"})
	if len(got) != 2 {
		t.Fatalf("len = %d", len(got))
	}
	if strings.Join(got[0].path, "|") != "meta|provider" || got[0].expected != "A=B" {
		t.Errorf("filter 0 = %+v", got[0])
	}
	if strings.Join(got[1].path, "|") != "ip" || got[1].expected != "1.2.3.4" {
		t.Errorf("filter 1 = %+v", got[1])
	}
	if compileFilters(nil) != nil {
		t.Error("compileFilters(nil) != nil")
	}
}

// --- Benchmarks ---

func benchInput() []byte {
	var b bytes.Buffer
	for i := range 1000 {
		if i%4 == 0 {
			b.WriteString(heliosEvent)
		} else {
			b.WriteString(strings.Replace(heliosEvent, "BRIGHTDATA", "OXYLABS", 1))
		}
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func benchmarkProcess(b *testing.B, opts streamOptions) {
	input := benchInput()
	r := bytes.NewReader(input)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		r.Reset(input)
		result := processRawStream(context.Background(), r, io.Discard, opts)
		if result.Err != nil {
			b.Fatal(result.Err)
		}
	}
}

func BenchmarkStreamUnfiltered(b *testing.B) {
	benchmarkProcess(b, streamOptions{})
}

func BenchmarkStreamFiltered(b *testing.B) {
	benchmarkProcess(b, streamOptions{filters: filters("meta.provider=BRIGHTDATA", "port=443")})
}

func BenchmarkStreamPretty(b *testing.B) {
	benchmarkProcess(b, streamOptions{pretty: true})
}

// benchmarkLegacy runs the pre-raw pipeline on the same input: the SDK's
// typed decode and re-encode, a map decode, map-based filtering, and an
// fmt.Fprintln per event. Writing to io.Discard leaves out the write(2)
// syscall the legacy path made for every event, so it understates the cost.
func benchmarkLegacy(b *testing.B, raw []string, pretty bool) {
	input := benchInput()
	lines := bytes.Split(bytes.TrimSpace(input), []byte("\n"))
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		for _, line := range lines {
			var typed synthient.HeliosHTTPSEvent
			if err := json.Unmarshal(line, &typed); err != nil {
				b.Fatal(err)
			}
			encoded, err := json.Marshal(typed)
			if err != nil {
				b.Fatal(err)
			}
			text := string(encoded)
			var event map[string]any
			if err := json.Unmarshal([]byte(text), &event); err != nil {
				b.Fatal(err)
			}
			if !legacyMatchEvent(event, raw) {
				continue
			}
			if pretty {
				out, _ := json.MarshalIndent(event, "", "  ")
				_, _ = fmt.Fprintln(io.Discard, string(out))
			} else {
				_, _ = fmt.Fprintln(io.Discard, text)
			}
		}
	}
}

func BenchmarkLegacyUnfiltered(b *testing.B) {
	benchmarkLegacy(b, nil, false)
}

func BenchmarkLegacyFiltered(b *testing.B) {
	benchmarkLegacy(b, []string{"meta.provider=BRIGHTDATA", "port=443"}, false)
}

func BenchmarkLegacyPretty(b *testing.B) {
	benchmarkLegacy(b, nil, true)
}
