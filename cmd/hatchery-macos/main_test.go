//go:build darwin

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

func TestBoundedLogWriterTailAndLimit(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "log-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	w := &boundedLogWriter{file: f, limit: 10}
	if _, err := w.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	if w.written != 10 {
		t.Fatalf("written = %d, want 10", w.written)
	}
	if !w.truncated {
		t.Fatal("expected truncated=true")
	}
	if got := w.preview(); got != "0123456789abcdef" {
		t.Fatalf("preview = %q, want full tail", got)
	}

	large := bytes.Repeat([]byte("x"), previewBytes+100)
	if _, err := w.Write(large); err != nil {
		t.Fatal(err)
	}
	if len(w.preview()) != previewBytes {
		t.Fatalf("preview len = %d, want %d", len(w.preview()), previewBytes)
	}
}

func TestHatchetPreviewBinary(t *testing.T) {
	if got := hatchetPreview("ok\n"); got != "ok\n" {
		t.Fatalf("got %q", got)
	}
	if got := hatchetPreview("a\x00b"); !strings.Contains(got, "Binary") {
		t.Fatalf("expected binary placeholder, got %q", got)
	}
}

func TestDecodeKeychainToken(t *testing.T) {
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig"
	cases := []struct {
		name string
		raw  string
	}{
		{"plain", jwt + "\n"},
		{"hex", hex.EncodeToString([]byte(jwt)) + "\n"},
		{"base64-prefix", "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))},
		{"hex-of-base64-prefix", hex.EncodeToString([]byte("go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeKeychainToken(tc.raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != jwt {
				t.Fatalf("got %q, want %q", got, jwt)
			}
		})
	}
}
