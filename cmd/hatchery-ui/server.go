package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"hatchery/cmd/hatchery-ui/web"
	"hatchery/internal/cockpit"
)

const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 15 * time.Second
	httpIdleTimeout       = 120 * time.Second
	jsonWriteTimeout      = 15 * time.Second
)

type cockpitServerOptions struct {
	Store             *cockpit.Store
	Streams           RunStreamSubscriber
	CD                cdPromotionClient
	Auth              *authenticator
	ModelsFile        string
	Assets            fs.FS
	Now               func() time.Time
	FloorPollInterval time.Duration
	HeartbeatInterval time.Duration
}

type cockpitServer struct {
	store             *cockpit.Store
	streams           RunStreamSubscriber
	cd                cdPromotionClient
	auth              *authenticator
	modelsFile        string
	assets            fs.FS
	nowFn             func() time.Time
	floorPollInterval time.Duration
	heartbeatInterval time.Duration
}

func newCockpitServer(opts cockpitServerOptions) *cockpitServer {
	assets := opts.Assets
	if assets == nil {
		assets = web.Assets()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	auth := opts.Auth
	if auth == nil {
		auth = newAuthenticator(nil, nil, false, false)
	}
	return &cockpitServer{
		store:             opts.Store,
		streams:           opts.Streams,
		cd:                opts.CD,
		auth:              auth,
		modelsFile:        opts.ModelsFile,
		assets:            assets,
		nowFn:             nowFn,
		floorPollInterval: opts.FloorPollInterval,
		heartbeatInterval: opts.HeartbeatInterval,
	}
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      0, // Per-write deadlines via http.ResponseController keep SSE streams alive.
		IdleTimeout:       httpIdleTimeout,
	}
}

func (s *cockpitServer) now() time.Time {
	return s.nowFn().UTC()
}

func (s *cockpitServer) effectiveFloorPollInterval() time.Duration {
	if s.floorPollInterval > 0 {
		return s.floorPollInterval
	}
	return defaultFloorPollInterval
}

func (s *cockpitServer) effectiveHeartbeatInterval() time.Duration {
	if s.heartbeatInterval > 0 {
		return s.heartbeatInterval
	}
	return defaultHeartbeatInterval
}

func (s *cockpitServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)

	protected := http.NewServeMux()
	protected.HandleFunc("GET /api/v1/floor", s.handleGetFloor)
	protected.HandleFunc("GET /api/v1/runs/{id}", s.handleGetRun)
	protected.HandleFunc("GET /api/v1/stream/floor", s.handleStreamFloor)
	protected.HandleFunc("GET /api/v1/stream/runs/{id}", s.handleStreamRun)
	protected.HandleFunc("GET /api/v1/models", s.handleGetModels)
	protected.Handle("PUT /api/v1/admin/models", s.auth.requireAdmin(http.HandlerFunc(s.handlePutAdminModels)))
	protected.Handle("POST /api/v1/admin/promote", s.auth.requireAdmin(http.HandlerFunc(s.handlePostAdminPromote)))
	protected.Handle("DELETE /api/v1/admin/promote", s.auth.requireAdmin(http.HandlerFunc(s.handleDeleteAdminPromote)))
	protected.Handle("/api/", http.HandlerFunc(handleAPINotFound))
	protected.Handle("/", s.staticHandler())

	mux.Handle("/", s.auth.requireAuth(protected))
	return mux
}

func (s *cockpitServer) staticHandler() http.Handler {
	fileServer := http.FileServerFS(s.assets)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if strings.HasSuffix(strings.ToLower(r.URL.Path), ".woff2") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		rc := http.NewResponseController(w)
		setWriteDeadlineSafe(rc, time.Now().Add(jsonWriteTimeout))
		defer setWriteDeadlineSafe(rc, time.Time{})
		fileServer.ServeHTTP(w, r)
	})
}

func (s *cockpitServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSONOK(w, map[string]string{"status": "ok"})
}

func handleAPINotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSONError(w, http.StatusNotFound, "endpoint not found")
}

func (s *cockpitServer) handleGetFloor(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.loadFloor(r.Context(), cockpit.FloorFilter{
		Env:     env,
		Project: strings.TrimSpace(r.URL.Query().Get("project")),
		Query:   strings.TrimSpace(r.URL.Query().Get("q")),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSONOK(w, resp)
}

func (s *cockpitServer) handleGetRun(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	runID := strings.TrimSpace(r.PathValue("id"))
	if runID == "" {
		writeJSONError(w, http.StatusBadRequest, "run id is required")
		return
	}

	var recent []StreamRecord
	if s.streams != nil {
		recent, _ = s.streams.RecentRunEvents(r.Context(), env, runID, maxRecentFoldEvents)
	}
	envelopes := decodeStreamRecordsForRun(runID, recent)

	detail, err := s.store.RunWithEnricher(r.Context(), env, runID, func(raw *cockpit.RawRun) {
		cockpit.FoldStreamEnvelopesIntoRun(raw, envelopes)
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}

	if len(recent) > 0 {
		foldStreamEvents(&detail, recent, s.now())
	}
	writeJSONOK(w, detail)
}

func parseQueryEnv(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", cockpit.EnvProd:
		return cockpit.EnvProd, nil
	case cockpit.EnvStaging:
		return cockpit.EnvStaging, nil
	default:
		return "", cockpit.ErrInvalidEnv
	}
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, cockpit.ErrInvalidEnv), errors.Is(err, cockpit.ErrInvalidRunID):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, cockpit.ErrStagingNotConfigured), errors.Is(err, cockpit.ErrTenantNotConfigured):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, errDemoRunNotFound):
		writeJSONError(w, http.StatusNotFound, "run not found")
	default:
		writeJSONError(w, http.StatusBadGateway, "failed to query workflow runs")
	}
}

func writeJSONOK(w http.ResponseWriter, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to encode response")
		return
	}
	body = append(body, '\n')

	rc := http.NewResponseController(w)
	setWriteDeadlineSafe(rc, time.Now().Add(jsonWriteTimeout))
	defer setWriteDeadlineSafe(rc, time.Time{})

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	payload, _ := json.Marshal(map[string]string{"error": message})
	payload = append(payload, '\n')

	rc := http.NewResponseController(w)
	setWriteDeadlineSafe(rc, time.Now().Add(jsonWriteTimeout))
	defer setWriteDeadlineSafe(rc, time.Time{})

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
