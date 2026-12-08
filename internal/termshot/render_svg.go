package termshot

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"image/color"
	"io"
	"strings"
)

const (
	svgCellW     = 9
	svgLineH     = 20
	svgFontSize  = 14
	svgOuterPad  = 16
	svgInnerPadX = 18
	svgInnerPadY = 14
	svgTitleBarH = 36
)

// RenderSVG renders raw terminal output (with ANSI SGR styling) as a vector dark terminal window SVG.
func RenderSVG(w io.Writer, raw string, opts Options) error {
	opts = opts.withDefaults()
	rows := ParseANSI(raw, opts)

	maxRowCols := maxLineLength(rows)
	displayCols := min(max(maxRowCols, pngMinCols), opts.Cols)

	winW := svgInnerPadX*2 + displayCols*svgCellW
	winH := svgTitleBarH + svgInnerPadY*2 + len(rows)*svgLineH
	svgW := winW + svgOuterPad*2
	svgH := winH + svgOuterPad*2

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`+"\n", svgW, svgH, svgW, svgH)
	fmt.Fprintf(&b, `  <rect width="%d" height="%d" fill="%s"/>`+"\n", svgW, svgH, hexColor(colorCanvasBG))
	fmt.Fprintf(&b, `  <rect x="%d" y="%d" width="%d" height="%d" rx="10" fill="%s"/>`+"\n", svgOuterPad, svgOuterPad, winW, winH, hexColor(colorTermBG))
	fmt.Fprintf(&b, `  <rect x="%d" y="%d" width="%d" height="%d" rx="10" fill="%s"/>`+"\n", svgOuterPad, svgOuterPad, winW, svgTitleBarH, hexColor(colorTitleBG))
	fmt.Fprintf(&b, `  <rect x="%d" y="%d" width="%d" height="%d" fill="%s"/>`+"\n", svgOuterPad, svgOuterPad+svgTitleBarH-10, winW, 10, hexColor(colorTitleBG))

	dotY := svgOuterPad + svgTitleBarH/2
	for i, c := range []color.NRGBA{colorDotRed, colorDotYel, colorDotGrn} {
		fmt.Fprintf(&b, `  <circle cx="%d" cy="%d" r="6" fill="%s"/>`+"\n", svgOuterPad+18+i*18, dotY, hexColor(c))
	}

	titleX := svgOuterPad + winW/2
	titleY := svgOuterPad + svgTitleBarH/2 + 5
	fmt.Fprintf(&b, `  <text x="%d" y="%d" text-anchor="middle" font-family="ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace" font-size="%d" fill="%s">%s</text>`+"\n",
		titleX, titleY, svgFontSize, hexColor(colorDefault), escapeXMLText(opts.Title))

	textStartX := svgOuterPad + svgInnerPadX
	textStartY := svgOuterPad + svgTitleBarH + svgInnerPadY + svgFontSize
	for rIdx, row := range rows {
		y := textStartY + rIdx*svgLineH
		writeSVGRow(&b, row, textStartX, y)
	}
	b.WriteString("</svg>\n")

	_, err := io.WriteString(w, b.String())
	return err
}

func writeSVGRow(b *strings.Builder, row []StyledCell, startX, baselineY int) {
	if len(row) == 0 {
		return
	}
	for cIdx, cell := range row {
		if cell.Style.HasBG {
			x := startX + cIdx*svgCellW
			fmt.Fprintf(b, `  <rect x="%d" y="%d" width="%d" height="%d" fill="%s"/>`+"\n",
				x, baselineY-svgFontSize, svgCellW, svgLineH, hexColor(cell.Style.BG))
		}
	}
	fmt.Fprintf(b, `  <text x="%d" y="%d" xml:space="preserve" font-family="ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace" font-size="%d">`, startX, baselineY, svgFontSize)
	for _, span := range groupSpans(row) {
		weight := ""
		if span.style.Bold {
			weight = ` font-weight="700"`
		}
		fmt.Fprintf(b, `<tspan fill="%s"%s>%s</tspan>`, hexColor(span.style.FG), weight, escapeXMLText(span.text))
	}
	b.WriteString("</text>\n")
}

type styledSpan struct {
	style CellStyle
	text  string
}

func groupSpans(row []StyledCell) []styledSpan {
	if len(row) == 0 {
		return nil
	}
	var out []styledSpan
	curStyle := row[0].Style
	var buf strings.Builder
	for _, c := range row {
		if c.Style.FG != curStyle.FG || c.Style.Bold != curStyle.Bold {
			out = append(out, styledSpan{style: curStyle, text: buf.String()})
			buf.Reset()
			curStyle = c.Style
		}
		buf.WriteRune(c.Rune)
	}
	out = append(out, styledSpan{style: curStyle, text: buf.String()})
	return out
}

func hexColor(c color.NRGBA) string {
	return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
}

func escapeXMLText(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
