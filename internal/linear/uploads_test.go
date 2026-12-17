package linear

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestValidateLinearUploadURL(t *testing.T) {
	valid := []string{
		"https://uploads.linear.app/org-1/asset-1/spec.pdf",
		"HTTPS://UPLOADS.LINEAR.APP:443/org-1/shot.png?signature=abc",
		"  https://uploads.linear.app/a/b/c.webp  ",
	}
	for _, raw := range valid {
		if _, err := ValidateLinearUploadURL(raw); err != nil {
			t.Errorf("ValidateLinearUploadURL(%q) unexpected error: %v", raw, err)
		}
		if !IsLinearUploadURL(raw) {
			t.Errorf("IsLinearUploadURL(%q) = false, want true", raw)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://uploads.linear.app/org-1/spec.pdf",
		"https://uploads.linear.app",
		"https://uploads.linear.app/",
		"https://uploads.linear.app:8443/org-1/spec.pdf",
		"https://user:pass@uploads.linear.app/org-1/spec.pdf",
		"https://uploads.linear.app.evil.com/org-1/spec.pdf",
		"https://evil.example.com/uploads.linear.app/spec.pdf",
		"https://127.0.0.1/org-1/spec.pdf",
		"file:///etc/passwd",
		"://bad-url",
	}
	for _, raw := range invalid {
		if _, err := ValidateLinearUploadURL(raw); err == nil {
			t.Errorf("ValidateLinearUploadURL(%q) expected error, got nil", raw)
		}
		if IsLinearUploadURL(raw) {
			t.Errorf("IsLinearUploadURL(%q) = true, want false", raw)
		}
	}
}

func TestClient_DownloadUpload_SuccessAnd401Retry(t *testing.T) {
	var seenAuth []string
	tokens := &rotatingTokenSource{tokens: []string{"expired-tok", "fresh-tok"}}

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") == "Bearer expired-tok" {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("unauthorized")),
					Request:    r,
				}, nil
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/pdf")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader([]byte("%PDF-1.7 test-body"))),
				Request:    r,
			}, nil
		}),
	}

	client, err := NewClient(ClientConfig{
		Endpoint:    "https://api.linear.app/graphql",
		TokenSource: tokens,
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	data, ct, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/doc.pdf", 1024)
	if err != nil {
		t.Fatalf("DownloadUpload: %v", err)
	}
	if string(data) != "%PDF-1.7 test-body" {
		t.Fatalf("data = %q, want %%PDF-1.7 test-body", string(data))
	}
	if ct != "application/pdf" {
		t.Fatalf("contentType = %q, want application/pdf", ct)
	}
	if len(seenAuth) != 2 || seenAuth[0] != "Bearer expired-tok" || seenAuth[1] != "Bearer fresh-tok" {
		t.Fatalf("unexpected auth attempts: %+v", seenAuth)
	}
}

func TestClient_DownloadUpload_Redirects(t *testing.T) {
	t.Run("allows same-host https redirect", func(t *testing.T) {
		var paths []string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path == "/org-1/old.png" {
					hdr := make(http.Header)
					hdr.Set("Location", "https://uploads.linear.app/org-1/new.png")
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     hdr,
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
				hdr := make(http.Header)
				hdr.Set("Content-Type", "image/png")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader([]byte("png-bytes"))),
					Request:    r,
				}, nil
			}),
		}
		client, _ := NewClient(ClientConfig{
			TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
			HTTPClient:  httpClient,
		})
		data, ct, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/old.png", 1024)
		if err != nil {
			t.Fatalf("DownloadUpload same-host redirect: %v", err)
		}
		if string(data) != "png-bytes" || ct != "image/png" {
			t.Fatalf("got (%q, %q)", string(data), ct)
		}
		if len(paths) != 2 {
			t.Fatalf("expected 2 requests, got %v", paths)
		}
	})

	t.Run("blocks off-host redirect to prevent SSRF and token leak", func(t *testing.T) {
		offHostContacted := false
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() != linearUploadsHost {
					offHostContacted = true
				}
				hdr := make(http.Header)
				hdr.Set("Location", "https://evil.example.com/steal-token")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}),
		}
		client, _ := NewClient(ClientConfig{
			TokenSource: &rotatingTokenSource{tokens: []string{"secret-tok"}},
			HTTPClient:  httpClient,
		})
		_, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/file.pdf", 1024)
		if err == nil || !strings.Contains(err.Error(), "redirect rejected") {
			t.Fatalf("expected redirect rejected error, got %v", err)
		}
		if offHostContacted {
			t.Fatal("off-host server was contacted on redirect")
		}
	})

	t.Run("blocks non-https redirect", func(t *testing.T) {
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Location", "http://uploads.linear.app/org-1/downgrade.pdf")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}),
		}
		client, _ := NewClient(ClientConfig{
			TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
			HTTPClient:  httpClient,
		})
		_, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/file.pdf", 1024)
		if err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("expected https redirect error, got %v", err)
		}
	})

	t.Run("blocks redirect loop", func(t *testing.T) {
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Location", "https://uploads.linear.app/org-1/loop.pdf")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}),
		}
		client, _ := NewClient(ClientConfig{
			TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
			HTTPClient:  httpClient,
		})
		_, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/loop.pdf", 1024)
		if err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("expected redirect count error, got %v", err)
		}
	})
}

func TestClient_DownloadUpload_ErrorsAndSizeCap(t *testing.T) {
	client, _ := NewClient(ClientConfig{
		TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/org-1/oversize.pdf":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 200))),
						Request:    r,
					}, nil
				case "/org-1/not-found.pdf":
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("missing")),
						Request:    r,
					}, nil
				default:
					return nil, errors.New("network down")
				}
			}),
		},
	})

	if _, _, err := client.DownloadUpload(context.Background(), "https://evil.example.com/a.pdf", 100); err == nil {
		t.Fatal("expected error for non-linear host")
	}
	if _, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/oversize.pdf", 0); err == nil {
		t.Fatal("expected error for zero maxBytes")
	}
	if _, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/oversize.pdf", 100); err == nil || !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("expected ErrUploadTooLarge, got %v", err)
	}
	if _, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/not-found.pdf", 100); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %v", err)
	}
	if _, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org-1/neterr.pdf", 100); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("expected network error, got %v", err)
	}
}

func TestClient_DownloadUpload_EarlyContentLengthAnd401Cooldown(t *testing.T) {
	t.Run("rejects early on Content-Length exceeding maxBytes without reading body", func(t *testing.T) {
		bodyRead := false
		client, _ := NewClient(ClientConfig{
			TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode:    http.StatusOK,
						ContentLength: 5000,
						Header:        make(http.Header),
						Body: io.NopCloser(readerFunc(func(_ []byte) (int, error) {
							bodyRead = true
							return 0, io.EOF
						})),
						Request: r,
					}, nil
				}),
			},
		})
		_, _, err := client.DownloadUpload(context.Background(), "https://uploads.linear.app/org/large.pdf", 100)
		if !errors.Is(err, ErrUploadTooLarge) {
			t.Fatalf("err = %v, want ErrUploadTooLarge", err)
		}
		if bodyRead {
			t.Fatal("expected body not to be read when Content-Length exceeds maxBytes")
		}
	})

	t.Run("caps 401 OAuth token invalidations within cooldown window", func(t *testing.T) {
		tokens := &rotatingTokenSource{tokens: []string{"t1", "t2", "t3", "t4"}}
		httpCalls := 0
		client, _ := NewClient(ClientConfig{
			TokenSource: tokens,
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					httpCalls++
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("unauthorized")),
						Request:    r,
					}, nil
				}),
			},
		})

		// First call gets 401 -> invalidates once and retries once (2 HTTP calls).
		_, _, err1 := client.DownloadUpload(context.Background(), "https://uploads.linear.app/foreign/a.pdf", 1024)
		if !errors.Is(err1, ErrUploadUnauthorized) {
			t.Fatalf("err1 = %v, want ErrUploadUnauthorized", err1)
		}
		// Second & third calls inside cooldown get 401 -> do NOT invalidate/retry again (1 HTTP call each).
		_, _, err2 := client.DownloadUpload(context.Background(), "https://uploads.linear.app/foreign/b.pdf", 1024)
		_, _, err3 := client.DownloadUpload(context.Background(), "https://uploads.linear.app/foreign/c.pdf", 1024)
		if !errors.Is(err2, ErrUploadUnauthorized) || !errors.Is(err3, ErrUploadUnauthorized) {
			t.Fatalf("err2=%v err3=%v, want ErrUploadUnauthorized", err2, err3)
		}
		if httpCalls != 4 {
			t.Fatalf("httpCalls = %d, want 4 (2 on first call + 1 each on cooled-down calls)", httpCalls)
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
