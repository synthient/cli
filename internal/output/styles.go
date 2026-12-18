package output

import (
	"image/color"
	"os"
	"strconv"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/term"
	"github.com/synthient/cli/internal/options"
)

type Styles struct {
	Bold      lipgloss.Style
	Muted     lipgloss.Style
	Subtle    lipgloss.Style
	Accent    lipgloss.Style
	Secondary lipgloss.Style
	Warm      lipgloss.Style

	Frame lipgloss.Style
	Title lipgloss.Style
	Key   lipgloss.Style
	Value lipgloss.Style
	Empty lipgloss.Style
	Bool  lipgloss.Style
	Num   lipgloss.Style

	Success lipgloss.Style
	Warning lipgloss.Style
	Error   lipgloss.Style

	BlockData lipgloss.Style

	SynthientColor lipgloss.Style
}

type palette struct {
	accent     color.Color
	secondary  color.Color
	warm       color.Color
	muted      color.Color
	subtle     color.Color
	foreground color.Color
	danger     color.Color
}

func newPalette(isDark bool, profile colorprofile.Profile) palette {
	lightDark := lipgloss.LightDark(isDark)
	pick := func(light, dark string) color.Color {
		return profile.Convert(lightDark(lipgloss.Color(light), lipgloss.Color(dark)))
	}
	return palette{
		accent:     pick("#7C3AED", "#A277FF"),
		secondary:  pick("#047857", "#61FFCA"),
		warm:       pick("#B45309", "#FFCA85"),
		muted:      pick("#6B7280", "#9A94A8"),
		subtle:     pick("#9CA3AF", "#4D4D4D"),
		foreground: pick("#111827", "#EDECEE"),
		danger:     profile.Convert(lipgloss.Color("#FF6767")),
	}
}

func detectProfile(out *os.File) colorprofile.Profile {
	if options.NoColor {
		return colorprofile.NoTTY
	}
	return colorprofile.Detect(out, os.Environ())
}

// Terminal background detection hooks. They are package variables so tests can
// replace them; production code never reassigns them.
var (
	isTerminal = func(f *os.File) bool { return term.IsTerminal(f.Fd()) }
	// probeBackground queries the terminal (OSC 11) for its background color.
	// It puts stdin into raw mode and can block for up to a few seconds on
	// terminals that do not answer, so it must run at most once per process.
	probeBackground = func(out *os.File) bool { return lipgloss.HasDarkBackground(os.Stdin, out) }

	backgroundOnce   sync.Once
	backgroundIsDark bool
)

// hasDarkBackground reports whether the terminal behind out has a dark
// background. Non-terminals default to dark. For terminals, the answer comes
// from COLORFGBG when set, otherwise from a single terminal probe whose result
// is cached for the rest of the process.
func hasDarkBackground(out *os.File) bool {
	if !isTerminal(os.Stdin) || !isTerminal(out) {
		return true
	}
	backgroundOnce.Do(func() {
		if isDark, ok := parseColorFGBG(os.Getenv("COLORFGBG")); ok {
			backgroundIsDark = isDark
			return
		}
		backgroundIsDark = probeBackground(out)
	})
	return backgroundIsDark
}

// parseColorFGBG reads the background color from a COLORFGBG value such as
// "15;0" or "15;default;0". The last field is the background as an ANSI color
// index: 0-6 and 8 are dark, 7 and 9-15 are light. ok is false when the value
// is empty or the background is not a valid index.
func parseColorFGBG(v string) (isDark, ok bool) {
	if v == "" {
		return false, false
	}
	fields := strings.Split(v, ";")
	bg, err := strconv.Atoi(strings.TrimSpace(fields[len(fields)-1]))
	if err != nil || bg < 0 || bg > 15 {
		return false, false
	}
	return bg <= 6 || bg == 8, true
}

func NewStyles(out *os.File) Styles {
	profile := detectProfile(out)
	// NoTTY (--no-color, non-terminal output) and ASCII (NO_COLOR on a
	// terminal) render no colors, so background polarity cannot matter: skip
	// probing the terminal entirely.
	isDark := true
	if profile > colorprofile.ASCII {
		isDark = hasDarkBackground(out)
	}
	p := newPalette(isDark, profile)
	return Styles{
		Bold:           lipgloss.NewStyle().Bold(true).Foreground(p.foreground),
		Muted:          lipgloss.NewStyle().Foreground(p.muted),
		Subtle:         lipgloss.NewStyle().Foreground(p.subtle),
		Accent:         lipgloss.NewStyle().Foreground(p.accent),
		Secondary:      lipgloss.NewStyle().Foreground(p.secondary),
		Warm:           lipgloss.NewStyle().Foreground(p.warm),
		Frame:          lipgloss.NewStyle().Foreground(p.accent),
		Title:          lipgloss.NewStyle().Bold(true).Foreground(p.accent),
		Key:            lipgloss.NewStyle().Foreground(p.secondary),
		Value:          lipgloss.NewStyle().Foreground(p.foreground),
		Empty:          lipgloss.NewStyle().Foreground(p.muted).Italic(true),
		Bool:           lipgloss.NewStyle().Foreground(p.warm),
		Num:            lipgloss.NewStyle().Foreground(p.warm),
		Success:        lipgloss.NewStyle().Foreground(p.secondary),
		Warning:        lipgloss.NewStyle().Foreground(p.warm),
		Error:          lipgloss.NewStyle().Foreground(p.danger),
		BlockData:      lipgloss.NewStyle().PaddingLeft(3),
		SynthientColor: lipgloss.NewStyle().Foreground(p.accent),
	}
}
