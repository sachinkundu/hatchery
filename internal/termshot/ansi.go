package termshot

import (
	"image/color"
	"strconv"
	"strings"
)

const (
	defaultCols     = 96
	defaultMaxLines = 48
	tabWidth        = 4
)

var (
	colorCanvasBG = color.NRGBA{R: 0x11, G: 0x11, B: 0x1b, A: 0xff}
	colorTermBG   = color.NRGBA{R: 0x1e, G: 0x1e, B: 0x2e, A: 0xff}
	colorTitleBG  = color.NRGBA{R: 0x31, G: 0x32, B: 0x44, A: 0xff}
	colorDefault  = color.NRGBA{R: 0xcd, G: 0xd6, B: 0xf4, A: 0xff}
	colorPrompt   = color.NRGBA{R: 0xa6, G: 0xe3, B: 0xa1, A: 0xff}
	colorMuted    = color.NRGBA{R: 0x93, G: 0x99, B: 0xb2, A: 0xff}
	colorDotRed   = color.NRGBA{R: 0xf3, G: 0x8b, B: 0xa8, A: 0xff}
	colorDotYel   = color.NRGBA{R: 0xf9, G: 0xe2, B: 0xaf, A: 0xff}
	colorDotGrn   = color.NRGBA{R: 0xa6, G: 0xe3, B: 0xa1, A: 0xff}
)

var ansi16Palette = [16]color.NRGBA{
	{R: 0x45, G: 0x47, B: 0x5a, A: 0xff}, // 0 black
	{R: 0xf3, G: 0x8b, B: 0xa8, A: 0xff}, // 1 red
	{R: 0xa6, G: 0xe3, B: 0xa1, A: 0xff}, // 2 green
	{R: 0xf9, G: 0xe2, B: 0xaf, A: 0xff}, // 3 yellow
	{R: 0x89, G: 0xb4, B: 0xfa, A: 0xff}, // 4 blue
	{R: 0xf5, G: 0xc2, B: 0xe7, A: 0xff}, // 5 magenta
	{R: 0x94, G: 0xe2, B: 0xd5, A: 0xff}, // 6 cyan
	{R: 0xba, G: 0xc2, B: 0xde, A: 0xff}, // 7 white
	{R: 0x58, G: 0x5b, B: 0x70, A: 0xff}, // 8 bright black
	{R: 0xf3, G: 0x8b, B: 0xa8, A: 0xff}, // 9 bright red
	{R: 0xa6, G: 0xe3, B: 0xa1, A: 0xff}, // 10 bright green
	{R: 0xf9, G: 0xe2, B: 0xaf, A: 0xff}, // 11 bright yellow
	{R: 0x89, G: 0xb4, B: 0xfa, A: 0xff}, // 12 bright blue
	{R: 0xf5, G: 0xc2, B: 0xe7, A: 0xff}, // 13 bright magenta
	{R: 0x94, G: 0xe2, B: 0xd5, A: 0xff}, // 14 bright cyan
	{R: 0xcd, G: 0xd6, B: 0xf4, A: 0xff}, // 15 bright white
}

// Options configures terminal screenshot layout and truncation.
type Options struct {
	Title    string
	Prompt   string
	Cols     int
	MaxLines int
}

func (o Options) withDefaults() Options {
	if strings.TrimSpace(o.Title) == "" {
		o.Title = "Demo"
	}
	if o.Cols <= 0 {
		o.Cols = defaultCols
	}
	if o.MaxLines <= 0 {
		o.MaxLines = defaultMaxLines
	}
	return o
}

// CellStyle holds foreground, background, and weight styling for a terminal cell.
type CellStyle struct {
	FG    color.NRGBA
	BG    color.NRGBA
	HasBG bool
	Bold  bool
}

func defaultCellStyle() CellStyle {
	return CellStyle{FG: colorDefault}
}

// StyledCell represents a single rendered rune with its style.
type StyledCell struct {
	Rune  rune
	Style CellStyle
}

// ParseANSI converts raw terminal text containing ANSI SGR sequences into wrapped rows.
func ParseANSI(raw string, opts Options) [][]StyledCell {
	opts = opts.withDefaults()
	var lines [][]StyledCell

	if prompt := strings.TrimSpace(opts.Prompt); prompt != "" {
		lines = append(lines, buildPromptLines(prompt, opts.Cols)...)
	}

	body := parseBodyLines(raw, opts.Cols)
	lines = append(lines, body...)
	if len(lines) == 0 {
		lines = append(lines, nil)
	}
	return capLines(lines, opts.MaxLines, opts.Cols)
}

func buildPromptLines(prompt string, cols int) [][]StyledCell {
	var cells []StyledCell
	prefixStyle := CellStyle{FG: colorPrompt, Bold: true}
	for _, r := range "$ " {
		cells = append(cells, StyledCell{Rune: r, Style: prefixStyle})
	}
	cmdStyle := CellStyle{FG: colorDefault, Bold: true}
	for _, r := range prompt {
		if r == '\n' || r == '\r' {
			r = ' '
		}
		cells = append(cells, StyledCell{Rune: r, Style: cmdStyle})
	}
	return wrapRow(cells, cols)
}

func parseBodyLines(raw string, cols int) [][]StyledCell {
	var rows [][]StyledCell
	var cur []StyledCell
	style := defaultCellStyle()
	runes := []rune(raw)

	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch r {
		case '\x1b':
			i = consumeEscape(runes, i, &style)
		case '\r':
			if i+1 < len(runes) && runes[i+1] == '\n' {
				rows = append(rows, wrapRow(cur, cols)...)
				cur = nil
				i++
			} else {
				cur = nil
			}
		case '\n':
			rows = append(rows, wrapRow(cur, cols)...)
			cur = nil
		case '\t':
			spaces := tabWidth - (len(cur) % tabWidth)
			for range spaces {
				cur = append(cur, StyledCell{Rune: ' ', Style: style})
			}
		default:
			if r >= 0x20 && r != 0x7f {
				cur = append(cur, StyledCell{Rune: r, Style: style})
			}
		}
	}
	if len(cur) > 0 || len(rows) == 0 {
		rows = append(rows, wrapRow(cur, cols)...)
	}
	return trimTrailingEmptyRows(rows)
}

func consumeEscape(runes []rune, start int, style *CellStyle) int {
	if start+1 >= len(runes) {
		return start
	}
	switch runes[start+1] {
	case '[':
		return consumeCSI(runes, start+2, style)
	case ']':
		return consumeOSC(runes, start+2)
	default:
		return start + 1
	}
}

func consumeCSI(runes []rune, start int, style *CellStyle) int {
	end := start
	for end < len(runes) && !isCSITerminator(runes[end]) {
		end++
	}
	if end >= len(runes) {
		return len(runes) - 1
	}
	if runes[end] == 'm' {
		applySGR(string(runes[start:end]), style)
	}
	return end
}

func isCSITerminator(r rune) bool {
	return r >= 0x40 && r <= 0x7e
}

func consumeOSC(runes []rune, start int) int {
	for i := start; i < len(runes); i++ {
		if runes[i] == '\a' {
			return i
		}
		if runes[i] == '\x1b' && i+1 < len(runes) && runes[i+1] == '\\' {
			return i + 1
		}
	}
	return len(runes) - 1
}

func applySGR(params string, style *CellStyle) {
	if strings.TrimSpace(params) == "" {
		*style = defaultCellStyle()
		return
	}
	codes := parseSGRInts(params)
	for i := 0; i < len(codes); i++ {
		i += applySingleSGR(codes[i:], style)
	}
}

func parseSGRInts(params string) []int {
	parts := strings.Split(params, ";")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			out = append(out, 0)
			continue
		}
		v, err := strconv.Atoi(p)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

func applySingleSGR(codes []int, style *CellStyle) int {
	code := codes[0]
	if code == 38 || code == 48 {
		return applyExtendedSGR(code, codes[1:], style)
	}
	if applyBasicColorSGR(code, style) {
		return 0
	}
	switch code {
	case 0:
		*style = defaultCellStyle()
	case 1:
		style.Bold = true
	case 22:
		style.Bold = false
	case 39:
		style.FG = colorDefault
	case 49:
		style.HasBG = false
	}
	return 0
}

func applyBasicColorSGR(code int, style *CellStyle) bool {
	switch {
	case code >= 30 && code <= 37:
		style.FG = ansi16Palette[code-30]
	case code >= 40 && code <= 47:
		style.BG = ansi16Palette[code-40]
		style.HasBG = true
	case code >= 90 && code <= 97:
		style.FG = ansi16Palette[8+code-90]
	case code >= 100 && code <= 107:
		style.BG = ansi16Palette[8+code-100]
		style.HasBG = true
	default:
		return false
	}
	return true
}

func applyExtendedSGR(code int, rest []int, style *CellStyle) int {
	c, consumed, ok := parseExtendedColor(rest)
	if !ok {
		return 0
	}
	if code == 38 {
		style.FG = c
	} else {
		style.BG = c
		style.HasBG = true
	}
	return consumed
}

func parseExtendedColor(rest []int) (color.NRGBA, int, bool) {
	if len(rest) >= 2 && rest[0] == 5 {
		return xterm256Color(rest[1]), 2, true
	}
	if len(rest) >= 4 && rest[0] == 2 {
		return color.NRGBA{
			R: clampByte(rest[1]),
			G: clampByte(rest[2]),
			B: clampByte(rest[3]),
			A: 0xff,
		}, 4, true
	}
	return color.NRGBA{}, 0, false
}

func xterm256Color(idx int) color.NRGBA {
	if idx < 0 {
		idx = 0
	}
	if idx < 16 {
		return ansi16Palette[idx]
	}
	if idx < 232 {
		n := idx - 16
		r := (n / 36) % 6
		g := (n / 6) % 6
		b := n % 6
		return color.NRGBA{
			R: cubeChannel(r),
			G: cubeChannel(g),
			B: cubeChannel(b),
			A: 0xff,
		}
	}
	if idx > 255 {
		idx = 255
	}
	gray := clampByte(8 + (idx-232)*10)
	return color.NRGBA{R: gray, G: gray, B: gray, A: 0xff}
}

func cubeChannel(step int) uint8 {
	if step <= 0 {
		return 0
	}
	return clampByte(55 + step*40)
}

func clampByte(v int) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v)
}

func wrapRow(row []StyledCell, cols int) [][]StyledCell {
	if len(row) == 0 {
		return [][]StyledCell{nil}
	}
	var out [][]StyledCell
	for start := 0; start < len(row); start += cols {
		end := min(start+cols, len(row))
		chunk := make([]StyledCell, end-start)
		copy(chunk, row[start:end])
		out = append(out, chunk)
	}
	return out
}

func trimTrailingEmptyRows(rows [][]StyledCell) [][]StyledCell {
	end := len(rows)
	for end > 1 && len(rows[end-1]) == 0 {
		end--
	}
	return rows[:end]
}

func capLines(rows [][]StyledCell, maxLines, cols int) [][]StyledCell {
	if len(rows) <= maxLines {
		return rows
	}
	kept := make([][]StyledCell, maxLines)
	copy(kept, rows[:maxLines-1])
	marker := "... (truncated)"
	if len(marker) > cols {
		marker = marker[:cols]
	}
	style := CellStyle{FG: colorMuted}
	row := make([]StyledCell, 0, len(marker))
	for _, r := range marker {
		row = append(row, StyledCell{Rune: r, Style: style})
	}
	kept[maxLines-1] = row
	return kept
}
