package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHatchetPreview(t *testing.T) {
	const text = "build finished\n"
	if got := hatchetPreview(text); got != text {
		t.Fatalf("text preview = %q, want %q", got, text)
	}
	payload, err := json.Marshal(hatchetPreview("prefix\x00suffix"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), `\u0000`) {
		t.Fatalf("binary preview is invalid for Hatchet JSONB: %s", payload)
	}
}
