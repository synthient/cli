package output

import (
	"os"
	"sync"
	"testing"

	"github.com/synthient/cli/internal/options"
)

func TestParseColorFGBG(t *testing.T) {
	tests := []struct {
		in     string
		isDark bool
		ok     bool
	}{
		{"15;0", true, true},
		{"0;15", false, true},
		{"15;default;0", true, true},
		{"0;7", false, true},
		{"0;8", true, true},
		{"0;9", false, true},
		{"7;6", true, true},
		{"0", true, true},
		{" 15 ; 0 ", true, true},
		{"", false, false},
		{"15;default", false, false},
		{"15;", false, false},
		{"0;16", false, false},
		{"0;-1", false, false},
		{"garbage", false, false},
	}
	for _, tt := range tests {
		isDark, ok := parseColorFGBG(tt.in)
		if isDark != tt.isDark || ok != tt.ok {
			t.Errorf("parseColorFGBG(%q) = (%v, %v), want (%v, %v)", tt.in, isDark, ok, tt.isDark, tt.ok)
		}
	}
}

// stubBackground replaces the terminal detection hooks for one test and resets
// the process-wide cache before and after it. It returns a pointer to the
// number of times the probe ran.
func stubBackground(t *testing.T, terminal bool, probeResult bool) *int {
	t.Helper()
	origIsTerminal, origProbe := isTerminal, probeBackground
	calls := 0
	isTerminal = func(*os.File) bool { return terminal }
	probeBackground = func(*os.File) bool {
		calls++
		return probeResult
	}
	backgroundOnce, backgroundIsDark = sync.Once{}, false
	t.Cleanup(func() {
		isTerminal, probeBackground = origIsTerminal, origProbe
		backgroundOnce, backgroundIsDark = sync.Once{}, false
	})
	return &calls
}

func setNoColor(t *testing.T, v bool) {
	t.Helper()
	orig := options.NoColor
	options.NoColor = v
	t.Cleanup(func() { options.NoColor = orig })
}

func tempFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestNewStylesNoColorSkipsProbe(t *testing.T) {
	calls := stubBackground(t, true, false)
	setNoColor(t, true)

	s := NewStyles(tempFile(t))
	if *calls != 0 {
		t.Fatalf("probe ran %d times with --no-color, want 0", *calls)
	}
	if got := s.Accent.Render("x"); got != "x" {
		t.Errorf("Accent.Render with --no-color = %q, want plain %q", got, "x")
	}
}

func TestNewStylesNoColorEnvSkipsProbe(t *testing.T) {
	// NO_COLOR on a terminal yields the ASCII profile, which renders no colors.
	calls := stubBackground(t, true, false)
	setNoColor(t, false)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TTY_FORCE", "1") // make colorprofile treat the file as a terminal
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORFGBG", "")

	NewStyles(tempFile(t))
	if *calls != 0 {
		t.Fatalf("probe ran %d times with NO_COLOR, want 0", *calls)
	}
}

func TestNewStylesNonTTYSkipsProbe(t *testing.T) {
	calls := stubBackground(t, false, false)
	setNoColor(t, false)
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "")
	t.Setenv("TERM", "xterm-256color")

	s := NewStyles(tempFile(t))
	if *calls != 0 {
		t.Fatalf("probe ran %d times for non-TTY output, want 0", *calls)
	}
	if got := s.Bold.Render("x"); got == "" {
		t.Error("Bold.Render returned empty string")
	}
}

func TestHasDarkBackgroundNonTerminalDefaultsDark(t *testing.T) {
	calls := stubBackground(t, false, false)
	if !hasDarkBackground(tempFile(t)) {
		t.Error("hasDarkBackground on non-terminal = false, want true")
	}
	if *calls != 0 {
		t.Fatalf("probe ran %d times for non-terminal, want 0", *calls)
	}
}

func TestHasDarkBackgroundProbesOnce(t *testing.T) {
	calls := stubBackground(t, true, false)
	t.Setenv("COLORFGBG", "")
	out := tempFile(t)

	for i := range 5 {
		if hasDarkBackground(out) {
			t.Fatalf("call %d: hasDarkBackground = true, want cached probe result false", i)
		}
	}
	if *calls != 1 {
		t.Fatalf("probe ran %d times, want 1", *calls)
	}
}

func TestNewStylesCachesProbe(t *testing.T) {
	// CLICOLOR_FORCE gives a color profile for a regular file, so NewStyles
	// takes the background-detection path.
	calls := stubBackground(t, true, true)
	setNoColor(t, false)
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORFGBG", "")
	out := tempFile(t)

	for range 3 {
		NewStyles(out)
	}
	NewStyles(tempFile(t))
	if *calls != 1 {
		t.Fatalf("probe ran %d times across NewStyles calls, want 1", *calls)
	}
}

func TestHasDarkBackgroundUsesColorFGBG(t *testing.T) {
	for _, tc := range []struct {
		env    string
		isDark bool
	}{
		{"15;0", true},
		{"0;15", false},
	} {
		t.Run(tc.env, func(t *testing.T) {
			calls := stubBackground(t, true, !tc.isDark)
			t.Setenv("COLORFGBG", tc.env)
			if got := hasDarkBackground(tempFile(t)); got != tc.isDark {
				t.Errorf("hasDarkBackground with COLORFGBG=%q = %v, want %v", tc.env, got, tc.isDark)
			}
			if *calls != 0 {
				t.Fatalf("probe ran %d times with COLORFGBG set, want 0", *calls)
			}
		})
	}
}

func TestHasDarkBackgroundFallsBackOnBadColorFGBG(t *testing.T) {
	calls := stubBackground(t, true, false)
	t.Setenv("COLORFGBG", "15;default")
	if hasDarkBackground(tempFile(t)) {
		t.Error("hasDarkBackground = true, want probe result false")
	}
	if *calls != 1 {
		t.Fatalf("probe ran %d times, want 1", *calls)
	}
}
