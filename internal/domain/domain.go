// Package domain holds the core types, enums and invariants of tick-scheduler.
package domain

import (
	"encoding/json"
	"time"
)

// Schedule kinds.
const (
	KindOnce = "once"
	KindCron = "cron"
)

// Schedule statuses.
const (
	ScheduleActive    = "active"
	SchedulePaused    = "paused"
	ScheduleCompleted = "completed"
	ScheduleCanceled  = "canceled"
)

// Execution statuses.
const (
	ExecutionPending   = "pending"
	ExecutionRunning   = "running"
	ExecutionSucceeded = "succeeded"
	ExecutionFailed    = "failed"
)

// Attempt statuses.
const (
	AttemptPendingAck  = "pending_ack"
	AttemptRunning     = "running"
	AttemptSucceeded   = "succeeded"
	AttemptFailed      = "failed"
	AttemptAckTimeout  = "ack_timeout"
	AttemptExecTimeout = "exec_timeout"
)

// Callback result error codes.
const (
	ErrCodeHTTPNon2xx  = "http_non_2xx"
	ErrCodeTimeout     = "timeout"
	ErrCodeNetwork     = "network_error"
	ErrCodeAckTimeout  = "ack_timeout"
	ErrCodeExecTimeout = "exec_timeout"
)

// Audit event types.
const (
	EventAttemptDispatched  = "attempt.dispatched"
	EventAttemptAcked       = "attempt.acked"
	EventAttemptSucceeded   = "attempt.succeeded"
	EventAttemptFailed      = "attempt.failed"
	EventAttemptAckTimeout  = "attempt.ack_timeout"
	EventAttemptExecTimeout = "attempt.exec_timeout"
	EventExecutionSucceeded = "execution.succeeded"
	EventExecutionFailed    = "execution.failed"
	EventExecutionRetry     = "execution.retry_scheduled"
)

// ErrDelivery outcomes used for metrics labels.
const (
	OutcomeHTTP2xx    = "http_2xx"
	OutcomeHTTPNon2xx = "http_non_2xx"
	OutcomeTimeout    = "timeout"
	OutcomeNetwork    = "network_error"
)

// Schedule is a row of the schedules table.
type Schedule struct {
	ID              int64             `json:"id"`
	Name            string            `json:"name"`
	Kind            string            `json:"kind"`
	Timezone        string            `json:"timezone"`
	CronExpr        *string           `json:"cron_expr,omitempty"`
	RunAt           *time.Time        `json:"run_at,omitempty"`
	NextRunAt       *time.Time        `json:"next_run_at,omitempty"`
	Status          string            `json:"status"`
	CallbackMethod  string            `json:"callback_method"`
	CallbackURL     string            `json:"callback_url"`
	CallbackHeaders map[string]string `json:"callback_headers"`
	CallbackBody    json.RawMessage   `json:"callback_body,omitempty"`
	TimeoutMS       int               `json:"timeout_ms"`
	MaxAttempts     int               `json:"max_attempts"`
	BackoffBaseMS   int64             `json:"backoff_base_ms"`
	BackoffMaxMS    int64             `json:"backoff_max_ms"`
	IdempotencyKey  *string           `json:"idempotency_key,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// Execution is a row of the executions table.
type Execution struct {
	ID             int64      `json:"id"`
	ScheduleID     int64      `json:"schedule_id"`
	ScheduledAt    time.Time  `json:"scheduled_at"`
	Status         string     `json:"status"`
	AttemptCount   int        `json:"attempt_count"`
	NextAttemptAt  *time.Time `json:"next_attempt_at,omitempty"`
	IdempotencyKey *string    `json:"idempotency_key,omitempty"`
	LastError      *string    `json:"last_error,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	Attempts       []Attempt  `json:"attempts,omitempty"`
}

// Attempt is a row of the attempts table. FenceToken is both the primary key
// and the monotonic fencing token handed to Workers.
type Attempt struct {
	FenceToken   int64      `json:"fence_token"`
	ExecutionID  int64      `json:"execution_id"`
	AttemptNo    int        `json:"attempt_no"`
	Status       string     `json:"status"`
	WorkerID     string     `json:"worker_id"`
	DispatchedAt time.Time  `json:"dispatched_at"`
	AckDeadline  time.Time  `json:"ack_deadline"`
	AckAt        *time.Time `json:"ack_at,omitempty"`
	ExecDeadline *time.Time `json:"exec_deadline,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	HTTPStatus   *int32     `json:"http_status,omitempty"`
	ErrorCode    *string    `json:"error_code,omitempty"`
	DurationMS   *int64     `json:"duration_ms,omitempty"`
}

// AuditEvent is a row of the audit_events table.
type AuditEvent struct {
	ID          int64           `json:"id"`
	OccurredAt  time.Time       `json:"occurred_at"`
	ActorID     string          `json:"actor_id"`
	ExecutionID int64           `json:"execution_id"`
	FenceToken  *int64          `json:"fence_token,omitempty"`
	EventType   string          `json:"event_type"`
	Detail      json.RawMessage `json:"detail"`
}

// IsActiveAttempt reports whether status counts as an active attempt
// (the partial unique index guards this set).
func IsActiveAttempt(status string) bool {
	return status == AttemptPendingAck || status == AttemptRunning
}

// IsTerminalAttempt reports whether an attempt can no longer change.
func IsTerminalAttempt(status string) bool {
	switch status {
	case AttemptSucceeded, AttemptFailed, AttemptAckTimeout, AttemptExecTimeout:
		return true
	}
	return false
}

// IsTerminalExecution reports whether an execution can no longer change.
func IsTerminalExecution(status string) bool {
	return status == ExecutionSucceeded || status == ExecutionFailed
}
