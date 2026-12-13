package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

const (
	hatcheryAttachmentPrefix = "hatchery-demo-"
	maxForgejoPRAttachments  = 20
)

// ReplacePRAttachments removes prior Hatchery demo attachments on PR #number
// (leaving any human-uploaded attachments intact) and uploads up to
// maxForgejoPRAttachments new attachments via Forgejo's issue assets API.
func (c *ForgejoClient) ReplacePRAttachments(ctx context.Context, repo string, number int, assets []AttachmentInput) ([]Attachment, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, errors.New("forge: pull request number must be positive")
	}

	if err := c.deletePriorDemoAttachments(ctx, owner, name, number); err != nil {
		return nil, err
	}
	if len(assets) == 0 {
		return nil, nil
	}

	if len(assets) > maxForgejoPRAttachments {
		return nil, fmt.Errorf("forge: PR #%d visual bundle has %d attachments (max %d)", number, len(assets), maxForgejoPRAttachments)
	}
	uploaded := make([]Attachment, 0, len(assets))
	for _, asset := range assets {
		att, err := c.uploadPRAttachment(ctx, owner, name, number, asset)
		if err != nil {
			return nil, err
		}
		uploaded = append(uploaded, att)
	}
	return uploaded, nil
}

func (c *ForgejoClient) deletePriorDemoAttachments(ctx context.Context, owner, name string, number int) error {
	listURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/assets",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var existing []Attachment
	if err := c.doJSON(ctx, http.MethodGet, listURL, nil, &existing); err != nil {
		return fmt.Errorf("forge: list attachments for PR #%d: %w", number, err)
	}
	for _, att := range existing {
		if att.ID <= 0 || !strings.HasPrefix(att.Name, hatcheryAttachmentPrefix) {
			continue
		}
		delURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/assets/%s",
			c.baseURL, url.PathEscape(owner), url.PathEscape(name), number, strconv.FormatInt(att.ID, 10))
		if err := c.doJSON(ctx, http.MethodDelete, delURL, nil, nil); err != nil {
			return fmt.Errorf("forge: delete prior attachment %d on PR #%d: %w", att.ID, number, err)
		}
	}
	return nil
}

func (c *ForgejoClient) uploadPRAttachment(ctx context.Context, owner, name string, number int, asset AttachmentInput) (Attachment, error) {
	baseName := sanitizeAttachmentName(asset.Name)
	if baseName == "" {
		return Attachment{}, errors.New("forge: attachment name is required")
	}
	uploadName := hatcheryAttachmentPrefix + baseName

	var payload bytes.Buffer
	mw := multipart.NewWriter(&payload)
	part, err := mw.CreateFormFile("attachment", uploadName)
	if err != nil {
		return Attachment{}, fmt.Errorf("forge: create multipart field for %s: %w", baseName, err)
	}
	if _, err := part.Write(asset.Data); err != nil {
		return Attachment{}, fmt.Errorf("forge: write attachment %s: %w", baseName, err)
	}
	if err := mw.Close(); err != nil {
		return Attachment{}, fmt.Errorf("forge: finalize multipart for %s: %w", baseName, err)
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/assets?name=%s",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), number, url.QueryEscape(uploadName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &payload)
	if err != nil {
		return Attachment{}, fmt.Errorf("forge: build attachment upload request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Attachment{}, fmt.Errorf("forge: upload attachment %s to PR #%d: %w", baseName, number, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return Attachment{}, fmt.Errorf("forge: read attachment upload response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Attachment{}, fmt.Errorf("forge: upload attachment %s to PR #%d: HTTP %d: %s",
			baseName, number, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var created Attachment
	if err := json.Unmarshal(rawResp, &created); err != nil {
		return Attachment{}, fmt.Errorf("forge: decode attachment response for %s: %w", baseName, err)
	}
	created.Name = baseName
	created.DownloadURL = normalizeAttachmentURL(c.baseURL, created.DownloadURL)
	return created, nil
}

func sanitizeAttachmentName(raw string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	base := path.Base(normalized)
	if base == "" || base == "." || base == "/" || base == ".." {
		return ""
	}
	return base
}

func normalizeAttachmentURL(baseURL, downloadURL string) string {
	trimmed := strings.TrimSpace(downloadURL)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") {
		return strings.TrimRight(baseURL, "/") + trimmed
	}
	return trimmed
}
