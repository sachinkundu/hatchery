package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"hatchery/internal/cockpit"
)

const (
	defaultUICDSockPath = "/run/hatchery-cd.sock"
	cdStatusTimeout     = 1500 * time.Millisecond
	cdActionTimeout     = 10 * time.Second
)

type cdPromotionClient interface {
	Status(ctx context.Context) (*cockpit.PromotionStatus, error)
	ArmPromote(ctx context.Context) (*cockpit.PromotionStatus, error)
	CancelPromote(ctx context.Context) (*cockpit.PromotionStatus, error)
}

type unixCDPromotionClient struct {
	client *http.Client
}

func newUnixCDPromotionClient(sockPath string) cdPromotionClient {
	trimmed := strings.TrimSpace(sockPath)
	if trimmed == "" {
		trimmed = strings.TrimSpace(os.Getenv("HATCHERY_CD_SOCK"))
	}
	if trimmed == "" {
		trimmed = defaultUICDSockPath
	}
	return &unixCDPromotionClient{
		client: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", trimmed)
				},
			},
		},
	}
}

type cdWireStatus struct {
	Status            string     `json:"status"`
	StagingVersion    string     `json:"staging_version"`
	ProdVersion       string     `json:"prod_version"`
	StagingAhead      bool       `json:"staging_ahead"`
	PromoteState      string     `json:"promote_state"`
	PromoteReason     string     `json:"promote_reason"`
	DrainArmedAt      *time.Time `json:"drain_armed_at"`
	HeldTriggersCount int        `json:"held_triggers_count"`
	LastPromoteError  string     `json:"last_promote_error"`
	Error             string     `json:"error"`
}

func (c *unixCDPromotionClient) Status(ctx context.Context) (*cockpit.PromotionStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, cdStatusTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://cd/status", http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cd status returned HTTP %d", resp.StatusCode)
	}
	var wire cdWireStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&wire); err != nil {
		return nil, err
	}
	return wireToPromotionStatus(wire), nil
}

func (c *unixCDPromotionClient) ArmPromote(ctx context.Context) (*cockpit.PromotionStatus, error) {
	if err := c.postCDAction(ctx, "/promote-prod", []byte(`{"drain":true}`)); err != nil {
		return nil, err
	}
	return c.Status(ctx)
}

func (c *unixCDPromotionClient) CancelPromote(ctx context.Context) (*cockpit.PromotionStatus, error) {
	if err := c.postCDAction(ctx, "/cancel-promote", nil); err != nil {
		return nil, err
	}
	return c.Status(ctx)
}

func (c *unixCDPromotionClient) postCDAction(ctx context.Context, path string, payload []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, cdActionTimeout)
	defer cancel()

	var body io.Reader = http.NoBody
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://cd"+path, body)
	if err != nil {
		return err
	}
	if len(payload) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("contact hatchery-cd daemon: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode != http.StatusOK {
		var errPayload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errPayload) == nil && strings.TrimSpace(errPayload.Error) != "" {
			return errors.New(strings.TrimSpace(errPayload.Error))
		}
		return fmt.Errorf("hatchery-cd returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func wireToPromotionStatus(wire cdWireStatus) *cockpit.PromotionStatus {
	st := cmp.Or(strings.ToLower(strings.TrimSpace(wire.PromoteState)), "idle")
	return &cockpit.PromotionStatus{
		StagingVersion:    strings.TrimSpace(wire.StagingVersion),
		ProdVersion:       strings.TrimSpace(wire.ProdVersion),
		StagingShortSHA:   shortVersionSHA(wire.StagingVersion),
		ProdShortSHA:      shortVersionSHA(wire.ProdVersion),
		StagingAhead:      wire.StagingAhead,
		State:             st,
		Reason:            strings.TrimSpace(wire.PromoteReason),
		DrainArmedAt:      wire.DrainArmedAt,
		HeldTriggersCount: wire.HeldTriggersCount,
		LastError:         strings.TrimSpace(wire.LastPromoteError),
	}
}

func shortVersionSHA(version string) string {
	sha, _, _ := strings.Cut(strings.TrimSpace(version), " ")
	if len(sha) >= 7 {
		return sha[:7]
	}
	return sha
}

func (s *cockpitServer) hydrateFloorPromotion(ctx context.Context, resp *cockpit.FloorResponse) {
	if resp == nil || s.cd == nil {
		return
	}
	promo, err := s.cd.Status(ctx)
	if err != nil || promo == nil {
		return
	}
	copyPromo := *promo
	if id, ok := identityFromContext(ctx); ok && id.IsAdmin {
		copyPromo.CanManage = true
	}
	resp.Promotion = &copyPromo
}

func (s *cockpitServer) handlePostAdminPromote(w http.ResponseWriter, r *http.Request) {
	if s.cd == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "promotion daemon is not configured")
		return
	}
	promo, err := s.cd.ArmPromote(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if promo == nil {
		promo = &cockpit.PromotionStatus{State: "draining"}
	}
	promo.CanManage = true
	writeJSONOK(w, promo)
}

func (s *cockpitServer) handleDeleteAdminPromote(w http.ResponseWriter, r *http.Request) {
	if s.cd == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "promotion daemon is not configured")
		return
	}
	promo, err := s.cd.CancelPromote(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if promo == nil {
		promo = &cockpit.PromotionStatus{State: "idle"}
	}
	promo.CanManage = true
	writeJSONOK(w, promo)
}
