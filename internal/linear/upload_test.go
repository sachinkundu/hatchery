package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClient_UploadFile_SuccessAndHeaderHandling(t *testing.T) {
	payload := []byte("\x89PNG\r\n\x1a\nfake-screenshot-bytes")

	t.Run("applies presigned headers, falls back Content-Type, omits Bearer token", func(t *testing.T) {
		var gotPutHeaders http.Header
		var gotPutBody []byte
		var gotPutContentLength int64

		storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				t.Fatalf("storage method = %s, want PUT", r.Method)
			}
			gotPutHeaders = r.Header.Clone()
			gotPutContentLength = r.ContentLength
			var err error
			gotPutBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read PUT body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer storageSrv.Close()

		var seenVars map[string]any
		linearSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer linear-oauth-secret" {
				t.Fatalf("unexpected GraphQL Authorization: %q", r.Header.Get("Authorization"))
			}
			var req graphQLRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode graphql: %v", err)
			}
			if !strings.Contains(req.Query, "mutation FileUpload") {
				t.Fatalf("unexpected query: %s", req.Query)
			}
			seenVars = req.Variables
			resp := map[string]any{
				"data": map[string]any{
					"fileUpload": map[string]any{
						"success": true,
						"uploadFile": map[string]any{
							"uploadUrl": storageSrv.URL + "/signed/shot-1.png?sig=abc",
							"assetUrl":  "https://uploads.linear.app/org/asset-1.png",
							"headers": []map[string]string{
								{"key": "x-goog-content-length-range", "value": "0,29"},
								{"key": "Cache-Control", "value": "public, max-age=31536000"},
								{"key": "   ", "value": "ignored"},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer linearSrv.Close()

		client, err := NewClient(ClientConfig{
			Endpoint:    linearSrv.URL,
			TokenSource: StaticTokenSource{AccessToken: "linear-oauth-secret"},
			HTTPClient:  linearSrv.Client(),
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		assetURL, err := client.UploadFile(context.Background(), "  shot-1.png  ", "  image/png  ", payload)
		if err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		if assetURL != "https://uploads.linear.app/org/asset-1.png" {
			t.Fatalf("assetURL = %q, want https://uploads.linear.app/org/asset-1.png", assetURL)
		}
		if seenVars["filename"] != "shot-1.png" || seenVars["contentType"] != "image/png" || seenVars["size"] != float64(len(payload)) {
			t.Fatalf("unexpected fileUpload vars: %+v", seenVars)
		}
		if gotPutHeaders.Get("Authorization") != "" {
			t.Fatalf("presigned PUT must NOT carry Linear Authorization header, got %q", gotPutHeaders.Get("Authorization"))
		}
		if gotPutHeaders.Get("Content-Type") != "image/png" {
			t.Fatalf("Content-Type = %q, want image/png", gotPutHeaders.Get("Content-Type"))
		}
		if gotPutHeaders.Get("X-Goog-Content-Length-Range") != "0,29" || gotPutHeaders.Get("Cache-Control") != "public, max-age=31536000" {
			t.Fatalf("missing presigned headers: %+v", gotPutHeaders)
		}
		if gotPutContentLength != int64(len(payload)) || !bytes.Equal(gotPutBody, payload) {
			t.Fatalf("PUT body len=%d (contentLength=%d), want %d", len(gotPutBody), gotPutContentLength, len(payload))
		}
	})

	t.Run("defaults blank contentType and respects explicit signed Content-Type and Authorization", func(t *testing.T) {
		var gotPutHeaders http.Header
		storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPutHeaders = r.Header.Clone()
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer storageSrv.Close()

		var seenContentType string
		linearSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenContentType, _ = req.Variables["contentType"].(string)
			resp := map[string]any{
				"data": map[string]any{
					"fileUpload": map[string]any{
						"success": true,
						"uploadFile": map[string]any{
							"uploadUrl": storageSrv.URL + "/signed/blob.bin",
							"assetUrl":  "https://uploads.linear.app/org/blob.bin",
							"headers": []map[string]string{
								{"key": "Content-Type", "value": "binary/custom"},
								{"key": "Authorization", "value": "AWS4-HMAC-SHA256 Credential=custom"},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer linearSrv.Close()

		client, err := NewClient(ClientConfig{
			Endpoint:    linearSrv.URL,
			TokenSource: StaticTokenSource{AccessToken: "linear-oauth-secret"},
			HTTPClient:  linearSrv.Client(),
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		assetURL, err := client.UploadFile(context.Background(), "blob.bin", "   ", []byte("abc"))
		if err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		if assetURL != "https://uploads.linear.app/org/blob.bin" {
			t.Fatalf("assetURL = %q", assetURL)
		}
		if seenContentType != "application/octet-stream" {
			t.Fatalf("seenContentType = %q, want application/octet-stream", seenContentType)
		}
		if gotPutHeaders.Get("Content-Type") != "binary/custom" {
			t.Fatalf("Content-Type = %q, want explicit binary/custom", gotPutHeaders.Get("Content-Type"))
		}
		if gotPutHeaders.Get("Authorization") != "AWS4-HMAC-SHA256 Credential=custom" {
			t.Fatalf("Authorization = %q, want explicit signed Authorization", gotPutHeaders.Get("Authorization"))
		}
	})
}

func TestClient_UploadFile_Errors(t *testing.T) {
	storageFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/empty-403") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("SignatureDoesNotMatch"))
	}))
	defer storageFailSrv.Close()

	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	linearSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		fn, _ := req.Variables["filename"].(string)
		switch fn {
		case "gql-err.png":
			_, _ = w.Write([]byte(`{"errors":[{"message":"upload quota exceeded"}]}`))
		case "unsuccessful.png":
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":false,"uploadFile":null}}}`))
		case "empty-upload-url.png":
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"uploadUrl":"","assetUrl":"https://uploads.linear.app/a.png"}}}}`))
		case "bad-upload-scheme.png":
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"uploadUrl":"ftp://bucket/a.png","assetUrl":"https://uploads.linear.app/a.png"}}}}`))
		case "bad-asset-url.png":
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"uploadUrl":"https://storage.example.com/a.png","assetUrl":"://bad"}}}}`))
		case "put-403-body.png":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"fileUpload": map[string]any{
						"success": true,
						"uploadFile": map[string]any{
							"uploadUrl": storageFailSrv.URL + "/body-403",
							"assetUrl":  "https://uploads.linear.app/a.png",
						},
					},
				},
			})
		case "put-403-empty.png":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"fileUpload": map[string]any{
						"success": true,
						"uploadFile": map[string]any{
							"uploadUrl": storageFailSrv.URL + "/empty-403",
							"assetUrl":  "https://uploads.linear.app/a.png",
						},
					},
				},
			})
		case "put-conn-err.png":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"fileUpload": map[string]any{
						"success": true,
						"uploadFile": map[string]any{
							"uploadUrl": closedURL + "/closed",
							"assetUrl":  "https://uploads.linear.app/a.png",
						},
					},
				},
			})
		}
	}))
	defer linearSrv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    linearSrv.URL,
		TokenSource: StaticTokenSource{AccessToken: "tok"},
		HTTPClient:  linearSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.UploadFile(context.Background(), "   ", "image/png", []byte("x")); err == nil {
		t.Fatal("expected error for blank filename")
	}
	if _, err := client.UploadFile(context.Background(), "shot.png", "image/png", nil); err == nil {
		t.Fatal("expected error for empty data")
	}

	errCases := []struct {
		filename string
		wantErr  string
	}{
		{"gql-err.png", "upload quota exceeded"},
		{"unsuccessful.png", "fileUpload failed"},
		{"empty-upload-url.png", "empty uploadUrl"},
		{"bad-upload-scheme.png", "invalid uploadUrl"},
		{"bad-asset-url.png", "invalid assetUrl"},
		{"put-403-body.png", "SignatureDoesNotMatch"},
		{"put-403-empty.png", "upload PUT returned 403"},
		{"put-conn-err.png", "upload PUT request failed"},
	}
	for _, tc := range errCases {
		t.Run(tc.filename, func(t *testing.T) {
			_, err := client.UploadFile(context.Background(), tc.filename, "image/png", []byte("png-bytes"))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UploadFile(%q) err = %v, want substring %q", tc.filename, err, tc.wantErr)
			}
		})
	}
}
