package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"unicode/utf8"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/synthient/cli/internal/options"
	"go.mattglei.ch/timber"
)

func WriteLine(out *os.File, v ...any) {
	writeOutput(out, profileFor(out), fmt.Appendln(nil, v...), nil)
}

func Open(path string) (*os.File, func()) {
	if path == "-" {
		return os.Stdout, func() {}
	}

	file, err := os.Create(path)
	if err != nil {
		timber.Fatalf(err, "failed to create output file: %s", path)
	}

	return file, func() {
		err := file.Close()
		if err != nil {
			timber.Fatalf(err, "failed to close output file: %s", path)
		}
	}
}

func JSON(out *os.File, value any) {
	enc := json.NewEncoder(out)
	err := enc.Encode(value)
	if err != nil {
		timber.Fatal(err, "failed to write json output")
	}
}

// maxCachedProfiles bounds profileCache so a long-running process that opens
// many output files cannot grow it without limit.
const maxCachedProfiles = 64

var (
	profileMu    sync.RWMutex
	profileCache = map[*os.File]colorprofile.Profile{}
)

// profileFor returns the color profile used to write to out. It matches
// detectProfile, but detects the terminal profile (an environment scan plus
// an ioctl) once per file instead of on every write. options.NoColor is read
// on every call, so toggling it at runtime still takes effect.
func profileFor(out *os.File) colorprofile.Profile {
	if options.NoColor {
		return colorprofile.NoTTY
	}

	profileMu.RLock()
	profile, ok := profileCache[out]
	profileMu.RUnlock()
	if ok {
		return profile
	}

	profile = colorprofile.Detect(out, os.Environ())
	profileMu.Lock()
	if len(profileCache) >= maxCachedProfiles {
		clear(profileCache)
	}
	profileCache[out] = profile
	profileMu.Unlock()
	return profile
}

// resetProfileCache forgets every detected profile, so the next write detects
// again. Tests use it after changing the environment.
func resetProfileCache() {
	profileMu.Lock()
	clear(profileCache)
	profileMu.Unlock()
}

// writeOutput writes text to out in a single write, converted for profile the
// same way a colorprofile.Writer converts it.
//
// chunks holds the end offsets of the pieces of text that used to be written
// by separate WriteLine calls. Stripping and downsampling run per piece, so an
// unterminated escape sequence in one piece cannot swallow the next one. A nil
// chunks treats text as one piece.
func writeOutput(out *os.File, profile colorprofile.Profile, text []byte, chunks []int) {
	switch {
	case profile == colorprofile.TrueColor:
	case profile <= colorprofile.NoTTY:
		if needsStripBytes(text) {
			stripped := make([]byte, 0, len(text))
			forEachChunk(text, chunks, func(chunk []byte) {
				stripped = append(stripped, ansi.Strip(string(chunk))...)
			})
			text = stripped
		}
	default:
		var b bytes.Buffer
		b.Grow(len(text))
		writer := &colorprofile.Writer{Forward: &b, Profile: profile}
		var err error
		forEachChunk(text, chunks, func(chunk []byte) {
			if err == nil {
				_, err = writer.Write(chunk)
			}
		})
		if err != nil {
			timber.Fatal(err, "failed to write string to output")
		}
		text = b.Bytes()
	}

	if len(text) == 0 {
		return
	}
	_, err := out.Write(text)
	if err != nil {
		timber.Fatal(err, "failed to write string to output")
	}
}

func forEachChunk(text []byte, chunks []int, fn func(chunk []byte)) {
	start := 0
	for _, end := range chunks {
		fn(text[start:end])
		start = end
	}
	if start < len(text) {
		fn(text[start:])
	}
}

// needsStripBytes reports whether ansi.Strip could change b. Text without
// escape sequences, DEL bytes or invalid UTF-8 passes through ansi.Strip
// unchanged.
func needsStripBytes(b []byte) bool {
	return bytes.IndexByte(b, ansi.ESC) >= 0 ||
		bytes.IndexByte(b, ansi.DEL) >= 0 ||
		!utf8.Valid(b)
}
