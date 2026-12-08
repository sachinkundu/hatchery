package termshot

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	pngFontSize   = 20.0
	pngOuterPad   = 24
	pngInnerPadX  = 24
	pngInnerPadY  = 18
	pngTitleBarH  = 44
	pngDotRadius  = 7
	pngDotSpacing = 22
	pngMinCols    = 48
)

var (
	monoFontOnce sync.Once
	monoFontData *opentype.Font
	monoFontErr  error
)

func loadMonoFont() (*opentype.Font, error) {
	monoFontOnce.Do(func() {
		monoFontData, monoFontErr = opentype.Parse(gomono.TTF)
	})
	return monoFontData, monoFontErr
}

// RenderPNG renders raw terminal output (with ANSI SGR styling) as a dark terminal window PNG.
func RenderPNG(w io.Writer, raw string, opts Options) error {
	opts = opts.withDefaults()
	rows := ParseANSI(raw, opts)

	parsedFont, err := loadMonoFont()
	if err != nil {
		return fmt.Errorf("termshot: parse gomono font: %w", err)
	}
	face, err := opentype.NewFace(parsedFont, &opentype.FaceOptions{
		Size:    pngFontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return fmt.Errorf("termshot: create font face: %w", err)
	}
	defer func() { _ = face.Close() }()

	metrics := face.Metrics()
	cellW := max(font.MeasureString(face, "M").Ceil(), 10)
	ascent := metrics.Ascent.Ceil()
	lineH := max(metrics.Height.Ceil()+6, 24)

	maxRowCols := maxLineLength(rows)
	displayCols := min(max(maxRowCols, pngMinCols), opts.Cols)

	winW := pngInnerPadX*2 + displayCols*cellW
	winH := pngTitleBarH + pngInnerPadY*2 + len(rows)*lineH
	imgW := winW + pngOuterPad*2
	imgH := winH + pngOuterPad*2

	img := image.NewNRGBA(image.Rect(0, 0, imgW, imgH))
	drawWindowChrome(img, face, ascent, pngOuterPad, pngOuterPad, winW, winH, opts.Title)
	drawTerminalRows(img, face, rows, pngOuterPad+pngInnerPadX, pngOuterPad+pngTitleBarH+pngInnerPadY, cellW, lineH, ascent)

	if err := png.Encode(w, img); err != nil {
		return fmt.Errorf("termshot: encode png: %w", err)
	}
	return nil
}

func maxLineLength(rows [][]StyledCell) int {
	best := 0
	for _, r := range rows {
		if len(r) > best {
			best = len(r)
		}
	}
	return best
}

func drawWindowChrome(img *image.NRGBA, face font.Face, ascent, x, y, w, h int, title string) {
	fillRect(img, img.Bounds(), colorCanvasBG)
	fillRect(img, image.Rect(x, y, x+w, y+h), colorTermBG)
	fillRect(img, image.Rect(x, y, x+w, y+pngTitleBarH), colorTitleBG)

	dotY := y + pngTitleBarH/2
	dotStartX := x + 22
	for i, c := range []color.NRGBA{colorDotRed, colorDotYel, colorDotGrn} {
		drawFilledCircle(img, dotStartX+i*pngDotSpacing, dotY, pngDotRadius, c)
	}

	titleW := font.MeasureString(face, title).Ceil()
	titleX := max(x+(w-titleW)/2, dotStartX+3*pngDotSpacing+12)
	titleY := y + (pngTitleBarH-ascent)/2 + ascent - 2
	drawer := font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(colorDefault),
		Face: face,
		Dot:  fixed.P(titleX, titleY),
	}
	drawer.DrawString(title)
}

func drawTerminalRows(img *image.NRGBA, face font.Face, rows [][]StyledCell, startX, startY, cellW, lineH, ascent int) {
	for rIdx, row := range rows {
		yTop := startY + rIdx*lineH
		baseline := yTop + ascent
		for cIdx, cell := range row {
			x := startX + cIdx*cellW
			if cell.Style.HasBG {
				fillRect(img, image.Rect(x, yTop, x+cellW, yTop+lineH), cell.Style.BG)
			}
			if cell.Rune == ' ' || cell.Rune == 0 {
				continue
			}
			drawGlyph(img, face, x, baseline, cell)
		}
	}
}

func drawGlyph(img *image.NRGBA, face font.Face, x, baseline int, cell StyledCell) {
	s := string(cell.Rune)
	src := image.NewUniform(cell.Style.FG)
	d := font.Drawer{
		Dst:  img,
		Src:  src,
		Face: face,
		Dot:  fixed.P(x, baseline),
	}
	d.DrawString(s)
	if cell.Style.Bold {
		d.Dot = fixed.P(x+1, baseline)
		d.DrawString(s)
	}
}

func fillRect(img *image.NRGBA, rect image.Rectangle, c color.NRGBA) {
	draw.Draw(img, rect, image.NewUniform(c), image.Point{}, draw.Src)
}

func drawFilledCircle(img *image.NRGBA, cx, cy, r int, c color.NRGBA) {
	r2 := r * r
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			if dx*dx+dy*dy <= r2 {
				img.SetNRGBA(cx+dx, cy+dy, c)
			}
		}
	}
}
