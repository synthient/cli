package utils

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func addrs(values ...string) []netip.Addr {
	out := make([]netip.Addr, len(values))
	for i, value := range values {
		out[i] = netip.MustParseAddr(value)
	}
	return out
}

func TestDedupeIPs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   []netip.Addr
		want []netip.Addr
	}{
		{name: "nil", in: nil, want: []netip.Addr{}},
		{name: "no duplicates", in: addrs("1.1.1.1", "8.8.8.8"), want: addrs("1.1.1.1", "8.8.8.8")},
		{
			name: "ipv4 first-seen order",
			in:   addrs("9.9.9.9", "1.1.1.1", "9.9.9.9", "8.8.8.8", "1.1.1.1", "9.9.9.9"),
			want: addrs("9.9.9.9", "1.1.1.1", "8.8.8.8"),
		},
		{
			name: "ipv6 spellings collapse",
			in:   addrs("2001:db8::1", "2001:0db8:0:0:0:0:0:1", "2001:db8::2", "2001:DB8::1"),
			want: addrs("2001:db8::1", "2001:db8::2"),
		},
		{
			name: "mixed families",
			in:   addrs("2001:db8::1", "1.1.1.1", "2001:db8::1", "1.1.1.1"),
			want: addrs("2001:db8::1", "1.1.1.1"),
		},
		{
			name: "ipv4-mapped collapses into ipv4, ipv4 first",
			in:   addrs("1.2.3.4", "::ffff:1.2.3.4", "5.6.7.8"),
			want: addrs("1.2.3.4", "5.6.7.8"),
		},
		{
			name: "ipv4-mapped collapses into ipv4, mapped first",
			in:   addrs("::ffff:1.2.3.4", "1.2.3.4"),
			want: addrs("::ffff:1.2.3.4"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := slices.Clone(tt.in)
			got := DedupeIPs(in)
			if !slices.Equal(got, tt.want) {
				t.Errorf("DedupeIPs(%v) = %v, want %v", tt.in, got, tt.want)
			}
			if !slices.Equal(in, tt.in) {
				t.Errorf("DedupeIPs modified its input: %v, want %v", in, tt.in)
			}
		})
	}
}

func TestScanPipedWords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "empty", input: "", want: nil},
		{name: "only whitespace", input: " \n\t\r\n  ", want: nil},
		{name: "spaces", input: "1.1.1.1 8.8.8.8", want: []string{"1.1.1.1", "8.8.8.8"}},
		{name: "newlines", input: "1.1.1.1\n8.8.8.8\n", want: []string{"1.1.1.1", "8.8.8.8"}},
		{name: "crlf", input: "1.1.1.1\r\n8.8.8.8\r\n", want: []string{"1.1.1.1", "8.8.8.8"}},
		{
			name:  "tabs and runs",
			input: "\t 1.1.1.1\t\t2001:db8::1 \n\n  9.9.9.9\t",
			want:  []string{"1.1.1.1", "2001:db8::1", "9.9.9.9"},
		},
		{name: "no trailing newline", input: "a\nb", want: []string{"a", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			err := ScanPipedWords(strings.NewReader(tt.input), func(word string) error {
				got = append(got, word)
				return nil
			})
			if err != nil {
				t.Fatalf("ScanPipedWords: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("words = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestScanPipedWordsStopsOnError(t *testing.T) {
	t.Parallel()
	stop := errors.New("stop")
	var calls int
	err := ScanPipedWords(strings.NewReader("a b c d"), func(word string) error {
		calls++
		if word == "b" {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Errorf("err = %v, want %v", err, stop)
	}
	if calls != 2 {
		t.Errorf("fn called %d times, want 2", calls)
	}
}

func TestScanPipedWordsTooLong(t *testing.T) {
	t.Parallel()
	err := ScanPipedWords(strings.NewReader(strings.Repeat("x", pipedBufferSize+1)), func(string) error {
		return nil
	})
	if err == nil {
		t.Error("ScanPipedWords accepted a word longer than its buffer")
	}
}

func TestScanPipedWordsLongInput(t *testing.T) {
	t.Parallel()
	// Far more input than one scanner buffer, so words straddle refills.
	var b strings.Builder
	const n = 50_000
	for i := range n {
		fmt.Fprintf(&b, "10.%d.%d.%d\n", i>>16&0xff, i>>8&0xff, i&0xff)
	}
	var count int
	err := ScanPipedWords(strings.NewReader(b.String()), func(word string) error {
		count++
		_, err := netip.ParseAddr(word)
		return err
	})
	if err != nil {
		t.Fatalf("ScanPipedWords: %v", err)
	}
	if count != n {
		t.Errorf("scanned %d words, want %d", count, n)
	}
}

// splitAll splits input with split, reading it through r so that words can
// straddle buffer refills.
func splitAll(t testing.TB, r io.Reader, split bufio.SplitFunc) []string {
	t.Helper()
	scanner := bufio.NewScanner(r)
	scanner.Split(split)
	var words []string
	for scanner.Scan() {
		words = append(words, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return words
}

func checkSplitMatchesScanWords(t testing.TB, input string) {
	t.Helper()
	want := splitAll(t, strings.NewReader(input), bufio.ScanWords)
	for _, r := range []io.Reader{strings.NewReader(input), iotest.OneByteReader(strings.NewReader(input))} {
		got := splitAll(t, r, scanWordsASCII)
		if !slices.Equal(got, want) {
			t.Fatalf("scanWordsASCII(%q) = %q, bufio.ScanWords = %q", input, got, want)
		}
	}
}

func TestScanWordsASCIIMatchesScanWords(t *testing.T) {
	t.Parallel()
	inputs := []string{
		"",
		" ",
		"a",
		"1.1.1.1 8.8.8.8",
		"\v\f1.1.1.1\r\n\t2001:db8::1\v",
		"no-trailing-space",
		// U+0085 (NEL) and U+00A0 (NBSP) are spaces only to the Unicode path.
		"1.1.1.1\u00852.2.2.2\u00a03.3.3.3",
		"\u00a0\u0085 lead",
		"caf\u00e9 1.1.1.1 \u2003 em-space \u3000ideographic",
		"\xff\xfe invalid utf-8 \xc3",
		"x\xc2",
	}
	for _, input := range inputs {
		checkSplitMatchesScanWords(t, input)
	}

	alphabet := []string{"a", "1", ".", ":", " ", "\t", "\n", "\r", "\v", "\f", "\u0085", "\u00a0", "\u2003", "\u00e9", "\xff"}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		var b strings.Builder
		for range rng.IntN(40) {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		checkSplitMatchesScanWords(t, b.String())
	}
}

func FuzzScanWordsASCII(f *testing.F) {
	f.Add("1.1.1.1 8.8.8.8\n")
	f.Add("a\u00a0b\u0085c")
	f.Add("\xff \xc2")
	f.Fuzz(func(t *testing.T, input string) {
		checkSplitMatchesScanWords(t, input)
	})
}

func TestParseIPs(t *testing.T) {
	t.Parallel()
	got, err := ParseIPs([]string{"1.1.1.1", "2001:db8::1", "1.1.1.1"})
	if err != nil {
		t.Fatalf("ParseIPs: %v", err)
	}
	want := addrs("1.1.1.1", "2001:db8::1", "1.1.1.1")
	if !slices.Equal(got, want) {
		t.Errorf("ParseIPs = %v, want %v (duplicates kept)", got, want)
	}

	_, err = ParseIPs([]string{"1.1.1.1", "not-an-ip"})
	if err == nil || err.Error() != `invalid IP address "not-an-ip"` {
		t.Errorf("ParseIPs error = %v, want invalid IP address \"not-an-ip\"", err)
	}
}

func TestParseUniqueIPs(t *testing.T) {
	t.Parallel()
	got, err := ParseUniqueIPs(
		[]string{"8.8.8.8", "1.1.1.1"},
		strings.NewReader("1.1.1.1\n2001:db8::1\t9.9.9.9 8.8.8.8\n::ffff:9.9.9.9\n2001:db8::1\n"),
	)
	if err != nil {
		t.Fatalf("ParseUniqueIPs: %v", err)
	}
	want := addrs("8.8.8.8", "1.1.1.1", "2001:db8::1", "9.9.9.9")
	if !slices.Equal(got, want) {
		t.Errorf("ParseUniqueIPs = %v, want %v", got, want)
	}

	got, err = ParseUniqueIPs([]string{"1.1.1.1", "1.1.1.1"}, nil)
	if err != nil {
		t.Fatalf("ParseUniqueIPs(nil reader): %v", err)
	}
	if !slices.Equal(got, addrs("1.1.1.1")) {
		t.Errorf("ParseUniqueIPs(nil reader) = %v, want [1.1.1.1]", got)
	}

	got, err = ParseUniqueIPs(nil, strings.NewReader(" \n\t "))
	if err != nil || len(got) != 0 {
		t.Errorf("ParseUniqueIPs(blank) = %v, %v, want empty, nil", got, err)
	}
}

func TestParseUniqueIPsInvalid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		values  []string
		input   string
		wantErr string
	}{
		{name: "invalid arg", values: []string{"1.1.1.1", "nope"}, wantErr: `invalid IP address "nope"`},
		{name: "invalid piped word", input: "1.1.1.1\n256.0.0.1\n", wantErr: `invalid IP address "256.0.0.1"`},
		{name: "cidr is not an address", input: "10.0.0.0/8", wantErr: `invalid IP address "10.0.0.0/8"`},
		{name: "host:port", input: "1.1.1.1:80", wantErr: `invalid IP address "1.1.1.1:80"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseUniqueIPs(tt.values, strings.NewReader(tt.input))
			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("ParseUniqueIPs error = %v, want %s", err, tt.wantErr)
			}
			if got != nil {
				t.Errorf("ParseUniqueIPs returned %v alongside an error", got)
			}
		})
	}
}

// duplicateHeavyLog is 10,000 lines drawn from 500 distinct addresses, like an
// access log.
func duplicateHeavyLog() string {
	var b strings.Builder
	for i := range 10_000 {
		u := i * 7919 % 500
		if u%5 == 0 {
			fmt.Fprintf(&b, "2001:db8::%x\n", u)
		} else {
			fmt.Fprintf(&b, "203.0.%d.%d\n", u/250, u%250)
		}
	}
	return b.String()
}

// BenchmarkPipedIPs compares the old path (read all of stdin, split into
// fields, parse every word, send duplicates) with streaming parse and dedupe.
func BenchmarkPipedIPs(b *testing.B) {
	input := duplicateHeavyLog()

	b.Run("ReadAllFieldsParse", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(input)))
		for b.Loop() {
			data := []byte(input) // stands in for io.ReadAll(os.Stdin)
			args := append([]string(nil), strings.Fields(string(data))...)
			got, err := ParseIPs(args)
			if err != nil || len(got) != 10_000 {
				b.Fatalf("ParseIPs = %d, %v", len(got), err)
			}
		}
	})

	b.Run("ReadAllFieldsParseDedupe", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(input)))
		for b.Loop() {
			data := []byte(input)
			args := append([]string(nil), strings.Fields(string(data))...)
			parsed, err := ParseIPs(args)
			if err != nil {
				b.Fatal(err)
			}
			if got := DedupeIPs(parsed); len(got) != 500 {
				b.Fatalf("DedupeIPs = %d addresses, want 500", len(got))
			}
		}
	})

	b.Run("StreamParseUnique", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(input)))
		for b.Loop() {
			got, err := ParseUniqueIPs(nil, strings.NewReader(input))
			if err != nil || len(got) != 500 {
				b.Fatalf("ParseUniqueIPs = %d, %v", len(got), err)
			}
		}
	})
}

func BenchmarkDedupeIPs(b *testing.B) {
	in, err := ParseIPs(strings.Fields(duplicateHeavyLog()))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := DedupeIPs(in); len(got) != 500 {
			b.Fatalf("DedupeIPs = %d addresses, want 500", len(got))
		}
	}
}
