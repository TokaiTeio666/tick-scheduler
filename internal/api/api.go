// Package api implements the scheduler HTTP API (management API, probes and
// /metrics). Any scheduler replica can serve it; the database is the source
// of truth, so leadership is not required.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
	"github.com/TokaiTeio666/tick-scheduler/internal/schedule"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

// Server is the HTTP API server.
type Server struct {
	store          *postgres.Store
	logger         *slog.Logger
	metricsHandler http.Handler
	mux            *http.ServeMux
}

// New builds the HTTP API server.
func New(store *postgres.Store, logger *slog.Logger, metricsHandler http.Handler) *Server {
	s := &Server{store: store, logger: logger, metricsHandler: metricsHandler, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/schedules", s.handleCreateSchedule)
	s.mux.HandleFunc("GET /v1/schedules/{id}", s.handleGetSchedule)
	s.mux.HandleFunc("POST /v1/schedules/{id}/pause", s.handlePauseSchedule)
	s.mux.HandleFunc("POST /v1/schedules/{id}/cancel", s.handleCancelSchedule)
	s.mux.HandleFunc("GET /v1/executions", s.handleListExecutions)
	s.mux.HandleFunc("GET /v1/executions/{id}", s.handleGetExecution)
	s.mux.HandleFunc("GET /v1/executions/{id}/audit", s.handleGetAudit)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.Handle("GET /metrics", metricsHandler)
	return s
}

// Handler returns the http.Handler.
func (s *Server) Handler() http.Handler { return s.mux }

type callbackSpec struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

type backoffSpec struct {
	BaseMS *int64 `json:"base_ms"`
	MaxMS  *int64 `json:"max_ms"`
}

type createScheduleRequest struct {
	Name           string       `json:"name"`
	Kind           string       `json:"kind"`
	Timezone       string       `json:"timezone"`
	CronExpr       string       `json:"cron_expr"`
	RunAt          *time.Time   `json:"run_at"`
	Callback       callbackSpec `json:"callback"`
	TimeoutMS      *int         `json:"timeout_ms"`
	MaxAttempts    *int         `json:"max_attempts"`
	Backoff        *backoffSpec `json:"backoff"`
	IdempotencyKey string       `json:"idempotency_key"`
}

type errorBody struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var req createScheduleRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	in, err := buildCreateInput(&req, time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if k := strings.TrimSpace(r.Header.Get("Idempotency-Key")); k != "" {
		in.IdempotencyKey = k
	}
	sched, replayed, err := s.store.CreateSchedule(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		writeJSON(w, http.StatusOK, sched)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/v1/schedules/%d", sched.ID))
	writeJSON(w, http.StatusCreated, sched)
}

func buildCreateInput(req *createScheduleRequest, now time.Time) (postgres.CreateScheduleInput, error) {
	var in postgres.CreateScheduleInput
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 200 {
		return in, errors.New("name is required and must be <= 200 chars")
	}
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	if req.Kind != domain.KindOnce && req.Kind != domain.KindCron {
		return in, errors.New("kind must be 'once' or 'cron'")
	}
	req.Timezone = strings.TrimSpace(req.Timezone)
	if req.Timezone == "" {
		req.Timezone = "UTC"
	}
	if _, err := schedule.LoadLocation(req.Timezone); err != nil {
		return in, err
	}
	req.Callback.Method = strings.ToUpper(strings.TrimSpace(req.Callback.Method))
	if req.Callback.Method == "" {
		req.Callback.Method = http.MethodPost
	}
	switch req.Callback.Method {
	case http.MethodPost, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return in, fmt.Errorf("callback.method %q is not allowed", req.Callback.Method)
	}
	u, err := url.Parse(req.Callback.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return in, errors.New("callback.url must be an absolute http(s) URL")
	}

	in.Name = req.Name
	in.Kind = req.Kind
	in.Timezone = req.Timezone
	in.CallbackMethod = req.Callback.Method
	in.CallbackURL = req.Callback.URL
	in.CallbackHeaders = req.Callback.Headers
	if len(req.Callback.Body) > 0 && string(req.Callback.Body) != "null" {
		if !json.Valid(req.Callback.Body) {
			return in, errors.New("callback.body must be valid JSON")
		}
		in.CallbackBody = req.Callback.Body
	}

	in.TimeoutMS = 30000
	if req.TimeoutMS != nil {
		in.TimeoutMS = *req.TimeoutMS
	}
	if in.TimeoutMS <= 0 || in.TimeoutMS > 24*3600*1000 {
		return in, errors.New("timeout_ms must be in (0, 86400000]")
	}
	in.MaxAttempts = 3
	if req.MaxAttempts != nil {
		in.MaxAttempts = *req.MaxAttempts
	}
	if in.MaxAttempts < 1 || in.MaxAttempts > 100 {
		return in, errors.New("max_attempts must be in [1, 100]")
	}
	in.BackoffBaseMS = 1000
	in.BackoffMaxMS = 60000
	if req.Backoff != nil {
		if req.Backoff.BaseMS != nil {
			in.BackoffBaseMS = *req.Backoff.BaseMS
		}
		if req.Backoff.MaxMS != nil {
			in.BackoffMaxMS = *req.Backoff.MaxMS
		}
	}
	if in.BackoffBaseMS < 0 || in.BackoffMaxMS < in.BackoffBaseMS {
		return in, errors.New("backoff requires base_ms >= 0 and max_ms >= base_ms")
	}

	switch req.Kind {
	case domain.KindOnce:
		if req.RunAt == nil {
			return in, errors.New("run_at is required for kind 'once'")
		}
		if strings.TrimSpace(req.CronExpr) != "" {
			return in, errors.New("cron_expr must be empty for kind 'once'")
		}
		runAt := *req.RunAt
		in.RunAt = &runAt
		in.NextRunAt = runAt
	case domain.KindCron:
		if strings.TrimSpace(req.CronExpr) == "" {
			return in, errors.New("cron_expr is required for kind 'cron'")
		}
		if req.RunAt != nil {
			return in, errors.New("run_at must be empty for kind 'cron'")
		}
		next, err := schedule.NextCron(req.CronExpr, req.Timezone, now)
		if err != nil {
			return in, err
		}
		in.CronExpr = req.CronExpr
		in.NextRunAt = next
	}
	in.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	return in, nil
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

func (s *Server) handleGetSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sched, err := s.store.GetSchedule(r.Context(), id)
	if errors.Is(err, postgres.ErrNotFound) {
		writeError(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sched)
}

func (s *Server) handlePauseSchedule(w http.ResponseWriter, r *http.Request) {
	s.lifecycle(w, r, s.store.PauseSchedule)
}

func (s *Server) handleCancelSchedule(w http.ResponseWriter, r *http.Request) {
	s.lifecycle(w, r, s.store.CancelSchedule)
}

func (s *Server) lifecycle(w http.ResponseWriter, r *http.Request, fn func(context.Context, int64) (*domain.Schedule, error)) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sched, err := fn(r.Context(), id)
	switch {
	case errors.Is(err, postgres.ErrNotFound):
		writeError(w, http.StatusNotFound, "schedule not found")
	case errors.Is(err, postgres.ErrConflict):
		writeError(w, http.StatusConflict, "schedule is not in a state that allows this transition")
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, sched)
	}
}

func (s *Server) handleGetExecution(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	exec, err := s.store.GetExecution(r.Context(), id)
	if errors.Is(err, postgres.ErrNotFound) {
		writeError(w, http.StatusNotFound, "execution not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, exec)
}

func (s *Server) handleListExecutions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var scheduleID int64
	if v := q.Get("schedule_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid schedule_id")
			return
		}
		scheduleID = id
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 500 {
			writeError(w, http.StatusBadRequest, "limit must be in [1, 500]")
			return
		}
		limit = n
	}
	execs, err := s.store.ListExecutions(r.Context(), scheduleID, q.Get("status"), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if execs == nil {
		execs = []domain.Execution{}
	}
	writeJSON(w, http.StatusOK, execs)
}

func (s *Server) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	events, err := s.store.ListAudit(r.Context(), id, 500)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []domain.AuditEvent{}
	}
	writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
