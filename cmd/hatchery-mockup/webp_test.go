package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int, blank bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	// Fast bulk fill avoids per-pixel SetNRGBA overhead under -race.
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 245
		img.Pix[i+1] = 245
		img.Pix[i+2] = 247
		img.Pix[i+3] = 255
	}
	if !blank {
		x0, x1 := w/4, 3*w/4
		y0, y1 := h/4, 3*h/4
		for y := y0; y < y1; y++ {
			row := y * img.Stride
			for x := x0; x < x1; x++ {
				off := row + x*4
				img.Pix[off] = 18
				img.Pix[off+1] = 96
				img.Pix[off+2] = 230
				img.Pix[off+3] = 255
			}
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func makeRIFFChunk(fourCC string, payload []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString(fourCC)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	if len(payload)%2 == 1 {
		buf.WriteByte(0)
	}
	return buf.Bytes()
}

func wrapRIFFWebP(chunks ...[]byte) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	for _, c := range chunks {
		body.Write(c)
	}
	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func makeVP8XPayload(w, h int, animated bool) []byte {
	p := make([]byte, 10)
	if animated {
		p[0] = 0x02
	}
	wm1 := uint32(w - 1)
	hm1 := uint32(h - 1)
	p[4] = byte(wm1)
	p[5] = byte(wm1 >> 8)
	p[6] = byte(wm1 >> 16)
	p[7] = byte(hm1)
	p[8] = byte(hm1 >> 8)
	p[9] = byte(hm1 >> 16)
	return p
}

func makeVP8LossyPayload(w, h int) []byte {
	p := make([]byte, 12)
	p[0] = 0x10 // keyframe bit (bit 0) = 0
	p[3] = 0x9d
	p[4] = 0x01
	p[5] = 0x2a
	binary.LittleEndian.PutUint16(p[6:8], uint16(w)&0x3fff)
	binary.LittleEndian.PutUint16(p[8:10], uint16(h)&0x3fff)
	return p
}

func makeVP8LPatchPayload(w, h int) []byte {
	p := make([]byte, 8)
	p[0] = 0x2f
	bits := uint32((w-1)&0x3fff) | (uint32((h-1)&0x3fff) << 14)
	binary.LittleEndian.PutUint32(p[1:5], bits)
	return p
}

func makeAnimatedWebPFixture(w, h, frameCount int, emptyFrameIdx int) []byte {
	chunks := [][]byte{
		makeRIFFChunk("VP8X", makeVP8XPayload(w, h, true)),
		makeRIFFChunk("ANIM", make([]byte, 6)),
	}
	for i := range frameCount {
		var anmf bytes.Buffer
		anmf.Write(make([]byte, 16))
		if i != emptyFrameIdx {
			anmf.Write(makeRIFFChunk("VP8L", makeVP8LPatchPayload(w, h)))
		}
		chunks = append(chunks, makeRIFFChunk("ANMF", anmf.Bytes()))
	}
	return wrapRIFFWebP(chunks...)
}

func TestInspectWebP(t *testing.T) {
	t.Run("simple lossy VP8", func(t *testing.T) {
		data := wrapRIFFWebP(makeRIFFChunk("VP8 ", makeVP8LossyPayload(393, 852)))
		info, err := inspectWebP(data)
		if err != nil {
			t.Fatalf("inspectWebP failed: %v", err)
		}
		if info.Width != 393 || info.Height != 852 {
			t.Fatalf("got dims %dx%d, want 393x852", info.Width, info.Height)
		}
		if info.Animated || info.FrameCount != 1 || info.NonEmptyFrames != 1 {
			t.Fatalf("unexpected info: %+v", info)
		}
	})

	t.Run("simple lossless VP8L", func(t *testing.T) {
		data := wrapRIFFWebP(makeRIFFChunk("VP8L", makeVP8LPatchPayload(640, 1280)))
		info, err := inspectWebP(data)
		if err != nil {
			t.Fatalf("inspectWebP failed: %v", err)
		}
		if info.Width != 640 || info.Height != 1280 || info.Animated || info.FrameCount != 1 {
			t.Fatalf("unexpected info: %+v", info)
		}
	})

	t.Run("extended static VP8X with odd chunk padding", func(t *testing.T) {
		data := wrapRIFFWebP(
			makeRIFFChunk("VP8X", makeVP8XPayload(500, 900, false)),
			makeRIFFChunk("ICCP", []byte{1, 2, 3}), // odd length triggers RIFF 1-byte pad
			makeRIFFChunk("VP8L", makeVP8LPatchPayload(500, 900)),
		)
		info, err := inspectWebP(data)
		if err != nil {
			t.Fatalf("inspectWebP failed: %v", err)
		}
		if info.Width != 500 || info.Height != 900 || info.Animated || info.FrameCount != 1 {
			t.Fatalf("unexpected info: %+v", info)
		}
	})

	t.Run("animated multi-frame WebP", func(t *testing.T) {
		data := makeAnimatedWebPFixture(590, 1280, 4, -1)
		info, err := inspectWebP(data)
		if err != nil {
			t.Fatalf("inspectWebP failed: %v", err)
		}
		if !info.Animated || info.Width != 590 || info.Height != 1280 || info.FrameCount != 4 || info.NonEmptyFrames != 4 {
			t.Fatalf("unexpected info: %+v", info)
		}
	})

	t.Run("animated WebP with empty frame", func(t *testing.T) {
		data := makeAnimatedWebPFixture(400, 800, 3, 1)
		info, err := inspectWebP(data)
		if err != nil {
			t.Fatalf("inspectWebP failed: %v", err)
		}
		if info.FrameCount != 3 || info.NonEmptyFrames != 2 {
			t.Fatalf("got frames %d non-empty %d, want 3 / 2", info.FrameCount, info.NonEmptyFrames)
		}
	})

	t.Run("invalid payloads rejected", func(t *testing.T) {
		badCases := [][]byte{
			[]byte("short"),
			[]byte("NOPE1234WEBP"),
			wrapRIFFWebP(makeRIFFChunk("VP8 ", []byte{1, 2, 3})),
			wrapRIFFWebP(makeRIFFChunk("VP8L", []byte{0x00, 1, 2, 3, 4})),
			wrapRIFFWebP(makeRIFFChunk("ANIM", []byte{1, 2})),
			wrapRIFFWebP(makeRIFFChunk("ICCP", []byte{1, 2, 3, 4})),
		}
		for i, tc := range badCases {
			if _, err := inspectWebP(tc); err == nil {
				t.Errorf("case %d: expected error, got nil", i)
			}
		}
	})
}

func TestCLIWebPEncoderPrefersImg2WebP(t *testing.T) {
	frames := [][]byte{makeTestPNG(t, 40, 40, false), makeTestPNG(t, 40, 40, false)}
	var gotTool string
	var gotArgs []string
	enc := &cliWebPEncoder{
		lookPath: func(file string) (string, error) {
			if file == "img2webp" {
				return "/usr/bin/img2webp", nil
			}
			return "/usr/bin/ffmpeg", nil
		},
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotTool = name
			gotArgs = append([]string(nil), args...)
			outIdx := slices.Index(args, "-o")
			if outIdx < 0 || outIdx+1 >= len(args) {
				return nil, errors.New("missing -o arg")
			}
			return nil, os.WriteFile(args[outIdx+1], makeAnimatedWebPFixture(40, 40, 2, -1), 0o600)
		},
		qualitySteps:  []int{85, 60},
		maxOutputSize: maxAssetBytes,
	}

	out, err := enc.EncodeAnimated(context.Background(), frames, 24)
	if err != nil {
		t.Fatalf("EncodeAnimated failed: %v", err)
	}
	if gotTool != "/usr/bin/img2webp" {
		t.Fatalf("expected img2webp, got %q", gotTool)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "-loop 0 -d 42 -lossy -q 85") {
		t.Fatalf("unexpected img2webp args: %s", joined)
	}
	info, err := inspectWebP(out)
	if err != nil || info.FrameCount != 2 {
		t.Fatalf("unexpected encoded webp: %+v err=%v", info, err)
	}
}

func TestCLIWebPEncoderFallbackFFmpegAndQualityStepdown(t *testing.T) {
	frames := [][]byte{makeTestPNG(t, 40, 40, false), makeTestPNG(t, 40, 40, false)}
	var qualities []string
	enc := &cliWebPEncoder{
		lookPath: func(file string) (string, error) {
			if file == "ffmpeg" {
				return "/usr/bin/ffmpeg", nil
			}
			return "", errors.New("not found")
		},
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "/usr/bin/ffmpeg" {
				t.Fatalf("expected ffmpeg, got %q", name)
			}
			qIdx := slices.Index(args, "-q:v")
			q := args[qIdx+1]
			qualities = append(qualities, q)
			outPath := args[len(args)-1]
			payload := makeAnimatedWebPFixture(40, 40, 2, -1)
			if q == "85" {
				// Inflate output above custom maxOutputSize so encoder steps down quality.
				padded := make([]byte, 512)
				payload = wrapRIFFWebP(
					makeRIFFChunk("VP8X", makeVP8XPayload(40, 40, true)),
					makeRIFFChunk("ANIM", make([]byte, 6)),
					makeRIFFChunk("ANMF", append(make([]byte, 16), makeRIFFChunk("VP8L", makeVP8LPatchPayload(40, 40))...)),
					makeRIFFChunk("ANMF", append(make([]byte, 16), makeRIFFChunk("VP8L", append(makeVP8LPatchPayload(40, 40), padded...))...)),
				)
			}
			return nil, os.WriteFile(outPath, payload, 0o600)
		},
		qualitySteps:  []int{85, 55, 25},
		maxOutputSize: 300,
	}

	out, err := enc.EncodeAnimated(context.Background(), frames, 24)
	if err != nil {
		t.Fatalf("EncodeAnimated failed: %v", err)
	}
	if len(out) > 300 {
		t.Fatalf("expected output <= 300 bytes, got %d", len(out))
	}
	if !slices.Equal(qualities, []string{"85", "55"}) {
		t.Fatalf("expected quality stepdown [85 55], got %v", qualities)
	}
}

func TestCLIWebPEncoderExceedsSizeCapFails(t *testing.T) {
	frames := [][]byte{makeTestPNG(t, 20, 20, false), makeTestPNG(t, 20, 20, false)}
	enc := &cliWebPEncoder{
		lookPath: func(file string) (string, error) {
			if file == "img2webp" {
				return "/usr/bin/img2webp", nil
			}
			return "", errors.New("missing")
		},
		runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			outIdx := slices.Index(args, "-o")
			return nil, os.WriteFile(args[outIdx+1], makeAnimatedWebPFixture(20, 20, 2, -1), 0o600)
		},
		qualitySteps:  []int{60, 25},
		maxOutputSize: 32,
	}

	_, err := enc.EncodeAnimated(context.Background(), frames, 24)
	if err == nil || !strings.Contains(err.Error(), "exceeds 32 byte limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}
}

func TestCLIWebPEncoderMissingToolsAndBadFrameCount(t *testing.T) {
	enc := &cliWebPEncoder{
		lookPath: func(string) (string, error) { return "", errors.New("not found") },
	}
	if _, err := enc.EncodeAnimated(context.Background(), [][]byte{makeTestPNG(t, 10, 10, false)}, 24); err == nil {
		t.Fatal("expected error for <2 frames")
	}
	if _, err := enc.EncodeAnimated(context.Background(), [][]byte{makeTestPNG(t, 10, 10, false), makeTestPNG(t, 10, 10, false)}, 24); err == nil || !strings.Contains(err.Error(), "img2webp or ffmpeg") {
		t.Fatalf("expected missing tool error, got %v", err)
	}
	if _, err := writeFramePNGs(t.TempDir(), [][]byte{nil}); err == nil {
		t.Fatal("expected error for empty frame")
	}
	if got := filepath.Base(buildWebPEncoderArgs("ffmpeg", "/tmp/x", nil, "/tmp/x/out.webp", 42, 24, 75)[len(buildWebPEncoderArgs("ffmpeg", "/tmp/x", nil, "/tmp/x/out.webp", 42, 24, 75))-1]); got != "out.webp" {
		t.Fatalf("unexpected ffmpeg output arg: %q", got)
	}
}
