package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/synthient/cli/internal/access"
	"github.com/synthient/cli/internal/app"
	"github.com/synthient/cli/internal/cli/auth"
	"github.com/synthient/cli/internal/conf"
	"github.com/synthient/cli/internal/feed"
	"github.com/synthient/cli/internal/output"
	"github.com/synthient/synthient-go"
	"go.mattglei.ch/timber"
)

var Command = &cobra.Command{
	Use:   "stream <stream>",
	Short: "Stream a feed to stdout",
	Long:  "Stream newline-delimited JSON from proxies, anonymizers, torrents, JA4T, and Helios honeypot feeds.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		stream, ok := feed.Find(args[0])
		if !ok {
			timber.FatalMsgf("unknown stream %q; valid streams: %s", args[0], feed.Names())
		}
		validateFilters()
		if flags.duration < 0 {
			timber.FatalMsgf("duration must be positive: %s", flags.duration)
		}
		filters := compileFilters(flags.filters)

		config, err := conf.Read()
		if err != nil {
			app.Fatal(err, "failed to read configuration file")
		}

		// Read credentials once: the keychain lookup can cost an IPC round
		// trip, and both the preflight client and the raw stream need the key.
		credentials, err := auth.ReadCredentials()
		if err != nil {
			app.Fatal(err, "failed to create synthient client")
		}
		client, err := synthient.NewClient(credentials.Key, config.ClientOptions()...)
		if err != nil {
			app.Fatal(err, "failed to create synthient client")
		}
		rawClient, err := feed.NewRawClient(feed.ResolveBaseURL(config.BaseApiURL), credentials.Key)
		if err != nil {
			app.Fatal(err, "failed to create synthient client")
		}

		if !flags.noPreflight {
			err = access.Require(client, access.Required(stream, "stream"))
			if err != nil {
				app.Fatal(err, "failed stream access preflight")
			}
		}

		out, closeOut := output.Open(flags.output)
		defer closeOut()

		ctx := context.Background()
		if flags.duration > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, flags.duration)
			defer cancel()
		}

		opts := streamOptions{filters: filters, pretty: flags.pretty}

		if !flags.reconnect {
			opts.maxEvents = flags.maxEvents
			result := streamOnce(ctx, rawClient, stream, out, opts)
			if result.Err != nil {
				app.Fatal(result.Err, "failed to stream feed")
			}
			return
		}

		attempt := 0
		total := 0
		for {
			remaining := 0
			if flags.maxEvents > 0 {
				remaining = flags.maxEvents - total
				if remaining <= 0 {
					return
				}
			}
			opts.maxEvents = remaining
			result := streamOnce(ctx, rawClient, stream, out, opts)
			total += result.Count
			if result.Done {
				return
			}
			err = result.Err
			if err == nil {
				attempt = 0
				continue
			}
			if permanent(err) {
				app.Fatal(err, "failed to stream feed")
			}
			delay := retryDelay(attempt)
			timber.Warningf("stream %s disconnected, reconnecting in %s", stream.Name, delay)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
			attempt++
		}
	},
}

type streamResult struct {
	Count int
	Done  bool
	Err   error
}

// writeError marks a failure to write output. It is permanent: reconnecting
// to the stream cannot fix a full disk or a closed pipe.
type writeError struct{ err error }

func (e writeError) Error() string { return "writing output: " + e.err.Error() }
func (e writeError) Unwrap() error { return e.err }

func permanent(err error) bool {
	if _, ok := errors.AsType[writeError](err); ok {
		return true
	}
	apiErr, ok := errors.AsType[*synthient.APIError](err)
	if !ok {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired:
		return true
	default:
		return false
	}
}

// writeBufferSize batches output writes. The buffer is flushed whenever the
// input has nothing more buffered, so a slow stream still sees each event
// immediately while a fast one is written in large chunks.
const writeBufferSize = 64 << 10

type streamOptions struct {
	// maxEvents stops the stream after this many matching events; zero means
	// no limit.
	maxEvents int
	filters   []compiledFilter
	pretty    bool
}

// streamOnce opens one connection to stream and copies its events to out.
func streamOnce(ctx context.Context, client *feed.RawClient, stream feed.Stream, out io.Writer, opts streamOptions) streamResult {
	body, err := client.Open(ctx, stream)
	if err != nil {
		if ctx.Err() != nil {
			return streamResult{Done: true}
		}
		return streamResult{Err: err}
	}
	defer func() { _ = body.Close() }()
	return processRawStream(ctx, body, out, opts)
}

// processRawStream copies the NDJSON events in r to out, keeping those that
// match opts.filters, until r ends, ctx is done, or opts.maxEvents events have
// been written. Unfiltered events are copied byte for byte without decoding.
func processRawStream(ctx context.Context, r io.Reader, out io.Writer, opts streamOptions) streamResult {
	lines := feed.NewLineReader(r)
	w := bufio.NewWriterSize(out, writeBufferSize)
	var indented bytes.Buffer
	count := 0

	finish := func(result streamResult) streamResult {
		err := w.Flush()
		if err != nil && result.Err == nil {
			result.Err = writeError{err}
			result.Done = false
		}
		return result
	}

	for {
		// Flush before a read that may block, so output never waits on input.
		if lines.Buffered() == 0 && w.Buffered() > 0 {
			err := w.Flush()
			if err != nil {
				return streamResult{Count: count, Err: writeError{err}}
			}
		}

		line, err := lines.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return finish(streamResult{Count: count})
			}
			if ctx.Err() != nil {
				return finish(streamResult{Count: count, Done: true})
			}
			return finish(streamResult{Count: count, Err: fmt.Errorf("reading stream: %w", err)})
		}

		if len(opts.filters) > 0 {
			ok, err := matchFilters(line, opts.filters)
			if err != nil {
				return finish(streamResult{Count: count, Err: fmt.Errorf("parsing stream event: %w", err)})
			}
			if !ok {
				continue
			}
		}

		if opts.pretty {
			indented.Reset()
			err = json.Indent(&indented, line, "", "  ")
			if err != nil {
				return finish(streamResult{Count: count, Err: fmt.Errorf("parsing stream event: %w", err)})
			}
			indented.WriteByte('\n')
			_, err = w.Write(indented.Bytes())
		} else {
			_, err = w.Write(line)
			if err == nil {
				err = w.WriteByte('\n')
			}
		}
		if err != nil {
			return streamResult{Count: count, Err: writeError{err}}
		}

		count++
		if opts.maxEvents > 0 && count >= opts.maxEvents {
			return finish(streamResult{Count: count, Done: true})
		}
	}
}

func retryDelay(attempt int) time.Duration {
	seconds := math.Min(60, math.Pow(2, float64(attempt)))
	jitter := 0.75 + rand.Float64()*0.5
	return time.Duration(seconds * jitter * float64(time.Second))
}

func validateFilters() {
	for _, raw := range flags.filters {
		field, expected, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(field) == "" || strings.TrimSpace(expected) == "" {
			timber.FatalMsgf("invalid filter %q, expected field=value", raw)
		}
	}
}

// compiledFilter is a field=value filter with its dotted path split once.
type compiledFilter struct {
	path     []string
	expected string
}

func compileFilters(raw []string) []compiledFilter {
	if len(raw) == 0 {
		return nil
	}
	filters := make([]compiledFilter, 0, len(raw))
	for _, filter := range raw {
		field, expected, _ := strings.Cut(filter, "=")
		filters = append(filters, compiledFilter{path: strings.Split(field, "."), expected: expected})
	}
	return filters
}

// matchFilters reports whether the JSON object event matches every filter.
// It scans the raw bytes instead of decoding the event, and keeps the
// semantics of decoding into map[string]any and comparing fmt.Sprint of the
// value: the last of duplicate keys wins, strings compare unescaped, null
// prints as "<nil>", and integral floats print as integers. Integer literals
// compare as written, so 64-bit IDs beyond 2^53 keep full precision.
func matchFilters(event []byte, filters []compiledFilter) (bool, error) {
	for _, filter := range filters {
		value, found, err := lookupPath(event, filter.path)
		if err != nil || !found {
			return false, err
		}
		ok, err := valueEquals(value, filter.expected)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

var errSyntax = errors.New("invalid JSON")

// lookupPath returns the raw JSON value at path in the object data.
func lookupPath(data []byte, path []string) ([]byte, bool, error) {
	i := skipSpace(data, 0)
	if i >= len(data) {
		return nil, false, errSyntax
	}
	switch data[i] {
	case '{':
	case 'n':
		// "null" decodes to a nil map, which has no fields.
		end, err := skipLiteral(data, i, "null")
		if err != nil {
			return nil, false, err
		}
		if skipSpace(data, end) != len(data) {
			return nil, false, errSyntax
		}
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w: event is not an object", errSyntax)
	}

	start, end, found, objEnd, err := findMember(data, i, path[0])
	if err != nil {
		return nil, false, err
	}
	if skipSpace(data, objEnd) != len(data) {
		return nil, false, errSyntax
	}
	for _, key := range path[1:] {
		if !found || data[start] != '{' {
			return nil, false, nil
		}
		start, end, found, _, err = findMember(data, start, key)
		if err != nil {
			return nil, false, err
		}
	}
	if !found {
		return nil, false, nil
	}
	return data[start:end], true, nil
}

// findMember scans the object starting at data[i] for key and returns the
// span of its last value, and the index just past the object.
func findMember(data []byte, i int, key string) (start int, end int, found bool, next int, err error) {
	i = skipSpace(data, i+1)
	if i < len(data) && data[i] == '}' {
		return 0, 0, false, i + 1, nil
	}
	for {
		if i >= len(data) || data[i] != '"' {
			return 0, 0, false, 0, errSyntax
		}
		keyEnd, escaped, err := scanString(data, i)
		if err != nil {
			return 0, 0, false, 0, err
		}
		match, err := stringEquals(data[i:keyEnd], escaped, key)
		if err != nil {
			return 0, 0, false, 0, err
		}
		i = skipSpace(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return 0, 0, false, 0, errSyntax
		}
		i = skipSpace(data, i+1)
		valueEnd, err := skipValue(data, i)
		if err != nil {
			return 0, 0, false, 0, err
		}
		if match {
			start, end, found = i, valueEnd, true
		}
		i = skipSpace(data, valueEnd)
		if i >= len(data) {
			return 0, 0, false, 0, errSyntax
		}
		switch data[i] {
		case ',':
			i = skipSpace(data, i+1)
		case '}':
			return start, end, found, i + 1, nil
		default:
			return 0, 0, false, 0, errSyntax
		}
	}
}

func skipSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanString returns the index just past the string starting at data[i] and
// whether it contains escapes.
func scanString(data []byte, i int) (int, bool, error) {
	escaped := false
	for j := i + 1; j < len(data); j++ {
		switch data[j] {
		case '"':
			return j + 1, escaped, nil
		case '\\':
			escaped = true
			j++
		}
	}
	return 0, false, errSyntax
}

// stringEquals compares the quoted JSON string raw with want after
// unescaping. Strings without escapes compare in place; the rest are decoded
// with encoding/json.
func stringEquals(raw []byte, escaped bool, want string) (bool, error) {
	content := raw[1 : len(raw)-1]
	if !escaped {
		// encoding/json replaces each invalid UTF-8 byte with the 3-byte
		// U+FFFD, so decoding never shortens a string and keeps its length
		// only if it is valid. That decides every case where the content is
		// at least as long as want without checking UTF-8.
		if len(content) >= len(want) {
			return string(content) == want && utf8.ValidString(want), nil
		}
		if utf8.Valid(content) {
			return false, nil
		}
	}
	var s string
	err := json.Unmarshal(raw, &s)
	if err != nil {
		return false, err
	}
	return s == want, nil
}

func skipLiteral(data []byte, i int, literal string) (int, error) {
	end := i + len(literal)
	if end > len(data) || string(data[i:end]) != literal {
		return 0, errSyntax
	}
	return end, nil
}

// skipValue returns the index just past the JSON value starting at data[i].
// Nested containers are matched by bracket depth, not fully validated.
func skipValue(data []byte, i int) (int, error) {
	if i >= len(data) {
		return 0, errSyntax
	}
	switch c := data[i]; {
	case c == '"':
		end, _, err := scanString(data, i)
		return end, err
	case c == '{' || c == '[':
		depth := 0
		for j := i; j < len(data); j++ {
			switch data[j] {
			case '"':
				end, _, err := scanString(data, j)
				if err != nil {
					return 0, err
				}
				j = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, nil
				}
			}
		}
		return 0, errSyntax
	case c == 't':
		return skipLiteral(data, i, "true")
	case c == 'f':
		return skipLiteral(data, i, "false")
	case c == 'n':
		return skipLiteral(data, i, "null")
	case c == '-' || (c >= '0' && c <= '9'):
		j := i + 1
		for j < len(data) {
			c := data[j]
			if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
				j++
				continue
			}
			break
		}
		return j, nil
	default:
		return 0, errSyntax
	}
}

// valueEquals reports whether fmt.Sprint of the decoded JSON value raw equals
// want, except that integer literals compare exactly as written.
func valueEquals(raw []byte, want string) (bool, error) {
	switch c := raw[0]; {
	case c == '"':
		escaped := bytes.IndexByte(raw[1:len(raw)-1], '\\') >= 0
		return stringEquals(raw, escaped, want)
	case c == 't' || c == 'f':
		return string(raw) == want, nil
	case c == 'n':
		return want == "<nil>", nil
	case c == '-' || (c >= '0' && c <= '9'):
		return numberEquals(raw, want)
	default:
		var value any
		err := json.Unmarshal(raw, &value)
		if err != nil {
			return false, err
		}
		return fmt.Sprint(value) == want, nil
	}
}

func numberEquals(raw []byte, want string) (bool, error) {
	digits := raw
	if digits[0] == '-' {
		digits = digits[1:]
	}
	integer := len(digits) > 0
	for _, c := range digits {
		if c < '0' || c > '9' {
			integer = false
			break
		}
	}
	if integer {
		if string(raw) == "-0" {
			return want == "0", nil
		}
		return string(raw) == want, nil
	}

	v, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return false, err
	}
	var buf [32]byte
	var formatted []byte
	if v == float64(int64(v)) {
		formatted = strconv.AppendInt(buf[:0], int64(v), 10)
	} else {
		// Same output as fmt.Sprint(v).
		formatted = strconv.AppendFloat(buf[:0], v, 'g', -1, 64)
	}
	return string(formatted) == want, nil
}
