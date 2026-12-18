package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/synthient/cli/internal/cli/auth"
	"github.com/synthient/cli/internal/conf"
	"github.com/synthient/synthient-go"
)

func TestIPLookupSchemaAcceptsAddress(t *testing.T) {
	schema, err := ipLookupSchema()
	if err != nil {
		t.Fatalf("ipLookupSchema returned error: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolving schema: %v", err)
	}

	output := ipLookupOutput{IPs: []synthient.IPInfo{{IP: netip.MustParseAddr("8.8.8.8")}}}
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("marshaling output: %v", err)
	}
	var value any
	err = json.Unmarshal(data, &value)
	if err != nil {
		t.Fatalf("unmarshaling output: %v", err)
	}

	err = resolved.Validate(value)
	if err != nil {
		t.Fatalf("output does not match schema: %v", err)
	}
}

func sampleOutputValue(t *testing.T, output sampleStreamOutput) any {
	t.Helper()
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("marshaling output: %v", err)
	}
	var value any
	err = json.Unmarshal(data, &value)
	if err != nil {
		t.Fatalf("unmarshaling output: %v", err)
	}
	return value
}

func TestSampleStreamSchemaAcceptsRawEvents(t *testing.T) {
	schema, err := sampleStreamSchema()
	if err != nil {
		t.Fatalf("sampleStreamSchema returned error: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolving schema: %v", err)
	}

	output := sampleStreamOutput{
		Stream: "honeypot_https",
		Count:  2,
		Events: []json.RawMessage{
			json.RawMessage(`{"tunnel_id":12345678901234567890,"meta":{"provider":"BRIGHTDATA"}}`),
			json.RawMessage(`{"ip":"1.2.3.4"}`),
		},
	}
	err = resolved.Validate(sampleOutputValue(t, output))
	if err != nil {
		t.Fatalf("output does not match schema: %v", err)
	}

	empty := sampleStreamOutput{Stream: "proxies", Events: []json.RawMessage{}}
	err = resolved.Validate(sampleOutputValue(t, empty))
	if err != nil {
		t.Fatalf("empty output does not match schema: %v", err)
	}

	bad := map[string]any{"stream": "proxies", "count": 1, "events": []any{"not an object"}}
	if resolved.Validate(bad) == nil {
		t.Error("schema accepted a non-object event")
	}
}

// TestInferredSchemaRejectsRawEvents documents why sampleStreamSchema sets a
// TypeSchemas entry: the inferred schema for json.RawMessage is an array of
// bytes, so the MCP SDK's output validation would reject every event.
func TestInferredSchemaRejectsRawEvents(t *testing.T) {
	schema, err := jsonschema.For[sampleStreamOutput](nil)
	if err != nil {
		t.Fatalf("inferring schema: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolving schema: %v", err)
	}
	output := sampleStreamOutput{Stream: "proxies", Count: 1, Events: []json.RawMessage{json.RawMessage(`{"ip":"1.2.3.4"}`)}}
	if resolved.Validate(sampleOutputValue(t, output)) == nil {
		t.Fatal("inferred schema accepted raw events; the TypeSchemas override may be unnecessary")
	}
}

func TestCollectEvents(t *testing.T) {
	input := `{"a":1}` + "\n\n" + `{"b":12345678901234567890}` + "\n" + `{"c":3}` + "\n"
	events, err := collectEvents(context.Background(), strings.NewReader(input), 2)
	if err != nil {
		t.Fatalf("collectEvents: %v", err)
	}
	if len(events) != 2 || string(events[0]) != `{"a":1}` || string(events[1]) != `{"b":12345678901234567890}` {
		t.Errorf("events = %q", events)
	}

	// Events must not alias the reader's buffer, which later reads overwrite.
	var b strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&b, "{\"n\":%d,\"pad\":\"%s\"}\n", i, strings.Repeat("p", 40))
	}
	events, err = collectEvents(context.Background(), strings.NewReader(b.String()), 500)
	if err != nil {
		t.Fatalf("collectEvents: %v", err)
	}
	for i, event := range events {
		var decoded struct{ N int }
		if json.Unmarshal(event, &decoded) != nil || decoded.N != i {
			t.Fatalf("event %d corrupted: %s", i, event)
		}
	}

	events, err = collectEvents(context.Background(), strings.NewReader(""), 10)
	if err != nil || events == nil || len(events) != 0 {
		t.Errorf("empty stream: events = %#v, err = %v", events, err)
	}
}

func TestCollectEventsRejectsInvalidEvents(t *testing.T) {
	for _, line := range []string{`[1]`, `{"a":`, `"str"`, `null`} {
		events, err := collectEvents(context.Background(), strings.NewReader(`{"ok":1}`+"\n"+line+"\n"), 10)
		if err == nil {
			t.Errorf("%s: no error", line)
		}
		if len(events) != 1 {
			t.Errorf("%s: events = %q, want the valid one", line, events)
		}
	}
}

type ctxErrReader struct{ ctx context.Context }

func (r ctxErrReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestCollectEventsReturnsPartialOnTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	r := io.MultiReader(strings.NewReader(`{"a":1}`+"\n"), ctxErrReader{ctx})
	events, err := collectEvents(ctx, r, 10)
	if err != nil || len(events) != 1 {
		t.Errorf("events = %q, err = %v", events, err)
	}
}

func TestCredentialCache(t *testing.T) {
	calls := 0
	fail := true
	cache := &credentialCache{read: func() (auth.Credentials, error) {
		calls++
		if fail {
			return auth.Credentials{}, errors.New("keychain locked")
		}
		return auth.Credentials{Key: "k", Source: "keychain"}, nil
	}}
	if _, err := cache.get(); err == nil {
		t.Fatal("expected error")
	}
	fail = false
	for range 3 {
		creds, err := cache.get()
		if err != nil || creds.Key != "k" {
			t.Fatalf("get = %+v, %v", creds, err)
		}
	}
	if calls != 2 {
		t.Errorf("reads = %d, want 2 (failure retried, success cached)", calls)
	}
}

// TestSampleStreamTool calls sample_stream through an MCP client, so the SDK
// validates the output against the tool's schema.
func TestSampleStreamTool(t *testing.T) {
	var gotPath, gotKey string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Api-Key")
		if r.URL.Path == "/api/v4/feeds/proxies/stream" {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		_, _ = io.WriteString(w, `{"timestamp":1,"tunnel_id":42,"meta":{"provider":"BRIGHTDATA"}}`+"\n"+`{"timestamp":2,"tunnel_id":43}`+"\n"+`{"timestamp":3}`+"\n")
	}))
	defer api.Close()

	baseURL, _ := url.Parse(api.URL + "/api/v4")
	var config conf.Config
	config.BaseApiURL = baseURL
	reads := 0
	creds := &credentialCache{read: func() (auth.Credentials, error) {
		reads++
		return auth.Credentials{Key: "test-key"}, nil
	}}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	registerSampleStream(server, config, creds)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sample_stream",
		Arguments: map[string]any{"stream": "https", "count": 2},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool error: %+v", result.Content)
	}
	if gotPath != "/api/v4/feeds/helio/https/stream" || gotKey != "test-key" {
		t.Errorf("request path = %q, key = %q", gotPath, gotKey)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshaling structured content: %v", err)
	}
	var output struct {
		Stream string           `json:"stream"`
		Count  int              `json:"count"`
		Events []map[string]any `json:"events"`
	}
	err = json.Unmarshal(data, &output)
	if err != nil {
		t.Fatalf("decoding structured content: %v", err)
	}
	if output.Stream != "honeypot_https" || output.Count != 2 || len(output.Events) != 2 {
		t.Fatalf("output = %+v", output)
	}
	if output.Events[0]["meta"].(map[string]any)["provider"] != "BRIGHTDATA" {
		t.Errorf("event 0 = %v", output.Events[0])
	}

	// An API error fails the call.
	result, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "sample_stream",
		Arguments: map[string]any{"stream": "proxies"},
	})
	if err == nil && !result.IsError {
		t.Error("402 from the API did not fail the tool call")
	}
	if reads != 1 {
		t.Errorf("credential reads = %d, want 1", reads)
	}
}

func sampleInput(n int) []byte {
	event := `{"timestamp":1760000000000,"tunnel_id":12345678901234567890,"domain":"example.com","port":443,"protocol":"https","meta":{"proxy_ip":"5.6.7.8","server":"sensor-1","pool_id":"pool-a","provider":"BRIGHTDATA"},"details":null,"raw":""}` + "\n"
	return []byte(strings.Repeat(event, n))
}

func BenchmarkCollectEvents(b *testing.B) {
	input := sampleInput(maxSampleCount)
	r := bytes.NewReader(input)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		r.Reset(input)
		events, err := collectEvents(context.Background(), r, maxSampleCount)
		if err != nil || len(events) != maxSampleCount {
			b.Fatalf("events = %d, err = %v", len(events), err)
		}
	}
}

// BenchmarkCollectEventsLegacy runs the previous pipeline on the same input:
// the SDK's typed decode and re-encode, then a decode into map[string]any.
func BenchmarkCollectEventsLegacy(b *testing.B) {
	input := sampleInput(maxSampleCount)
	lines := bytes.Split(bytes.TrimSpace(input), []byte("\n"))
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		events := []map[string]any{}
		for _, line := range lines {
			var typed synthient.HeliosHTTPSEvent
			if err := json.Unmarshal(line, &typed); err != nil {
				b.Fatal(err)
			}
			encoded, err := json.Marshal(typed)
			if err != nil {
				b.Fatal(err)
			}
			obj := map[string]any{}
			if err := json.Unmarshal(encoded, &obj); err != nil {
				b.Fatal(err)
			}
			events = append(events, obj)
		}
	}
}
