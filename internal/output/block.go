package output

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type Block struct {
	Name   string
	Values []BlockValue
}

type BlockValue struct {
	Key   string
	Value any
}

func (b Block) Output(out *os.File, styles Styles, indentation int, final bool) {
	render(out, styles, func(r *renderer) { b.render(r, indentation, final) })
}

// render appends the block: its name line, then all of its rows as one line
// group, matching the two WriteLine calls Output used to make.
func (b Block) render(r *renderer, indentation int, final bool) {
	rows := r.rows[:0]
	for _, v := range b.Values {
		text, id := styledValue(v.Value)
		rows = append(rows, row{key: v.Key, text: text, style: id})
	}
	r.block(b.Name, rows, indentation, final)
	r.rows = rows[:0]
}

// row is a block row whose value is already formatted by styledValue.
type row struct {
	key   string
	text  string
	style styleID
}

func stringRow(key, value string) row {
	text, id := styledString(value)
	return row{key: key, text: text, style: id}
}

func listRow(key string, value []string) row {
	text, id := styledList(value)
	return row{key: key, text: text, style: id}
}

func intRow(key string, value int64) row {
	return row{key: key, text: strconv.FormatInt(value, 10), style: styleNum}
}

func floatRow(key string, value float64) row {
	return row{key: key, text: strconv.FormatFloat(value, 'g', -1, 64), style: styleNum}
}

// block appends a block with the given name and rows.
func (r *renderer) block(name string, rows []row, indentation int, final bool) {
	maxKeyLength := 0
	for _, v := range rows {
		if l := len(v.key); l > maxKeyLength {
			maxKeyLength = l
		}
	}

	connector := "├"
	finalIndex := 0
	if final {
		connector = "└"
		finalIndex = 1
	}
	padding := 2 + indentation

	frame, frameSpan := &r.styles.Frame, r.span(styleFrame)
	defaultFrame := r.framePadding() == indentation
	if !defaultFrame {
		indented := frame.PaddingLeft(indentation)
		frame, frameSpan = &indented, spanOf(&indented)
	}

	if name != "" {
		r.styledWith(frameSpan, frame, connector)
		r.text("  ")
		r.styled(styleWarmBold, name)
		r.endLine()
	}

	if len(rows) == 0 {
		return
	}

	var rowPrefix string
	if defaultFrame {
		rowPrefix = r.rowPrefix(final)
	} else {
		rowPrefix = r.styledString(frameSpan, frame, rowConnectors[finalIndex]) + "  "
	}
	keyWidth := maxKeyLength + padding
	valueWidth := blockValueWidth(r.terminalWidth(), maxKeyLength, padding, indentation)
	keySpan := r.span(styleKey)
	blankKey := ""

	for i, value := range rows {
		if i != 0 {
			r.text("\n")
		}
		r.text(rowPrefix)
		r.keyCell(keySpan, value.key, keyWidth)
		r.text(" ")

		if textWidth(value.text) <= valueWidth {
			r.styled(value.style, value.text)
			continue
		}
		for j, line := range wrapText(value.text, valueWidth) {
			if j != 0 {
				if blankKey == "" {
					blankKey = spaces(keyWidth)
				}
				r.text("\n")
				r.text(rowPrefix)
				r.text(blankKey)
				r.text(" ")
			}
			r.styled(value.style, line)
		}
	}
	r.endLine()
}

// rowConnectors holds the frame drawn before the rows of a block that is not
// final, and of one that is.
var rowConnectors = [2]string{"│", " "}

// rowPrefix returns the rendered frame and spacing before each row of a block
// drawn with the unindented frame style.
func (r *renderer) rowPrefix(final bool) string {
	finalIndex, plainIndex := 0, 0
	if final {
		finalIndex = 1
	}
	if r.plain {
		plainIndex = 1
	}
	prefix := &r.rowPrefixes[plainIndex][finalIndex]
	if *prefix == "" {
		*prefix = r.styledString(r.span(styleFrame), &r.styles.Frame, rowConnectors[finalIndex]) + "  "
	}
	return *prefix
}

// framePadding returns the left padding of the frame style.
func (r *renderer) framePadding() int {
	if r.frameLeft < 0 {
		r.frameLeft = r.styles.Frame.GetPaddingLeft()
	}
	return r.frameLeft
}

// keyCell appends styles.Key.Width(width).Render(key).
func (r *renderer) keyCell(sp *span, key string, width int) {
	if !sp.padFast || len(key) > width || !isPrintableASCII(key) {
		if r.plain && !isStripClean(key) {
			r.dirty = true
		}
		r.text(r.styles.Key.Width(width).Render(key))
		return
	}
	r.styledWith(sp, &r.styles.Key, key)
	r.text(spaces(width - len(key)))
}

// blockValueWidth returns the width left for values on a terminal of the
// given width.
func blockValueWidth(termWidth int, maxKeyLength int, padding int, indentation int) int {
	prefixWidth := indentation + 1 + 2 + maxKeyLength + padding + 1
	return max(24, termWidth-prefixWidth)
}

// styledValue returns the text shown for value and the id of the style it is
// shown in.
func styledValue(value any) (string, styleID) {
	switch v := value.(type) {
	case string:
		return styledString(v)
	case []string:
		return styledList(v)
	case bool:
		if v {
			return "true", styleSuccess
		}
		return "false", styleMuted
	case int:
		return strconv.Itoa(v), styleNum
	case int8:
		return strconv.FormatInt(int64(v), 10), styleNum
	case int16:
		return strconv.FormatInt(int64(v), 10), styleNum
	case int32:
		return strconv.FormatInt(int64(v), 10), styleNum
	case int64:
		return strconv.FormatInt(v, 10), styleNum
	case uint:
		return strconv.FormatUint(uint64(v), 10), styleNum
	case uint8:
		return strconv.FormatUint(uint64(v), 10), styleNum
	case uint16:
		return strconv.FormatUint(uint64(v), 10), styleNum
	case uint32:
		return strconv.FormatUint(uint64(v), 10), styleNum
	case uint64:
		return strconv.FormatUint(v, 10), styleNum
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32), styleNum
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), styleNum
	case nil:
		return "None", styleEmpty
	default:
		return fmt.Sprint(value), styleValue
	}
}

func styledString(value string) (string, styleID) {
	if strings.TrimSpace(value) == "" {
		return "None", styleEmpty
	}
	return value, styleValue
}

func styledList(value []string) (string, styleID) {
	if len(value) == 0 {
		return "None", styleEmpty
	}
	return strings.Join(value, ", "), styleSecondary
}

// wrapText breaks value into lines no wider than width, at spaces, splitting
// words wider than width.
func wrapText(value string, width int) []string {
	if width <= 0 || textWidth(value) <= width {
		return []string{value}
	}

	words := strings.Fields(value)
	if len(words) == 0 {
		return []string{value}
	}

	if !additiveWords(value, words) {
		return wrapWords(words, width)
	}

	lines := []string{}
	var line strings.Builder
	lineWidth := 0
	for _, word := range words {
		wordWidth := len(word)
		if !isPrintableASCII(word) {
			wordWidth = ansi.StringWidth(word)
		}
		if wordWidth > width {
			if line.Len() != 0 {
				lines = append(lines, line.String())
				line.Reset()
			}
			lines = append(lines, splitLongWord(word, width)...)
			continue
		}
		if line.Len() == 0 {
			line.WriteString(word)
			lineWidth = wordWidth
			continue
		}
		if lineWidth+1+wordWidth <= width {
			line.WriteByte(' ')
			line.WriteString(word)
			lineWidth += 1 + wordWidth
			continue
		}
		lines = append(lines, line.String())
		line.Reset()
		line.WriteString(word)
		lineWidth = wordWidth
	}
	if line.Len() != 0 {
		lines = append(lines, line.String())
	}
	return lines
}

// additiveWords reports whether the width of any words joined by single
// spaces is the sum of their widths plus one per space. That holds unless the
// text holds escape sequences or invalid UTF-8, or a grapheme cluster could
// reach across a space because a word starts with a character that extends
// the cluster before it or ends with one that joins the cluster after it.
func additiveWords(value string, words []string) bool {
	if isPrintableASCII(value) {
		return true
	}
	if strings.IndexByte(value, ansi.ESC) >= 0 || !utf8.ValidString(value) {
		return false
	}
	for _, word := range words {
		first, _ := utf8.DecodeRuneInString(word)
		last, _ := utf8.DecodeLastRuneInString(word)
		if !startsCluster(first) || !endsCluster(last) {
			return false
		}
	}
	return true
}

// startsCluster reports whether r always begins a new grapheme cluster after
// a space: it is a letter, number, punctuation or symbol that is not an
// Extend or SpacingMark character.
func startsCluster(r rune) bool {
	switch {
	case r >= 0x20 && r < 0x7f:
		return true
	case r == 0x0E33, r == 0x0EB3, r == 0xFF9E, r == 0xFF9F, r >= 0x1F3FB && r <= 0x1F3FF:
		return false
	}
	return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S)
}

// endsCluster reports whether a space after r always begins a new grapheme
// cluster: r is a letter, mark, number, punctuation or symbol that is not a
// Prepend character.
func endsCluster(r rune) bool {
	switch {
	case r >= 0x20 && r < 0x7f:
		return true
	case r == 0x0D4E, r == 0x111C2, r == 0x111C3, r == 0x1193F, r == 0x11941,
		r == 0x11A3A, r >= 0x11A84 && r <= 0x11A89, r == 0x11D46, r == 0x11F02:
		return false
	}
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S)
}

// wrapWords wraps words by measuring each candidate line, for text whose
// width is not additive across spaces.
func wrapWords(words []string, width int) []string {
	lines := []string{}
	line := ""
	for _, word := range words {
		if lipgloss.Width(word) > width {
			if line != "" {
				lines = append(lines, line)
				line = ""
			}
			lines = append(lines, splitLongWord(word, width)...)
			continue
		}
		if line == "" {
			line = word
			continue
		}
		candidate := line + " " + word
		if lipgloss.Width(candidate) <= width {
			line = candidate
			continue
		}
		lines = append(lines, line)
		line = word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func splitLongWord(word string, width int) []string {
	if !utf8.ValidString(word) {
		return splitInvalidWord(word, width)
	}
	lines := []string{}
	start := 0
	lineWidth := 0
	for i, r := range word {
		nextWidth := 1
		if r < 0x20 || r >= 0x7f {
			nextWidth = lipgloss.Width(string(r))
		}
		if lineWidth+nextWidth > width && i > start {
			lines = append(lines, word[start:i])
			start = i
			lineWidth = 0
		}
		lineWidth += nextWidth
	}
	if start < len(word) {
		lines = append(lines, word[start:])
	}
	return lines
}

// splitInvalidWord splits a word holding invalid UTF-8 rune by rune, writing
// each invalid byte as utf8.RuneError.
func splitInvalidWord(word string, width int) []string {
	lines := []string{}
	var line strings.Builder
	lineWidth := 0
	for _, r := range word {
		nextWidth := lipgloss.Width(string(r))
		if lineWidth+nextWidth > width && line.Len() > 0 {
			lines = append(lines, line.String())
			line.Reset()
			lineWidth = 0
		}
		line.WriteRune(r)
		lineWidth += nextWidth
	}
	if line.Len() > 0 {
		lines = append(lines, line.String())
	}
	return lines
}
