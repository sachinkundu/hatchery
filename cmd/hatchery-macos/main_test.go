//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"hatchery/internal/microvm"
)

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

func TestApplyRunError(t *testing.T) {
	var okRes microvm.Result
	applyRunError(context.Background(), nil, &okRes)
	if okRes.ExitStatus == nil || *okRes.ExitStatus != 0 {
		t.Fatalf("ExitStatus = %v, want 0", okRes.ExitStatus)
	}

	timeoutCtx, cancelTimeout := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelTimeout()
	var timeoutRes microvm.Result
	applyRunError(timeoutCtx, errors.New("killed"), &timeoutRes)
	if !timeoutRes.TimedOut || timeoutRes.State != "failed" {
		t.Fatalf("timeoutRes = %+v, want TimedOut=true State=failed", timeoutRes)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var cancelRes microvm.Result
	applyRunError(cancelCtx, errors.New("killed"), &cancelRes)
	if cancelRes.State != "cancelled" {
		t.Fatalf("cancelRes.State = %q, want cancelled", cancelRes.State)
	}
}
