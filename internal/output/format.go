package output

import (
	"strings"

	"charm.land/lipgloss/v2"
)

func PadRight(value string, width int) string {
	gap := width - textWidth(value)
	if gap <= 0 {
		return value
	}
	return value + spaces(gap)
}

func PadLeft(value string, width int) string {
	gap := width - textWidth(value)
	if gap <= 0 {
		return value
	}
	return spaces(gap) + value
}

// textWidth returns lipgloss.Width(s). Plain printable ASCII, optionally
// wrapped in SGR style sequences like the ones lipgloss renders, is measured
// directly; anything else is measured by lipgloss.
func textWidth(s string) int {
	if w, ok := simpleWidth(s); ok {
		return w
	}
	return lipgloss.Width(s)
}

// simpleWidth measures s when it holds only printable ASCII and complete SGR
// sequences (ESC [ params m), which have no width. It reports false for
// anything else: control characters, other escape sequences, newlines or
// non-ASCII text.
func simpleWidth(s string) (int, bool) {
	width := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c < 0x7f {
			width++
			continue
		}
		if c != 0x1b || i+1 >= len(s) || s[i+1] != '[' {
			return 0, false
		}
		j := i + 2
		for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';' || s[j] == ':') {
			j++
		}
		if j >= len(s) || s[j] != 'm' {
			return 0, false
		}
		i = j
	}
	return width, true
}

// isPrintableASCII reports whether every byte of s is printable ASCII, so its
// width is len(s) and no renderer treats any byte specially.
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

const spaceRun = "                                                                                                                                "

// spaces returns n spaces, without allocating for common widths.
func spaces(n int) string {
	if n <= len(spaceRun) {
		return spaceRun[:n]
	}
	return strings.Repeat(" ", n)
}
