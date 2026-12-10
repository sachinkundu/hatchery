package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type webpInfo struct {
	Width          int
	Height         int
	Animated       bool
	FrameCount     int
	NonEmptyFrames int
	FileSize       int
}

type webpEncoder interface {
	EncodeAnimated(ctx context.Context, pngFrames [][]byte, fps int) ([]byte, error)
}

type cliWebPEncoder struct {
	lookPath      func(file string) (string, error)
	runCmd        func(ctx context.Context, name string, args ...string) ([]byte, error)
	qualitySteps  []int
	maxOutputSize int
}

func newCLIWebPEncoder() *cliWebPEncoder {
	return &cliWebPEncoder{
		lookPath:      exec.LookPath,
		runCmd:        defaultRunCmd,
		qualitySteps:  []int{85, 75, 65, 55, 45, 35, 25},
		maxOutputSize: maxAssetBytes,
	}
}

func defaultRunCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // invokes verified img2webp or ffmpeg binary with constructed arguments
	return cmd.CombinedOutput()
}

func (e *cliWebPEncoder) EncodeAnimated(ctx context.Context, pngFrames [][]byte, fps int) ([]byte, error) {
	if len(pngFrames) < 2 {
		return nil, fmt.Errorf("animated webp requires at least 2 frames, got %d", len(pngFrames))
	}
	if fps <= 0 {
		return nil, fmt.Errorf("fps must be positive, got %d", fps)
	}

	toolKind, toolBin, err := e.resolveTool()
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "hatchery-mockup-webp-*")
	if err != nil {
		return nil, fmt.Errorf("create temp webp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	framePaths, err := writeFramePNGs(tmpDir, pngFrames)
	if err != nil {
		return nil, err
	}

	maxSize := e.maxOutputSize
	if maxSize <= 0 {
		maxSize = maxAssetBytes
	}
	qualities := e.qualitySteps
	if len(qualities) == 0 {
		qualities = []int{85, 70, 55, 40, 25}
	}

	return e.encodeWithQualityStepdown(ctx, toolKind, toolBin, tmpDir, framePaths, fps, qualities, maxSize)
}

func (e *cliWebPEncoder) resolveTool() (string, string, error) {
	look := e.lookPath
	if look == nil {
		look = exec.LookPath
	}
	if bin, err := look("img2webp"); err == nil && bin != "" {
		return "img2webp", bin, nil
	}
	if bin, err := look("ffmpeg"); err == nil && bin != "" {
		return "ffmpeg", bin, nil
	}
	return "", "", errors.New("animated webp encoding requires img2webp or ffmpeg on PATH")
}

func writeFramePNGs(tmpDir string, pngFrames [][]byte) ([]string, error) {
	paths := make([]string, 0, len(pngFrames))
	for i, frame := range pngFrames {
		if len(frame) == 0 {
			return nil, fmt.Errorf("frame %d is empty", i)
		}
		p := filepath.Join(tmpDir, fmt.Sprintf("frame-%04d.png", i+1))
		if err := os.WriteFile(p, frame, 0o600); err != nil {
			return nil, fmt.Errorf("write frame %d: %w", i, err)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

func (e *cliWebPEncoder) encodeWithQualityStepdown(
	ctx context.Context,
	toolKind, toolBin, tmpDir string,
	framePaths []string,
	fps int,
	qualities []int,
	maxSize int,
) ([]byte, error) {
	run := e.runCmd
	if run == nil {
		run = defaultRunCmd
	}
	outPath := filepath.Join(tmpDir, "out.webp")
	frameMS := max(1, int(math.Round(1000.0/float64(fps))))

	var lastSize int
	for _, quality := range qualities {
		_ = os.Remove(outPath)
		args := buildWebPEncoderArgs(toolKind, tmpDir, framePaths, outPath, frameMS, fps, quality)
		out, err := run(ctx, toolBin, args...)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return nil, fmt.Errorf("%s encode failed (q=%d): %w: %s", toolKind, quality, err, msg)
			}
			return nil, fmt.Errorf("%s encode failed (q=%d): %w", toolKind, quality, err)
		}
		data, err := os.ReadFile(outPath) //nolint:gosec // outPath is constructed inside private os.MkdirTemp directory
		if err != nil {
			return nil, fmt.Errorf("read encoded webp: %w", err)
		}
		if _, err := inspectWebP(data); err != nil {
			return nil, fmt.Errorf("encoded webp invalid: %w", err)
		}
		lastSize = len(data)
		if lastSize <= maxSize {
			return data, nil
		}
	}
	return nil, fmt.Errorf("animated webp exceeds %d byte limit even at lowest quality (got %d bytes)", maxSize, lastSize)
}

func buildWebPEncoderArgs(toolKind, tmpDir string, framePaths []string, outPath string, frameMS, fps, quality int) []string {
	if toolKind == "img2webp" {
		args := make([]string, 0, 9+len(framePaths))
		args = append(args,
			"-loop", "0",
			"-d", strconv.Itoa(frameMS),
			"-lossy",
			"-q", strconv.Itoa(quality),
		)
		args = append(args, framePaths...)
		args = append(args, "-o", outPath)
		return args
	}
	return []string{
		"-y",
		"-framerate", strconv.Itoa(fps),
		"-i", filepath.Join(tmpDir, "frame-%04d.png"),
		"-vcodec", "libwebp",
		"-loop", "0",
		"-lossless", "0",
		"-q:v", strconv.Itoa(quality),
		outPath,
	}
}

func inspectWebP(data []byte) (webpInfo, error) {
	if len(data) < 12 {
		return webpInfo{}, fmt.Errorf("webp too short (%d bytes)", len(data))
	}
	if !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WEBP")) {
		return webpInfo{}, errors.New("missing RIFF/WEBP header")
	}

	riffSize := uint64(binary.LittleEndian.Uint32(data[4:8]))
	end := uint64(8) + riffSize
	if end < 12 || end > uint64(len(data)) {
		return webpInfo{}, fmt.Errorf("invalid RIFF size %d for %d-byte file", riffSize, len(data))
	}

	info := webpInfo{FileSize: len(data)}
	if err := walkWebPChunks(data[12:end], &info); err != nil {
		return webpInfo{}, err
	}
	if info.Width <= 0 || info.Height <= 0 {
		return webpInfo{}, errors.New("webp missing valid canvas dimensions")
	}
	return info, nil
}

func walkWebPChunks(chunks []byte, info *webpInfo) error {
	var offset uint64
	total := uint64(len(chunks))
	for offset < total {
		if total-offset < 8 {
			return fmt.Errorf("truncated chunk header at offset %d", offset+12)
		}
		chunkID := string(chunks[offset : offset+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(chunks[offset+4 : offset+8]))
		payloadStart := offset + 8
		if chunkSize > total-payloadStart {
			return fmt.Errorf("chunk %q size %d exceeds container", chunkID, chunkSize)
		}
		payload := chunks[payloadStart : payloadStart+chunkSize]
		if err := parseWebPChunk(chunkID, payload, info); err != nil {
			return err
		}
		pad := chunkSize & 1
		offset = payloadStart + chunkSize + pad
	}
	return nil
}

func parseWebPChunk(chunkID string, payload []byte, info *webpInfo) error {
	switch chunkID {
	case "VP8X":
		return parseVP8XChunk(payload, info)
	case "VP8 ":
		return parseVP8Chunk(payload, info)
	case "VP8L":
		return parseVP8LChunk(payload, info)
	case "ANIM":
		if len(payload) < 6 {
			return fmt.Errorf("ANIM chunk too short (%d bytes)", len(payload))
		}
		info.Animated = true
		return nil
	case "ANMF":
		return parseANMFChunk(payload, info)
	default:
		return nil
	}
}

func parseVP8XChunk(payload []byte, info *webpInfo) error {
	if len(payload) < 10 {
		return fmt.Errorf("VP8X chunk too short (%d bytes)", len(payload))
	}
	const vp8xAnimationFlag = 0x02
	if payload[0]&vp8xAnimationFlag != 0 {
		info.Animated = true
	}
	w := int(readLE24(payload[4:7])) + 1
	h := int(readLE24(payload[7:10])) + 1
	info.Width = w
	info.Height = h
	return nil
}

func parseVP8Chunk(payload []byte, info *webpInfo) error {
	if len(payload) < 10 {
		return fmt.Errorf("VP8 chunk too short (%d bytes)", len(payload))
	}
	if payload[0]&1 != 0 {
		return errors.New("VP8 frame is not a keyframe")
	}
	if payload[3] != 0x9d || payload[4] != 0x01 || payload[5] != 0x2a {
		return errors.New("VP8 missing keyframe start code")
	}
	w := int(binary.LittleEndian.Uint16(payload[6:8]) & 0x3fff)
	h := int(binary.LittleEndian.Uint16(payload[8:10]) & 0x3fff)
	if info.Width == 0 && info.Height == 0 {
		info.Width = w
		info.Height = h
	}
	if !info.Animated && info.FrameCount == 0 {
		info.FrameCount = 1
		info.NonEmptyFrames = 1
	}
	return nil
}

func parseVP8LChunk(payload []byte, info *webpInfo) error {
	if len(payload) < 5 {
		return fmt.Errorf("VP8L chunk too short (%d bytes)", len(payload))
	}
	if payload[0] != 0x2f {
		return errors.New("VP8L missing signature byte 0x2f")
	}
	bits := binary.LittleEndian.Uint32(payload[1:5])
	w := int(bits&0x3fff) + 1
	h := int((bits>>14)&0x3fff) + 1
	if info.Width == 0 && info.Height == 0 {
		info.Width = w
		info.Height = h
	}
	if !info.Animated && info.FrameCount == 0 {
		info.FrameCount = 1
		info.NonEmptyFrames = 1
	}
	return nil
}

func parseANMFChunk(payload []byte, info *webpInfo) error {
	if len(payload) < 16 {
		return fmt.Errorf("ANMF chunk too short (%d bytes)", len(payload))
	}
	info.Animated = true
	info.FrameCount++
	if hasNonEmptyFrameBitstream(payload[16:]) {
		info.NonEmptyFrames++
	}
	return nil
}

func hasNonEmptyFrameBitstream(sub []byte) bool {
	var offset uint64
	total := uint64(len(sub))
	for offset+8 <= total {
		chunkID := string(sub[offset : offset+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(sub[offset+4 : offset+8]))
		payloadStart := offset + 8
		if chunkSize > total-payloadStart {
			return false
		}
		if (chunkID == "VP8 " || chunkID == "VP8L") && chunkSize > 0 {
			return true
		}
		offset = payloadStart + chunkSize + (chunkSize & 1)
	}
	return false
}

func readLE24(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}
