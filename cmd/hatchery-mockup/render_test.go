package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubCapturer struct {
	called bool
	req    captureRequest
	frames [][]byte
	err    error
}

func (s *stubCapturer) Capture(_ context.Context, req captureRequest) ([][]byte, error) {
	s.called = true
	s.req = req
	return s.frames, s.err
}

type stubEncoder struct {
	called bool
	frames [][]byte
	fps    int
	out    []byte
	err    error
}

func (s *stubEncoder) EncodeAnimated(_ context.Context, frames [][]byte, fps int) ([]byte, error) {
	s.called = true
	s.frames = frames
	s.fps = fps
	return s.out, s.err
}

func TestExternalURLDetectionHTMLAndLocalCSS(t *testing.T) {
	t.Run("rejects external HTML and CSS resource imports", func(t *testing.T) {
		cases := []struct {
			name string
			html string
			want string
		}{
			{
				name: "script src https",
				html: `<script src="https://cdn.example.com/app.js"></script>`,
				want: "https://cdn.example.com/app.js",
			},
			{
				name: "link stylesheet http",
				html: `<link rel="stylesheet" href="http://fonts.googleapis.com/css2?family=Inter">`,
				want: "http://fonts.googleapis.com/css2?family=Inter",
			},
			{
				name: "link preload protocol-relative",
				html: `<link rel="preload" as="font" href="//cdn.example.com/font.woff2">`,
				want: "//cdn.example.com/font.woff2",
			},
			{
				name: "img src external",
				html: `<img src="https://images.example.com/hero.png" alt="Hero">`,
				want: "https://images.example.com/hero.png",
			},
			{
				name: "img srcset external",
				html: `<img srcset="./local.png 1x, https://images.example.com/hero@2x.png 2x">`,
				want: "https://images.example.com/hero@2x.png",
			},
			{
				name: "style block url",
				html: `<style>.card { background: url("https://cdn.example.com/bg.png"); }</style>`,
				want: "https://cdn.example.com/bg.png",
			},
			{
				name: "style block @import",
				html: `<style>@import url('https://cdn.example.com/tokens.css');</style>`,
				want: "https://cdn.example.com/tokens.css",
			},
			{
				name: "inline style url",
				html: `<div style="background-image: url(http://evil.example/x.png)"></div>`,
				want: "http://evil.example/x.png",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				found := findExternalResourceURLsInHTML(tc.html)
				if len(found) == 0 || !strings.Contains(strings.Join(found, " "), tc.want) {
					t.Fatalf("expected external URL %q, got %v", tc.want, found)
				}
			})
		}
	})

	t.Run("allows offline assets, data URIs, anchors, and comments", func(t *testing.T) {
		safeHTML := `<!doctype html>
<html>
<head>
  <!-- <script src="https://commented.example.com/ignored.js"></script> -->
  <link rel="stylesheet" href="./tokens.css">
  <style>
    /* @import "https://commented.example.com/ignored.css"; */
    .icon { background: url("data:image/svg+xml;utf8,<svg></svg>"); }
    .bg { background: url('./local-texture.png'); }
  </style>
</head>
<body>
  <a href="https://mobbin.com/screens/abc">Reference</a>
  <img src="./local-avatar.png" alt="Avatar">
</body>
</html>`
		if found := findExternalResourceURLsInHTML(safeHTML); len(found) > 0 {
			t.Fatalf("expected no violations for safe offline HTML, got %v", found)
		}
	})

	t.Run("scans linked local CSS recursively", func(t *testing.T) {
		dir := t.TempDir()
		htmlPath := filepath.Join(dir, "board.html")
		css1Path := filepath.Join(dir, "tokens.css")
		css2Path := filepath.Join(dir, "fonts.css")

		if err := os.WriteFile(htmlPath, []byte(`<link rel="stylesheet" href="./tokens.css">`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(css1Path, []byte(`@import "./fonts.css";`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(css2Path, []byte(`@font-face { src: url("https://fonts.gstatic.com/inter.woff2"); }`), 0o600); err != nil {
			t.Fatal(err)
		}

		err := scanHTMLAndLocalCSSForExternalURLs(htmlPath)
		if err == nil || !strings.Contains(err.Error(), "https://fonts.gstatic.com/inter.woff2") {
			t.Fatalf("expected external URL violation from linked CSS, got %v", err)
		}
	})
}

func TestDownscaleAndBlankDetection(t *testing.T) {
	t.Run("blank PNG detected", func(t *testing.T) {
		blankRaw := makeTestPNG(t, 120, 200, true)
		if _, err := processStaticPNG(blankRaw, 1280); err == nil || !strings.Contains(err.Error(), "blank") {
			t.Fatalf("expected blank image error, got %v", err)
		}
	})

	t.Run("portrait 786x1704 downscales proportionally to 590x1280", func(t *testing.T) {
		raw := makeTestPNG(t, 786, 1704, false)
		out, err := processStaticPNG(raw, 1280)
		if err != nil {
			t.Fatalf("processStaticPNG failed: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("decode scaled PNG: %v", err)
		}
		b := img.Bounds()
		if b.Dx() != 590 || b.Dy() != 1280 {
			t.Fatalf("got %dx%d, want 590x1280", b.Dx(), b.Dy())
		}
	})

	t.Run("landscape 2000x1000 downscales proportionally to 1280x640", func(t *testing.T) {
		raw := makeTestPNG(t, 2000, 1000, false)
		out, err := processStaticPNG(raw, 1280)
		if err != nil {
			t.Fatalf("processStaticPNG failed: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("decode scaled PNG: %v", err)
		}
		b := img.Bounds()
		if b.Dx() != 1280 || b.Dy() != 640 {
			t.Fatalf("got %dx%d, want 1280x640", b.Dx(), b.Dy())
		}
	})

	t.Run("image within maxDim is not resized", func(t *testing.T) {
		raw := makeTestPNG(t, 393, 852, false)
		out, err := processStaticPNG(raw, 1280)
		if err != nil {
			t.Fatalf("processStaticPNG failed: %v", err)
		}
		if !bytes.Equal(raw, out) {
			t.Fatal("expected unscaled PNG bytes to remain unchanged")
		}
	})
}

func TestExecuteRenderOrchestration(t *testing.T) {
	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "screen.html")
	if err := os.WriteFile(htmlPath, []byte(`<html><body><h1>Polestr</h1></body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("static PNG render downscales and writes atomically", func(t *testing.T) {
		outPath := filepath.Join(dir, "out", "concept.png")
		capStub := &stubCapturer{frames: [][]byte{makeTestPNG(t, 786, 1704, false)}}
		cfg := renderConfig{
			InPath:   htmlPath,
			OutPath:  outPath,
			Width:    393,
			Height:   852,
			Mobile:   true,
			Scale:    2,
			MaxDim:   1280,
			Animated: false,
		}
		if err := executeRender(context.Background(), cfg, capStub, nil); err != nil {
			t.Fatalf("executeRender static PNG failed: %v", err)
		}
		if !capStub.called || !capStub.req.Mobile || capStub.req.Width != 393 || capStub.req.Height != 852 {
			t.Fatalf("unexpected capture request: %+v", capStub.req)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read rendered PNG: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode rendered PNG: %v", err)
		}
		if img.Bounds().Dx() != 590 || img.Bounds().Dy() != 1280 {
			t.Fatalf("got %dx%d, want 590x1280", img.Bounds().Dx(), img.Bounds().Dy())
		}
	})

	t.Run("animated WebP render downscales frames and enforces multi-frame", func(t *testing.T) {
		outPath := filepath.Join(dir, "out", "sheet-motion.webp")
		capStub := &stubCapturer{
			frames: [][]byte{
				makeTestPNG(t, 400, 800, false),
				makeTestPNG(t, 400, 800, false),
				makeTestPNG(t, 400, 800, false),
			},
		}
		encStub := &stubEncoder{out: makeAnimatedWebPFixture(160, 320, 3, -1)}
		cfg := renderConfig{
			InPath:     htmlPath,
			OutPath:    outPath,
			Width:      393,
			Height:     852,
			Mobile:     true,
			DurationMS: 1200,
			FPS:        24,
			Scale:      2,
			MaxDim:     320,
			Animated:   true,
		}
		if err := executeRender(context.Background(), cfg, capStub, encStub); err != nil {
			t.Fatalf("executeRender animated WebP failed: %v", err)
		}
		if !encStub.called || encStub.fps != 24 || len(encStub.frames) != 3 {
			t.Fatalf("unexpected encoder invocation: called=%v fps=%d frames=%d", encStub.called, encStub.fps, len(encStub.frames))
		}
		frameImg, err := png.Decode(bytes.NewReader(encStub.frames[0]))
		if err != nil || frameImg.Bounds().Dx() != 160 || frameImg.Bounds().Dy() != 320 {
			t.Fatalf("expected scaled frame 160x320, got %v err=%v", frameImg.Bounds(), err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read webp output: %v", err)
		}
		info, err := inspectWebP(data)
		if err != nil || info.FrameCount != 3 {
			t.Fatalf("unexpected webp info: %+v err=%v", info, err)
		}
	})

	t.Run("external URL fails closed before invoking capturer", func(t *testing.T) {
		badHTML := filepath.Join(dir, "bad.html")
		if err := os.WriteFile(badHTML, []byte(`<script src="https://evil.example/x.js"></script>`), 0o600); err != nil {
			t.Fatal(err)
		}
		capStub := &stubCapturer{frames: [][]byte{makeTestPNG(t, 100, 100, false)}}
		cfg := renderConfig{
			InPath:  badHTML,
			OutPath: filepath.Join(dir, "bad.png"),
			Width:   393,
			Height:  852,
			Scale:   2,
			MaxDim:  1280,
		}
		if err := executeRender(context.Background(), cfg, capStub, nil); err == nil {
			t.Fatal("expected external URL rejection")
		}
		if capStub.called {
			t.Fatal("capturer must not be invoked when external URL scan fails")
		}
	})

	t.Run("animated webp exceeding 8 MiB fails", func(t *testing.T) {
		capStub := &stubCapturer{
			frames: [][]byte{makeTestPNG(t, 40, 40, false), makeTestPNG(t, 40, 40, false)},
		}
		oversized := make([]byte, maxAssetBytes+1)
		encStub := &stubEncoder{out: oversized}
		cfg := renderConfig{
			InPath:     htmlPath,
			OutPath:    filepath.Join(dir, "too-big.webp"),
			Width:      393,
			Height:     852,
			DurationMS: 500,
			FPS:        10,
			Scale:      2,
			MaxDim:     1280,
			Animated:   true,
		}
		err := executeRender(context.Background(), cfg, capStub, encStub)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected 8 MiB limit error, got %v", err)
		}
	})
}

func TestChromiumArgsAndFindBinary(t *testing.T) {
	args := chromiumArgs("/tmp/profile-dir")
	required := []string{
		"--headless=new",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-sandbox",
		"--hide-scrollbars",
		"--allow-file-access-from-files",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE localhost",
		"--remote-debugging-port=0",
		"--user-data-dir=/tmp/profile-dir",
	}
	for _, flag := range required {
		if !slices.Contains(args, flag) {
			t.Errorf("missing required chromium flag %q in %v", flag, args)
		}
	}

	fakeBin := filepath.Join(t.TempDir(), "fake-chromium")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_CHROMIUM_BIN", fakeBin)
	got, err := findChromiumBinary()
	if err != nil || got != fakeBin {
		t.Fatalf("findChromiumBinary override got %q err=%v, want %q", got, err, fakeBin)
	}

	t.Setenv("HATCHERY_CHROMIUM_BIN", filepath.Join(t.TempDir(), "does-not-exist"))
	if _, err := findChromiumBinary(); err == nil {
		t.Fatal("expected error for invalid HATCHERY_CHROMIUM_BIN")
	}
}

func TestWaitForDevToolsURLAndResolvePageTarget(t *testing.T) {
	stderr := strings.NewReader("some log line\nDevTools listening on ws://127.0.0.1:41234/devtools/browser/abc\n")
	wsURL, err := waitForDevToolsURL(context.Background(), stderr)
	if err != nil || wsURL != "ws://127.0.0.1:41234/devtools/browser/abc" {
		t.Fatalf("got %q err=%v", wsURL, err)
	}

	if _, err := waitForDevToolsURL(context.Background(), strings.NewReader("crash!\n")); err == nil {
		t.Fatal("expected error when chromium exits without DevTools URL")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/list" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]devtoolsTarget{
			{Type: "service_worker", WebSocketDebuggerURL: "ws://127.0.0.1:1/sw"},
			{Type: "page", WebSocketDebuggerURL: "ws://127.0.0.1:1/devtools/page/42"},
		})
	}))
	defer srv.Close()

	browserWS := strings.Replace(srv.URL, "http://", "ws://", 1) + "/devtools/browser/root"
	pageWS, err := resolvePageWSURL(context.Background(), browserWS)
	if err != nil || pageWS != "ws://127.0.0.1:1/devtools/page/42" {
		t.Fatalf("resolvePageWSURL got %q err=%v", pageWS, err)
	}
}

func TestCDPWebSocketClientStaticAndAnimated(t *testing.T) {
	pngBytes := makeTestPNG(t, 64, 64, false)
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	var (
		mu      sync.Mutex
		methods []string
		evals   []string
	)
	wsURL, shutdown := startMockCDPServer(t, func(method string, params map[string]any, sendEvent func(string)) (any, error) {
		mu.Lock()
		methods = append(methods, method)
		if method == "Runtime.evaluate" {
			if expr, ok := params["expression"].(string); ok {
				evals = append(evals, expr)
			}
		}
		mu.Unlock()

		switch method {
		case "Page.navigate":
			go func() {
				time.Sleep(5 * time.Millisecond)
				sendEvent("Page.loadEventFired")
			}()
			return map[string]any{"frameId": "1"}, nil
		case "Emulation.setVirtualTimePolicy":
			if _, hasBudget := params["budget"]; hasBudget {
				go func() {
					time.Sleep(5 * time.Millisecond)
					sendEvent("Emulation.virtualTimeBudgetExpired")
				}()
			}
			return map[string]any{}, nil
		case "Page.captureScreenshot":
			return map[string]any{"data": pngB64}, nil
		default:
			return map[string]any{}, nil
		}
	})
	defer shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := dialCDP(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialCDP failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	frames, err := captureWithCDP(ctx, client, captureRequest{
		HTMLPath:   "/tmp/motion.html",
		Width:      393,
		Height:     852,
		Scale:      2,
		Mobile:     true,
		Animated:   true,
		DurationMS: 200,
		FPS:        15, // 200*15/1000 = 3 frames
	})
	if err != nil {
		t.Fatalf("captureWithCDP animated failed: %v", err)
	}
	if len(frames) != 3 {
		t.Fatalf("expected 3 captured frames, got %d", len(frames))
	}
	for i, f := range frames {
		if !bytes.Equal(f, pngBytes) {
			t.Fatalf("frame %d mismatch", i)
		}
	}

	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	gotEvals := append([]string(nil), evals...)
	mu.Unlock()

	if !slices.Contains(gotMethods, "Emulation.setDeviceMetricsOverride") || !slices.Contains(gotMethods, "Emulation.setVirtualTimePolicy") {
		t.Fatalf("missing expected CDP calls: %v", gotMethods)
	}
	hookCalls := 0
	for _, expr := range gotEvals {
		if strings.Contains(expr, "__hatcheryAdvanceFrame") {
			hookCalls++
		}
	}
	if hookCalls != 3 {
		t.Fatalf("expected 3 __hatcheryAdvanceFrame evaluations, got %d", hookCalls)
	}

	// Static capture on same mock CDP server.
	staticFrames, err := captureWithCDP(ctx, client, captureRequest{
		HTMLPath: "/tmp/static.html",
		Width:    393,
		Height:   852,
		Scale:    2,
		Mobile:   true,
		Animated: false,
	})
	if err != nil || len(staticFrames) != 1 || !bytes.Equal(staticFrames[0], pngBytes) {
		t.Fatalf("captureWithCDP static failed: len=%d err=%v", len(staticFrames), err)
	}
}

func startMockCDPServer(
	t *testing.T,
	handler func(method string, params map[string]any, sendEvent func(string)) (any, error),
) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock CDP: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveMockCDPConn(conn, handler)
		}
	}()
	wsURL := fmt.Sprintf("ws://%s/devtools/page/test", ln.Addr().String())
	return wsURL, func() {
		_ = ln.Close()
		<-done
	}
}

func serveMockCDPConn(
	conn net.Conn,
	handler func(method string, params map[string]any, sendEvent func(string)) (any, error),
) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	accept := computeWSAccept(req.Header.Get("Sec-WebSocket-Key"))
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if _, err := io.WriteString(conn, resp); err != nil {
		return
	}

	var writeMu sync.Mutex
	writeServerText := func(payload []byte) {
		writeMu.Lock()
		defer writeMu.Unlock()
		// Split larger responses across two frames to also exercise WS fragmentation.
		if len(payload) > 64 {
			mid := len(payload) / 2
			_, _ = conn.Write(buildUnmaskedWSFrame(false, 0x1, payload[:mid]))
			_, _ = conn.Write(buildUnmaskedWSFrame(true, 0x0, payload[mid:]))
			return
		}
		_, _ = conn.Write(buildUnmaskedWSFrame(true, 0x1, payload))
	}
	sendEvent := func(method string) {
		b, _ := json.Marshal(map[string]any{"method": method})
		writeServerText(b)
	}

	// Send one ping frame to verify pong handling.
	writeMu.Lock()
	_, _ = conn.Write(buildUnmaskedWSFrame(true, 0x9, []byte("hi")))
	writeMu.Unlock()

	for {
		_, op, payload, err := readWSFrame(br)
		if err != nil {
			return
		}
		if op == 0xA {
			continue
		}
		if op == 0x8 {
			return
		}
		var reqMsg struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(payload, &reqMsg); err != nil {
			continue
		}
		res, hErr := handler(reqMsg.Method, reqMsg.Params, sendEvent)
		out := map[string]any{"id": reqMsg.ID}
		if hErr != nil {
			out["error"] = map[string]any{"code": -32000, "message": hErr.Error()}
		} else {
			out["result"] = res
		}
		b, _ := json.Marshal(out)
		writeServerText(b)
	}
}

func buildUnmaskedWSFrame(fin bool, opcode byte, payload []byte) []byte {
	n := len(payload)
	first := opcode & 0x0f
	if fin {
		first |= 0x80
	}
	hdr := make([]byte, 0, 10)
	hdr = append(hdr, first)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	return append(hdr, payload...)
}

func TestExecuteRenderErrorPaths(t *testing.T) {
	if err := executeRender(context.Background(), renderConfig{}, nil, nil); err == nil {
		t.Fatal("expected error when capturer is nil")
	}
	if err := executeRender(context.Background(), renderConfig{InPath: t.TempDir()}, &stubCapturer{}, nil); err == nil {
		t.Fatal("expected error when input is directory")
	}
	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "ok.html")
	_ = os.WriteFile(htmlPath, []byte(`<html></html>`), 0o600)

	if err := executeRender(context.Background(), renderConfig{
		InPath: htmlPath, OutPath: filepath.Join(dir, "a.png"), MaxDim: 1280,
	}, &stubCapturer{err: errors.New("boom")}, nil); err == nil {
		t.Fatal("expected capture error")
	}
}
