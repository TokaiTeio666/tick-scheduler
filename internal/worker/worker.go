// Package worker implements the worker process: etcd lease self-registration
// with a 5s TTL, the gRPC Execute service and the HTTP callback executor.
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tickv1 "github.com/TokaiTeio666/tick-scheduler/gen/tick/v1"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// Callback is the HTTP callback to perform.
type Callback struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
}

// ExecResult is the outcome of one callback.
type ExecResult struct {
	Success      bool
	HTTPStatus   int32
	ErrorCode    string
	ErrorMessage string
	Duration     time.Duration
	Outcome      string // metric label: http_2xx | http_non_2xx | timeout | network_error
}

// Executor performs HTTP callbacks with a deadline.
type Executor struct {
	client *http.Client
	logger *slog.Logger
}

// NewExecutor creates an Executor.
func NewExecutor(client *http.Client, logger *slog.Logger) *Executor {
	if client == nil {
		client = &http.Client{}
	}
	return &Executor{client: client, logger: logger}
}

// Do executes the callback. timeout is the execution timeout; it is applied
// on top of ctx (the stream context).
func (e *Executor) Do(ctx context.Context, cb Callback, timeout time.Duration) ExecResult {
	start := time.Now()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	method := cb.Method
	if method == "" {
		method = http.MethodPost
	}
	var body io.Reader
	if len(cb.Body) > 0 {
		body = bytes.NewReader(cb.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, cb.URL, body)
	if err != nil {
		return ExecResult{
			ErrorCode:    "network_error",
			ErrorMessage: fmt.Sprintf("build request: %v", err),
			Duration:     time.Since(start),
			Outcome:      "network_error",
		}
	}
	for k, v := range cb.Headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	dur := time.Since(start)
	if err != nil {
		outcome, code := classifyError(ctx, err)
		return ExecResult{
			ErrorCode:    code,
			ErrorMessage: err.Error(),
			Duration:     dur,
			Outcome:      outcome,
		}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return ExecResult{
			Success:    true,
			HTTPStatus: int32(resp.StatusCode),
			Duration:   dur,
			Outcome:    "http_2xx",
		}
	}
	return ExecResult{
		HTTPStatus:   int32(resp.StatusCode),
		ErrorCode:    "http_non_2xx",
		ErrorMessage: fmt.Sprintf("HTTP %d", resp.StatusCode),
		Duration:     dur,
		Outcome:      "http_non_2xx",
	}
}

func classifyError(ctx context.Context, err error) (outcome, code string) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout", "timeout"
	}
	return "network_error", "network_error"
}

// Server implements tickv1.WorkerServiceServer.
type Server struct {
	tickv1.UnimplementedWorkerServiceServer
	exec    *Executor
	logger  *slog.Logger
	metrics *observability.Metrics
}

// NewServer creates the gRPC worker server.
func NewServer(exec *Executor, logger *slog.Logger, m *observability.Metrics) *Server {
	return &Server{exec: exec, logger: logger, metrics: m}
}

// Execute is a server-streaming RPC: Ack first, then Result.
func (s *Server) Execute(req *tickv1.ExecuteRequest, stream tickv1.WorkerService_ExecuteServer) error {
	if err := stream.Send(&tickv1.ExecuteEvent{Event: &tickv1.ExecuteEvent_Ack{Ack: &tickv1.Ack{FenceToken: req.GetFenceToken()}}}); err != nil {
		return status.Errorf(codes.Unavailable, "send ack: %v", err)
	}
	cb := req.GetCallback()
	s.metrics.WorkerInflight.Inc()
	defer s.metrics.WorkerInflight.Dec()
	res := s.exec.Do(stream.Context(), Callback{
		Method:  cb.GetMethod(),
		URL:     cb.GetUrl(),
		Headers: cb.GetHeaders(),
		Body:    cb.GetBody(),
	}, time.Duration(req.GetTimeoutMs())*time.Millisecond)
	s.metrics.WorkerCallbackTotal.WithLabelValues(res.Outcome).Inc()
	s.metrics.WorkerCallbackSeconds.WithLabelValues(res.Outcome).Observe(res.Duration.Seconds())
	s.logger.Info("callback finished",
		"execution_id", req.GetExecutionId(), "fence_token", req.GetFenceToken(),
		"outcome", res.Outcome, "http_status", res.HTTPStatus,
		"duration_ms", res.Duration.Milliseconds())
	return stream.Send(&tickv1.ExecuteEvent{Event: &tickv1.ExecuteEvent_Result{Result: &tickv1.Result{
		FenceToken:   req.GetFenceToken(),
		Success:      res.Success,
		HttpStatus:   res.HTTPStatus,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
		DurationMs:   res.Duration.Milliseconds(),
	}}})
}

// NewGRPCServer builds a *grpc.Server with the worker service registered.
func NewGRPCServer(srv *Server) *grpc.Server {
	g := grpc.NewServer()
	tickv1.RegisterWorkerServiceServer(g, srv)
	return g
}
