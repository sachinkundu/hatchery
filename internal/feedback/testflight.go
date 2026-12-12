package feedback

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultASCBaseURL is the production Apple App Store Connect REST API base URL.
	DefaultASCBaseURL = "https://api.appstoreconnect.apple.com"

	// ASCEventWebhookPingCreated is Apple's webhook connectivity ping event type.
	ASCEventWebhookPingCreated = "WEBHOOK_PING_CREATED"
	// ASCEventScreenshotCreated is Apple's TestFlight screenshot feedback webhook event type.
	ASCEventScreenshotCreated = "BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED"
	// ASCEventCrashCreated is Apple's TestFlight crash feedback webhook event type.
	ASCEventCrashCreated = "BETA_FEEDBACK_CRASH_SUBMISSION_CREATED"

	ascJWTAudience        = "appstoreconnect-v1"
	ascJWTClockSkew       = 10 * time.Second
	ascJWTLifetime        = 900 * time.Second
	ascJWTRefreshLeadTime = 120 * time.Second
	maxASCAPIResponseSize = 4 << 20
)

// VerifyAppStoreConnectSignature verifies Apple's X-Apple-Signature HMAC-SHA256 header
// (hmacsha256=<hex>) in constant time, failing closed on empty body, secret, or signature.
func VerifyAppStoreConnectSignature(body []byte, sigHeader string, secret []byte) bool {
	return verifyHMACSHA256(body, sigHeader, secret)
}

type ascResourceIdentifier struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type ascSingleRelationship struct {
	Data *ascResourceIdentifier `json:"data,omitempty"`
}

type ascWebhookEnvelope struct {
	Data *struct {
		Type       string `json:"type"`
		ID         string `json:"id"`
		Attributes struct {
			EventType string `json:"eventType"`
		} `json:"attributes"`
		Relationships struct {
			Instance *ascSingleRelationship `json:"instance,omitempty"`
			Resource *ascSingleRelationship `json:"resource,omitempty"`
		} `json:"relationships"`
	} `json:"data"`
}

// ParseAppStoreConnectWebhook classifies a verified App Store Connect webhook JSON payload
// into ActionPing, ActionTrigger (KindScreenshot or KindCrash), or ActionIgnore.
func ParseAppStoreConnectWebhook(project string, body []byte, now time.Time) (ClassifiedWebhook, error) {
	var env ascWebhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ClassifiedWebhook{}, fmt.Errorf("feedback: decode app store connect webhook: %w", err)
	}
	if env.Data == nil {
		return ClassifiedWebhook{}, errors.New("feedback: app store connect webhook missing data object")
	}
	dataType := strings.TrimSpace(env.Data.Type)
	attrEventType := strings.TrimSpace(env.Data.Attributes.EventType)
	if dataType == "" && attrEventType == "" {
		return ClassifiedWebhook{}, errors.New("feedback: app store connect webhook missing event type")
	}
	if now.IsZero() {
		now = time.Now()
	}

	action, kind, directType, eventType := classifyASCWebhookType(dataType, attrEventType)
	switch action {
	case ActionPing:
		return ClassifiedWebhook{
			Action: ActionPing,
			Reason: "app store connect webhook ping",
		}, nil
	case ActionIgnore:
		return ClassifiedWebhook{
			Action: ActionIgnore,
			Reason: fmt.Sprintf("unsupported app store connect event %q", eventType),
		}, nil
	default:
		subID := extractASCSubmissionID(env, directType)
		if subID == "" {
			return ClassifiedWebhook{}, fmt.Errorf("feedback: app store connect %s event missing submission id", kind)
		}
		return ClassifiedWebhook{
			Action: ActionTrigger,
			Reason: "app store connect testflight " + kind + " submission",
			Trigger: &TriggerPayload{
				Project:      strings.TrimSpace(project),
				Source:       SourceTestFlight,
				SubmissionID: subID,
				EventID:      strings.TrimSpace(env.Data.ID),
				EventType:    eventType,
				Kind:         kind,
				ReceivedAt:   now.UTC().Format(time.RFC3339),
			},
		}, nil
	}
}

func classifyASCWebhookType(dataType, attrEventType string) (action, kind, directType, eventType string) {
	eventType = attrEventType
	if eventType == "" {
		eventType = dataType
	}
	switch {
	case dataType == "webhookPingCreated" || dataType == "webhookPings" || attrEventType == ASCEventWebhookPingCreated:
		return ActionPing, "", "", eventType
	case dataType == "betaFeedbackScreenshotSubmissionCreated" ||
		dataType == "betaFeedbackScreenshotSubmissions" ||
		attrEventType == ASCEventScreenshotCreated:
		return ActionTrigger, KindScreenshot, "betaFeedbackScreenshotSubmissions", eventType
	case dataType == "betaFeedbackCrashSubmissionCreated" ||
		dataType == "betaFeedbackCrashSubmissions" ||
		attrEventType == ASCEventCrashCreated:
		return ActionTrigger, KindCrash, "betaFeedbackCrashSubmissions", eventType
	default:
		return ActionIgnore, "", "", eventType
	}
}

func extractASCSubmissionID(env ascWebhookEnvelope, directResourceType string) string {
	if env.Data == nil {
		return ""
	}
	if inst := env.Data.Relationships.Instance; inst != nil && inst.Data != nil {
		if id := strings.TrimSpace(inst.Data.ID); id != "" {
			return id
		}
	}
	if res := env.Data.Relationships.Resource; res != nil && res.Data != nil {
		if id := strings.TrimSpace(res.Data.ID); id != "" {
			return id
		}
	}
	if strings.TrimSpace(env.Data.Type) == directResourceType {
		return strings.TrimSpace(env.Data.ID)
	}
	return ""
}

// ASCAuthConfig configures App Store Connect REST API ES256 JWT authentication.
type ASCAuthConfig struct {
	IssuerID   string
	KeyID      string
	PrivateKey string
	Now        func() time.Time
}

// ASCTokenSource mints and caches short-lived ES256 JWTs for App Store Connect REST API v1.
type ASCTokenSource struct {
	issuerID   string
	keyID      string
	privateKey *ecdsa.PrivateKey
	now        func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

// NewASCTokenSource parses a raw PEM or single-line base64-encoded PKCS#8 ECDSA P-256
// private key (.p8) and returns a thread-safe ES256 JWT token source.
func NewASCTokenSource(cfg ASCAuthConfig) (*ASCTokenSource, error) {
	issuerID := strings.TrimSpace(cfg.IssuerID)
	keyID := strings.TrimSpace(cfg.KeyID)
	if issuerID == "" || keyID == "" {
		return nil, errors.New("feedback: asc issuer_id and key_id are required")
	}
	ecKey, err := parseASCECDSAPrivateKey(cfg.PrivateKey)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ASCTokenSource{
		issuerID:   issuerID,
		keyID:      keyID,
		privateKey: ecKey,
		now:        nowFn,
	}, nil
}

// Token returns a valid ES256 JWT, reusing the cached token until 120s before expiry.
func (s *ASCTokenSource) Token() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Add(ascJWTRefreshLeadTime).Before(s.expiresAt) {
		return s.token, nil
	}

	jwt, exp, err := s.mintJWT(now)
	if err != nil {
		return "", err
	}
	s.token = jwt
	s.expiresAt = exp
	return jwt, nil
}

// Invalidate clears the cached JWT so the next Token call signs a fresh token.
func (s *ASCTokenSource) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = ""
	s.expiresAt = time.Time{}
}

type ascJWTHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

type ascJWTClaims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Aud string `json:"aud"`
}

func (s *ASCTokenSource) mintJWT(now time.Time) (string, time.Time, error) {
	headerBytes, err := json.Marshal(ascJWTHeader{
		Alg: "ES256",
		Kid: s.keyID,
		Typ: "JWT",
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("feedback: marshal asc jwt header: %w", err)
	}
	iat := now.Add(-ascJWTClockSkew).Unix()
	exp := now.Add(ascJWTLifetime).Unix()
	claimsBytes, err := json.Marshal(ascJWTClaims{
		Iss: s.issuerID,
		Iat: iat,
		Exp: exp,
		Aud: ascJWTAudience,
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("feedback: marshal asc jwt claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))

	r, sigS, err := ecdsa.Sign(rand.Reader, s.privateKey, digest[:])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("feedback: sign asc jwt: %w", err)
	}
	var rawSig [64]byte
	r.FillBytes(rawSig[:32])
	sigS.FillBytes(rawSig[32:])

	token := signingInput + "." + base64.RawURLEncoding.EncodeToString(rawSig[:])
	return token, time.Unix(exp, 0), nil
}

func parseASCECDSAPrivateKey(raw string) (*ecdsa.PrivateKey, error) {
	der, err := decodeASCPrivateKeyDER(raw)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		if ecKey, ecErr := x509.ParseECPrivateKey(der); ecErr == nil {
			parsed = ecKey
		} else {
			return nil, fmt.Errorf("feedback: parse asc pkcs8 private key: %w", err)
		}
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || ecKey.Curve != elliptic.P256() {
		return nil, errors.New("feedback: asc private key must be an ECDSA P-256 key")
	}
	return ecKey, nil
}

func decodeASCPrivateKeyDER(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("feedback: asc private_key is required")
	}
	normalized := trimmed
	if strings.Contains(normalized, "-----BEGIN") && !strings.Contains(normalized, "\n") {
		normalized = strings.ReplaceAll(normalized, `\n`, "\n")
	}
	if block, _ := pem.Decode([]byte(normalized)); block != nil {
		return block.Bytes, nil
	}

	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, trimmed)
	decoded, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(compact)
		if err != nil {
			return nil, errors.New("feedback: asc private_key is neither valid PEM nor base64-encoded PEM")
		}
	}
	if block, _ := pem.Decode(decoded); block != nil {
		return block.Bytes, nil
	}
	return decoded, nil
}

// TestFlightConfig configures the App Store Connect TestFlight feedback Source adapter.
type TestFlightConfig struct {
	BaseURL            string
	TokenSource        *ASCTokenSource
	HTTPClient         *http.Client
	MediaHTTPClient    *http.Client
	MaxScreenshots     int
	MaxScreenshotBytes int64
}

// TestFlightSource hydrates TestFlight screenshot and crash feedback submissions via
// App Store Connect REST API v1 and manages App Store Connect webhook registrations.
type TestFlightSource struct {
	baseURL            string
	tokenSource        *ASCTokenSource
	httpClient         *http.Client
	mediaHTTPClient    *http.Client
	maxScreenshots     int
	maxScreenshotBytes int64
}

// NewTestFlightSource validates cfg and returns a TestFlightSource adapter.
func NewTestFlightSource(cfg TestFlightConfig) (*TestFlightSource, error) {
	if cfg.TokenSource == nil {
		return nil, errors.New("feedback: testflight token source is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultASCBaseURL
	}
	if _, err := validateHTTPURL(baseURL); err != nil {
		return nil, fmt.Errorf("feedback: invalid asc base url: %w", err)
	}
	apiClient := cfg.HTTPClient
	if apiClient == nil {
		apiClient = &http.Client{Timeout: 30 * time.Second}
	}
	mediaClient := cfg.MediaHTTPClient
	if mediaClient == nil {
		mediaClient = &http.Client{Timeout: 60 * time.Second}
	}
	maxShots := cfg.MaxScreenshots
	if maxShots <= 0 {
		maxShots = DefaultMaxScreenshots
	}
	maxShotBytes := cfg.MaxScreenshotBytes
	if maxShotBytes <= 0 {
		maxShotBytes = DefaultMaxScreenshotBytes
	}
	return &TestFlightSource{
		baseURL:            baseURL,
		tokenSource:        cfg.TokenSource,
		httpClient:         apiClient,
		mediaHTTPClient:    mediaClient,
		maxScreenshots:     maxShots,
		maxScreenshotBytes: maxShotBytes,
	}, nil
}

// Name returns SourceTestFlight ("testflight").
func (s *TestFlightSource) Name() string {
	return SourceTestFlight
}

type ascImageAsset struct {
	URL            string `json:"url"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	ExpirationDate string `json:"expirationDate"`
}

type ascFeedbackAttributes struct {
	CreatedDate             string          `json:"createdDate"`
	Comment                 string          `json:"comment"`
	Email                   string          `json:"email"`
	DeviceModel             string          `json:"deviceModel"`
	OSVersion               string          `json:"osVersion"`
	Locale                  string          `json:"locale"`
	TimeZone                string          `json:"timeZone"`
	ConnectionType          string          `json:"connectionType"`
	BatteryPercentage       *int            `json:"batteryPercentage"`
	AppUptimeInMilliseconds *int64          `json:"appUptimeInMilliseconds"`
	DiskBytesAvailable      *int64          `json:"diskBytesAvailable"`
	ScreenWidthInPoints     *int            `json:"screenWidthInPoints"`
	ScreenHeightInPoints    *int            `json:"screenHeightInPoints"`
	Architecture            string          `json:"architecture"`
	AppPlatform             string          `json:"appPlatform"`
	DevicePlatform          string          `json:"devicePlatform"`
	DeviceFamily            string          `json:"deviceFamily"`
	PairedAppleWatch        string          `json:"pairedAppleWatch"`
	BuildBundleID           string          `json:"buildBundleId"`
	Screenshots             []ascImageAsset `json:"screenshots"`
}

type ascIncludedResource struct {
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	Attributes    json.RawMessage `json:"attributes"`
	Relationships struct {
		PreReleaseVersion *ascSingleRelationship `json:"preReleaseVersion,omitempty"`
	} `json:"relationships"`
}

type ascFeedbackResponse struct {
	Data struct {
		ID            string                `json:"id"`
		Type          string                `json:"type"`
		Attributes    ascFeedbackAttributes `json:"attributes"`
		Relationships struct {
			Build  *ascSingleRelationship `json:"build,omitempty"`
			Tester *ascSingleRelationship `json:"tester,omitempty"`
		} `json:"relationships"`
	} `json:"data"`
	Included []ascIncludedResource `json:"included"`
}

// FetchSubmission hydrates a TestFlight screenshot or crash feedback submission from
// App Store Connect REST API v1, downloading any expiring screenshot URLs immediately.
func (s *TestFlightSource) FetchSubmission(ctx context.Context, trig TriggerPayload) (Submission, error) {
	subID, err := sanitizeASCResourceID(trig.SubmissionID, "submission_id")
	if err != nil {
		return Submission{}, err
	}
	isCrash := strings.EqualFold(strings.TrimSpace(trig.Kind), KindCrash)
	kind := KindScreenshot
	endpoint := "betaFeedbackScreenshotSubmissions"
	if isCrash {
		kind = KindCrash
		endpoint = "betaFeedbackCrashSubmissions"
	}

	fbResp, err := s.fetchFeedbackWithIncludeFallback(ctx, endpoint, subID)
	if err != nil {
		return Submission{}, err
	}
	sub := mapASCSubmission(subID, kind, fbResp)

	if len(fbResp.Data.Attributes.Screenshots) > 0 {
		shots, dlErr := s.downloadASCScreenshots(ctx, fbResp.Data.Attributes.Screenshots)
		if dlErr != nil {
			return Submission{}, dlErr
		}
		sub.Screenshots = shots
	}

	if isCrash {
		crashLog, logErr := s.fetchASCCrashLog(ctx, subID)
		if logErr != nil {
			return Submission{}, logErr
		}
		sub.CrashLog = crashLog
	}
	return sub, nil
}

func (s *TestFlightSource) fetchFeedbackWithIncludeFallback(
	ctx context.Context,
	endpoint, subID string,
) (ascFeedbackResponse, error) {
	escapedID := url.PathEscape(subID)
	primaryPath := fmt.Sprintf("/v1/%s/%s?include=build,build.preReleaseVersion,tester", endpoint, escapedID)
	status, raw, err := s.doASCRequest(ctx, http.MethodGet, primaryPath, nil)
	if err != nil {
		return ascFeedbackResponse{}, err
	}
	if status == http.StatusBadRequest {
		fallbackPath := fmt.Sprintf("/v1/%s/%s?include=build,tester", endpoint, escapedID)
		status, raw, err = s.doASCRequest(ctx, http.MethodGet, fallbackPath, nil)
		if err != nil {
			return ascFeedbackResponse{}, err
		}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return ascFeedbackResponse{}, formatASCAPIError("fetch "+endpoint, status, raw)
	}
	var parsed ascFeedbackResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ascFeedbackResponse{}, fmt.Errorf("feedback: decode %s response: %w", endpoint, err)
	}
	return parsed, nil
}

func (s *TestFlightSource) fetchASCCrashLog(ctx context.Context, subID string) (string, error) {
	path := fmt.Sprintf("/v1/betaFeedbackCrashSubmissions/%s/crashLog?fields[betaCrashLogs]=logText", url.PathEscape(subID))
	status, raw, err := s.doASCRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return "", formatASCAPIError("fetch crashLog", status, raw)
	}
	var parsed struct {
		Data *struct {
			Attributes struct {
				LogText string `json:"logText"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("feedback: decode crashLog response: %w", err)
	}
	if parsed.Data == nil {
		return "", nil
	}
	return truncateUTF8Bytes(parsed.Data.Attributes.LogText, DefaultMaxCrashLogBytes), nil
}

func (s *TestFlightSource) downloadASCScreenshots(
	ctx context.Context,
	assets []ascImageAsset,
) ([]ScreenshotAsset, error) {
	out := make([]ScreenshotAsset, 0, min(len(assets), s.maxScreenshots))
	for _, asset := range assets {
		if len(out) >= s.maxScreenshots {
			break
		}
		rawURL := strings.TrimSpace(asset.URL)
		if rawURL == "" {
			continue
		}
		data, headerCT, urlPath, err := downloadScreenshotURL(ctx, s.mediaHTTPClient, rawURL, s.maxScreenshotBytes)
		if err != nil {
			return nil, err
		}
		idx := len(out)
		contentType, ext := inferImageContentTypeAndExt("", headerCT, urlPath, data)
		out = append(out, ScreenshotAsset{
			Filename:    fmt.Sprintf("screenshot-%d%s", idx+1, ext),
			ContentType: contentType,
			Width:       asset.Width,
			Height:      asset.Height,
			Data:        data,
		})
	}
	return out, nil
}

func mapASCSubmission(subID, kind string, resp ascFeedbackResponse) Submission {
	attr := resp.Data.Attributes
	sub := Submission{
		Source:         SourceTestFlight,
		SubmissionID:   subID,
		Kind:           kind,
		SubmittedAt:    strings.TrimSpace(attr.CreatedDate),
		Comment:        attr.Comment,
		DeviceModel:    strings.TrimSpace(attr.DeviceModel),
		OSVersion:      strings.TrimSpace(attr.OSVersion),
		Locale:         strings.TrimSpace(attr.Locale),
		Timezone:       strings.TrimSpace(attr.TimeZone),
		ConnectionType: strings.TrimSpace(attr.ConnectionType),
		BatteryPct:     attr.BatteryPercentage,
		AppUptimeMs:    attr.AppUptimeInMilliseconds,
		DiskBytesLeft:  attr.DiskBytesAvailable,
		ScreenWidth:    attr.ScreenWidthInPoints,
		ScreenHeight:   attr.ScreenHeightInPoints,
		TesterEmail:    strings.TrimSpace(attr.Email),
		Metadata:       extractASCOptionalMetadata(attr),
	}
	applyASCIncludedResources(&sub, resp)
	return sub
}

func extractASCOptionalMetadata(attr ascFeedbackAttributes) map[string]string {
	pairs := [][2]string{
		{"architecture", strings.TrimSpace(attr.Architecture)},
		{"app_platform", strings.TrimSpace(attr.AppPlatform)},
		{"device_platform", strings.TrimSpace(attr.DevicePlatform)},
		{"device_family", strings.TrimSpace(attr.DeviceFamily)},
		{"paired_apple_watch", strings.TrimSpace(attr.PairedAppleWatch)},
		{"build_bundle_id", strings.TrimSpace(attr.BuildBundleID)},
	}
	var meta map[string]string
	for _, kv := range pairs {
		if kv[1] == "" {
			continue
		}
		if meta == nil {
			meta = make(map[string]string)
		}
		meta[kv[0]] = kv[1]
	}
	return meta
}

func applyASCIncludedResources(sub *Submission, resp ascFeedbackResponse) {
	if len(resp.Included) == 0 {
		return
	}
	wantBuildID := relationshipID(resp.Data.Relationships.Build)
	wantTesterID := relationshipID(resp.Data.Relationships.Tester)
	var wantPreRelID string

	if buildRes, ok := findASCIncluded(resp.Included, "builds", wantBuildID); ok {
		var buildAttr struct {
			Version      string `json:"version"`
			UploadedDate string `json:"uploadedDate"`
		}
		if json.Unmarshal(buildRes.Attributes, &buildAttr) == nil {
			sub.BuildNumber = strings.TrimSpace(buildAttr.Version)
			sub.BuildUploaded = strings.TrimSpace(buildAttr.UploadedDate)
		}
		wantPreRelID = relationshipID(buildRes.Relationships.PreReleaseVersion)
	}
	if preRes, ok := findASCIncluded(resp.Included, "preReleaseVersions", wantPreRelID); ok {
		var preAttr struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(preRes.Attributes, &preAttr) == nil {
			sub.AppVersion = strings.TrimSpace(preAttr.Version)
		}
	}
	if testerRes, ok := findASCIncluded(resp.Included, "betaTesters", wantTesterID); ok {
		var testerAttr struct {
			Email     string `json:"email"`
			FirstName string `json:"firstName"`
			LastName  string `json:"lastName"`
		}
		if json.Unmarshal(testerRes.Attributes, &testerAttr) == nil {
			if sub.TesterEmail == "" {
				sub.TesterEmail = strings.TrimSpace(testerAttr.Email)
			}
			fullName := strings.TrimSpace(strings.TrimSpace(testerAttr.FirstName) + " " + strings.TrimSpace(testerAttr.LastName))
			sub.TesterName = fullName
		}
	}
}

func relationshipID(rel *ascSingleRelationship) string {
	if rel == nil || rel.Data == nil {
		return ""
	}
	return strings.TrimSpace(rel.Data.ID)
}

func findASCIncluded(included []ascIncludedResource, resType, wantID string) (ascIncludedResource, bool) {
	var fallback *ascIncludedResource
	for i := range included {
		item := &included[i]
		if strings.TrimSpace(item.Type) != resType {
			continue
		}
		if wantID != "" && strings.TrimSpace(item.ID) == wantID {
			return *item, true
		}
		if fallback == nil {
			fallback = item
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return ascIncludedResource{}, false
}

// EnsureWebhook idempotently creates or updates an App Store Connect webhook subscription
// for TestFlight screenshot and crash feedback submissions on appID.
func (s *TestFlightSource) EnsureWebhook(
	ctx context.Context,
	appID, name, webhookURL, secret string,
) (webhookID string, created bool, err error) {
	cleanAppID, err := sanitizeASCResourceID(appID, "app_id")
	if err != nil {
		return "", false, err
	}
	cleanName := strings.TrimSpace(name)
	cleanSecret := strings.TrimSpace(secret)
	if cleanName == "" || cleanSecret == "" {
		return "", false, errors.New("feedback: webhook name and secret are required")
	}
	parsedURL, err := validateHTTPURL(webhookURL)
	if err != nil {
		return "", false, fmt.Errorf("feedback: invalid webhook url: %w", err)
	}
	cleanURL := parsedURL.String()

	existingID, err := s.findExistingASCWebhook(ctx, cleanAppID, cleanName, cleanURL)
	if err != nil {
		return "", false, err
	}
	eventTypes := []string{ASCEventScreenshotCreated, ASCEventCrashCreated}
	if existingID == "" {
		newID, createErr := s.createASCWebhook(ctx, cleanAppID, cleanName, cleanURL, cleanSecret, eventTypes)
		if createErr != nil {
			return "", false, createErr
		}
		return newID, true, nil
	}
	updatedID, updateErr := s.updateASCWebhook(ctx, existingID, cleanName, cleanURL, cleanSecret, eventTypes)
	if updateErr != nil {
		return "", false, updateErr
	}
	return updatedID, false, nil
}

func (s *TestFlightSource) findExistingASCWebhook(
	ctx context.Context,
	appID, name, webhookURL string,
) (string, error) {
	listPath := fmt.Sprintf("/v1/apps/%s/webhooks", url.PathEscape(appID))
	status, raw, err := s.doASCRequest(ctx, http.MethodGet, listPath, nil)
	if err != nil {
		return "", err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return "", formatASCAPIError("list app webhooks", status, raw)
	}
	var listResp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
				URL  string `json:"url"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return "", fmt.Errorf("feedback: decode app webhooks list: %w", err)
	}
	var nameMatchID string
	for _, item := range listResp.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if strings.TrimSpace(item.Attributes.URL) == webhookURL {
			return id, nil
		}
		if nameMatchID == "" && strings.EqualFold(strings.TrimSpace(item.Attributes.Name), name) {
			nameMatchID = id
		}
	}
	return nameMatchID, nil
}

func (s *TestFlightSource) createASCWebhook(
	ctx context.Context,
	appID, name, webhookURL, secret string,
	eventTypes []string,
) (string, error) {
	reqBody := map[string]any{
		"data": map[string]any{
			"type": "webhooks",
			"attributes": map[string]any{
				"enabled":    true,
				"eventTypes": eventTypes,
				"name":       name,
				"secret":     secret,
				"url":        webhookURL,
			},
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{
						"type": "apps",
						"id":   appID,
					},
				},
			},
		},
	}
	status, raw, err := s.doASCJSONRequest(ctx, http.MethodPost, "/v1/webhooks", reqBody)
	if err != nil {
		return "", err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return "", formatASCAPIError("create webhook", status, raw)
	}
	return parseASCResourceDataID(raw, "create webhook")
}

func (s *TestFlightSource) updateASCWebhook(
	ctx context.Context,
	webhookID, name, webhookURL, secret string,
	eventTypes []string,
) (string, error) {
	reqBody := map[string]any{
		"data": map[string]any{
			"type": "webhooks",
			"id":   webhookID,
			"attributes": map[string]any{
				"enabled":    true,
				"eventTypes": eventTypes,
				"name":       name,
				"secret":     secret,
				"url":        webhookURL,
			},
		},
	}
	patchPath := fmt.Sprintf("/v1/webhooks/%s", url.PathEscape(webhookID))
	status, raw, err := s.doASCJSONRequest(ctx, http.MethodPatch, patchPath, reqBody)
	if err != nil {
		return "", err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return "", formatASCAPIError("update webhook", status, raw)
	}
	if id, idErr := parseASCResourceDataID(raw, "update webhook"); idErr == nil && id != "" {
		return id, nil
	}
	return webhookID, nil
}

// SendWebhookPing triggers an App Store Connect connectivity ping (POST /v1/webhookPings)
// for the given webhookID.
func (s *TestFlightSource) SendWebhookPing(ctx context.Context, webhookID string) error {
	cleanID, err := sanitizeASCResourceID(webhookID, "webhook_id")
	if err != nil {
		return err
	}
	reqBody := map[string]any{
		"data": map[string]any{
			"type": "webhookPings",
			"relationships": map[string]any{
				"webhook": map[string]any{
					"data": map[string]string{
						"type": "webhooks",
						"id":   cleanID,
					},
				},
			},
		},
	}
	status, raw, err := s.doASCJSONRequest(ctx, http.MethodPost, "/v1/webhookPings", reqBody)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return formatASCAPIError("send webhook ping", status, raw)
	}
	return nil
}

func (s *TestFlightSource) doASCJSONRequest(
	ctx context.Context,
	method, path string,
	payload any,
) (int, []byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("feedback: marshal asc request body: %w", err)
	}
	return s.doASCRequest(ctx, method, path, encoded)
}

func (s *TestFlightSource) doASCRequest(
	ctx context.Context,
	method, path string,
	body []byte,
) (int, []byte, error) {
	jwt, err := s.tokenSource.Token()
	if err != nil {
		return 0, nil, err
	}
	var bodyReader io.Reader = http.NoBody
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("feedback: build asc %s %s request: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("feedback: asc %s %s request failed: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		s.tokenSource.Invalidate()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxASCAPIResponseSize))
	if err != nil {
		return 0, nil, fmt.Errorf("feedback: read asc %s %s response: %w", method, path, err)
	}
	return resp.StatusCode, raw, nil
}

func sanitizeASCResourceID(raw, fieldName string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", fmt.Errorf("feedback: asc %s is required", fieldName)
	}
	if strings.ContainsAny(clean, `/\`) || strings.Contains(clean, "..") {
		return "", fmt.Errorf("feedback: invalid asc %s %q", fieldName, clean)
	}
	return clean, nil
}

func parseASCResourceDataID(raw []byte, op string) (string, error) {
	var parsed struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("feedback: decode %s response: %w", op, err)
	}
	id := strings.TrimSpace(parsed.Data.ID)
	if id == "" {
		return "", fmt.Errorf("feedback: %s response missing data.id", op)
	}
	return id, nil
}

func formatASCAPIError(op string, status int, raw []byte) error {
	snippet := strings.TrimSpace(truncateUTF8Bytes(string(raw), 512))
	if snippet == "" {
		return fmt.Errorf("feedback: asc %s returned HTTP %d", op, status)
	}
	return fmt.Errorf("feedback: asc %s returned HTTP %d: %s", op, status, snippet)
}
