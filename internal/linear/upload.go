package linear

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const defaultUploadContentType = "application/octet-stream"

const fileUploadMutation = `mutation FileUpload($filename: String!, $contentType: String!, $size: Int!) {
	fileUpload(filename: $filename, contentType: $contentType, size: $size) {
		success
		uploadFile {
			uploadUrl
			assetUrl
			headers {
				key
				value
			}
		}
	}
}`

type fileUploadHeader struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type fileUploadResponse struct {
	FileUpload struct {
		Success    bool `json:"success"`
		UploadFile *struct {
			UploadURL string             `json:"uploadUrl"`
			AssetURL  string             `json:"assetUrl"`
			Headers   []fileUploadHeader `json:"headers"`
		} `json:"uploadFile"`
	} `json:"fileUpload"`
}

// UploadFile persists media bytes to Linear cloud storage using Linear's two-step
// fileUpload GraphQL mutation followed by a presigned HTTP PUT, returning the permanent assetUrl.
func (c *Client) UploadFile(ctx context.Context, filename, contentType string, data []byte) (string, error) {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return "", errors.New("linear: upload filename is required")
	}
	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		contentType = defaultUploadContentType
	}
	if len(data) == 0 {
		return "", errors.New("linear: upload data must not be empty")
	}

	var gqlResp fileUploadResponse
	vars := map[string]any{
		"filename":    filename,
		"contentType": contentType,
		"size":        len(data),
	}
	if err := c.doGraphQL(ctx, fileUploadMutation, vars, &gqlResp); err != nil {
		return "", err
	}
	if !gqlResp.FileUpload.Success || gqlResp.FileUpload.UploadFile == nil {
		return "", fmt.Errorf("linear: fileUpload failed for %q", filename)
	}

	uploadURL := strings.TrimSpace(gqlResp.FileUpload.UploadFile.UploadURL)
	assetURL := strings.TrimSpace(gqlResp.FileUpload.UploadFile.AssetURL)
	if err := validatePresignedURL(uploadURL, "uploadUrl"); err != nil {
		return "", err
	}
	if err := validatePresignedURL(assetURL, "assetUrl"); err != nil {
		return "", err
	}

	if err := c.putPresignedUpload(ctx, uploadURL, contentType, gqlResp.FileUpload.UploadFile.Headers, data); err != nil {
		return "", err
	}
	return assetURL, nil
}

func validatePresignedURL(raw, field string) error {
	if raw == "" {
		return fmt.Errorf("linear: fileUpload returned empty %s", field)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("linear: fileUpload returned invalid %s %q", field, raw)
	}
	return nil
}

func (c *Client) putPresignedUpload(ctx context.Context, uploadURL, contentType string, headers []fileUploadHeader, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("linear: build upload PUT request: %w", err)
	}
	req.ContentLength = int64(len(data))

	hasContentType := false
	for _, hdr := range headers {
		k := strings.TrimSpace(hdr.Key)
		if k == "" {
			continue
		}
		if strings.EqualFold(k, "Content-Type") {
			hasContentType = true
		}
		req.Header.Set(k, hdr.Value)
	}
	if !hasContentType {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("linear: upload PUT request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(errBody))
		if msg != "" {
			return fmt.Errorf("linear: upload PUT returned %d: %s", resp.StatusCode, msg)
		}
		return fmt.Errorf("linear: upload PUT returned %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxGraphQLResponseSize))
	return nil
}
