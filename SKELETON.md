# tick-scheduler 项目骨架文档

> 来源：简历条目「tick-scheduler 分布式定时任务调度系统（2026.06 – 2026.08）」
> 定位：骨架级蓝图，用于仓库初始化、接口/表结构先行与分阶段实施对齐。
> 约定：文中标注「假设」的内容是简历未写明、由骨架补全的工程决策，落地前可再确认。

---

## 1. 项目定位

一个高可用、可观测的分布式定时任务调度系统：支持 **Once / Cron** 计划任务，通过 **HTTP 回调**执行，提供**自动重试、超时恢复与执行时间追踪**。

核心质量属性：

| 维度 | 目标 | 主要手段 |
| --- | --- | --- |
| 高可用 | Scheduler 多副本、Worker 多副本，主节点/依赖故障后自动恢复 | etcd Session + Campaign 选主；Worker 5s 租约自注册；任期 context 同步退出四循环 |
| 正确性 | at-least-once，不变量下沉到数据库 | partial unique index、IDENTITY fencing token、CHECK 约束、单条 CTE 回收 |
| 可观测 | 指标、审计、执行时间可追踪 | Prometheus 自定义指标；Grafana 配置即代码；`audit_events` 记录 actor_id |
| 可验证 | 故障与性能都能重复演练 | 4 类故障注入脚本 + 证据留存；5 万到期 schedule 物化基线 |

术语：

- **Schedule（计划）**：Once 或 Cron 定义，含回调配置、超时、重试与退避策略、IANA 时区。
- **Execution（执行）**：某个计划在某个计划时刻 `scheduled_at` 的一次触发，按 `(schedule_id, scheduled_at)` 唯一。
- **Attempt（尝试）**：Execution 的一次实际投递/执行，带单调递增的 **fencing token**。
- **物化（Materialize）**：到期的 Schedule → 生成 Execution。
- **回收（Recover / Reclaim）**：超时未 ACK 或超时未完成的 Attempt 被判定失败，并决定重试或终结。
- **派发（Dispatch）**：为 pending 的 Execution 创建 Attempt 并推给 Worker。
- **任期（Term）**：一次 Leader 当选到失去租约之间的时间段；任期内的 context 绑定租约。

---

## 2. 总体架构

```mermaid
flowchart LR
  C[管理 API 调用方] -->|HTTP + Idempotency-Key| S

  subgraph Scheduler 副本 x N
    L["Leader 任期 (termCtx)"]
    L --> M["Materializer x4"]
    L --> R["Reclaimer"]
    L --> D["Dispatcher"]
    L --> W["Worker Registry (Watch)"]
    API["管理 API / metrics / healthz"]
  end

  S <-->|Session + Campaign 选主| E[(etcd)]
  W <-->|Get 快照 R + Watch(WithRev(R))| E

  subgraph Worker 副本 x M
    REG["租约 5s 自注册"] --- EXE["gRPC 服务 + HTTP 回调执行器"]
  end
  REG <-->|lease KeepAlive| E
  D -->|gRPC Execute 流: ACK / Result| EXE
  EXE -->|HTTP 回调| T[业务回调地址]
  S <--> PG[(PostgreSQL)]
```

组件职责：

| 组件 | 职责 |
| --- | --- |
| Scheduler | 多副本部署；仅 Leader 运行四个循环（物化 / 回收 / 派发 / Watch 注册表）；提供管理 API、`/metrics`、`/healthz` |
| Worker | 以 5s etcd 租约自注册；接收派发、ACK、执行 HTTP 回调（带 deadline）、回报结果；提供 `/metrics` |
| etcd | 选主（Session + Campaign）与 Worker 注册表（租约 key + Watch） |
| PostgreSQL | 唯一事实来源：schedules / executions / attempts / audit_events 及全部不变量约束 |
| Prometheus / Grafana | 采集 Scheduler/Worker 自定义指标；规则与 Dashboard 以代码管理 |
| Argo CD + Kustomize | 部署编排：sync-wave 顺序 + PreSync 迁移 Hook |
| GHCR | tag 触发的发布镜像仓库 |

---

## 3. 技术栈

| 领域 | 选型 | 用途 |
| --- | --- | --- |
| 语言 | Go | 全部组件 |
| 选主/注册 | `go.etcd.io/etcd/client/v3`（`concurrency` 包 + `Watch`） | Session + Campaign；Worker 租约注册表 |
| 数据库 | PostgreSQL + `pgx/v5` | 状态机、约束、CTE 回收、审计 |
| 计划计算 | `github.com/robfig/cron/v3` + `time/tzdata` | Once/Cron 物化，IANA 时区（内置 tzdata，适配精简镜像） |
| 组件通信 | gRPC + protobuf（假设） | Scheduler → Worker 派发与结果回报 |
| 指标 | `prometheus/client_golang` | Scheduler/Worker 自定义指标 |
| 迁移 | SQL 迁移文件 + `golang-migrate`（或等价工具） | PreSync Hook Job 执行 |
| 测试 | `testing` + `testcontainers-go`（Postgres、etcd） | 单测、集成、race |
| 部署 | Kustomize + Argo CD | sync-wave、PreSync 迁移 Hook |
| CI/CD | GitHub Actions + GHCR | 门禁、tag 发布镜像 |
| 可观测性 | Prometheus 规则 + Grafana provisioning（JSON 即代码） | `promtool` 与 Dashboard 校验 |

---

## 4. 仓库目录骨架

```text
tick-sch/
├── cmd/
│   ├── scheduler/main.go          # Scheduler 入口：管理 API + 选主 + 四循环 + /metrics
│   ├── worker/main.go             # Worker 入口：etcd 自注册 + gRPC 服务 + HTTP 执行器 + /metrics
│   └── migrate/main.go            # 迁移入口（本地 / Argo CD PreSync Job 复用）
├── api/
│   └── proto/tick/v1/worker.proto # Scheduler → Worker 派发协议
├── internal/
│   ├── config/                    # flag / env 解析与校验
│   ├── domain/                    # Schedule / Execution / Attempt 类型、状态枚举、转移规则
│   ├── schedule/                  # Once/Cron 计算：robfig/cron + IANA 时区
│   ├── backoff/                   # 指数退避 + 抖动（与 SQL 退避公式共用规格）
│   ├── store/
│   │   ├── migrations/            # 0001_init.up.sql / 0001_init.down.sql ...
│   │   └── postgres/              # 物化领取、派发领取、回收 CTE、结果落库、审计、查询
│   ├── election/                  # etcd Session + Campaign，任期 context
│   ├── registry/                  # Worker 注册表：Get 快照 revision R + Watch(WithRev(R)) + compact 重同步
│   ├── materializer/              # 物化循环（4 并发）
│   ├── dispatcher/                # 派发循环 + ACK/结果处理 + fencing 校验
│   ├── reclaimer/                 # 回收循环（驱动单条回收 CTE）
│   ├── scheduler/                 # 组合根：任期 context 下并行启动四循环，任期结束全部退出
│   ├── worker/                    # Worker：租约续期、注册、执行回调、结果回报
│   ├── api/                       # 管理 HTTP API（schedule 创建/查询、execution 查询、Idempotency-Key）
│   └── observability/             # 指标注册、结构化日志、/metrics /healthz
├── test/
│   ├── integration/               # testcontainers(Postgres+etcd)，-tags=integration
│   ├── fault/                     # 故障场景断言（配合 hack/drills）
│   └── bench/                     # 物化基线：5 万到期 schedule、4 materializer
├── deploy/
│   ├── kustomize/
│   │   ├── base/                  # Deployment/Service/ConfigMap/PDB + PreSync 迁移 Job
│   │   └── overlays/{dev,prod}/
│   ├── argocd/application.yaml    # Argo CD Application
│   └── observability/
│       ├── prometheus/rules/      # 告警 / 记录规则（promtool 校验）
│       └── grafana/               # provisioning/ + dashboards/*.json（配置即代码）
├── hack/drills/                   # 四类故障注入脚本 + evidence/
├── scripts/                       # CI 校验脚本（dashboard 校验、kustomize 渲染等）
├── .github/workflows/
│   ├── ci.yml                     # 门禁
│   └── release.yml                # tag 触发 → 镜像 → GHCR
├── Dockerfile                     # 多阶段构建，内置 tzdata，非 root
├── Makefile                       # test / test-race / test-integration / kustomize-build / bench / drill
├── go.mod
└── SKELETON.md
```

---

## 5. 数据模型与数据库约束

```mermaid
erDiagram
    SCHEDULES ||--o{ EXECUTIONS : "物化产生"
    EXECUTIONS ||--o{ ATTEMPTS : "每次尝试"
    EXECUTIONS ||--o{ AUDIT_EVENTS : "审计"
    ATTEMPTS ||--o{ AUDIT_EVENTS : "fence_token 引用"
```

> 枚举统一用 `TEXT + CHECK`，避免 `ALTER TYPE` 迁移成本。以下为骨架 DDL（权威版本落在 `internal/store/migrations/`）。

```sql
-- 计划表
CREATE TABLE schedules (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name             TEXT        NOT NULL,
    kind             TEXT        NOT NULL CHECK (kind IN ('once', 'cron')),
    timezone         TEXT        NOT NULL DEFAULT 'UTC',          -- IANA 时区名，如 Asia/Shanghai
    cron_expr        TEXT,                                         -- kind = 'cron' 时必填
    run_at           TIMESTAMPTZ,                                  -- kind = 'once' 时必填
    next_run_at      TIMESTAMPTZ,                                  -- 下一次待物化时刻
    status           TEXT        NOT NULL DEFAULT 'active'
                     CHECK (status IN ('active', 'paused', 'completed', 'canceled')),
    callback_method  TEXT        NOT NULL DEFAULT 'POST'
                     CHECK (callback_method IN ('GET','POST','PUT','PATCH','DELETE')),
    callback_url     TEXT        NOT NULL,
    callback_headers JSONB       NOT NULL DEFAULT '{}',
    callback_body    JSONB,
    timeout_ms       INTEGER     NOT NULL CHECK (timeout_ms > 0),  -- 执行超时
    max_attempts     INTEGER     NOT NULL CHECK (max_attempts >= 1),
    backoff_base_ms  BIGINT      NOT NULL CHECK (backoff_base_ms >= 0),
    backoff_max_ms   BIGINT      NOT NULL CHECK (backoff_max_ms >= backoff_base_ms),
    idempotency_key  TEXT,                                         -- 创建请求的 Idempotency-Key
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((kind = 'cron') = (cron_expr IS NOT NULL AND run_at IS NULL)),
    CHECK ((kind = 'once') = (run_at IS NOT NULL AND cron_expr IS NULL)),
    CHECK (status <> 'active'    OR next_run_at IS NOT NULL),
    CHECK (status <> 'completed' OR next_run_at IS NULL)
);

-- 物化领取查询命中该部分索引
CREATE INDEX schedules_due_idx ON schedules (next_run_at) WHERE status = 'active';
CREATE UNIQUE INDEX schedules_idem_key_uq ON schedules (idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- 执行表：一个 (schedule, scheduled_at) 只有一条 execution
CREATE TABLE executions (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    schedule_id     BIGINT      NOT NULL REFERENCES schedules (id),
    scheduled_at    TIMESTAMPTZ NOT NULL,             -- 计划触发时刻（物化依据）
    status          TEXT        NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'running', 'succeeded', 'failed')),
    attempt_count   INTEGER     NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ,                      -- pending 且到点后可被派发
    idempotency_key TEXT,                             -- Once 计划从 schedules 继承
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at     TIMESTAMPTZ,
    UNIQUE (schedule_id, scheduled_at),               -- 重复物化为 0 的硬保证
    CHECK (status <> 'pending' OR next_attempt_at IS NOT NULL),
    CHECK (status <> 'running' OR attempt_count > 0),
    CHECK ((status IN ('succeeded', 'failed')) = (finished_at IS NOT NULL))
);
-- 相同 Idempotency-Key 重放不产生第二条 execution
CREATE UNIQUE INDEX executions_idem_key_uq ON executions (idempotency_key)
    WHERE idempotency_key IS NOT NULL;
-- 派发领取查询命中该部分索引
CREATE INDEX executions_dispatch_idx ON executions (next_attempt_at) WHERE status = 'pending';

-- 尝试表：fence_token 即 fencing token，由 IDENTITY 保证单调
CREATE TABLE attempts (
    fence_token   BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    execution_id  BIGINT      NOT NULL REFERENCES executions (id),
    attempt_no    INTEGER     NOT NULL CHECK (attempt_no >= 1),
    status        TEXT        NOT NULL CHECK (status IN
                  ('pending_ack', 'running', 'succeeded', 'failed', 'ack_timeout', 'exec_timeout')),
    worker_id     TEXT        NOT NULL,
    dispatched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ack_deadline  TIMESTAMPTZ NOT NULL,               -- ACK 超时判定线
    ack_at        TIMESTAMPTZ,                         -- Worker ACK 时刻
    exec_deadline TIMESTAMPTZ,                         -- 执行超时判定线 = ack_at + timeout_ms
    finished_at   TIMESTAMPTZ,
    http_status   INTEGER,
    error_code    TEXT,
    duration_ms   BIGINT CHECK (duration_ms IS NULL OR duration_ms >= 0),
    UNIQUE (execution_id, attempt_no),
    -- 状态与时间字段绑定
    CHECK (ack_deadline > dispatched_at),
    CHECK ((status IN ('pending_ack', 'ack_timeout')) = (ack_at IS NULL)),
    CHECK ((status IN ('running', 'succeeded', 'failed', 'exec_timeout')) = (exec_deadline IS NOT NULL)),
    CHECK (exec_deadline IS NULL OR ack_at IS NULL OR exec_deadline > ack_at),
    CHECK ((status IN ('succeeded', 'failed', 'ack_timeout', 'exec_timeout')) = (finished_at IS NOT NULL))
);
-- 每个 execution 至多一个活跃 attempt
CREATE UNIQUE INDEX attempts_one_active_uq ON attempts (execution_id)
    WHERE status IN ('pending_ack', 'running');
-- 回收扫描命中部分索引
CREATE INDEX attempts_reclaim_ack_idx ON attempts (ack_deadline) WHERE status = 'pending_ack';
CREATE INDEX attempts_reclaim_exec_idx ON attempts (exec_deadline) WHERE status = 'running';

-- 审计事件表
CREATE TABLE audit_events (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_id     TEXT        NOT NULL,   -- 写入事件的 Scheduler 实例 ID（可区分故障前后实例）
    execution_id BIGINT      NOT NULL REFERENCES executions (id),
    fence_token  BIGINT,                  -- 涉及的 attempt
    event_type   TEXT        NOT NULL,    -- execution.created / attempt.dispatched / attempt.acked /
                                          -- attempt.succeeded / attempt.failed / attempt.ack_timeout /
                                          -- attempt.exec_timeout / execution.retry_scheduled /
                                          -- execution.succeeded / execution.failed
    detail       JSONB       NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_events_execution_idx ON audit_events (execution_id, id);
```

不变量 → 数据库机制映射（对应简历「执行状态机与 Fencing」「调度物化基线」）：

| 不变量 | 数据库机制 |
| --- | --- |
| 每个 execution 仅一个活跃 attempt | `attempts_one_active_uq` 部分唯一索引 |
| fencing token 单调递增 | `attempts.fence_token` 为 `IDENTITY` |
| 状态与时间字段一致 | `attempts` 上 4 条 CHECK 约束 |
| 重复物化为 0 | `UNIQUE (schedule_id, scheduled_at)` + 物化 `ON CONFLICT DO NOTHING` |
| Idempotency-Key 重放不产生第二条 execution | `executions_idem_key_uq`（及 `schedules_idem_key_uq`） |
| 领取 / 回收扫描走部分索引 | `schedules_due_idx`、`executions_dispatch_idx`、`attempts_reclaim_*_idx` |

---

## 6. 运行时设计

### 6.1 Leader 选举与任期绑定

```text
etcd concurrency.NewSession(WithTTL(electionTTL))
        └─ concurrency.NewElection(session, /tick-scheduler/election/<instance_id>)
Campaign(rootCtx) 成功
        └─ termCtx, cancel := context.WithCancel(rootCtx)
        └─ 在 termCtx 下启动四循环：materializer / reclaimer / dispatcher / registry-watch
session.Done() 或 Campaign 返回错误（租约丢失 / 被抢占）
        └─ cancel(termCtx) → 四循环全部返回 → WaitGroup.Wait → 新建 Session 重新 Campaign
```

- 四循环**只认 termCtx**，不各自持有独立生命周期；租约丢失即整体退出，避免旧 Leader 残留派发。
- 循环内可恢复错误（DB 抖动、RPC 失败）只记日志/指标并重试，不终止任期；`termCtx.Done()` 才退出。
- 即使新旧任期短暂重叠，DB 侧部分唯一索引 + fencing token 仍保证不会产生两个活跃 attempt（at-least-once 兜底）。
- 所有写库操作的 `actor_id = instance_id`（Pod 名 + 随机后缀），审计事件因此能区分故障前后的 Scheduler 实例。

### 6.2 任期内的四个循环

| 循环 | 并发 | 触发 | 职责 |
| --- | --- | --- | --- |
| Materializer | 4 goroutine | ticker / 上批未满则立即下一批 | 领取到期 schedule → 推进 `next_run_at` → 写 execution（唯一约束去重） |
| Reclaimer | 1 | 固定间隔（默认 1s） | 驱动单条回收 CTE，处理 ACK 超时 / 执行超时 |
| Dispatcher | 1 | ticker + 待派发唤醒 | 领取 pending execution → 选 Worker → 建 attempt → gRPC 派发 → 处理 ACK 与结果 |
| Registry Watch | 1 | 事件驱动 | Get 快照 revision R → Watch(WithRev(R))（start_revision 包含 R，事件幂等）维护 Worker 注册表；compact 时重同步 |

### 6.3 物化（Materialize）

- **计划计算**：`robfig/cron/v3` 解析 Cron 表达式 + `time.LoadLocation(schedule.timezone)`（IANA 时区）；`spec.Next(now.In(loc))` 得到下一次触发时刻。二进制内嵌 `time/tzdata`，保证容器内时区完整。
- **Once**：`scheduled_at = run_at`；物化后 schedule 置为 `completed`、`next_run_at = NULL`。
- **Cron**：`scheduled_at = next_run_at`；`next_run_at = spec.Next(now)`。
- **单批事务**：

```sql
-- 1) 领取到期 schedule（命中 schedules_due_idx）
SELECT id, kind, timezone, cron_expr, run_at, next_run_at, idempotency_key, timeout_ms
FROM schedules
WHERE status = 'active' AND next_run_at <= now()
ORDER BY next_run_at
LIMIT $batch
FOR UPDATE SKIP LOCKED;

-- 2) Go 侧计算 next_run_at / status
-- 3) 推进计划 + 写入 execution（重复物化被唯一约束吞掉）
UPDATE schedules SET next_run_at = $next, status = $status, updated_at = now() WHERE id = $id;

INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
VALUES ($schedule_id, $scheduled_at, 'pending', now(), $idempotency_key)
ON CONFLICT DO NOTHING;
-- 提交
```

- **Misfire 策略**（假设）：默认 skip —— 以物化时刻 `now` 计算下一次，不补发错过周期；4 个 materializer 并发 + `SKIP LOCKED` + 唯一约束保证 `execution 数 == 到期 schedule 数`、重复物化为 0。
- **Idempotency-Key**（假设）：创建 schedule 时可带 `Idempotency-Key`；Once 计划物化时把 key 写入 execution，重复物化/重放请求命中 `executions_idem_key_uq` 或 `schedules_idem_key_uq`，不会产生第二条 execution。

### 6.4 Worker 注册与发现

- **Worker 自注册**：etcd Session `TTL = 5s` + KeepAlive；`PUT /tick-scheduler/workers/{worker_id}` 绑定租约，value 为 `{id, grpc_addr, started_at, version}`；优雅退出时 revoke。
- **Scheduler 注册表**：

```text
loop:
  1. resp := Get(prefix)                       // 快照，记为 revision R
  2. 用快照整体替换本地注册表
  3. wch := Watch(prefix, WithRev(R))          // 从 R 开始（start_revision 包含 R）；R 的事件可能重放一次，PUT/DELETE 幂等
  4. 处理 PUT / DELETE 事件更新本地注册表
  5. 若 Watch 响应 CompactRevision != 0（ErrCompacted）或 channel 关闭 → 回到 1 全量重同步
     （tick_scheduler_registry_resync_total += 1）
```

- 租约过期（Worker 5s 内未续约）→ key 自动删除 → Watch 收到 DELETE → 从注册表移除。
- Dispatcher 只向注册表中的 Worker 派发；注册表为空时暂停领取（避免产生无人接收的 attempt），待有 Worker 后再继续。

### 6.5 派发、ACK 与结果回报（状态机 + Fencing）

```mermaid
sequenceDiagram
    participant D as Dispatcher (Leader)
    participant DB as PostgreSQL
    participant W as Worker
    participant H as HTTP 回调目标

    D->>DB: BEGIN；领取 pending execution (FOR UPDATE SKIP LOCKED)；INSERT attempt(pending_ack, ack_deadline)；COMMIT → fence_token
    D->>W: gRPC Execute(fence_token, callback, timeout_ms)
    W-->>D: ACK（流首帧）
    D->>DB: UPDATE attempts SET status='running', ack_at=now(), exec_deadline=ack_at+timeout_ms WHERE fence_token=? AND status='pending_ack'
    W->>H: HTTP 回调（ctx 带 exec_deadline）
    H-->>W: 2xx / 非 2xx / 错误 / 超时
    W-->>D: Result(fence_token, http_status, error_code)
    D->>DB: 事务：fence 守卫 UPDATE attempts WHERE fence_token=? AND status='running' → 推进 execution（成功/重试/终结）→ 写审计事件
```

- Dispatcher 提交 attempt 后、发出 RPC 前崩溃 → attempt 停在 `pending_ack`，到 `ack_deadline` 被回收（ACK 超时）。
- Worker 在回调中途被强杀 → attempt 停在 `running`，到 `exec_deadline` 被回收（执行超时）。
- 任何过期结果（旧 Leader 收到的 / 旧 attempt 的）带更小的 fence token：`WHERE fence_token = ? AND status = 'running'` 命中 0 行即丢弃（`tick_scheduler_stale_results_total += 1`）。
- 回调结果分类（假设）：2xx 成功；非 2xx / 网络错误 / 超时均记为失败并参与重试，直至 `max_attempts`。

**Attempt 状态机**

| 当前状态 | 事件 | 新状态 | 触发者 | 守卫条件 |
| --- | --- | --- | --- | --- |
| `pending_ack` | Worker ACK | `running` | Dispatcher | `fence_token` 匹配且仍为 `pending_ack` |
| `pending_ack` | `ack_deadline` 到期 | `ack_timeout` | Reclaimer CTE | 仍为 `pending_ack` |
| `running` | 结果 2xx | `succeeded` | Dispatcher（结果落库） | `fence_token` 匹配且仍为 `running` |
| `running` | 结果非 2xx / 错误 | `failed` | Dispatcher（结果落库） | 同上 |
| `running` | `exec_deadline` 到期 | `exec_timeout` | Reclaimer CTE | 仍为 `running` |
| 任意终态 | — | 不可变 | — | — |

**Execution 状态机**

| 当前状态 | 事件 | 新状态 | 附带动作 |
| --- | --- | --- | --- |
| `pending` | Dispatcher 领取 | `running` | `attempt_count += 1`，新建 attempt（attempt_no = attempt_count） |
| `running` | attempt `succeeded` | `succeeded` | `finished_at = now()` |
| `running` | attempt 失败 / `ack_timeout` / `exec_timeout`，且 `attempt_count < max_attempts` | `pending` | `next_attempt_at = now() + backoff(attempt_no)`，写 `execution.retry_scheduled` 审计 |
| `running` | 同上，且 `attempt_count >= max_attempts` | `failed` | `finished_at = now()`，写 `execution.failed` 审计 |

**重试退避**：`delay_ms = min(backoff_max_ms, backoff_base_ms × 2^(attempt_no − 1))`，再乘等抖动因子 `0.5 + rand×0.5`。回收路径在 SQL 内计算，结果路径在 Go 内计算，两者共用同一规格与单测。

### 6.6 回收（单条 CTE）

Reclaimer 每个事务只执行一条 CTE 语句：锁定过期 attempt（`FOR UPDATE SKIP LOCKED`）→ 区分 ACK 超时 / 执行超时 → 关闭 attempt → 更新 execution（重试或终结）→ 计算退避 → 写入审计事件。示意 SQL：

```sql
WITH expired AS (
    SELECT a.fence_token, a.execution_id,
           CASE WHEN a.status = 'pending_ack' THEN 'ack_timeout' ELSE 'exec_timeout' END AS timeout_kind
    FROM attempts a
    WHERE (a.status = 'pending_ack' AND a.ack_deadline <= now())
       OR (a.status = 'running'     AND a.exec_deadline <= now())
    ORDER BY a.fence_token
    LIMIT $1
    FOR UPDATE SKIP LOCKED
),
closed_attempts AS (
    UPDATE attempts a
       SET status      = e.timeout_kind,
           finished_at = now(),
           error_code  = e.timeout_kind,
           duration_ms = CASE WHEN e.timeout_kind = 'exec_timeout'
                              THEN (extract(epoch FROM now() - a.ack_at) * 1000)::bigint END
      FROM expired e
     WHERE a.fence_token = e.fence_token
    RETURNING a.fence_token, a.execution_id, e.timeout_kind
),
decided AS (
    UPDATE executions x
       SET status          = CASE WHEN x.attempt_count >= s.max_attempts THEN 'failed' ELSE 'pending' END,
           next_attempt_at = CASE WHEN x.attempt_count >= s.max_attempts THEN NULL
                                  ELSE now() + make_interval(secs =>
                                       LEAST(s.backoff_max_ms, s.backoff_base_ms * power(2, x.attempt_count - 1))
                                       / 1000.0 * (0.5 + random() * 0.5)) END,
           finished_at     = CASE WHEN x.attempt_count >= s.max_attempts THEN now() END,
           last_error      = c.timeout_kind
      FROM closed_attempts c
      JOIN executions ex ON ex.id = c.execution_id
      JOIN schedules  s  ON s.id  = ex.schedule_id
     WHERE x.id = c.execution_id
       AND x.status = 'running'
    RETURNING x.id AS execution_id, x.status, x.next_attempt_at, x.attempt_count, c.fence_token, c.timeout_kind
),
audited AS (
    INSERT INTO audit_events (actor_id, execution_id, fence_token, event_type, detail)
    SELECT $actor_id, d.execution_id, d.fence_token,
           'attempt.' || d.timeout_kind,
           jsonb_build_object('timeout_kind', d.timeout_kind, 'execution_status', d.status,
                              'attempt_no', d.attempt_count, 'next_attempt_at', d.next_attempt_at)
      FROM decided d
    RETURNING 1
)
SELECT execution_id, status, next_attempt_at FROM decided;
```

要点：

- `FOR UPDATE SKIP LOCKED` 让多个回收者/并发循环互不阻塞。
- 超时的 attempt 在 `closed_attempts` 中离开活跃集合（部分唯一索引释放），execution 回到 `pending` 后由 Dispatcher 创建**更大的 fence token** 的新 attempt。
- 审计事件的 `actor_id` 是当前 Leader 实例 ID；故障切换后新旧事件可区分。

### 6.7 管理 API（假设）

由任意 Scheduler 副本提供（不要求是 Leader，DB 为唯一事实来源）：

| 方法与路径 | 说明 |
| --- | --- |
| `POST /v1/schedules` | 创建计划；可带 `Idempotency-Key` 请求头；重放返回原资源（200），不新建 |
| `GET /v1/schedules/{id}` | 查询计划 |
| `POST /v1/schedules/{id}/pause` / `resume` / `cancel` | 计划生命周期（可选） |
| `GET /v1/executions/{id}` | 执行详情 + 各 attempt 的时间追踪字段 |
| `GET /v1/executions?schedule_id=&status=` | 执行列表 |
| `GET /v1/executions/{id}/audit` | 审计事件时间线 |
| `GET /healthz` `/readyz` `/metrics` | 探针与指标 |

---

## 7. 可观测性

### 7.1 指标目录（自定义 Prometheus 指标）

**Scheduler**

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `tick_scheduler_leader` | gauge | 当前实例是否为 Leader |
| `tick_scheduler_term_changes_total{reason}` | counter | 当选 / 失任次数 |
| `tick_scheduler_loop_running{loop}` | gauge | materializer / reclaimer / dispatcher 三循环运行状态（registry-watch 未打点） |
| `tick_scheduler_materialize_batch_seconds` | histogram | 物化批次耗时 |
| `tick_scheduler_materialize_item_seconds` | histogram | 单条 schedule 物化延迟（P99 口径） |
| `tick_scheduler_executions_created_total` | counter | 新建 execution 数 |
| `tick_scheduler_materialize_duplicates_total` | counter | 唯一约束吞掉的重复物化（基线应为 0） |
| `tick_scheduler_due_schedules` | gauge | 到期未物化积压 |
| `tick_scheduler_dispatch_attempts_total{result}` | counter | 派发结果（ok / no_worker / error） |
| `tick_scheduler_pending_executions` | gauge | 待派发积压 |
| `tick_scheduler_reclaims_total{reason}` | counter | 回收数（ack_timeout / exec_timeout） |
| `tick_scheduler_retries_scheduled_total` | counter | 进入重试数 |
| `tick_scheduler_executions_terminal_total{status}` | counter | 终结为 succeeded / failed |
| `tick_scheduler_stale_results_total` | counter | 被 fencing 拒绝的过期结果 |
| `tick_scheduler_attempt_duration_seconds{outcome}` | histogram | 执行时间追踪（ACK → 结束） |
| `tick_scheduler_registry_workers` | gauge | 注册表内健康 Worker 数 |
| `tick_scheduler_registry_resync_total` | counter | Watch compact / 断流后的全量重同步次数 |
| `tick_scheduler_db_tx_seconds{op}` | histogram | 各事务耗时（materialize / dispatch / reclaim / result） |

**Worker**

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `tick_worker_lease_keepalive_failures_total` | counter | 租约续期失败 |
| `tick_worker_registered` | gauge | 是否已注册成功 |
| `tick_worker_inflight` | gauge | 在途回调数 |
| `tick_worker_callback_seconds{outcome}` | histogram | HTTP 回调耗时 |
| `tick_worker_callback_total{outcome}` | counter | 回调结果（http_2xx / http_non_2xx / timeout / network_error） |

### 7.2 Grafana 配置即代码

```text
deploy/observability/grafana/
├── provisioning/
│   ├── datasources/prometheus.yaml
│   └── dashboards/dashboards.yaml        # provider，指向 /var/lib/grafana/dashboards
└── dashboards/
    ├── 01-scheduler-overview.json        # 选主/任期、四循环、积压
    ├── 02-dispatch-recovery.json         # 派发、ACK/执行超时回收、重试、stale result
    ├── 03-materialize-bench.json         # 物化吞吐与 P99
    └── 04-worker-runtime.json            # 租约、在途、回调耗时/结果
```

- Dashboard JSON 与告警规则一起进 Git；K8s 部署时以带 `grafana_dashboard: "1"` 标签的 ConfigMap 挂载（假设）。
- Dashboard 校验（CI）：`scripts/ci/validate-dashboards.sh`（或 Go 小工具）检查 JSON 合法、必备字段（uid / title / panels / datasource）、面板 PromQL 引用的指标名存在于导出指标目录中。

### 7.3 日志与审计

- 结构化日志（`slog` JSON）：`instance_id`、`term`、`execution_id`、`fence_token`、`loop`、`err`。
- `audit_events` 为持久审计：`actor_id` 可区分故障前后 Scheduler 实例；attempt 的 `dispatched_at / ack_at / finished_at / duration_ms` 支撑执行时间追踪。

---

## 8. 故障演练（四类故障可重复）

目录：`hack/drills/`

```text
hack/drills/
├── lib.sh                              # 通用：等待、采集指标、导出 SQL 证据
├── 01-scheduler-leader-failover.sh     # 删除 Leader key / 强杀 Leader Pod
├── 02-worker-kill.sh                   # 回调进行中 SIGKILL Worker
├── 03-etcd-raft-leader-failure.sh      # 3 节点 etcd 停掉 Raft Leader
├── 04-postgres-primary-switch.sh       # PostgreSQL Primary 切换
├── verify-invariants.sql               # 演练后不变量检查
└── evidence/<drill-id>/<UTC时间戳>/
    ├── timeline.log                    # 带时间戳的关键事件
    ├── metrics_*.prom                  # 演练前/中/后指标抓取
    ├── sql_attempts.txt / sql_audit_events.txt / sql_invariants.txt
    └── summary.md                      # 结论与截图
```

| # | 场景 | 注入方式 | 预期系统行为 | 证据要点 |
| --- | --- | --- | --- | --- |
| 1 | Scheduler 选主切换 | 删除 Leader 选举 key（或强杀 Leader Pod） | 约 1.21s 新任期接管；旧任期 context 取消，四循环同时退出；旧 Leader 已派发但未完成的 attempt 按 deadline 于 24.3s 被回收，并以更大 fence token 重试成功 | 接管耗时、attempt 时间线、`actor_id` 前后不同、`reclaims_total{reason}` |
| 2 | Worker 强杀 | 回调进行中 `kill -9` Worker | 5s 租约到期后从注册表移除；attempt 按 `exec_deadline` 回收为 `exec_timeout`；新 attempt 以更大 token 在其它 Worker 成功 | 注册表事件、attempt 状态、token 单调 |
| 3 | etcd Raft Leader 失效 | 3 节点 etcd 中停掉 Leader 节点 | Session/租约失效 → 任期 context 取消 → 重参选；Watch 断流或 compact 后自动重同步；无并发派发产生的双活跃 attempt | 选主日志、`registry_resync_total`、不变量检查 0 行 |
| 4 | PostgreSQL Primary 切换 | `pg_ctl promote` 备库 / 杀掉 Primary | 在途事务失败回滚、循环重连重试；切换后无 execution 丢失、无重复活跃 attempt | 错误率尖峰后恢复、`sql_invariants`、最终 execution 计数 |

`verify-invariants.sql` 核心断言（均应返回 0 行）：

```sql
-- 每个 execution 至多一个活跃 attempt
SELECT execution_id, count(*) FROM attempts
WHERE status IN ('pending_ack', 'running')
GROUP BY execution_id HAVING count(*) > 1;

-- 重复物化检查
SELECT schedule_id, scheduled_at, count(*) FROM executions
GROUP BY 1, 2 HAVING count(*) > 1;
```

---

## 9. 调度物化基线与验收（性能）

| 项目 | 基线值 |
| --- | --- |
| 数据集 | 本机 5 万条到期 schedule |
| Materializer 并发 | 4 |
| 吞吐 | 1266 executions/s |
| 物化延迟 | P99 4.96ms（假设口径：单条 schedule 物化延迟） |
| 一致性 | execution 数 == 到期 schedule 数；重复物化 = 0 |
| 幂等 | 相同 Idempotency-Key 重放不产生第二条 execution |

- 压测 harness：`test/bench/materialize`（Go），seed 脚本生成 5 万到期 schedule，结果落 `hack/bench/results/<时间戳>.json`。
- 断言 SQL：

```sql
SELECT (SELECT count(*) FROM executions) = (SELECT count(*) FROM schedules WHERE next_run_at <= $t0); -- true
SELECT count(*) FROM (SELECT 1 FROM executions GROUP BY schedule_id, scheduled_at HAVING count(*) > 1) d; -- 0
```

---

## 10. 交付：CI/CD 与部署

### 10.1 CI 门禁（`.github/workflows/ci.yml`）

| Job | 命令 / 内容 |
| --- | --- |
| 单测 | `go test ./...` |
| Race | `go test -race ./...` |
| Vet | `go vet ./...` |
| 集成测试 | `go test -tags=integration ./test/integration/...`（services: PostgreSQL、etcd） |
| Kustomize 渲染 | `kustomize build deploy/kustomize/overlays/dev`、`.../prod` 均成功 |
| promtool | `promtool check rules deploy/observability/prometheus/rules/*.yaml` |
| Dashboard 校验 | `scripts/ci/validate-dashboards.sh` |

### 10.2 发布（`.github/workflows/release.yml`）

- 触发：推送 tag（`v*`）。
- 步骤：`docker buildx build` → `ghcr.io/<owner>/tick-scheduler:<tag>`（单镜像多入口：`scheduler` / `worker` / `migrate`，或分镜像，按需二选一）→ 推送 GHCR。

### 10.3 Kustomize + Argo CD

```text
deploy/kustomize/base/
├── kustomization.yaml
├── namespace.yaml
├── configmap.yaml
├── scheduler-deployment.yaml     # replicas >= 2，/healthz /readyz /metrics
├── worker-deployment.yaml        # replicas >= 2
├── services.yaml
├── pdb.yaml
└── migration-job.yaml            # Argo CD PreSync Hook + sync-wave "-5"
deploy/kustomize/overlays/{dev,prod}/
├── kustomization.yaml            # images.newTag、副本数、资源限制
└── patches/
deploy/argocd/application.yaml    # Application → overlays/prod，automated sync
```

部署顺序（sync-wave + PreSync 迁移 Hook）：

| 阶段 | 资源 | 注解 |
| --- | --- | --- |
| PreSync | 迁移 Job（`tick-migrate up`，幂等、advisory lock） | `argocd.argoproj.io/hook: PreSync`、`sync-wave: "-5"`、`hook-delete-policy: BeforeHookCreation` |
| -1 | Namespace / ConfigMap / Secret | `argocd.argoproj.io/sync-wave: "-1"` |
| 0 | Service | `sync-wave: "0"` |
| 1 | Scheduler Deployment | `sync-wave: "1"` |
| 2 | Worker Deployment | `sync-wave: "2"` |
| 3 | Prometheus 规则 / Dashboard ConfigMap / ServiceMonitor | `sync-wave: "3"` |

迁移策略：expand/contract，保证 PreSync 迁移先于新版本 Pod 启动，旧版本 Pod 在滚动期间仍可工作。

---

## 11. 配置项

| 配置 | 默认值 | 说明 |
| --- | --- | --- |
| `TICK_INSTANCE_ID` | Pod 名 + 随机后缀 | 实例 ID，写入审计 `actor_id` |
| `TICK_DATABASE_URL` | — | PostgreSQL DSN |
| `TICK_ETCD_ENDPOINTS` | — | etcd 地址列表 |
| `TICK_ELECTION_PREFIX` | `/tick-scheduler/election` | 选主前缀 |
| `TICK_ELECTION_TTL` | 10s（假设） | 选主 Session 租约 |
| `TICK_WORKER_KEY_PREFIX` | `/tick-scheduler/workers/` | Worker 注册前缀 |
| `TICK_WORKER_LEASE_TTL` | 5s | Worker 自注册租约 |
| `TICK_MATERIALIZER_CONCURRENCY` | 4 | materializer 并发 |
| `TICK_MATERIALIZER_BATCH` | 可调 | 单批领取条数 |
| `TICK_ACK_TIMEOUT` | 5s（假设） | ACK 超时 |
| `TICK_RECOVERY_INTERVAL` | 1s | 回收循环间隔 |
| `TICK_RECOVERY_BATCH` | 可调 | 单次回收条数 |
| `TICK_DISPATCH_CONCURRENCY` | 可调 | 派发并发 |
| `TICK_METRICS_ADDR` | `:9090` | /metrics 监听地址 |
| `TICK_WORKER_GRPC_ADDR` / `TICK_WORKER_ADVERTISE_ADDR` | `:9091` | Worker gRPC 监听 / 注册广播地址 |

---

## 12. 测试策略

- **单测**：Cron/Once 下次触发计算（含 IANA 时区与 DST 边界）、退避公式、状态机转移、fencing 守卫、注册表快照+增量合并逻辑（fake Watch）。
- **集成测试**（testcontainers：PostgreSQL + etcd）：
  - 物化：并发 4 materializer 下 execution 数 == 到期 schedule 数、重复 0、Idempotency-Key 重放只 1 条。
  - 回收 CTE：ack_timeout / exec_timeout 区分、重试与终结分流、退避、审计事件一次事务落库。
  - 约束：插入第二个活跃 attempt 被部分唯一索引拒绝；违反 CHECK 被拒绝。
  - 注册表：人为触发 compaction（写入大量 key 后 compact）验证自动重同步。
  - 选主：删除 Leader key 后旧任期四循环全部退出、新任期接管。
- **Race / Vet**：CI 门禁。
- **故障演练**：`hack/drills/*` 脚本 + 证据。
- **性能**：`test/bench/materialize`。

---

## 13. 实施里程碑（2026.06 – 2026.08）

| 阶段 | 内容 | 产出 |
| --- | --- | --- |
| M1（6 月上旬） | 仓库骨架、schema + 迁移、Once/Cron 计算（IANA 时区）、Materializer + 物化压测 harness | 迁移文件、materializer、bench |
| M2（6 月下旬） | etcd 选主与任期 context、Worker 5s 租约注册、注册表（快照 R + Watch(WithRev(R)) + compact 重同步） | election / registry / worker registrar |
| M3（7 月上旬） | Dispatcher、Worker HTTP 执行器、Attempt/Execution 状态机、fencing、回收 CTE、退避、审计 | 完整调度闭环 + 集成测试 |
| M4（7 月下旬） | Prometheus 指标、Grafana 即代码、告警规则、CI 门禁、Dockerfile、Kustomize、Argo CD、GHCR 发布 | ci.yml / release.yml / deploy |
| M5（8 月） | 四类故障演练脚本与证据、物化基线复测、文档收敛 | hack/drills/evidence、基线结果 |

---

## 14. 验收清单（简历要点 → 证据映射）

| 简历要点 | 验收方式 | 证据位置 |
| --- | --- | --- |
| 租约丢失即 cancel 任期 context，四循环同时退出并重新参选 | 集成测试 + 演练 1/3 | `test/integration`、`hack/drills/evidence/01-*`、`03-*` |
| Worker 5s 租约自注册；Get 快照 revision R + Watch(WithRev(R))；compact 自动重同步 | 集成测试 + 代码 | `internal/registry`、`TestRegistrySnapshotWatchAndCompactionResync` |
| 每个 execution 仅一个活跃 attempt（partial unique index） | 约束测试 + 不变量 SQL | `verify-invariants.sql` |
| fencing token 由 IDENTITY 保证单调、CHECK 绑定状态与时间字段 | 迁移 SQL + 约束测试 | `migrations/0001_init.up.sql` |
| 回收收敛为单条 CTE，一事务内区分 ACK 超时/执行超时、重试或终结、退避、审计 | 集成测试 + 代码评审 | `internal/store/postgres/reclaim.go`、`internal/reclaimer` |
| 1.21s 接管、24.3s 回收、更大 token 重试成功、actor_id 区分前后实例 | 演练 1 证据 | `hack/drills/evidence/01-*` |
| 四类故障脚本与证据 | 演练 1–4 | `hack/drills/` |
| 5 万到期 schedule、4 materializer：1266 exec/s、P99 4.96ms、一致、重复 0、幂等重放 | 压测 + 断言 SQL | `test/bench/materialize`、`hack/bench/results/` |
| CI 门禁：单测 / 集成 / race / vet / Kustomize 渲染 / promtool / Dashboard 校验 | CI 配置 + 绿色运行记录 | `.github/workflows/ci.yml`、`scripts/ci/` |
| tag 触发镜像发布至 GHCR | release 工作流 + 包记录 | `.github/workflows/release.yml` |
| Argo CD + Kustomize sync-wave 与 PreSync 迁移 Hook | 渲染产物 + Application | `deploy/kustomize`、`deploy/argocd` |
| Scheduler/Worker 自定义 Prometheus 指标；Grafana 配置即代码 | 指标目录 + Dashboard JSON | 本文档 §7、`deploy/observability/` |

---

## 15. 假设与待确认

1. **Scheduler ↔ Worker 协议**：选用 gRPC 服务端流（ACK 为首帧，Result 为终帧）；简历未指定协议。
2. **管理 API 形态**：`POST /v1/schedules` 等 REST 接口与 `Idempotency-Key` 作用域为补全设计；简历只要求「相同 Idempotency-Key 重放不产生第二条 execution」。
3. **失败分类**：非 2xx、网络错误、超时统一按失败重试至 `max_attempts`，未区分永久性错误。
4. **Misfire 策略**：默认 skip，不补发错过的周期。
5. **默认参数**：`election TTL = 10s`、`ack_timeout = 5s` 为假设值，可配置。
6. **P99 4.96ms 口径**：理解为单条 schedule 物化延迟（`tick_scheduler_materialize_item_seconds`）。
7. **Dashboard 校验工具**：CI 内自研 lint 脚本（JSON 结构 + 指标名存在性 + 必备字段）。
8. **Grafana 部署方式**：K8s 下以 ConfigMap（`grafana_dashboard: "1"`）加载，或独立 provisioning；二选一在部署阶段确定。

---

## 16. 实现对照与实测结果（2026-12-28 落地记录）

本章节记录最终实现与本骨架文档的差异，以及本机实测数据；日常使用说明见 [README.md](README.md)。

### 16.1 与骨架设计的差异

| 项 | 骨架中的假设 | 实际实现 |
| --- | --- | --- |
| 集成测试基础设施 | testcontainers-go | 真实 PostgreSQL + etcd，通过 `TICK_TEST_PG_DSN` / `TICK_TEST_ETCD_ENDPOINT` 注入（本地用 compose 容器，CI 用 service + docker run），`-tags=integration` |
| 审计事件类型 | 含 `execution.created` 示例 | 实际：`attempt.dispatched / acked / succeeded / failed / ack_timeout / exec_timeout`、`execution.succeeded / failed / retry_scheduled` |
| 管理 API | `pause` / `resume` / `cancel` | 已实现 `POST /v1/schedules`、`GET /v1/schedules/{id}`、`pause`、`cancel`、执行列表/详情/审计、健康与指标；**未实现 `resume`** |
| 选主任期取消条件 | 租约丢失 | 租约失效（Session.Done）**或**监听到自身 Leader Key 被删除/改写（Watch Leader Key）二者任一都会 cancel 任期 context |
| Idempotency-Key | schedule 级去重、重放不产生第二条 execution | schedule 级去重；仅 `once` 类型把 key 透传到 `executions.idempotency_key`，**cron 每次触发各自独立**（演练 04 中发现的缺陷已修复并加回归测试） |
| PostgreSQL 多主机 DSN | 未提及 | 必须 `target_session_attrs=read-write&connect_timeout=3`，否则主库宕机时 pgx 连接已停主机要等 OS TCP 超时（约 120s）；加上后实测 10s 内恢复 |
| 代码评审/静态检查 | 代码评审 | gofmt + `go vet` + `go test -race`（CI Linux）+ 集成测试 `-race` + 迁移/约束测试 |
| 指标 | 见 §7 | 见 `internal/observability/metrics.go`（23 个 `tick_*` 指标）；Dashboard 校验脚本从该文件解析指标目录 |

### 16.2 实测数据（本机 Docker Desktop / WSL2，16 逻辑核）

**物化基线**（50,000 到期 schedule、4 materializer、batch 200）：

| 指标 | 简历基线 | 本次实测 |
| --- | --- | --- |
| 吞吐 | 1266 exec/s | 2076.69 exec/s |
| P99 单条物化延迟 | 4.96 ms | 5.23 ms |
| 物化记录数 / 重复 | — / 0 | 50,000 / 0 |
| 幂等重放 | 不产生第二条 | 返回同一 schedule，execution 数不增 |

**四类故障演练**（证据位于 `hack/drills/evidence/<drill>/<UTC 时间戳>/`，均校验 4 项不变量 = 0）：

| 演练 | 简历基线 | 本次实测 |
| --- | --- | --- |
| 01 Leader 故障切换 | 1.21s 接管；24.3s 回收 | 1.060s 接管；exec_deadline 后 70ms 回收（ACK 后 24.070s）；旧任期循环全停；attempt 1→2 栅栏单调；actor_id 区分前后任 Leader |
| 02 Worker 强杀 | 5s 租约自注册 | kill 后 6.546s etcd key 过期、7.076s 注册表移除；attempt 1 按 exec_timeout 回收，attempt 2 由存活 Worker 成功 |
| 03 etcd Raft Leader 故障 | — | 2.096s 选出新 Raft Leader（term 2→3），2.719s 控制面恢复；Scheduler 未发生选主切换（scheduler-b 全程 Leader；证据 summary 的 0→1 为旧脚本误算，已修正），故障前后任务均成功执行 |
| 04 PostgreSQL 主切换 | — | 同步流复制生效后停主库并 `pg_promote` 提升备库；切换 8.313s，停机后 10.131s 恢复产出成功执行；故障时 total/succeeded=6/6，恢复后 12/12，failed=0，不变量 0 |

### 16.3 交付物清单

- 源码：`cmd/`、`internal/`、`api/proto/`、`gen/`、`test/`
- 部署：`Dockerfile`、`deploy/compose`、`deploy/kustomize`、`deploy/argocd`、`deploy/observability`
- 演练与压测：`hack/drills`（4 脚本 + `run-all.sh` + `lib.sh` + 证据）、`hack/bench`、`hack/callback-server.py`
- CI/CD：`.github/workflows/ci.yml`（unit / race / integration / manifests）、`release.yml`（tag → GHCR）
- 工具：`Makefile`、`scripts/ci/validate_dashboards.py`
