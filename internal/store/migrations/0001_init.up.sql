-- tick-scheduler initial schema.
-- Invariants are pushed down into the database:
--   * one active attempt per execution        -> attempts_one_active_uq
--   * monotonic fencing token                 -> attempts.fence_token IDENTITY
--   * attempt status <-> time fields          -> CHECK constraints
--   * no duplicate materialization            -> UNIQUE (schedule_id, scheduled_at)
--   * Idempotency-Key never yields 2nd row    -> partial unique indexes

CREATE TABLE schedules (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name             TEXT        NOT NULL,
    kind             TEXT        NOT NULL CHECK (kind IN ('once', 'cron')),
    timezone         TEXT        NOT NULL DEFAULT 'UTC',
    cron_expr        TEXT,
    run_at           TIMESTAMPTZ,
    next_run_at      TIMESTAMPTZ,
    status           TEXT        NOT NULL DEFAULT 'active'
                     CHECK (status IN ('active', 'paused', 'completed', 'canceled')),
    callback_method  TEXT        NOT NULL DEFAULT 'POST'
                     CHECK (callback_method IN ('GET', 'POST', 'PUT', 'PATCH', 'DELETE')),
    callback_url     TEXT        NOT NULL,
    callback_headers JSONB       NOT NULL DEFAULT '{}',
    callback_body    JSONB,
    timeout_ms       INTEGER     NOT NULL CHECK (timeout_ms > 0),
    max_attempts     INTEGER     NOT NULL CHECK (max_attempts >= 1),
    backoff_base_ms  BIGINT      NOT NULL CHECK (backoff_base_ms >= 0),
    backoff_max_ms   BIGINT      NOT NULL CHECK (backoff_max_ms >= backoff_base_ms),
    idempotency_key  TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((kind = 'cron') = (cron_expr IS NOT NULL AND run_at IS NULL)),
    CHECK ((kind = 'once') = (run_at IS NOT NULL AND cron_expr IS NULL)),
    CHECK (status <> 'active'    OR next_run_at IS NOT NULL),
    CHECK (status <> 'completed' OR next_run_at IS NULL)
);

-- Claim query for the materializer hits this partial index.
CREATE INDEX schedules_due_idx ON schedules (next_run_at) WHERE status = 'active';
CREATE UNIQUE INDEX schedules_idem_key_uq ON schedules (idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE TABLE executions (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    schedule_id     BIGINT      NOT NULL REFERENCES schedules (id),
    scheduled_at    TIMESTAMPTZ NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'running', 'succeeded', 'failed')),
    attempt_count   INTEGER     NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ,
    idempotency_key TEXT,
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at     TIMESTAMPTZ,
    UNIQUE (schedule_id, scheduled_at),
    CHECK (status <> 'pending' OR next_attempt_at IS NOT NULL),
    CHECK (status <> 'running' OR attempt_count > 0),
    CHECK ((status IN ('succeeded', 'failed')) = (finished_at IS NOT NULL))
);

CREATE UNIQUE INDEX executions_idem_key_uq ON executions (idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX executions_dispatch_idx ON executions (next_attempt_at) WHERE status = 'pending';
CREATE INDEX executions_schedule_idx ON executions (schedule_id, scheduled_at DESC);

CREATE TABLE attempts (
    fence_token   BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    execution_id  BIGINT      NOT NULL REFERENCES executions (id),
    attempt_no    INTEGER     NOT NULL CHECK (attempt_no >= 1),
    status        TEXT        NOT NULL CHECK (status IN
                  ('pending_ack', 'running', 'succeeded', 'failed', 'ack_timeout', 'exec_timeout')),
    worker_id     TEXT        NOT NULL,
    dispatched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ack_deadline  TIMESTAMPTZ NOT NULL,
    ack_at        TIMESTAMPTZ,
    exec_deadline TIMESTAMPTZ,
    finished_at   TIMESTAMPTZ,
    http_status   INTEGER,
    error_code    TEXT,
    duration_ms   BIGINT CHECK (duration_ms IS NULL OR duration_ms >= 0),
    UNIQUE (execution_id, attempt_no),
    CHECK (ack_deadline > dispatched_at),
    CHECK ((status IN ('pending_ack', 'ack_timeout')) = (ack_at IS NULL)),
    CHECK ((status IN ('running', 'succeeded', 'failed', 'exec_timeout')) = (exec_deadline IS NOT NULL)),
    CHECK (exec_deadline IS NULL OR ack_at IS NULL OR exec_deadline > ack_at),
    CHECK ((status IN ('succeeded', 'failed', 'ack_timeout', 'exec_timeout')) = (finished_at IS NOT NULL))
);

-- At most one active attempt per execution.
CREATE UNIQUE INDEX attempts_one_active_uq ON attempts (execution_id)
    WHERE status IN ('pending_ack', 'running');
CREATE INDEX attempts_reclaim_ack_idx ON attempts (ack_deadline) WHERE status = 'pending_ack';
CREATE INDEX attempts_reclaim_exec_idx ON attempts (exec_deadline) WHERE status = 'running';
CREATE INDEX attempts_execution_idx ON attempts (execution_id, fence_token);

CREATE TABLE audit_events (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_id     TEXT        NOT NULL,
    execution_id BIGINT      NOT NULL REFERENCES executions (id),
    fence_token  BIGINT,
    event_type   TEXT        NOT NULL,
    detail       JSONB       NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_events_execution_idx ON audit_events (execution_id, id);
