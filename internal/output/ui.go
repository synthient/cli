package output

import (
	"fmt"
	"image/color"
	"os"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

func Header(out *os.File, styles Styles, title string, detail ...any) {
	render(out, styles, func(r *renderer) { r.header(title, detail...) })
}

func Intro(out *os.File, styles Styles, title string) {
	render(out, styles, func(r *renderer) {
		r.markLine(styleFrame, "┌", styleTitle, title)
		r.divider()
	})
}

func Outro(out *os.File, styles Styles, message string) {
	render(out, styles, func(r *renderer) { r.markLine(styleFrame, "└", styleValue, message) })
}

func Divider(out *os.File, styles Styles) {
	render(out, styles, func(r *renderer) { r.divider() })
}

func Info(out *os.File, styles Styles, message string) {
	render(out, styles, func(r *renderer) { r.markLine(styleSecondary, "●", styleValue, message) })
}

func Done(out *os.File, styles Styles, message string) {
	render(out, styles, func(r *renderer) { r.markLine(styleSuccess, "◇", styleValue, message) })
}

func Warn(out *os.File, styles Styles, message string) {
	render(out, styles, func(r *renderer) { r.markLine(styleWarning, "▲", styleValue, message) })
}

func Fail(out *os.File, styles Styles, message string) {
	render(out, styles, func(r *renderer) { r.markLine(styleError, "■", styleValue, message) })
}

// header renders the line Header writes.
func (r *renderer) header(title string, detail ...any) {
	r.styled(styleAccent, "◆")
	r.text("  ")
	r.styled(styleTitle, title)
	if len(detail) != 0 {
		r.text(" ")
		r.styled(styleWarm, fmt.Sprint(detail...))
	}
	r.endLine()
}

// divider renders the line Divider writes.
func (r *renderer) divider() {
	r.styled(styleFrame, "│")
	r.endLine()
}

// markLine renders "<mark>  <message>" as one line.
func (r *renderer) markLine(markStyle styleID, mark string, messageStyle styleID, message string) {
	r.styled(markStyle, mark)
	r.text("  ")
	r.styled(messageStyle, message)
	r.endLine()
}

// render builds the output of fn in memory and writes it to out at once.
//
// The text is identical to what writing each line with WriteLine produces.
// Rendering for a terminal without color support skips style sequences that
// writing would strip again; if any text could make stripping depend on its
// surroundings, fn runs again with full styling so the result still matches.
func render(out *os.File, styles Styles, fn func(r *renderer)) {
	profile := profileFor(out)
	r := renderers.Get().(*renderer)
	r.start(out, &styles, profile <= colorprofile.NoTTY)
	fn(r)
	if r.dirty {
		r.reset()
		r.plain = false
		fn(r)
	}
	writeOutput(out, profile, r.buf, r.chunks)
	r.out = nil
	if cap(r.buf) <= maxPooledBuffer {
		renderers.Put(r)
	}
}

// maxPooledBuffer keeps renderers that grew very large out of the pool.
const maxPooledBuffer = 1 << 20

var renderers = sync.Pool{New: func() any { return &renderer{frameLeft: -1} }}

// renderer builds styled output in memory.
type renderer struct {
	out    *os.File
	styles Styles

	// plain drops style sequences from text that ansi.Strip would leave
	// unchanged, because the output is stripped when written.
	plain bool
	// dirty records that plain rendering met text whose stripping depends on
	// the sequences around it.
	dirty bool

	buf []byte
	// chunks holds the end offset in buf of each line written so far.
	chunks []int

	termWidth int
	// rows is scratch space for the rows of a block.
	rows []row

	// spans caches the span of each style in styles. Pooled renderers keep
	// them while they render with the same styles.
	spans [styleCount]*span
	// rowPrefixes caches rowPrefix by plain and final.
	rowPrefixes [2][2]string
	// frameLeft caches the left padding of styles.Frame, or is -1.
	frameLeft int
}

// start prepares a pooled renderer to render with styles to out.
func (r *renderer) start(out *os.File, styles *Styles, plain bool) {
	r.out = out
	r.plain = plain
	r.termWidth = 0
	r.reset()
	if !sameStyles(&r.styles, styles) {
		r.styles = *styles
		r.spans = [styleCount]*span{}
		r.rowPrefixes = [2][2]string{}
		r.frameLeft = -1
	}
}

// sameStyles reports whether a and b hold the same bytes. Then every style
// in them is the same value: equal pointers in them refer to the same
// memory, and r.styles keeps that memory alive while it is cached. Values
// that compare equal but differ in their bytes only cost a cache miss.
func sameStyles(a, b *Styles) bool {
	size := unsafe.Sizeof(*a)
	return string(unsafe.Slice((*byte)(unsafe.Pointer(a)), size)) ==
		string(unsafe.Slice((*byte)(unsafe.Pointer(b)), size))
}

func (r *renderer) reset() {
	r.buf = r.buf[:0]
	r.chunks = r.chunks[:0]
	r.dirty = false
}

// text appends unstyled text.
func (r *renderer) text(s string) {
	r.buf = append(r.buf, s...)
}

// endLine ends the current line, as one WriteLine call would.
func (r *renderer) endLine() {
	r.buf = append(r.buf, '\n')
	r.chunks = append(r.chunks, len(r.buf))
}

// terminalWidth returns the width of the terminal out is attached to, or 100
// if out is not a terminal. It asks the terminal once per render.
func (r *renderer) terminalWidth() int {
	if r.termWidth == 0 {
		width, _, err := term.GetSize(r.out.Fd())
		if err != nil || width <= 0 {
			width = 100
		}
		r.termWidth = width
	}
	return r.termWidth
}

// styled appends style.Render(s) for the style with the given id.
func (r *renderer) styled(id styleID, s string) {
	if !r.appendSpan(r.span(id), s) {
		r.text(r.styles.byID(id).Render(s))
	}
}

// styledWith appends style.Render(s), where sp is the span of style.
func (r *renderer) styledWith(sp *span, style *lipgloss.Style, s string) {
	if !r.appendSpan(sp, s) {
		r.text(style.Render(s))
	}
}

// styledString returns the text styledWith appends, for text that is
// repeated many times.
func (r *renderer) styledString(sp *span, style *lipgloss.Style, s string) string {
	start := len(r.buf)
	r.styledWith(sp, style, s)
	rendered := string(r.buf[start:])
	r.buf = r.buf[:start]
	return rendered
}

// appendSpan appends s styled by sp and reports true, or reports false and
// appends nothing when sp cannot render s.
func (r *renderer) appendSpan(sp *span, s string) bool {
	singleLine, clean := classifyText(s)
	if r.plain && !clean {
		r.dirty = true
	}
	if !sp.fast || !singleLine {
		return false
	}
	if r.plain {
		r.buf = append(r.buf, sp.plainPrefix...)
		r.buf = append(r.buf, s...)
		r.buf = append(r.buf, sp.plainSuffix...)
		return true
	}
	r.buf = append(r.buf, sp.prefix...)
	r.buf = append(r.buf, s...)
	r.buf = append(r.buf, sp.suffix...)
	return true
}

func (r *renderer) span(id styleID) *span {
	if sp := r.spans[id]; sp != nil {
		return sp
	}
	sp := spanOf(r.styles.byID(id))
	r.spans[id] = sp
	return sp
}

// classifyText reports whether lipgloss renders s as a single line without
// changing it (s holds no newline, carriage return or tab), and whether
// ansi.Strip leaves s unchanged (see needsStripBytes), in one pass over s.
func classifyText(s string) (singleLine, clean bool) {
	singleLine, clean = true, true
	ascii := true
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 0x20 && c < 0x7f:
		case c == '\n', c == '\r', c == '\t':
			singleLine = false
		case c == ansi.ESC, c == ansi.DEL:
			clean = false
		case c >= utf8.RuneSelf:
			ascii = false
		}
	}
	if !ascii && clean {
		clean = utf8.ValidString(s)
	}
	return singleLine, clean
}

// isStripClean reports whether ansi.Strip leaves s unchanged.
func isStripClean(s string) bool {
	_, clean := classifyText(s)
	return clean
}

type styleID int

const (
	styleFrame styleID = iota
	styleTitle
	styleKey
	styleValue
	styleEmpty
	styleNum
	styleMuted
	styleAccent
	styleSecondary
	styleWarm
	styleWarmBold
	styleSuccess
	styleWarning
	styleError
	styleCount
)

func (s *Styles) byID(id styleID) *lipgloss.Style {
	switch id {
	case styleFrame:
		return &s.Frame
	case styleTitle:
		return &s.Title
	case styleKey:
		return &s.Key
	case styleValue:
		return &s.Value
	case styleEmpty:
		return &s.Empty
	case styleNum:
		return &s.Num
	case styleMuted:
		return &s.Muted
	case styleAccent:
		return &s.Accent
	case styleSecondary:
		return &s.Secondary
	case styleWarm:
		return &s.Warm
	case styleWarmBold:
		bold := s.Warm.Bold(true)
		return &bold
	case styleSuccess:
		return &s.Success
	case styleWarning:
		return &s.Warning
	case styleError:
		return &s.Error
	default:
		panic(fmt.Sprintf("output: unknown style id %d", id))
	}
}

// span describes how a style renders a single line of text.
type span struct {
	// fast reports that the style renders any single line of text s as
	// prefix + s + suffix, and that stripping that leaves
	// plainPrefix + s + plainSuffix when s is unchanged by stripping.
	fast                     bool
	prefix, suffix           string
	plainPrefix, plainSuffix string
	// padFast reports that style.Width(w).Render(s) is
	// prefix + s + suffix followed by w - len(s) spaces, for printable ASCII
	// s no longer than w.
	padFast bool
}

var (
	slowSpan  = &span{}
	spanCache sync.Map // spanKey -> *span
)

// spanKey holds every property of a style that changes how Render styles a
// single line of text, for styles that have no size, border, margin, vertical
// padding, transform, value, underline or strikethrough.
type spanKey struct {
	bold, italic, reverse, blink, faint  bool
	underlineSpaces, strikethroughSpaces bool
	inline, colorWhitespace              bool
	fg, bg, underlineColor               color.Color
	link, linkParams                     string
	paddingLeft, paddingRight            int
	paddingChar                          rune
}

// spanOf returns the span of style. Rendering probe strings is slow, so
// spans are cached by the style properties that determine them.
func spanOf(style *lipgloss.Style) *span {
	key, ok := spanKeyOf(*style)
	if !ok {
		return slowSpan
	}
	if sp, ok := spanCache.Load(key); ok {
		return sp.(*span)
	}
	sp, _ := spanCache.LoadOrStore(key, probeSpan(*style))
	return sp.(*span)
}

func spanKeyOf(style lipgloss.Style) (spanKey, bool) {
	if style.GetWidth() != 0 || style.GetHeight() != 0 ||
		style.GetMaxWidth() != 0 || style.GetMaxHeight() != 0 ||
		style.GetTransform() != nil || style.Value() != "" ||
		style.GetUnderline() || style.GetStrikethrough() ||
		style.GetHorizontalBorderSize() != 0 || style.GetVerticalBorderSize() != 0 ||
		style.GetHorizontalMargins() != 0 || style.GetVerticalMargins() != 0 ||
		style.GetVerticalPadding() != 0 {
		return spanKey{}, false
	}

	fg, bg, underlineColor := style.GetForeground(), style.GetBackground(), style.GetUnderlineColor()
	if !isKeyColor(fg) || !isKeyColor(bg) || !isKeyColor(underlineColor) {
		return spanKey{}, false
	}

	link, linkParams := style.GetHyperlink()
	return spanKey{
		bold:    style.GetBold(),
		italic:  style.GetItalic(),
		reverse: style.GetReverse(),
		blink:   style.GetBlink(),
		faint:   style.GetFaint(),
		// Without underline or strikethrough, these still style spaces.
		underlineSpaces:     style.GetUnderlineSpaces(),
		strikethroughSpaces: style.GetStrikethroughSpaces(),
		inline:              style.GetInline(),
		colorWhitespace:     style.GetColorWhitespace(),
		fg:                  fg,
		bg:                  bg,
		underlineColor:      underlineColor,
		link:                link,
		linkParams:          linkParams,
		paddingLeft:         style.GetPaddingLeft(),
		paddingRight:        style.GetPaddingRight(),
		paddingChar:         style.GetPaddingChar(),
	}, true
}

// isKeyColor reports whether c can be part of a map key and stands for the
// same color every time: it is comparable and not a pointer.
func isKeyColor(c color.Color) bool {
	if c == nil {
		return true
	}
	t := reflect.TypeOf(c)
	return t.Comparable() && t.Kind() != reflect.Pointer && t.Kind() != reflect.UnsafePointer
}

// spanProbes are rendered to confirm that a style wraps text in a fixed
// prefix and suffix.
var spanProbes = []string{"", "a", "ab", "a b", " x ", "Mixed Case 123", "ünï ✓"}

func probeSpan(style lipgloss.Style) *span {
	const marker = "x"
	rendered := style.Render(marker)
	at := strings.LastIndex(rendered, marker)
	if at < 0 {
		return slowSpan
	}
	sp := &span{
		fast:   true,
		prefix: rendered[:at],
		suffix: rendered[at+len(marker):],
	}
	sp.plainPrefix, sp.plainSuffix = ansi.Strip(sp.prefix), ansi.Strip(sp.suffix)

	for _, probe := range spanProbes {
		got := style.Render(probe)
		if got != sp.prefix+probe+sp.suffix || ansi.Strip(got) != sp.plainPrefix+probe+sp.plainSuffix {
			return slowSpan
		}
	}

	// Width pads with unstyled spaces only when the style colors no
	// whitespace and adds no padding of its own.
	if style.GetHorizontalPadding() == 0 && !style.GetReverse() &&
		isNoColor(style.GetBackground()) && isNoColor(style.GetUnderlineColor()) {
		sp.padFast = true
	probes:
		for _, probe := range spanProbes {
			if !isPrintableASCII(probe) {
				continue
			}
			for _, width := range []int{len(probe), len(probe) + 1, len(probe) + 7} {
				if style.Width(width).Render(probe) != sp.prefix+probe+sp.suffix+spaces(width-len(probe)) {
					sp.padFast = false
					break probes
				}
			}
		}
	}
	return sp
}

func isNoColor(c color.Color) bool {
	if c == nil {
		return true
	}
	_, ok := c.(lipgloss.NoColor)
	return ok
}
