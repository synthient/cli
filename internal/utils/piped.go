package utils

import (
	"bufio"
	"io"
	"os"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"
	"go.mattglei.ch/timber"
)

// pipedBufferSize is the scanner buffer for piped input, and so also the
// longest word ScanPipedWords accepts.
const pipedBufferSize = 64 << 10

// ReadPipedInput reads all data from standard input when stdin is being piped,
// and returns it as a UTF-8 string.
//
// If stdin is attached to an interactive terminal (TTY), there is no piped input,
// so ReadPipedInput returns an empty string.
//
// This is useful for CLIs that support both:
//
//	echo "hello" | cli
//
// and normal interactive usage without blocking on stdin.
//
// On read failure, this function terminates the process via timber.Fatal.
// Prefer PipedStdin with ScanPipedWords for large input, which streams it.
func ReadPipedInput() string {
	stdin := PipedStdin()
	if stdin == nil {
		return ""
	}
	inputBinary, err := io.ReadAll(stdin)
	if err != nil {
		timber.Fatal(err, "failed to read standard input")
	}
	return string(inputBinary)
}

// PipedStdin returns standard input when it is piped, or nil when it is an
// interactive terminal, so callers never block waiting on a TTY.
func PipedStdin() io.Reader {
	if term.IsTerminal(os.Stdin.Fd()) {
		return nil
	}
	return os.Stdin
}

// ScanPipedWords calls fn with each whitespace-separated word read from r, in
// order, without reading all of r into memory. It stops at the first error
// from fn or from reading r and returns it. A word longer than 64 KiB is an
// error.
func ScanPipedWords(r io.Reader, fn func(string) error) error {
	return scanWords(r, func(word []byte) error {
		return fn(string(word))
	})
}

// scanWords is ScanPipedWords without a string per word: word is valid only
// until fn returns.
func scanWords(r io.Reader, fn func(word []byte) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, pipedBufferSize), pipedBufferSize)
	scanner.Split(scanWordsASCII)
	for scanner.Scan() {
		err := fn(scanner.Bytes())
		if err != nil {
			return err
		}
	}
	return scanner.Err()
}

// scanWordsASCII is a bufio.SplitFunc that splits exactly as bufio.ScanWords
// does. It handles ASCII itself, which is all an IP list holds, and hands any
// buffer with a non-ASCII byte in the next word to bufio.ScanWords, which
// decodes UTF-8 and knows the Unicode spaces.
func scanWordsASCII(data []byte, atEOF bool) (int, []byte, error) {
	start := 0
	for start < len(data) && isASCIISpace(data[start]) {
		start++
	}
	for i := start; i < len(data); i++ {
		c := data[i]
		if c >= utf8.RuneSelf {
			return bufio.ScanWords(data, atEOF)
		}
		if isASCIISpace(c) {
			return i + 1, data[start:i], nil
		}
	}
	if atEOF && len(data) > start {
		return len(data), data[start:], nil
	}
	return start, nil, nil
}

// isASCIISpace reports whether c is one of the ASCII bytes bufio.ScanWords
// treats as space.
func isASCIISpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}
