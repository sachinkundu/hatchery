package termshot

import (
	"bytes"
	"encoding/xml"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func TestParseANSI_ColorsWrapAndTruncation(t *testing.T) {
	raw := "\x1b[1;32mOK\x1b[0m \x1b[38;5;208morange\x1b[39m \x1b[38;2;12;34;56mrgb\x1b[48;2;1;2;3mbg\x1b[0m\n" +
		"tab\there\n" +
		"old\rnew\n" +
		"\x1b]0;ignored title\x07visible\n" +
		strings.Repeat("x", 30) + "\n" +
		"line6\nline7\n"

	rows := ParseANSI(raw, Options{
		Prompt:   "mycli run",
		Cols:     20,
		MaxLines: 6,
	})
	if len(rows) != 6 {
		t.Fatalf("len(rows) = %d, want 6", len(rows))
	}

	gotRow0 := rowString(rows[0])
	if gotRow0 != "$ mycli run" {
		t.Fatalf("row[0] = %q, want %q", gotRow0, "$ mycli run")
	}
	if !rows[0][0].Style.Bold || rows[0][0].Style.FG != colorPrompt {
		t.Fatalf("unexpected prompt style: %+v", rows[0][0].Style)
	}

	// Row 1 starts with bold green "OK"
	if got := rowString(rows[1]); !strings.HasPrefix(got, "OK orange rgb") {
		t.Fatalf("row[1] = %q", got)
	}
	if rows[1][0].Style.FG != ansi16Palette[2] || !rows[1][0].Style.Bold {
		t.Fatalf("expected bold green on O, got %+v", rows[1][0].Style)
	}
	// Check truecolor foreground on 'r' in "rgb" (index 10)
	wantRGB := color.NRGBA{R: 12, G: 34, B: 56, A: 0xff}
	if rows[1][10].Style.FG != wantRGB {
		t.Fatalf("expected truecolor %+v on 'r', got %+v", wantRGB, rows[1][10].Style.FG)
	}
	// Check truecolor background on 'b' in "bg" (index 13)
	wantBG := color.NRGBA{R: 1, G: 2, B: 3, A: 0xff}
	if !rows[1][13].Style.HasBG || rows[1][13].Style.BG != wantBG {
		t.Fatalf("expected truecolor bg %+v on 'b', got %+v", wantBG, rows[1][13].Style)
	}

	if got := rowString(rows[2]); got != "tab here" {
		t.Fatalf("row[2] = %q, want tab expanded to 1 space at col 3", got)
	}
	if got := rowString(rows[3]); got != "new" {
		t.Fatalf("row[3] = %q, want carriage-return overwrite to %q", got, "new")
	}
	if got := rowString(rows[4]); got != "visible" {
		t.Fatalf("row[4] = %q, want OSC stripped leaving %q", got, "visible")
	}
	if got := rowString(rows[5]); got != "... (truncated)" {
		t.Fatalf("row[5] = %q, want truncation marker", got)
	}
}

func TestRenderPNGAndSVG(t *testing.T) {
	sample := "\x1b[32m✓\x1b[0m Calculated 42 <ok> & \x1b[44;97mhighlighted\x1b[0m\nResult: 100%\n"
	opts := Options{
		Title:  "Calc Demo <v1>",
		Prompt: "calc eval '21 * 2'",
	}

	var pngBuf bytes.Buffer
	if err := RenderPNG(&pngBuf, sample, opts); err != nil {
		t.Fatalf("RenderPNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBuf.Bytes()))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	bounds := img.Bounds()
	if bounds.Dx() < 400 || bounds.Dy() < 120 {
		t.Fatalf("unexpected PNG dimensions: %v", bounds)
	}
	// Verify the image is not a uniform solid color.
	first := img.At(0, 0)
	distinct := false
	for y := 0; y < bounds.Dy() && !distinct; y += 5 {
		for x := 0; x < bounds.Dx(); x += 5 {
			if img.At(x, y) != first {
				distinct = true
				break
			}
		}
	}
	if !distinct {
		t.Fatal("rendered PNG appears to be blank/uniform")
	}

	var svgBuf bytes.Buffer
	if err := RenderSVG(&svgBuf, sample, opts); err != nil {
		t.Fatalf("RenderSVG: %v", err)
	}
	svgStr := svgBuf.String()
	if !strings.Contains(svgStr, "Calc Demo &lt;v1&gt;") || !strings.Contains(svgStr, "Calculated 42 &lt;ok&gt; &amp;") {
		t.Fatalf("SVG missing XML-escaped title/content:\n%s", svgStr)
	}
	var parsed any
	if err := xml.Unmarshal(svgBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("xml.Unmarshal SVG failed: %v\n%s", err, svgStr)
	}
}

func rowString(row []StyledCell) string {
	var b strings.Builder
	for _, c := range row {
		b.WriteRune(c.Rune)
	}
	return b.String()
}
