# 03 数据模型与正确性不变量
tick-scheduler 把 PostgreSQL 当作唯一事实来源（Single Source of Truth）：Scheduler 不在内存里协调任务状态，多副本之间的正确性依靠 **表约束、条件更新、行锁和单语句事务** 兜底。本文逐表、逐约束、逐段 SQL 说明“它防住了什么竞态”，所有结论都能落到仓库源码与测试行号上。正确性证据见集成测试 [store_test.go](../test/integration/store_test.go)、演练不变量 [verify-invariants.sql](../hack/drills/verify-invariants.sql) 以及 2026-12-28 的本机实测（[local.json](../hack/bench/results/local.json)、`hack/drills/evidence/`）。

## 读完这篇你能回答什么
- 四张表各自存什么、为什么是 1:N 关系，为什么 `audit_events.fence_token` 故意没有外键。
- `attempts_one_active_uq`、`executions_idem_key_uq`、`schedules_idem_key_uq`、`UNIQUE (schedule_id, scheduled_at)`、`fence_token IDENTITY`、各类时间 CHECK 分别防什么 bug。
- 两个 materializer 同时物化、两个 dispatcher 同时认领、Leader 切换瞬间新旧 Leader 重叠，为什么不会被重复物化或重复认领（以及为什么回调副作用仍可能重复）。
- fencing token（栅栏令牌，单调递增的尝试编号，用于拒绝过期写入）如何挡住旧 attempt 的迟到结果；`ReclaimExpired` 与 `ApplyResult` 同时发生谁赢。
- 为什么 `ReclaimExpired` 是一条数据修改 CTE（Common Table Expression，公用表表达式），而不是“先查后改”。
- `Idempotency-Key`（幂等键）的两级作用域、201 与 200 的判定，以及 cron 透传 key 的真实回归 bug。
- 退避公式在 Go 与 SQL 中是否一致、Equal Jitter（等抖动）的上下界、`next_attempt_at` 的单位与取整。
- 哪些操作在事务里、锁顺序是什么、为什么把决策下沉到 SQL。

### 30 秒口述版（背这一段就能开场）

> “数据模型四张表：`schedules` 存调度定义，`executions` 存一次计划时刻的业务执行，`attempts` 存一次具体派发（`fence_token` 是主键也是单调栅栏令牌），`audit_events` 只追加记录谁在哪个 attempt 上做了什么决策。正确性靠五条不变量：同一 execution 至多一个活跃 attempt（部分唯一索引 `attempts_one_active_uq`）；旧结果写不回去（`WHERE fence_token=$1 AND status='running'`）；同一计划时刻只物化一次（`UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING`）；创建幂等（`Idempotency-Key` 部分唯一索引，只对 once 透传到 execution）；状态与时间字段自洽（各类 CHECK）。三条队列式领取——物化、认领、回收——都用 `FOR UPDATE SKIP LOCKED`，回收收敛成一条数据修改 CTE。语义是 at-least-once，不是 exactly-once。”

五条主线（后面各节都挂在这五条上）：

| # | 不变量 | 数据库机制 | 详见 |
|---|---|---|---|
| 1 | 同一 execution 同时至多一个活跃 attempt | `attempts_one_active_uq` 部分唯一索引 + `FOR UPDATE SKIP LOCKED` 认领 | §2.3、§4、§5.3 |
| 2 | 过期 attempt 的迟到结果写不回去 | `fence_token` IDENTITY 单调递增 + `WHERE fence_token=$1 AND status='running'/'pending_ack'` | §3.7、§4、§5.4、§5.5 |
| 3 | 同一 schedule 同一时刻只物化一次 | `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` | §2.2、§5.2 |
| 4 | 同一 `Idempotency-Key` 不产生第二条 schedule / once execution | `schedules_idem_key_uq`、`executions_idem_key_uq` 两个部分唯一索引 | §7 |
| 5 | 状态、时间、重试参数自洽 | 各类 CHECK 约束 + 退避公式 Go/SQL 同规格 | §2、§8 |

## 1. 领域模型：四张表一张图
一句话解释四个实体：

| 实体 | 表 | 一句话含义 | 主键 | 关系 |
|---|---|---|---|---|
| Schedule | `schedules` | 调度定义：once 在某个时刻触发一次，cron 按表达式周期触发；带回调配置与重试策略 | `id` | 1 个 schedule 产生 N 个 execution |
| Execution | `executions` | 一个计划时刻的一次业务执行，状态为 pending / running / succeeded / failed | `id` | 1 个 execution 经历 N 次 attempt、有 N 条审计 |
| Attempt | `attempts` | 对某个 execution 的一次具体派发；`fence_token` 既是主键也是栅栏令牌 | `fence_token` | 与 `audit_events` 通过 `fence_token` 逻辑关联，无外键 |
| AuditEvent | `audit_events` | 只追加（append-only）的状态变更审计：谁（`actor_id`）在哪个 attempt 上做了什么决策 | `id` | 1 个 execution 对应 N 条 |

```mermaid
erDiagram
    SCHEDULES ||--o{ EXECUTIONS : "1:N 物化生成"
    EXECUTIONS ||--o{ ATTEMPTS : "1:N 每次认领"
    EXECUTIONS ||--o{ AUDIT_EVENTS : "1:N 审计记录"
    ATTEMPTS ||..o{ AUDIT_EVENTS : "fence_token 逻辑引用(无外键)"
    SCHEDULES {
        bigint id PK
        text kind
        text status
        timestamptz next_run_at
    }
    EXECUTIONS {
        bigint id PK
        bigint schedule_id FK
        timestamptz scheduled_at
        text status
        int attempt_count
    }
    ATTEMPTS {
        bigint fence_token PK
        bigint execution_id FK
        text status
        timestamptz ack_deadline
        timestamptz exec_deadline
    }
    AUDIT_EVENTS {
        bigint id PK
        bigint execution_id FK
        bigint fence_token
        text event_type
    }
```
为什么这样拆：

- **Schedule 与 Execution 分开**：cron 每次触发生成独立 execution，不能把上次结果覆盖到 schedule 上；once 执行完 schedule 置 `completed`，历史 execution 仍保留。
- **Execution 与 Attempt 分开**：一个 execution 可能被多次派发（失败重试、ACK 超时、执行超时），`attempt_count` 记录已尝试次数，每次尝试有独立 worker、超时时间和结果；`attempts_one_active_uq` 保证同一 execution 同时至多一个活跃 attempt。
- **Attempt 与 AuditEvent 不建外键**：审计只追加不修改，DDL 中 `audit_events.fence_token BIGINT` 可空且没有 `REFERENCES attempts`（[0001_init.up.sql:95-103](../internal/store/migrations/0001_init.up.sql)）；代价是数据库不校验 token 是否存在，依赖所有写入路径写非空真值。

状态集合与 `domain` 包、演练校验一致：活跃 attempt 为 `pending_ack`、`running`（`domain.IsActiveAttempt`，[domain.go:138-142](../internal/domain/domain.go)），对应 `attempts_one_active_uq`；终态 attempt 为 `succeeded`、`failed`、`ack_timeout`、`exec_timeout`（[domain.go:144-151](../internal/domain/domain.go)）；终态 execution 为 `succeeded`、`failed`（[domain.go:154-156](../internal/domain/domain.go)），与 `finished_at` 非空等价。

## 2. 逐表详解：每个约束都在防一个 bug
### 2.1 `schedules`：调度定义
DDL 位于 [0001_init.up.sql:9-40](../internal/store/migrations/0001_init.up.sql)。下表覆盖全部字段、约束与索引：“防什么 bug”即该约束存在的理由。

| 字段 / 约束 | 类型 / 定义 | 约束与默认 | 防什么 bug / 说明 |
|---|---|---|---|
| `id` | `BIGINT` | `GENERATED ALWAYS AS IDENTITY PRIMARY KEY` | 自增主键；IDENTITY 由序列生成，防手工写入冲突 |
| `name` | `TEXT` | `NOT NULL` | 无 DB 长度 CHECK；API 校验非空且 <=200 字符（[api.go:121-124](../internal/api/api.go)） |
| `kind` | `TEXT` | `NOT NULL`，`CHECK (kind IN ('once','cron'))` | 防止未知类型进入物化器 |
| `timezone` | `TEXT` | `NOT NULL DEFAULT 'UTC'` | 无 DB CHECK；API 用 `schedule.LoadLocation` 校验（[api.go:129-135](../internal/api/api.go)） |
| `cron_expr` / `run_at` | `TEXT` / `TIMESTAMPTZ` | 均可空 | 分别存 cron 表达式与 once 计划时刻；与 `kind` 的互斥由下方复合 CHECK 保证 |
| `next_run_at` | `TIMESTAMPTZ` | 可空 | 下一次应被物化的时刻；active 时必须有值 |
| `status` | `TEXT` | `NOT NULL DEFAULT 'active'`，`CHECK (status IN ('active','paused','completed','canceled'))` | 只允许四种生命周期状态 |
| `callback_method` | `TEXT` | `NOT NULL DEFAULT 'POST'`，`CHECK (callback_method IN ('GET','POST','PUT','PATCH','DELETE'))` | HTTP 方法白名单 |
| `callback_url` | `TEXT` | `NOT NULL` | API 校验绝对 http(s) URL（[api.go:145-148](../internal/api/api.go)） |
| `callback_headers` / `callback_body` | `JSONB` / `JSONB` | headers `NOT NULL DEFAULT '{}'`；body 可空 | headers 为 Go `map[string]string` 序列化；body 未传或 `null` 时不写 |
| `timeout_ms` / `max_attempts` | `INTEGER` / `INTEGER` | 均 `NOT NULL`；`timeout_ms > 0`；`max_attempts >= 1` | 前者防非正超时；后者为最大尝试次数，**含首次**，禁止 0 次或负值 |
| `backoff_base_ms` / `backoff_max_ms` | `BIGINT` / `BIGINT` | 均 `NOT NULL`；`backoff_base_ms >= 0`；`backoff_max_ms >= backoff_base_ms` | 基数不可为负；上限不得小于基数，保证 `LEAST(max, base*2^n)` 语义明确 |
| `idempotency_key` | `TEXT` | 可空 | 空字符串写入时转 NULL（[schedules.go:90-92](../internal/store/postgres/schedules.go)） |
| `created_at` / `updated_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` | `updated_at` 在 Pause / Cancel / 物化推进时显式写 `now()` |
| kind 一致 CHECK | `:31-32` | `(kind='cron') = (cron_expr IS NOT NULL AND run_at IS NULL)`；`(kind='once') = (run_at IS NOT NULL AND cron_expr IS NULL)` | 防止“cron 带 run_at”或“once 无 run_at”的半成品行进入物化器，避免 `Plan` 运行期报错或二义 |
| next_run_at 状态 CHECK | `:33-34` | `status <> 'active' OR next_run_at IS NOT NULL`；`status <> 'completed' OR next_run_at IS NULL` | active 必须有排期（防因 NULL 永不满足 `next_run_at <= $1` 而悄悄不调度）；completed 必须无排期（防残留，强制 once 物化传 nil，[materialize.go:73-76](../internal/store/postgres/materialize.go)） |
| `schedules_due_idx` | 部分索引 | `(next_run_at) WHERE status = 'active'` | 加速物化领取到期 schedule；只索引 active 行，避免历史行膨胀 |
| `schedules_idem_key_uq` | 部分唯一索引 | `UNIQUE (idempotency_key) WHERE idempotency_key IS NOT NULL` | 防止同一非空 key 创建两条 schedule；`ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL` 依赖它推断冲突 |

### 2.2 `executions`：一次业务执行
DDL 位于 [0001_init.up.sql:42-63](../internal/store/migrations/0001_init.up.sql)。

| 字段 / 约束 | 类型 / 定义 | 约束与默认 | 防什么 bug / 说明 |
|---|---|---|---|
| `id` | `BIGINT` | `GENERATED ALWAYS AS IDENTITY PRIMARY KEY` | 自增主键 |
| `schedule_id` | `BIGINT` | `NOT NULL REFERENCES schedules (id)` | 外键，未声明 `ON DELETE`，默认 NO ACTION；不会出现无主执行 |
| `scheduled_at` | `TIMESTAMPTZ` | `NOT NULL` | 计划触发时刻：once 用 `run_at`，cron 用被领取的 `next_run_at` |
| `status` | `TEXT` | `NOT NULL DEFAULT 'pending'`，`CHECK (status IN ('pending','running','succeeded','failed'))` | 执行状态机取值范围 |
| `attempt_count` | `INTEGER` | `NOT NULL DEFAULT 0`，`CHECK (attempt_count >= 0)` | 已认领次数，认领时自增；负值无意义 |
| `next_attempt_at` | `TIMESTAMPTZ` | 可空 | 下次可被认领时刻；pending 时必须有值 |
| `idempotency_key` / `last_error` | `TEXT` | 均可空 | 前者仅 once 继承 schedule 的 key；后者为最近失败原因，成功时置 NULL |
| `created_at` / `finished_at` | `TIMESTAMPTZ` | `created_at NOT NULL DEFAULT now()`；`finished_at` 可空 | 物化时间；终态时刻，与终态等价 |
| `UNIQUE (schedule_id, scheduled_at)` | 表内唯一约束（`:54`，未显式命名） | 同左 | 防止同一 schedule 同一计划时刻被物化两次（重复触发、重复回调）；物化用 `ON CONFLICT DO NOTHING` 收尾 |
| pending 时间 CHECK | `:55` | `status <> 'pending' OR next_attempt_at IS NOT NULL` | 防止 pending 行永不满足 `next_attempt_at <= now()` 成为僵尸待办 |
| running 次数 CHECK | `:56` | `status <> 'running' OR attempt_count > 0` | 防止未认领过的 execution 处于 running，破坏“running 必有活跃 attempt” |
| 终态 CHECK | `:57` | `(status IN ('succeeded','failed')) = (finished_at IS NOT NULL)` | 防止终态缺结束时间或非终态写结束时间；告警/查询按 `finished_at` 判断终态时可信 |
| `executions_idem_key_uq` | 部分唯一索引 `:60-61` | `UNIQUE (idempotency_key) WHERE idempotency_key IS NOT NULL` | 防止同一 once 幂等键出现第二条 execution；直接插入重复 key 报 `23505`，测试断言约束名（[store_test.go:192-199](../test/integration/store_test.go)） |
| `executions_dispatch_idx` | 部分索引 `:62` | `(next_attempt_at) WHERE status = 'pending'` | 加速 `ClaimForDispatch` 的 `status='pending' AND next_attempt_at <= now()`；只索引 pending 行 |
| `executions_schedule_idx` | 索引 `:63` | `(schedule_id, scheduled_at DESC)` | 服务按 schedule 过滤；`ListExecutions` 实际 `ORDER BY id DESC`，列不完全一致，可能仍需排序或走主键（见 §2.5） |

### 2.3 `attempts`：一次具体派发
DDL 位于 [0001_init.up.sql:65-93](../internal/store/migrations/0001_init.up.sql)。

| 字段 / 约束 | 类型 / 定义 | 约束与默认 | 防什么 bug / 说明 |
|---|---|---|---|
| `fence_token` | `BIGINT` | `GENERATED ALWAYS AS IDENTITY PRIMARY KEY` | 主键兼单调栅栏令牌；新尝试拿到更大、从未用过的 token；IDENTITY 保证递增但**不保证连续**（回滚不回退序列） |
| `execution_id` | `BIGINT` | `NOT NULL REFERENCES executions (id)` | 外键 |
| `attempt_no` | `INTEGER` | `NOT NULL CHECK (attempt_no >= 1)` | 第几次尝试，从 1 开始 |
| `status` | `TEXT` | `NOT NULL CHECK (status IN ('pending_ack','running','succeeded','failed','ack_timeout','exec_timeout'))` | 尝试状态取值范围 |
| `worker_id` | `TEXT` | `NOT NULL` | 选中的 Worker 实例 ID |
| `dispatched_at` / `ack_deadline` | `TIMESTAMPTZ` / `TIMESTAMPTZ` | 前者 `NOT NULL DEFAULT now()`；后者 `NOT NULL` 且 CHECK `ack_deadline > dispatched_at`（`:81`） | 派发时刻（`ClaimForDispatch` 显式传 Go `time.Now()`）；ACK 截止，CHECK 防止 `ack_timeout <= 0` 写出无意义截止 |
| `ack_at` / `exec_deadline` / `finished_at` | `TIMESTAMPTZ` | 均可空 | 收到 ACK 的时刻；执行截止 `ack_at + timeout_ms`；终态时刻（三者与状态由下方 CHECK 绑定） |
| `http_status` / `error_code` / `duration_ms` | `INTEGER` / `TEXT` / `BIGINT` | 均可空；`duration_ms IS NULL OR duration_ms >= 0` | 回调 HTTP 状态码；错误码（`http_non_2xx`、`timeout`、`network_error`、`ack_timeout`、`exec_timeout`，无 CHECK）；耗时防负数，回收用 `GREATEST(0, ...)` 防时钟回拨（[reclaim.go:41-42](../internal/store/postgres/reclaim.go)） |
| `UNIQUE (execution_id, attempt_no)` | 表内唯一约束 `:80` | 同左 | 防止同一 execution 出现两个同号 attempt；与 `attempt_count` 自增配合严格 1,2,3… |
| `ack_at` 状态 CHECK | `:82` | `(status IN ('pending_ack','ack_timeout')) = (ack_at IS NULL)` | 把“未 ACK/ACK 超时”与 `ack_at IS NULL` 绑定，防止状态与时间字段互相矛盾 |
| `exec_deadline` 状态 CHECK | `:83` | `(status IN ('running','succeeded','failed','exec_timeout')) = (exec_deadline IS NOT NULL)` | 保证 running 及之后状态都有执行截止；`pending_ack`/`ack_timeout` 没有 |
| 时间先后 CHECK | `:84` | `exec_deadline IS NULL OR ack_at IS NULL OR exec_deadline > ack_at` | 执行截止必须晚于 ACK 时刻 |
| `finished_at` 状态 CHECK | `:85` | `(status IN ('succeeded','failed','ack_timeout','exec_timeout')) = (finished_at IS NOT NULL)` | 四个终态必须有结束时间，活跃态必须没有；测试对非法组合断言 `23514`（[store_test.go:238-250](../test/integration/store_test.go)） |
| `attempts_one_active_uq` | 部分唯一索引 `:88-90` | `UNIQUE (execution_id) WHERE status IN ('pending_ack','running')` | 同一 execution 同时至多一个活跃 attempt，是防“双派发/双执行”的**最后防线**；插入第二个 `pending_ack` 或 `running` attempt 均报 `23505`（[store_test.go:223-236](../test/integration/store_test.go)） |
| `attempts_reclaim_ack_idx` / `attempts_reclaim_exec_idx` | 部分索引 `:91-92` | `(ack_deadline) WHERE status='pending_ack'`；`(exec_deadline) WHERE status='running'` | 分别服务 ACK 超时与执行超时回收的谓词形状 |
| `attempts_execution_idx` | 索引 `:93` | `(execution_id, fence_token)` | 服务 `GetExecution` 的 `WHERE execution_id=$1 ORDER BY fence_token`（[queries.go:49](../internal/store/postgres/queries.go)） |

由 CHECK 唯一确定的时间字段组合：`pending_ack` 三者全 NULL；`running` 的 `ack_at` 与 `exec_deadline` 非空、`finished_at` 为 NULL；`ack_timeout` 仅 `finished_at` 非空；`succeeded`、`failed`、`exec_timeout` 三者均非空。

### 2.4 `audit_events`：只追加审计
DDL 位于 [0001_init.up.sql:95-105](../internal/store/migrations/0001_init.up.sql)。

| 字段 / 索引 | 类型 / 定义 | 约束与默认 | 说明 |
|---|---|---|---|
| `id` / `occurred_at` | `BIGINT` / `TIMESTAMPTZ` | id `GENERATED ALWAYS AS IDENTITY PRIMARY KEY`；occurred_at `NOT NULL DEFAULT now()` | id 自增，`ListAudit` 按 `id ASC` 排序即写入顺序（[queries.go:107-108](../internal/store/postgres/queries.go)）；occurred_at 未显式传值，用表默认 |
| `actor_id` | `TEXT` | `NOT NULL` | 写事件的 Scheduler 实例 ID（`TICK_INSTANCE_ID` 或 `hostname-<4位hex>`，[config.go:111-122](../internal/config/config.go)）；演练/测试用它区分哪个实例做的决策（[store_test.go:338-340](../test/integration/store_test.go)、[store_test.go:407-412](../test/integration/store_test.go)） |
| `execution_id` | `BIGINT` | `NOT NULL REFERENCES executions (id)` | 外键 |
| `fence_token` | `BIGINT` | 可空，**无外键** | 逻辑指向 attempt；所有写入路径都写非空值；不设外键让回收 CTE 直接批量 `INSERT ... SELECT` 且审计 append-only |
| `event_type` | `TEXT` | `NOT NULL`，无 CHECK | 实际 9 种事件：`attempt.dispatched/acked/succeeded/failed/ack_timeout/exec_timeout`、`execution.succeeded/failed/retry_scheduled`（[domain.go:50-61](../internal/domain/domain.go)）；旧设计稿的 `execution.created` 并未实现 |
| `detail` | `JSONB` | `NOT NULL DEFAULT '{}'` | Go 路径 `json.Marshal`，回收 SQL 用 `jsonb_build_object` |
| `audit_events_execution_idx` | 索引 `:105` | `(execution_id, id)` | 精确匹配 `WHERE execution_id=$1 ORDER BY id ASC LIMIT $2` |

不要审计的动作：创建 schedule、pause/cancel、物化生成 execution（只写首次 `attempt.dispatched` 起的事件）；审计记录的是执行与尝试的状态决策，不是 CRUD 日志。

### 2.5 索引与查询的对应关系
下表按“谓词 + 列形状”列出索引服务的查询。是否真正走索引由规划器按统计信息决定（小表可能顺序扫描），仓库未附带 `EXPLAIN` 证据，这里只给设计对齐关系：

| 查询 / 写入 | 关键谓词 / 排序 | 对应索引 | 代码 |
|---|---|---|---|
| 物化领取到期 schedule | `status='active' AND next_run_at <= $1 ORDER BY next_run_at, id LIMIT $2` | `schedules_due_idx`（谓词一致；`id` 只做并列次级排序） | [materialize.go:41-46](../internal/store/postgres/materialize.go) |
| 按幂等键创建 / 回查 schedule | `ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL`；`WHERE idempotency_key=$1` | `schedules_idem_key_uq` | [schedules.go:94-100](../internal/store/postgres/schedules.go)、[schedules.go:133](../internal/store/postgres/schedules.go) |
| 认领到期 execution | `status='pending' AND next_attempt_at <= now() ORDER BY next_attempt_at, id LIMIT $1` | `executions_dispatch_idx` | [dispatch.go:46-53](../internal/store/postgres/dispatch.go) |
| 按 schedule 列 execution | `schedule_id=$n ... ORDER BY id DESC LIMIT` | `executions_schedule_idx` 可服务 `schedule_id` 过滤；排序列不是 `id`，可能额外排序或走主键 | [queries.go:66-100](../internal/store/postgres/queries.go) |
| 查询 execution 的 attempts | `execution_id=$1 ORDER BY fence_token` | `attempts_execution_idx` | [queries.go:49](../internal/store/postgres/queries.go) |
| 回收过期 attempt | `pending_ack` 过 `ack_deadline` 或 `running` 过 `exec_deadline`，`ORDER BY fence_token LIMIT $1` | `attempts_reclaim_ack_idx` 与 `attempts_reclaim_exec_idx` 分别对齐两个 OR 分支 | [reclaim.go:26-34](../internal/store/postgres/reclaim.go) |
| 查询审计 | `execution_id=$1 ORDER BY id ASC LIMIT $2` | `audit_events_execution_idx` | [queries.go:107-108](../internal/store/postgres/queries.go) |
| 检测重复活跃 attempt | `status IN ('pending_ack','running') GROUP BY execution_id HAVING count(*) > 1` | `attempts_one_active_uq` 的列与谓词形状一致 | [queries.go:139-140](../internal/store/postgres/queries.go) |
| `Stats` 积压指标 | 到期 schedule 数、pending execution 数 | 可复用上述两个部分索引；表小时也可能顺序扫描 | [queries.go:130-132](../internal/store/postgres/queries.go) |

**面试怎么答（口述版）**：如果被问“为什么拆四张表”，先给一句话：“定义、一次触发、一次派发、一条决策日志，四者生命周期不同，所以不能塞进一张表。”然后各补一个理由：schedule 与 execution 分开，是为了 cron 每次触发生成独立 execution、历史结果不被覆盖；execution 与 attempt 分开，是因为一次触发可能重试多次，每次有独立的 worker、超时和结果，`attempt_count` 记次数；audit 与 attempt 只用 `fence_token` 逻辑关联而不建外键，是因为它只追加、由单条 CTE 批量写入，且缺 token 时宁可留给不变量 SQL 校验。被追问“索引怎么设计”就指 §2.5 的表：部分索引只收活跃/待派发行，谓词与查询一致，并主动说“仓库里没有 EXPLAIN 证据，我只能讲预期的索引对齐”。

## 3. PostgreSQL 机制小课堂（结合本项目）
**3.1 MVCC 与 READ COMMITTED**：MVCC（Multi-Version Concurrency Control，多版本并发控制）让读写互不阻塞；READ COMMITTED（读已提交）下每条语句开始时取新快照，只看到语句开始前已提交的数据。本项目 `withTx` 用 `pool.Begin(ctx)` 不开隔离级别，即 READ COMMITTED（[store.go:34-44](../internal/store/postgres/store.go)）；条件 UPDATE 撞上并发已提交修改时，PostgreSQL 会在最新版本上重新判断 WHERE（EvalPlanQual），于是 `MarkAcked` / `ApplyResult` 的栅栏条件能可靠地拒绝过期写入。若改成 REPEATABLE READ，并发更新会报序列化错误（`40001`），现有代码没有重试逻辑。面试答法：选 READ COMMITTED 是因为正确性靠条件更新 + 行锁 + 唯一约束，而不是靠隔离级别兜底。

**3.2 行级锁与 `FOR UPDATE` / `FOR UPDATE OF e`**：`SELECT ... FOR UPDATE` 锁住选中行直到事务结束。物化锁 schedules 行（[materialize.go:46](../internal/store/postgres/materialize.go)），认领锁 executions 行（[dispatch.go:52](../internal/store/postgres/dispatch.go)），回收锁 attempts 行（[reclaim.go:34](../internal/store/postgres/reclaim.go)），`ApplyResult` 用 `FOR UPDATE OF e` 只锁 executions 行（[result.go:73-75](../internal/store/postgres/result.go)）。不用行锁，同一 execution 的结果决策会与回收/重试读改写交错；`OF e` 的作用是只锁需要串行化的表，不阻塞 schedule 配置行。

**3.3 `FOR UPDATE SKIP LOCKED`**：跳过已被其他事务锁住的行，不等待，专为多消费者抢同一队列设计。三处队列式领取都用它：物化到期 schedule、认领 pending execution、回收过期 attempt。只用 `FOR UPDATE` 时后到者会阻塞，等前者提交后重判 WHERE 通常得到 0 行——正确但制造无谓锁等待；连 `FOR UPDATE` 都不用则两事务都通过 WHERE，产生重复物化/认领（唯一约束只能作为报错回滚的最后防线）。面试答法：`SKIP LOCKED` 是并发协作手段，唯一约束是正确性底线，二者互补。

**3.4 单语句数据修改 CTE**：`WITH a AS (UPDATE ... RETURNING ...), b AS (INSERT ... SELECT ... FROM a) SELECT ...` 在一条语句内串起多个数据修改子句，整体是一个原子单位，同语句各子句共享同一快照，只能靠 `RETURNING` 传值。`ReclaimExpired` 用一条 CTE 完成“选过期 attempt → 关闭 attempt → 决策 execution → 写两条审计 → 返回统计输入”（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)）。不用它就得拆成多条语句 + 显式事务 + 应用层循环，多出往返和崩溃窗口；面试时记住：`audited` 未被主查询引用也一定执行一次，`decided` 里的 `ex`/`s` 读取的是语句开始快照，更新后的值通过 `RETURNING` 传递。

**3.5 部分索引（partial index）**：带 WHERE 谓词的索引，只收录满足谓词的行；查询条件必须能推出索引谓词才能命中。本项目有 `schedules_due_idx`（仅 active）、`executions_dispatch_idx`（仅 pending）、两个回收索引（仅 `pending_ack` / `running`）、两个幂等键唯一索引（仅非 NULL）和 `attempts_one_active_uq`（仅活跃态）。不用部分索引，历史完成行会膨胀索引；更重要的是“同一 execution 至多一个活跃 attempt”这种**子集唯一约束**用普通唯一索引无法表达（要么全表唯一导致无法重试，要么只能靠应用层加锁，在多 Leader 下不可靠）。

**3.6 `ON CONFLICT DO NOTHING`**：遇唯一冲突不报错、不插入，`RowsAffected=0`。`CreateSchedule` 带冲突目标 `(idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`（[schedules.go:99](../internal/store/postgres/schedules.go)），只忽略该部分唯一索引冲突，再回查已有行；`MaterializeBatch` 的 `INSERT INTO executions ... ON CONFLICT DO NOTHING` 不带目标（[materialize.go:88-91](../internal/store/postgres/materialize.go)），同时兜住 `UNIQUE (schedule_id, scheduled_at)` 与 `executions_idem_key_uq`，0 行计入 `Duplicates`。面试注意：带目标的 `ON CONFLICT` 必须能推断出对应唯一索引（含部分索引谓词）；不带目标会吞掉该表任意唯一冲突，本项目当前只有两个预期唯一约束，新增唯一约束时要重新审视。

**3.7 `GENERATED ALWAYS AS IDENTITY` 与 fencing token**：标识列由 PostgreSQL 序列生成，不能随意显式写入。`attempts.fence_token` 用它做单调令牌：每次新尝试的 token 从未用过且更大，旧 attempt 的 token 永远无法冒充新 attempt；配合 `WHERE fence_token=$1 AND status='running'` 的等值 + 状态守卫拒绝迟到结果；序列不随事务回滚而回收，所以可能跳号（只保证递增与唯一，不保证连续），测试断言后插入值严格大于前值（[store_test.go:258-266](../test/integration/store_test.go)）。若用时间戳或随机数，会受时钟回拨或碰撞影响。

**3.8 advisory lock（咨询锁，迁移用）**：与表/行无关的应用级锁，用整数 key 约定；`pg_advisory_lock(key)` 是会话级锁，持有到显式解锁或会话断开。迁移器用固定 key `0x7469636b`（ASCII `"tick"`，[migrate.go:17-19](../internal/store/migrate.go)）串行化并发迁移：先 `pool.Acquire` 拿独占连接（[migrate.go:27-31](../internal/store/migrate.go)），加锁（`:33`），`defer` 在 `context.Background()` 上解锁（`:36-38`），再建 `schema_migrations`、逐个 `*.up.sql` 在各自事务中执行并记录版本（`:40-81`）。不用锁，Argo CD PreSync hook 或手工并发执行 `migrate` 会同时判断版本未应用并同时跑 DDL，可能因对象已存在而失败。不用事务级 `pg_advisory_xact_lock` 是因为一次迁移跨越多个文件事务且要先建元数据表，事务锁会提前释放。面试答法：加锁与解锁必须在同一连接上，所以用 `pool.Acquire` 而非 `pool.Exec`；进程崩溃连接断开时 PostgreSQL 自动释放会话锁。

## 4. 并发与竞态分析表
读法：发生顺序 → 可能后果 → 数据库层兜底。**兜底不依赖 etcd 选主，而是靠这一列。**

| 竞态场景 | 发生顺序 | 可能后果 | 兜底机制（约束 / SQL 条件 / 锁） | 代码位置 |
|---|---|---|---|---|
| 两个 materializer 同时物化同一 schedule | 两者同时执行 `SELECT ... FOR UPDATE SKIP LOCKED` | 同一 schedule 同一时刻生成两条 execution，重复回调 | 先到事务锁住 schedule 行，后到者被 `SKIP LOCKED` 跳过；前者同事务推进 `next_run_at` 后提交；重叠/重试还有 `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 兜底 | [materialize.go:41-46](../internal/store/postgres/materialize.go)、[materialize.go:88-99](../internal/store/postgres/materialize.go) |
| 两个 dispatcher 同时认领同一 execution | 两者同时执行认领 CTE，选中同一 pending 行 | 同一 execution 被两个 Worker 各执行一次 | `FOR UPDATE SKIP LOCKED` 只让一个事务锁行并改 `running`；另一个跳过或不再满足 `status='pending'` | [dispatch.go:45-59](../internal/store/postgres/dispatch.go) |
| 同一 execution 重复派发（异常或代码 bug） | 已有活跃 attempt 时又插入第二个 | 同一 execution 两个活跃 attempt 并行执行 | `attempts_one_active_uq` 唯一约束，第二个 INSERT 抛 `23505` 整批回滚 | [0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql)、[dispatch.go:106-112](../internal/store/postgres/dispatch.go) |
| Leader 切换瞬间旧 Leader 残留执行 | 旧 Leader 任期 ctx 取消，in-flight 事务/流尚未结束；新 Leader 已开始循环 | 新旧 Leader 同时物化、认领或回写结果 | 任期取消后旧循环退出并等待全部结束（[scheduler.go:61-83](../internal/scheduler/scheduler.go)）；数据库侧 `SKIP LOCKED` + 唯一约束让重叠也安全；旧 Leader 已发出的 attempt 仍合法，超时由新 Leader 回收 | [scheduler.go:61-83](../internal/scheduler/scheduler.go)、[dispatch.go:46-59](../internal/store/postgres/dispatch.go) |
| 旧 attempt 迟到结果 | attempt 1 已被回收为 `exec_timeout`，attempt 2 运行中；attempt 1 结果此时到达 | 旧结果覆盖新状态 | `UPDATE attempts ... WHERE fence_token=$1 AND status='running'` 对终态 attempt 命中 0 行 → `Applied=false`、无审计、无 execution 变更 | [result.go:57-68](../internal/store/postgres/result.go)；测试 [store_test.go:507-513](../test/integration/store_test.go) |
| 同一结果重复提交 | 同一 fence_token 结果提交两次 | 重复审计、重复推进 | 第一次已把 attempt 改为终态；第二次 `status='running'` 不命中返回 `Applied=false` | [result.go:57-68](../internal/store/postgres/result.go)；测试 [store_test.go:529-535](../test/integration/store_test.go) |
| reclaim 先、ApplyResult 后 | reclaimer 先锁 attempt 行并提交为 `exec_timeout`，结果 UPDATE 后到 | 超时判定与结果写入冲突 | 后到者等待行锁后按最新版本重判 `status='running'` 不成立，0 行拒绝 | [reclaim.go:26-45](../internal/store/postgres/reclaim.go)、[result.go:57-62](../internal/store/postgres/result.go) |
| ApplyResult 先、reclaim 后 | 结果写入先更新 attempt 并提交；reclaimer 后到 | 已完成结果被回收覆盖成超时 | reclaimer 的 `FOR UPDATE SKIP LOCKED` 在结果事务未提交时跳过该行；提交后重判，attempt 已非 `running`，不再命中 | [reclaim.go:30-34](../internal/store/postgres/reclaim.go)、[result.go:57-62](../internal/store/postgres/result.go) |
| ACK 超时与 ACK 到达竞争 | reclaimer 刚把 attempt 关成 `ack_timeout`，dispatcher 同时收到 ACK 调 `MarkAcked` | ACK 记到已超时 attempt，或超时误杀正常 ACK | `MarkAcked` 条件 `WHERE fence_token=$1 AND status='pending_ack'`；回收先提交则 0 行返回 `false,nil`，dispatcher 计 `stale_results_total` 并放弃该流（[dispatcher.go:223-226](../internal/dispatcher/dispatcher.go)）；ACK 先提交则变 `running`，回收条件不再成立 | [dispatch.go:156-165](../internal/store/postgres/dispatch.go)、[reclaim.go:26-34](../internal/store/postgres/reclaim.go) |
| ACK 超时后 Worker 仍在执行 | attempt 1 已被回收并安排重试/终结；worker-a 的 HTTP 回调还在跑 | 回调副作用重复，或旧 worker 结果影响新状态 | 旧 attempt 已是终态，任何结果都被栅栏拒绝；重试会以更大 fence_token 派发新 attempt；但**回调副作用仍可能重复**，系统语义是 at-least-once（至少一次），下游需按 execution ID 自建幂等（回调只带用户配置的头，[worker.go:82-84](../internal/worker/worker.go)） | [reclaim.go:36-55](../internal/store/postgres/reclaim.go)、[result.go:57-62](../internal/store/postgres/result.go)、[worker.go:82-84](../internal/worker/worker.go) |
| 同 Idempotency-Key 并发创建 schedule | 两个 POST 同时执行 `INSERT ... ON CONFLICT ... DO NOTHING` | 两条同 key schedule，重放返回不同任务 | `schedules_idem_key_uq` 部分唯一索引；先到者成功（201），后到者等冲突事务结束后返回 0 行，再 `GetScheduleByIdempotencyKey` 取回同一行返回 `replayed=true`（200）；先到者若回滚，后到者正常插入 | [schedules.go:94-117](../internal/store/postgres/schedules.go)、[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql) |
| 同一 key 创建 once 执行 | 同一 once schedule 因回拨/重复物化再次到期 | 物化出第二条 execution | once 的 execution 继承 schedule key；`executions_idem_key_uq` 全局唯一，`ON CONFLICT DO NOTHING` 吞掉第二条计 `Duplicates`；直接插同 key 抛 `23505 executions_idem_key_uq` | [materialize.go:84-99](../internal/store/postgres/materialize.go)、[0001_init.up.sql:60-61](../internal/store/migrations/0001_init.up.sql)；测试 [store_test.go:139-161](../test/integration/store_test.go)、[store_test.go:192-199](../test/integration/store_test.go) |
| cron 带 key 的回归 bug | 修复前 cron 每次触发都继承 schedule 的 `idempotency_key`；第 2 次触发插 execution | 第 2 次起全部撞 `executions_idem_key_uq` 被 `ON CONFLICT DO NOTHING` 吞掉，只计 `Duplicates`，任务看似在跑却没执行 | 修复为仅 `sc.Kind == domain.KindOnce` 时传 key（[materialize.go:78-87](../internal/store/postgres/materialize.go)）；回归测试强制 cron 两次到期，断言每轮 `Created=1, Duplicates=0`、共 2 条 execution（[store_test.go:162-190](../test/integration/store_test.go)） | [materialize.go:78-87](../internal/store/postgres/materialize.go) |
| pause / cancel 与物化竞争 | 物化事务锁着 schedule 行时，另一请求调 Pause/Cancel | 已暂停/取消的任务仍被物化出执行，或状态不一致 | 对同一 schedule 行的行锁竞争：pause 先持锁未提交时，物化 `SELECT ... FOR UPDATE SKIP LOCKED` 跳过该行，提交后查询 `status='active'` 也不再命中；物化先锁行时，pause 等提交后重判 `WHERE status='active'`——cron 变 paused，once 已 completed 则 0 行返回 `ErrConflict`。已生成的 execution 不会被 pause/cancel 自动取消 | [materialize.go:41-46](../internal/store/postgres/materialize.go)、[schedules.go:143-158](../internal/store/postgres/schedules.go) |
| 没有可用 Worker 时认领 | `UPDATE executions` 已把批次置 running，随后 `pick` 返回 `ok=false` | 事务已 UPDATE 却无法派发，execution 卡在无 attempt 的 running | 选 Worker 在事务内、插 attempt 之前；任一 `ErrNoWorker` 让整个 `withTx` 回滚，executions 恢复 pending、无 attempt、无审计 | [dispatch.go:90-99](../internal/store/postgres/dispatch.go)、[store.go:34-44](../internal/store/postgres/store.go) |
| 两个 reclaimer 并发回收 | 两个事务同时扫描过期 attempt | 同一 attempt 被回收两次，重复重试或重复审计 | `expired` 的 `FOR UPDATE SKIP LOCKED` 保证一个 attempt 只被一个事务选中；`decided` 另带 `AND x.status='running'`；二次调用结果全 0（[store_test.go:418-421](../test/integration/store_test.go)） | [reclaim.go:26-35](../internal/store/postgres/reclaim.go)、[reclaim.go:59-60](../internal/store/postgres/reclaim.go) |
| 同一 execution 并发认领导致 `attempt_count` 重复自增 | 两个事务同时认领同一 pending execution | `attempt_count` 加两次、attempt_no 冲突或双派发 | 认领 CTE 的 `FOR UPDATE SKIP LOCKED` 锁 execution 行，`attempt_count = attempt_count + 1` 在锁内执行，返回新值即 `attempt_no`；`UNIQUE (execution_id, attempt_no)` 与 `attempts_one_active_uq` 兜底 | [dispatch.go:46-59](../internal/store/postgres/dispatch.go)、[0001_init.up.sql:80](../internal/store/migrations/0001_init.up.sql)、[0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql) |

**面试怎么答（口述版）**：先给一句总纲——“这里没有一把全局锁，每个竞态都靠数据库的‘锁行 + 条件更新 + 唯一约束’三层兜底，所以不依赖 etcd 选主保证正确性”。然后只挑三个最常被问的讲：① 两个 materializer 同时看到同一条到期 schedule，`FOR UPDATE SKIP LOCKED` 让一个锁行推进、另一个跳过；万一重叠，`UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 仍是底线。② 两个 dispatcher 同时认领，只有一个能把同一 execution 从 `pending` 改成 `running`，且 `attempts_one_active_uq` 保证不会出现两个活跃 attempt。③ 回收和结果写入同时发生，谁先提交谁赢：`ApplyResult` 只认 `status='running'` 的 attempt，reclaimer 只认已过 `ack_deadline`/`exec_deadline` 且仍活跃的 attempt，后到者按最新版本重判 WHERE、命中 0 行。最后主动补一句：“这保证的是数据库状态不重复，回调副作用仍可能重复，是 at-least-once。”

## 5. 关键 SQL 逐句走读
### 5.1 `CreateSchedule`：创建与幂等重放
SQL 原文（[schedules.go:94-100](../internal/store/postgres/schedules.go)，`RETURNING` 使用 19 列 `scheduleCols`，见 [schedules.go:15-18](../internal/store/postgres/schedules.go)）：
```sql
INSERT INTO schedules
    (name, kind, timezone, cron_expr, run_at, next_run_at, status,
     callback_method, callback_url, callback_headers, callback_body,
     timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms, idempotency_key)
VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
RETURNING id, name, kind, timezone, cron_expr, run_at, next_run_at, status,
          callback_method, callback_url, callback_headers, callback_body,
          timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms,
          idempotency_key, created_at, updated_at
```
- **入参归一化**（[schedules.go:72-92](../internal/store/postgres/schedules.go)）：headers 为 nil 用空 map；body 为空不传；`kind='cron'` 只传 `cron_expr`（`run_at` 为 nil），否则只传 `run_at`；空 `IdempotencyKey` 转 nil，不进入部分唯一索引。
- **`status` 写死 `'active'`**（`:98`）：`next_run_at` 由调用方算好传入——once 为 `run_at`，cron 为 `NextCron(expr, tz, now)`（[api.go:191-214](../internal/api/api.go)）。
- **`ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`**（`:99`）：冲突目标精确指向部分唯一索引 `schedules_idem_key_uq`（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)），谓词必须写出来才能推断部分索引；冲突时不报错也不返回行。
- **成功 / 重放**（[schedules.go:107-118](../internal/store/postgres/schedules.go)）：`RETURNING` 有行 → `replayed=false`；若 `scanSchedule` 得到 `pgx.ErrNoRows` 且带 key → `GetScheduleByIdempotencyKey` 回查，`replayed=true`。回查返回已有 schedule，**忽略本次请求其他字段**（测试用不同 name/runAt 验证返回原 ID，[store_test.go:139-151](../test/integration/store_test.go)）。API 据此返回 201 + `Location` 或 200 + `Idempotent-Replayed: true`（[api.go:110-116](../internal/api/api.go)）。
- **无显式事务**：INSERT 与回查 SELECT 是两条自动提交语句、两个快照（并发影响见 §7「并发创建时唯一索引竞态如何处理」）；`kind`、active `next_run_at` 等 CHECK 在 INSERT 时即由数据库兜底。

### 5.2 `MaterializeBatch`：领取、插入、推进、循环
领取到期 schedule（[materialize.go:38-46](../internal/store/postgres/materialize.go)）：
```go
func (s *Store) MaterializeBatch(ctx context.Context, limit int, now time.Time, plan PlanFunc) (MaterializeResult, error) {
    var res MaterializeResult
    err := s.withTx(ctx, func(tx pgx.Tx) error {
        rows, err := tx.Query(ctx, `SELECT `+scheduleCols+`
            FROM schedules
            WHERE status = 'active' AND next_run_at <= $1
            ORDER BY next_run_at, id
            LIMIT $2
            FOR UPDATE SKIP LOCKED`, now, limit)
```
- **整批一个事务**（`withTx`）：任何 plan / 更新 / 插入失败都整体回滚（[materialize.go:102-107](../internal/store/postgres/materialize.go)）；`rows` 扫描完立即 `rows.Close()`（`:50-63`）再发后续语句。
- **到期判断用调用方传入的 `now`**（`MaterializeOnce` 中 `start := time.Now()`，[materializer.go:124-126](../internal/materializer/materializer.go)），不是 DB `now()`；`status='active'` 与 `schedules_due_idx` 部分索引谓词一致；`ORDER BY next_run_at, id` 稳定排序；`LIMIT $2` 由 `TICK_MATERIALIZER_BATCH` 控制（默认 200，[config.go:56](../internal/config/config.go)）。
- **`FOR UPDATE SKIP LOCKED`** 锁住选中的 schedule 行直到事务提交，其他并发 materializer 跳过它们。

逐条推进 schedule（[materialize.go:67-76](../internal/store/postgres/materialize.go)）：
```go
dec, err := plan(sc, now)                                    // :69；err != nil 时返回错误、整批回滚
if _, err := tx.Exec(ctx, `UPDATE schedules
    SET next_run_at = $2, status = $3, updated_at = now()
    WHERE id = $1`, sc.ID, dec.NextRunAt, dec.NewStatus); err != nil { // :73-75
    return fmt.Errorf("advance schedule %d: %w", sc.ID, err)
}
```
- `plan` 由调用方注入，生产实现是 `materializer.Plan`（[materializer.go:43-70](../internal/materializer/materializer.go)）：once 返回 `ScheduledAt=*sc.RunAt`、`NextRunAt=nil`、`NewStatus=completed`（满足 CHECK `completed ⇒ next_run_at IS NULL`）；cron 返回 `ScheduledAt=*sc.NextRunAt`、`NextRunAt=&NextCron(*sc.CronExpr, sc.Timezone, now)`、`NewStatus=active`（misfire 策略：跳过错过周期）。
- 行已被 `FOR UPDATE` 锁住，所以 UPDATE 不再加 `AND status='active'` 条件。

幂等 key 与插入 execution（[materialize.go:78-91](../internal/store/postgres/materialize.go)，节选：保留原注释与关键行，省略 `:92-94` 的错误处理）：
```go
// Idempotency-Key semantics: the key makes schedule creation
// idempotent and, for Once tasks, identifies the single
// execution (replays never create a second one). Cron schedules
// fire many times, so their executions must NOT inherit the key -
// otherwise executions_idem_key_uq would swallow every firing
// after the first.
var keyArg any
if sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil {
	keyArg = *sc.IdempotencyKey
}
tag, err := tx.Exec(ctx, `INSERT INTO executions
	(schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
	VALUES ($1, $2, 'pending', $3, $4)
	ON CONFLICT DO NOTHING`, sc.ID, dec.ScheduledAt, now, keyArg)
```
- 注释第一句说明语义：key 让 schedule 创建幂等，并对 once 任务标识唯一那条 execution；cron 触发多次，若继承 key，`executions_idem_key_uq` 会吞掉第一次之后的每次触发，所以只有 `sc.Kind == domain.KindOnce` 才传 key。
- `$1=sc.ID`、`$2=dec.ScheduledAt`、`$3=now`（首次可认领时刻）、`$4=keyArg`（cron 恒为 nil）。
- **`ON CONFLICT DO NOTHING` 不带目标**：同时吞掉 `UNIQUE (schedule_id, scheduled_at)`（重复物化）与 `executions_idem_key_uq`（同 once key 已存在）冲突；`RowsAffected()==1` → `Created++`，否则 `Duplicates++`（`:95-99`）；`ItemDurations` 记录该条耗时（`:100`）。
- **批次循环**（[materializer.go:114-119](../internal/materializer/materializer.go)）：`Claimed >= batch` 立即继续下一批，否则等待 `MaterializerInterval`（默认 200ms，[config.go:57](../internal/config/config.go)）；每轮观测 `db_tx_seconds{op="materialize"}`、`materialize_batch_seconds`、`executions_created_total`、`materialize_duplicates_total` 等（[materializer.go:124-143](../internal/materializer/materializer.go)）。
- **实测**：4 materializer × 批 200 × 50,000 条到期 schedule，2026-12-28 实测 24.08s、2,076.69 exec/s、单条 P99 5.23ms、executions 50,000、重复 0（[local.json](../hack/bench/results/local.json)）；集成测试 4 并发 × 1,000 schedule 断言 `Claimed=Created=1000, Duplicates=0`（[store_test.go:47-101](../test/integration/store_test.go)）。

### 5.3 `ClaimForDispatch`：认领、选 Worker、生成 fence token、审计
认领 SQL（[dispatch.go:45-59](../internal/store/postgres/dispatch.go)）：
```sql
WITH claimed AS (
    SELECT e.id
    FROM executions e
    WHERE e.status = 'pending' AND e.next_attempt_at <= now()
    ORDER BY e.next_attempt_at, e.id
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
UPDATE executions e
   SET status = 'running', attempt_count = e.attempt_count + 1
  FROM claimed c, schedules s
 WHERE e.id = c.id AND s.id = e.schedule_id
RETURNING e.id, e.schedule_id, e.attempt_count,
          s.timeout_ms, s.callback_method, s.callback_url, s.callback_headers, s.callback_body
```
- **`WITH claimed`**：按 `status='pending'`、`next_attempt_at <= now()`（DB 事务时间）、`ORDER BY next_attempt_at, id`、`LIMIT $1`（`TICK_DISPATCH_BATCH` 默认 100，[config.go:61](../internal/config/config.go)）选出并 `FOR UPDATE SKIP LOCKED` 锁住 execution 行；谓词对齐 `executions_dispatch_idx`。
- **`UPDATE ... FROM claimed c, schedules s`**：置 `running`、`attempt_count = attempt_count + 1`；`RETURNING e.attempt_count` 是**自增后的新值**，即本次 `attempt_no`；join `schedules` 只为取回调配置与 `timeout_ms`，不锁 schedules 行。
- **选 Worker**（[dispatch.go:90-99](../internal/store/postgres/dispatch.go)）：在事务内、插 attempt 之前 `pick(execID)`；任一返回 `ok=false` 立即 `ErrNoWorker` → 整个事务回滚，绝不留“已 running 但没有 attempt”的 execution。
- **时间戳**（[dispatch.go:101-102](../internal/store/postgres/dispatch.go)）：`dispatchedAt := time.Now()`（Go 时钟），`ackDeadline := dispatchedAt.Add(ackTimeout)`（`TICK_ACK_TIMEOUT` 默认 5s，[config.go:60](../internal/config/config.go)），同一批共用；它们是 Go 时间，而回收比较用 DB `now()`（见 §9 诚实边界「时间基不统一」）。
- **插入 attempt**（[dispatch.go:106-112](../internal/store/postgres/dispatch.go)）：
```sql
INSERT INTO attempts
    (execution_id, attempt_no, status, worker_id, dispatched_at, ack_deadline)
VALUES ($1, $2, 'pending_ack', $3, $4, $5)
RETURNING fence_token
```
  `fence_token` 由 IDENTITY 生成并返回；`attempt_no` 等于上面返回的新 `attempt_count`；初始 `pending_ack` 与时间字段 CHECK 一致；若该 execution 已有活跃 attempt，`attempts_one_active_uq` 在这里抛 `23505` 使整批回滚。
- **审计**（[dispatch.go:114-118](../internal/store/postgres/dispatch.go)）：同事务写 `attempt.dispatched`，detail 含 `attempt_no`、`worker_id`、`ack_deadline`。外层 dispatcher 随后用信号量限制并发 gRPC 派发（默认 64，[config.go:62](../internal/config/config.go)）。

### 5.4 `MarkAcked`：ACK 到达后的栅栏更新
SQL（[dispatch.go:156-160](../internal/store/postgres/dispatch.go)）：
```sql
UPDATE attempts
SET status = 'running', ack_at = $2, exec_deadline = $3
WHERE fence_token = $1 AND status = 'pending_ack'
RETURNING execution_id, attempt_no
```
- 参数：`$1=fenceToken`、`$2=ackAt`（dispatcher 收到 ACK 后的 Go `time.Now()`）、`$3=ackAt.Add(timeout)`；`timeout = time.Duration(it.TimeoutMS) * time.Millisecond`（[dispatcher.go:189](../internal/dispatcher/dispatcher.go)、[dispatcher.go:217-218](../internal/dispatcher/dispatcher.go)）。
- **守卫**：`fence_token` 精确匹配且状态仍为 `pending_ack`；`pgx.ErrNoRows` 时返回 `false, nil`（不是错误），表示 ACK 被栅栏拒绝/attempt 已被回收（[dispatch.go:161-165](../internal/store/postgres/dispatch.go)）。
- **审计与调用方**：同事务写 `attempt.acked`（`attempt_no`、`ack_at`、`exec_deadline`，[dispatch.go:168-172](../internal/store/postgres/dispatch.go)）；`applied=false` 时 dispatcher 增加 `stale_results_total` 并记 `ack fenced out: attempt already reclaimed`，不再读取结果流（[dispatcher.go:223-227](../internal/dispatcher/dispatcher.go)）；同一 fence 第二次 `MarkAcked` 返回 `false, nil`（[store_test.go:451-453](../test/integration/store_test.go)）。

### 5.5 `ApplyResult`：结果写入、退避重试、终结失败
第一步，fence 守卫更新 attempt（[result.go:57-62](../internal/store/postgres/result.go)）：
```sql
UPDATE attempts
SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
WHERE fence_token = $1 AND status = 'running'
RETURNING execution_id, attempt_no, worker_id
```
- `$2` 为 `succeeded` 或 `failed`（由 `in.Success` 决定，[result.go:41-44](../internal/store/postgres/result.go)）；`$3=in.Now`；`http_status <= 0` 写 NULL、`error_code == ""` 写 NULL（[result.go:45-52](../internal/store/postgres/result.go)）；0 行即 `pgx.ErrNoRows` → 返回 `nil`，`ResultOutcome` 零值 `Applied=false`（`:63-68`）。
- 审计 detail 记录的是原始 `in.HTTPStatus`（可能 0）与原始 `in.ErrorCode`（可能空串），与表列写 NULL 的规则不同（[result.go:81-84](../internal/store/postgres/result.go)）。

第二步，锁定 execution 并读取重试参数（[result.go:73-78](../internal/store/postgres/result.go)）：
```sql
SELECT e.status, e.attempt_count, s.max_attempts, s.backoff_base_ms, s.backoff_max_ms
FROM executions e JOIN schedules s ON s.id = e.schedule_id
WHERE e.id = $1 FOR UPDATE OF e
```
`FOR UPDATE OF e` 只锁 execution 行，不锁 schedule 行，串行化同一 execution 的后续决策；取出 `attemptCount`（等于刚失败的 `attempt_no`）、`maxAttempts`、`backoffBase`、`backoffMax`。读出的 `execStatus` 未再使用，分支判断用 `in.Success` 与 `attemptCount < maxAttempts`。

第三步，三种结果分支（详情已写在同一事务的 `attempt.*` 与 `execution.*` 审计中，[result.go:80-87](../internal/store/postgres/result.go)）：

| 分支 | 条件 | execution UPDATE | 审计 | 返回 `ResultOutcome` |
|---|---|---|---|---|
| 成功 | `in.Success` | `SET status='succeeded', finished_at=$2, last_error=NULL WHERE id=$1`（[result.go:90-92](../internal/store/postgres/result.go)） | `attempt.succeeded` + `execution.succeeded` | `Applied=true, ExecutionStatus=succeeded` |
| 失败可重试 | `!in.Success && attemptCount < maxAttempts` | 见下方 SQL | `attempt.failed` + `execution.retry_scheduled`（含 `reason`、`base_delay_ms`、`next_attempt_at`） | `Applied=true, ExecutionStatus=pending, RetryBaseMS=baseMS, NextAttemptAt` |
| 失败终结 | `!in.Success && attemptCount >= maxAttempts` | `SET status='failed', finished_at=$2, last_error=$3 WHERE id=$1`（[result.go:133-135](../internal/store/postgres/result.go)） | `attempt.failed` + `execution.failed`（含 `reason`） | `Applied=true, ExecutionStatus=failed` |

可重试分支的退避（[result.go:109-115](../internal/store/postgres/result.go)）：
```go
baseMS := backoff.BaseDelay(backoffBase, backoffMax, attemptCount).Milliseconds()
tx.QueryRow(ctx, `UPDATE executions
    SET status = 'pending', last_error = $2,
        next_attempt_at = now() + ($3::double precision * (0.5 + random() * 0.5)) * interval '1 millisecond'
    WHERE id = $1
    RETURNING next_attempt_at`, executionID, in.ErrorCode, float64(baseMS))
```
- Go 只算未抖动 `baseMS`，抖动与时间在 DB 算：`now()` 是事务开始时间，`random()` 每行 `[0,1)`，`$3` 为 `baseMS`，单位 `interval '1 millisecond'`；`last_error` 写 `in.ErrorCode`（空串就写空串）；`next_attempt_at` 来自 `RETURNING` 并写入审计。
- 三条 `UPDATE executions` 都没有 `AND status='running'` 条件，正确性依赖前面已命中的 attempt 守卫 + `FOR UPDATE OF e`；`ReclaimExpired` 的 `decided` 则显式带 `AND x.status='running'`（[reclaim.go:59-60](../internal/store/postgres/reclaim.go)）。
- 成功与终结失败分支都**不清空** `executions.next_attempt_at`（只有回收终结时置 NULL），表上也没有 CHECK 要求终态为空。
- 测试证据：[store_test.go:455-535](../test/integration/store_test.go) 覆盖未知 fence 拒绝、base=200ms 首次失败退避 `[100,200)`（实测窗口带容差）、attempt 2 成功、旧 attempt 迟到结果被拒、重复结果被拒。

### 5.6 `ReclaimExpired`：为什么写成单条 CTE
完整 SQL（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)，由 `s.pool.Query(ctx, q, batch, actorID)` 执行，`:80`）：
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
                              THEN GREATEST(0, (extract(epoch FROM now() - a.ack_at) * 1000)::bigint) END
      FROM expired e
     WHERE a.fence_token = e.fence_token
    RETURNING a.fence_token, a.execution_id, e.timeout_kind
),
decided AS (
    UPDATE executions x
       SET status = CASE WHEN x.attempt_count >= s.max_attempts THEN 'failed' ELSE 'pending' END,
           next_attempt_at = CASE WHEN x.attempt_count >= s.max_attempts THEN NULL
                                  ELSE now() + make_interval(secs => (
                                       LEAST(s.backoff_max_ms, s.backoff_base_ms * power(2::double precision, (x.attempt_count - 1)::double precision))
                                       / 1000.0) * (0.5 + random() * 0.5)) END,
           finished_at = CASE WHEN x.attempt_count >= s.max_attempts THEN now() END,
           last_error = c.timeout_kind
      FROM closed_attempts c
      JOIN executions ex ON ex.id = c.execution_id
      JOIN schedules  s  ON s.id  = ex.schedule_id
     WHERE x.id = c.execution_id
       AND x.status = 'running'
    RETURNING x.id AS execution_id, x.status, x.next_attempt_at, x.attempt_count, c.fence_token, c.timeout_kind,
              LEAST(s.backoff_max_ms, s.backoff_base_ms * power(2::double precision, (x.attempt_count - 1)::double precision))::bigint AS base_delay_ms
),
audited AS (
    INSERT INTO audit_events (actor_id, execution_id, fence_token, event_type, detail)
    SELECT $2, d.execution_id, d.fence_token, ev.event_type, ev.detail
    FROM decided d
    CROSS JOIN LATERAL (VALUES
        (1, 'attempt.' || d.timeout_kind,
            jsonb_build_object('timeout_kind', d.timeout_kind, 'attempt_no', d.attempt_count)),
        (2, CASE WHEN d.status = 'failed' THEN 'execution.failed' ELSE 'execution.retry_scheduled' END,
            jsonb_build_object('reason', d.timeout_kind, 'attempt_no', d.attempt_count,
                               'next_attempt_at', d.next_attempt_at, 'execution_status', d.status,
                               'backoff_base_ms', d.base_delay_ms))
    ) AS ev(ord, event_type, detail)
    RETURNING 1
)
SELECT execution_id, status, timeout_kind FROM decided
```
逐段解释：

1. **`expired`（`:26-35`）**：选出 `pending_ack` 过 `ack_deadline` 或 `running` 过 `exec_deadline` 的 attempt，`CASE` 把前者标 `ack_timeout`、其余（只能是 `running`）标 `exec_timeout`；按 `fence_token` 排序、`LIMIT $1` 每轮最多 `batch` 条（`TICK_RECOVERY_BATCH` 默认 100，[config.go:59](../internal/config/config.go)）；`FOR UPDATE SKIP LOCKED` 防止并发 reclaimer 抢同一行，两个 OR 分支分别对齐两个回收部分索引。
2. **`closed_attempts`（`:36-46`）**：关闭 attempt——`status=timeout_kind`、`finished_at=now()`、`error_code=timeout_kind`；`duration_ms` 只在 `exec_timeout` 时计算为 `now()-ack_at` 毫秒数并套 `GREATEST(0, ...)` 防负值（测试把 `ack_at` 设 3s 前，断言 `>=1500`，[store_test.go:371-395](../test/integration/store_test.go)），`ack_timeout` 时为 NULL。状态离开活跃集合，释放 `attempts_one_active_uq` 名额；`RETURNING` 把 token、execution_id、timeout_kind 传给下一段。
3. **`decided`（`:47-63`）**：`attempt_count >= max_attempts` → `failed`、`next_attempt_at=NULL`、`finished_at=now()`；否则 `pending`、`finished_at=NULL`、`next_attempt_at=now()+退避`（公式同 §8）；两种都写 `last_error=timeout_kind`。守卫 `AND x.status='running'` 保证只推进仍在 running 的 execution；`RETURNING` 带出新状态、`next_attempt_at`、`attempt_count`、`fence_token`、`timeout_kind` 与未抖动 `base_delay_ms`。
4. **`audited`（`:64-77`）**：对每个 decided 行用 `CROSS JOIN LATERAL (VALUES ...)` 生成**两条**审计：`attempt.<timeout_kind>`（`timeout_kind`、`attempt_no`）与 `execution.failed` 或 `execution.retry_scheduled`（`reason`、`attempt_no`、`next_attempt_at`、`execution_status`、`backoff_base_ms`）；`actor_id=$2` 是 reclaimer 实例 ID（[reclaimer.go:57](../internal/reclaimer/reclaimer.go)，`r.actorID` 由 `New` 传入），`fence_token=d.fence_token`。未被主查询引用的数据修改 CTE 仍保证执行一次。
5. **主查询（`:78`）与 Go 统计（[reclaim.go:85-102](../internal/store/postgres/reclaim.go)）**：Go 按 `timeout_kind` 累加 `AckTimeouts`/`ExecTimeouts`，按 `status=='failed'` 累加 `Failed`，否则 `Retried`；正常 `AckTimeouts + ExecTimeouts == Retried + Failed`。测试覆盖 ack 超时+重试 `{1,0,1,0}`、exec 超时+终结 `{0,1,0,1}`、`max_attempts=1` 首次 ACK 超时直接终结 `{1,0,0,1}`（[store_test.go:297-303](../test/integration/store_test.go)、[store_test.go:374-380](../test/integration/store_test.go)、[store_test.go:557-583](../test/integration/store_test.go)）。

**为什么一条 SQL 而不是“先查后改”**：

- **消除 TOCTOU**（Time-of-Check to Time-Use，检查后使用时间差）：先在 Go 里查过期 attempt，再逐条关 attempt、改 execution、写审计，两个 reclaimer 之间或 reclaimer 与 `ApplyResult` 之间会插入竞态；要安全就得显式 `FOR UPDATE` + 显式事务 + 大量状态判断，单语句把这些锁和判断压进数据库。
- **原子性与少往返**：attempt 关闭、execution 决策、两条审计同属一个语句事务，进程中途崩溃不会留下“attempt 关了但 execution 没动”；一批只发一次 SQL、一次往返，`VALUES` 生成两条审计避免 N+1。
- **代价要承认**：SQL 很长、可读性差；退避公式与 Go `backoff.BaseDelay` 是两份实现，需要测试与注释保持同步（[backoff.go:1-6](../internal/backoff/backoff.go)）。

### 5.7 迁移 advisory lock
关键代码（[migrate.go:27-38](../internal/store/migrate.go)）：
```go
conn, err := pool.Acquire(ctx)            // 独占连接
...
if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
    return fmt.Errorf("acquire migration lock: %w", err)
}
defer func() {
    _, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLockID)
}()
```
- `migrationLockID = 0x7469636b`（十进制 1953063787，ASCII `"tick"`，[migrate.go:17-19](../internal/store/migrate.go)）；解锁用 `context.Background()`，保证原 `ctx` 已取消时仍尝试解锁。
- 持锁后建 `schema_migrations`（[migrate.go:40-45](../internal/store/migrate.go)），`fs.Glob` + `sort.Strings` 处理 `*.up.sql`（`:47-51`）；每个版本先查 `EXISTS`，已存在则跳过（`:55-61`），否则在事务里执行整份迁移 SQL 并 `INSERT INTO schema_migrations`（`:66-81`）——PostgreSQL DDL 是事务性的，失败连同版本记录一起回滚。
- 需要锁的原因：`cmd/migrate` 既是本地工具，也是 Argo CD PreSync hook Job；多个迁移 Job 并发时，后到者等锁后查到版本已存在直接跳过。没有锁，两个进程可能同时执行 `CREATE TABLE` 或同时写 `schema_migrations` 而冲突。另：只执行 `*.up.sql`，`0001_init.down.sql` 被嵌入但不会被调用；判重只看文件名，不校验 checksum。

**面试怎么答（口述版）**：被问“为什么回收写成一条这么长的 CTE”，按 3 句话答：“第一，把‘选过期 attempt、关 attempt、决定 execution 重试还是失败、写两条审计’压进一条语句，原子性由 PostgreSQL 保证，进程崩溃不会留下半截状态；第二，单语句只发一次 SQL、一次往返，`VALUES` 一次生成两条审计，避免 N+1；第三，配合 `FOR UPDATE SKIP LOCKED` 和 `AND x.status='running'`，多个 reclaimer 或与 `ApplyResult` 并发时不需要应用层协调。”再主动说代价：“SQL 可读性差，退避公式在 SQL 和 Go 里各写了一份，必须靠测试和注释保持同步。”如果被问“为什么迁移要 advisory lock”，答“PreSync hook 可能并发跑多个迁移 Job，会话级 advisory lock 让它们串行；锁必须和解锁在同一连接上，所以用 `pool.Acquire` 拿独占连接，进程崩溃连接断开时锁也会被 PostgreSQL 自动释放。”

## 6. 事务边界、锁顺序与“为什么把决策下沉到 SQL”

| 操作 | 事务范围 | 原子性保证 | 代码 |
|---|---|---|---|
| `CreateSchedule` | 单条 INSERT 自动提交；重放回查是另一条语句 | 插入本身原子；INSERT 与回查不在同一快照 | [schedules.go:71-119](../internal/store/postgres/schedules.go) |
| `MaterializeBatch` | 整批一个事务（`withTx`） | 领取、推进 schedule、插入 execution 一起提交或回滚 | [materialize.go:40-107](../internal/store/postgres/materialize.go) |
| `ClaimForDispatch` | 整批一个事务 | 置 running、选 Worker、插 attempt、写 `attempt.dispatched` 同生共死；无 Worker 整批回滚 | [dispatch.go:44-145](../internal/store/postgres/dispatch.go) |
| `MarkAcked` | 单事务 | 更新 attempt 与 `attempt.acked` 审计同事务；栅栏拒绝时无修改 | [dispatch.go:153-176](../internal/store/postgres/dispatch.go) |
| `ApplyResult` | 单事务 | 更新 attempt、锁并更新 execution、两条审计同一事务 | [result.go:40-152](../internal/store/postgres/result.go) |
| `ReclaimExpired` | 单条数据修改 CTE（隐式单语句事务） | 关闭 attempt、推进 execution、两条审计原子完成 | [reclaim.go:23-104](../internal/store/postgres/reclaim.go) |
| `PauseSchedule` / `CancelSchedule` | 单条条件 UPDATE 自动提交 | 仅满足状态条件的行被更新，未命中再查决定 `ErrNotFound`/`ErrConflict` | [schedules.go:142-167](../internal/store/postgres/schedules.go) |
| `Migrate` | 每个迁移文件一个事务；advisory lock 与元数据建表在事务外 | DDL + 版本记录同事务；锁跨多个事务 | [migrate.go:23-84](../internal/store/migrate.go) |

**锁顺序**：`ApplyResult` 先锁 attempt 行、再 `FOR UPDATE OF e` 锁 execution 行；`ReclaimExpired` 先 `FOR UPDATE` 锁 attempt 行，再在 `decided` 更新 execution 行——同一 execution 上两者都是 **attempt → execution**，不会成环。`ClaimForDispatch` 只处理 `pending` execution（正常状态机下此时不应有活跃 attempt），锁 execution 行后插入**新** attempt 行；`MaterializeBatch` 先锁 schedule 行再插入**新** execution 行；`PauseSchedule` / `CancelSchedule` 只锁 schedule 行，与物化在 schedule 行上串行化。当前没有跨表环状加锁路径，因此不需要全局悲观锁。

**为什么决策下沉到 SQL**：（1）少一次网络往返就少一个竞态窗口，“读出来判断再写回去”期间其他 Scheduler 或 reclaimer 可以改行，把判断写进 `WHERE status=...` 或 `CASE WHEN` 后判断与修改在同语句/事务内完成；（2）正确性不依赖“只有一个 Leader”，etcd 选主只减少重复劳动，Leader 切换时旧实例短暂重叠也安全（[05 高可用机制与故障演练](05-high-availability-drills.md)）；（3）约束是最后防线，未来代码引入 bug（例如误把 cron key 传给 execution）时数据库以明确错误或确定性结果暴露，而不是静默产生脏数据。代价是业务规则分散在 Go（`Plan`、`BaseDelay`、状态分支）与 SQL（`CASE WHEN`、退避、审计 detail）两处，可读性与调试成本更高，靠集成测试和公式注释守护。

## 7. 幂等语义专节：Idempotency-Key 到底保证了什么

| 层级 | 表 / 索引 | 作用 | 结果 |
|---|---|---|---|
| schedule 级 | `schedules.idempotency_key` + `schedules_idem_key_uq`（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)） | 相同非空 key 的创建请求只产生一条 schedule | 首次 201 + `Location`；重放 200 + `Idempotent-Replayed: true` + 原 schedule（[api.go:110-116](../internal/api/api.go)） |
| once execution 级 | `executions.idempotency_key` + `executions_idem_key_uq`（[0001_init.up.sql:60-61](../internal/store/migrations/0001_init.up.sql)） | once 任务只允许一条 execution 携带该 key，回放/重复物化不会产生第二条 | 重放创建不新增 schedule；物化 `ON CONFLICT DO NOTHING`；直接插同 key 报 `23505 executions_idem_key_uq`（[store_test.go:192-199](../test/integration/store_test.go)） |

- **key 来源**：body 的 `idempotency_key` 先去空格，若请求头 `Idempotency-Key` 非空则**用请求头覆盖** body（[api.go:102-104](../internal/api/api.go)、[api.go:216](../internal/api/api.go)）。
- **空 key 不入索引**：空串写库转 NULL（[schedules.go:90-92](../internal/store/postgres/schedules.go)），部分唯一索引 `WHERE idempotency_key IS NOT NULL` 允许多条 NULL 共存。
- **重放忽略请求体**：`replayed=true` 返回数据库已有 schedule，不比对 name、run_at；e2e 测试故意用不同 body 重放并断言返回原任务（[e2e_test.go:167-179](../test/integration/e2e_test.go)）。**作用域是全局的**：无租户/用户维度、无 TTL 清理、无请求指纹，同一 key 永远指向同一条 schedule / execution；改进方向见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)。

**并发创建时唯一索引竞态如何处理**（[schedules.go:94-117](../internal/store/postgres/schedules.go)）：

1. 两个同 key 的 `POST /v1/schedules` 同时执行 `INSERT ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING RETURNING ...`。
2. PostgreSQL 对唯一索引插入冲突会等待先到事务结束：先到者提交 → 后到者冲突、`DO NOTHING` 返回 0 行（`pgx.ErrNoRows`）→ 后到者调用 `GetScheduleByIdempotencyKey` 查出已提交行 → `replayed=true` → HTTP 200；先到者若回滚，后到者正常插入返回 201。
3. 因此不会有两条 schedule，也不会让后到者直接 500。细节：INSERT 与回查 SELECT 不在同一事务/快照（没有 `withTx`），现有功能无删除 schedule 接口，所以“冲突后回查不到”不会发生；未来加删除功能需重新评估。
4. 不先 `SELECT` 再 `INSERT` 的原因：两个并发请求都会查不到再都插入，其中一个报 `23505` 变 500；唯一索引 + `ON CONFLICT DO NOTHING` 把原子去重交给数据库。

**cron 为什么不透传 key（真实回归 bug）**：`executions_idem_key_uq` 是全局唯一索引。修复前，cron 每次触发都从 schedule 继承 `idempotency_key` 插 execution：第 1 次成功，第 2 次起新 execution 撞唯一索引，被 `ON CONFLICT DO NOTHING` 吞掉、只增 `Duplicates`——后续触发不再产生 execution。这是故障演练 04（PostgreSQL 主切换，演练使用带 `Idempotency-Key: drill-04` 的 cron 任务）过程中暴露的缺陷，README 演练小节记录“cron 任务带 Idempotency-Key 时 key 被透传到每次 execution，导致后续触发被唯一索引吞掉（已改为仅 once 透传 + 集成回归测试）”。修复方式：只有 `sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil` 才传 key（[materialize.go:78-87](../internal/store/postgres/materialize.go)），代码注释写明 “otherwise executions_idem_key_uq would swallow every firing after the first”。回归测试（[store_test.go:162-190](../test/integration/store_test.go)）构造带 key 的 cron（测试先创建 cron 再用 SQL 给 `schedules.idempotency_key` 赋值），连续两轮把 `next_run_at` 拨到过去并物化，断言每轮 `Claimed=1, Created=1, Duplicates=0`，最终 2 条 execution。语义分工：cron 在 **schedule 创建层**仍幂等（同 key 重放返回同一条 schedule）；**execution 层**每次触发独立，不共享 key。

**幂等边界**：这是调度层幂等，不是回调副作用幂等——同一 execution 可能因超时重试多次执行回调（at-least-once），回调只携带用户配置的 `callback_headers`（[worker.go:82-84](../internal/worker/worker.go)），不会自动带 `execution_id` 或幂等头；需要业务侧自行去重。同 key 不同 payload 会静默返回旧 schedule，生产上通常应存请求摘要、不一致返回 409。

**面试怎么答（口述版）**：“我的 `Idempotency-Key` 分两级。schedule 层：`schedules.idempotency_key` 上有部分唯一索引，`INSERT ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`，冲突后回查已有行返回 200 + `Idempotent-Replayed: true`，首次是 201。execution 层只有 once 任务继承 key，因为 once 只应该有一次 execution；cron 每次触发都是独立的，所以不能继承——这里踩过一个真实回归 bug，修复前 cron 第二次触发被 `executions_idem_key_uq` 吞掉，修复后只有 `KindOnce` 才传 key，并补了两次触发的集成回归测试。”接着主动交代边界：“作用域是全局的，没有租户维度、TTL 和请求指纹；重放不看请求体；它不保证回调只执行一次。”

## 8. 重试与退避：一次失败之后到底等多久
**尝试次数语义**：`max_attempts >= 1` 是表 CHECK（[0001_init.up.sql:25](../internal/store/migrations/0001_init.up.sql)），API 默认 3、范围 `[1,100]`（[api.go:170-176](../internal/api/api.go)）。`executions.attempt_count` 在认领时自增（[dispatch.go:55](../internal/store/postgres/dispatch.go)），执行第 k 次尝试时 `attempt_count = attempt_no = k`；`ApplyResult` 用 `attemptCount < maxAttempts` 判重试，`ReclaimExpired` 用 `attempt_count >= max_attempts` 判终结。所以 `max_attempts` **包含首次**：`max_attempts=1` 首次失败/超时即终结，`max_attempts=3` 最多执行 3 次（首次 + 2 次重试）。`running` 要求 `attempt_count > 0`（[0001_init.up.sql:56](../internal/store/migrations/0001_init.up.sql)），保证指数 `attempt_count - 1 >= 0`。

Go 侧公式（[backoff.go:1-33](../internal/backoff/backoff.go)，精简排版，逻辑与原文一致）：
```go
// base_delay = min(max_ms, base_ms * 2^(attempt_no-1))
// delay      = base_delay * (0.5 + rand*0.5)        // equal jitter
func BaseDelay(baseMS, maxMS int64, attempt int) time.Duration {
    if baseMS <= 0 { return 0 }
    if attempt < 1 { attempt = 1 }
    d := baseMS
    for i := 1; i < attempt; i++ { if d >= maxMS { break }; d *= 2 }
    if d > maxMS { d = maxMS }
    return time.Duration(d) * time.Millisecond
}
```
SQL 与 Go 对照：

| 维度 | `ApplyResult`（结果路径） | `ReclaimExpired`（回收路径） |
|---|---|---|
| base 计算 | Go：`backoff.BaseDelay(backoffBase, backoffMax, attemptCount).Milliseconds()` | SQL：`LEAST(backoff_max_ms, backoff_base_ms * power(2, attempt_count - 1))` |
| 抖动 | SQL：`$3::double precision * (0.5 + random() * 0.5)`，`$3=baseMS` | SQL：同样 `(0.5 + random() * 0.5)` |
| 加时间 | `now() + (...) * interval '1 millisecond'` | `now() + make_interval(secs => (LEAST(...)/1000.0) * (0.5 + random()*0.5))` |
| 时间基准 | DB `now()`（事务开始时间） | DB `now()`（事务开始时间） |
| 审计中的 base | `base_delay_ms = baseMS`（整数毫秒） | `backoff_base_ms = LEAST(...)::bigint`（整数毫秒） |

一致性结论：两边数学规格相同——`min(max_ms, base_ms * 2^(attempt_count - 1)) * (0.5 + random * 0.5)`，指数变量是刚失败的尝试序号（1-based）：第 1 次失败后指数 0，延迟 `[min(max,base)/2, min(max,base))`；第 2 次失败后指数 1，延迟 `[min(max,2*base)/2, min(max,2*base))`。单位一致（毫秒；回收路径 `/1000.0` 转秒再 `make_interval`）；边界一致（`base=0` 两边都为 0；`max=base` 不再增长；`attempt<1` Go 防御性按 1 处理，SQL 由 CHECK 保证 `attempt_count>=1`）；抖动源一致（两条生产路径都用 PostgreSQL `random()`，Go 的 `EqualJitter`/`Delay`（[backoff.go:37-44](../internal/backoff/backoff.go)）只在单元测试使用，生产未调用）。唯一差异是计算位置：`ApplyResult` base 在 Go、抖动在 SQL；`ReclaimExpired` 全部在 SQL——属于两份实现，改公式必须同时改两处与测试。

**Equal Jitter 的上下界与效果**：`base * (0.5 + r * 0.5)`，`r=random() ∈ [0,1)`，延迟落在 `[base/2, base)`。对比：无抖动会让所有失败 execution 同时重试形成惊群（thundering herd）；Full Jitter（`rand()*base`，`[0,base)`）分散最好但可能过早重试、浪费尝试；Equal Jitter 保留“至少等一半”的退避效果，同时用上半区间打散请求。抖动作用于封顶后的 base，因此结果永不超过 `backoff_max_ms`。

**`next_attempt_at` 的单位与取整**：它是 `TIMESTAMPTZ` 绝对时间点，`now() + interval` 算出，认领时比较 `next_attempt_at <= now()`。退避配置与 base 是整数毫秒：Go `BaseDelay` 返回 `time.Duration(d) * time.Millisecond` 且 `RetryBaseMS` 为 `int64` 毫秒；SQL `base_delay_ms` 为 `LEAST(...)::bigint` 毫秒（对整数 base 乘 2 的幂精确）。抖动后是小数毫秒：`double * interval '1 millisecond'` 与 `make_interval(secs => double)` 由 PostgreSQL 以微秒精度存储，不会四舍五入到毫秒，`next_attempt_at` 可带微秒分量。回收的 `duration_ms` 用 `(extract(epoch FROM now()-a.ack_at) * 1000)::bigint` 并 `GREATEST(0, ...)`（防负值）。测试容差：base=200ms 首次失败（[store_test.go:463-480](../test/integration/store_test.go)）断言 `next_attempt_at - now()` 在 `[-50,250]ms` 内（期望 `[100,200)`）；base=100ms 回收重试（[store_test.go:316-323](../test/integration/store_test.go)）断言在 `[-50,150]ms` 内（期望 `[50,100)`）；容差来自测试与 SQL 取 `now()` 的间隔及调度抖动。

**面试怎么答（口述版）**：“`max_attempts` 包含首次，第 k 次尝试时 `attempt_count = k`；失败后可重试时 base 是 `min(max_ms, base_ms * 2^(attempt_count-1))`，再乘 `0.5 + random()*0.5` 做 Equal Jitter，所以第 2 次失败后延迟落在 `[base, 2*base)` 的一半区间里，且永不超过 `backoff_max_ms`。结果路径的 base 在 Go 用 `backoff.BaseDelay` 算，抖动和加时间在 SQL 用 `now() + ... * interval` 算；回收路径整条都在 SQL 里算，两边公式规格一致。”如果面试官问“两份实现怎么维护”，可以答：“这是当前设计的代价；如果我来改，会让退避公式只有一份权威实现（把 base 放进 SQL 或由 Go 统一算好传给 SQL），再加覆盖两条路径的一致性单测和公式变更检查。”此外要主动说出时间基的边界：`dispatched_at`/`ack_deadline` 等由 Go `time.Now()` 写入，回收和认领比较用 DB `now()`，跨节点部署需统一时间源。

## 9. 正确性证据、验证范围与诚实边界

| 证据 | 验证了什么 | 位置 |
|---|---|---|
| `TestMaterializeConsistencyAndIdempotency` | 4 并发 materializer × 1,000 到期 schedule：`Claimed=Created=1000, Duplicates=0`，executions=1,000，重复组 0，once 全部 completed 且 `next_run_at` NULL，cron 全部推到未来；key 重放只产生 1 条 execution；cron+key 两次触发产生 2 条；直接插重复 key 报 `23505 executions_idem_key_uq` | [store_test.go:47-200](../test/integration/store_test.go) |
| `TestDatabaseConstraints` | 第二个 `pending_ack`/`running` attempt 均报 `23505 attempts_one_active_uq`；非法时间组合报 `23514`；`fence_token` 严格递增 | [store_test.go:203-267](../test/integration/store_test.go) |
| `TestReclaimCTE` / `TestReclaimExhaustedImmediately` | ack 超时重试、exec 超时终结并计算 `duration_ms`、`actor_id` 区分实例、`max_attempts=1` 首次超时即终结、重复回收 no-op | [store_test.go:273-422](../test/integration/store_test.go)、[store_test.go:557-583](../test/integration/store_test.go) |
| `TestApplyResultFencingAndBackoff` | 第二次 `MarkAcked` 拒绝、未知/未来 fence 拒绝、base=200ms 退避、attempt 2 成功、旧 attempt 迟到结果拒绝、重复结果拒绝、六种审计事件齐全 | [store_test.go:427-553](../test/integration/store_test.go) |
| `TestSchedulerFailover` | 双 Scheduler + 真实 Worker，删 leader key 后切换；每 20ms 轮询“活跃 attempt 数 >1”全程 0 次违规；`failed` execution 为 0；`execution.succeeded` 审计的 `DISTINCT actor_id` 恰为 2 | [e2e_test.go:361-530](../test/integration/e2e_test.go) |
| 物化压测 | 2026-12-28：4 materializer × 批 200 × 50,000 schedule，24.08s、2,076.69 exec/s、单条 P99 5.23ms、重复组 0、重放不新增 execution | [local.json](../hack/bench/results/local.json) |
| 四类故障演练不变量 | 每次演练后跑 4 项不变量 SQL，violations 全为 0：活跃 attempt 越界、重复物化、running 无活跃 attempt、终态 attempt 缺审计 | [verify-invariants.sql](../hack/drills/verify-invariants.sql)、演练 01 的 [sql_invariants.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_invariants.txt) |

诚实边界（被连环追问时主动交代）：

- **at-least-once，不是 exactly-once（恰好一次）**：约束保证“同 execution 至多一个活跃 attempt”“旧结果不能覆盖新状态”“同计划时刻只物化一次”，但阻止不了回调副作用重复（ACK 超时后旧 Worker 仍在跑、结果写入前崩溃等）；需要副作用唯一时下游按 execution ID 自建幂等。
- **`audit_events.fence_token` 无外键**：数据库不校验 token 真实性，依赖写入路径永远写非空真值；不变量 SQL 只能按 token 做 `NOT EXISTS` 关联。
- **`ApplyResult` 终态不清空 `next_attempt_at`**：succeeded/failed 分支都不修改它，只有 `ReclaimExpired` 终结时置 NULL；表上也没有 CHECK 要求终态为空，查询不能假设终态必有 `next_attempt_at IS NULL`。
- **错误码无 CHECK**：`attempts.error_code`、`executions.last_error` 是自由文本，数据库不拦拼写错误或新值。
- **时间基不统一**：`dispatched_at` / `ack_deadline` / `ack_at` / `exec_deadline` 由 Go `time.Now()` 计算（[dispatch.go:101-102](../internal/store/postgres/dispatch.go)、[dispatch.go:160](../internal/store/postgres/dispatch.go)），而认领到期判断、超时回收、退避基准用 DB `now()`（[dispatch.go:49](../internal/store/postgres/dispatch.go)、[reclaim.go:30-31](../internal/store/postgres/reclaim.go)）；两者有钟差时实际超时窗口会偏移约钟差，跨节点部署需要统一时间源（NTP）。
- **`CreateSchedule` 的 INSERT 与回查不在同一事务**，`GetExecution` 的 execution 与 attempts 也是两条独立语句（[queries.go:40-61](../internal/store/postgres/queries.go)），两次读取可能不同快照；前者靠“无删除接口”保持可用，后者只影响展示一致性。
- **迁移器**不执行 down、不校验 checksum、解锁错误被忽略（[migrate.go:36-38](../internal/store/migrate.go)）；advisory lock 是协作式的，要求所有迁移者都走 `Migrate`。
- **`fence_token` 单调性依赖单个 PostgreSQL 的 IDENTITY 序列**：序列不回滚、可能跳号；主备切换后的序列行为属于 PostgreSQL 运维范畴，演练 04 验证了切换后不变量全 0，但未断言序列间隙。
- **幂等键没有过期、租户隔离、请求指纹**：见 §7 末尾与 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)。

## 自测清单
1. **为什么有了 `executions.status`，还需要 `attempts_one_active_uq` 这个部分唯一索引？**

<details><summary>参考答案</summary>

只靠应用逻辑或 `executions.status` 无法在多 Scheduler、Leader 切换或代码 bug 下保证“同一 execution 同时至多一个活跃 attempt”：两次认领间有竞态窗口，或在置 running 之后、插 attempt 之前出错。部分唯一索引把“每个 execution 的 `pending_ack`/`running` attempt 至多一行”写进数据库（[0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql)）；测试验证第二个 `pending_ack` 或 `running` attempt 都报 `23505 attempts_one_active_uq`（[store_test.go:223-236](../test/integration/store_test.go)）。它与 `FOR UPDATE SKIP LOCKED` 分工：前者保证正确性，后者避免并发重复劳动与阻塞。
</details>

2. **读 SQL：写出“找出有超过一个活跃 attempt 的 execution_id”的查询，并说明为什么它能利用 `attempts_one_active_uq` 的索引形状。**

<details><summary>参考答案</summary>

```sql
SELECT execution_id FROM attempts
WHERE status IN ('pending_ack', 'running')
GROUP BY execution_id HAVING count(*) > 1;
```
与 [queries.go:139-140](../internal/store/postgres/queries.go) 和 [verify-invariants.sql:3-10](../hack/drills/verify-invariants.sql) 第一项一致。`attempts_one_active_uq` 定义在 `(execution_id)` 上、谓词为 `WHERE status IN ('pending_ack','running')` 的部分索引；查询 WHERE 与索引谓词一致，分组列正是索引键，所以可走该索引（正常应恒为空）。注意唯一索引保证插入时就不可能出现第二行，这条查询是事后校验/演练证据。
</details>

3. **写 SQL：把 `fence_token=1001` 的 running attempt 置为成功，并解释为什么同一请求重放会安全返回 0 行。**

<details><summary>参考答案</summary>

```sql
UPDATE attempts SET status = 'succeeded', finished_at = now(), http_status = 200, duration_ms = 12
WHERE fence_token = 1001 AND status = 'running';
```
核心栅栏是 `WHERE fence_token = $1 AND status = 'running'`（[result.go:57-62](../internal/store/postgres/result.go)）；真实实现只按 fence_token 定位，代码可附带其他一致条件。第一次把状态从 `running` 改为终态 `succeeded`；重放时 `status='running'` 不成立，UPDATE 影响 0 行，代码把 `pgx.ErrNoRows` 当“栅栏拒绝”，返回 `Applied=false`，不写审计、不改 execution（[result.go:63-68](../internal/store/postgres/result.go)）。时间字段 CHECK 要求 succeeded 的 `ack_at`、`exec_deadline` 非空（此前 `MarkAcked` 已写入）、`finished_at` 非空；这条 UPDATE 只改 `status`、`finished_at`、`http_status`、`duration_ms`，保持 `ack_at` 与 `exec_deadline` 不变，组合合法。
</details>

4. **读 SQL：`ReclaimExpired` 的 `decided` 为什么带 `AND x.status = 'running'`？去掉会怎样？**

<details><summary>参考答案</summary>

`closed_attempts` 与 `decided` 在同一数据修改 CTE 语句、共享同一快照；按不变量，活跃 attempt 对应的 execution 应为 `running`（认领时同事务置 running 并插 attempt）。但若出现数据损坏、未来代码路径或历史异常行，过期 attempt 对应的 execution 可能已不是 `running`；去掉守卫就会把已 succeeded/failed 的 execution 改回 pending/failed、覆盖 `finished_at` 并写错误审计，破坏终态不可变。守卫还确保 `decided` 返回的每行确实推进了状态，`audited` 与 Go 计数才不会多算（[reclaim.go:59-60](../internal/store/postgres/reclaim.go)）。`ApplyResult` 则靠先命中的 attempt 守卫与 `FOR UPDATE OF e` 保证只推进 running 的 execution。
</details>

5. **两个 materializer 同时看到同一条到期 schedule，分别会发生什么？谁写 execution？如果第一个事务中途失败呢？**

<details><summary>参考答案</summary>

两者都在事务里执行 `SELECT ... WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at, id LIMIT $2 FOR UPDATE SKIP LOCKED`。先到事务锁住 schedule 行；后到者被 `SKIP LOCKED` 直接跳过，不阻塞。先到者在同一事务里推进 `next_run_at`（once 置 completed 且 `next_run_at=NULL`）并 `INSERT INTO executions ... ON CONFLICT DO NOTHING`，提交后后到者下一轮在新快照里不再看到它到期（READ COMMITTED 每条语句取新快照）。若先到者失败/回滚，锁释放、schedule 仍 active 且未推进，后到者或下一轮重新领取，不会丢调度；即使重叠或异常回拨，`UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 仍是最后防线，重复插入计 `Duplicates`（[materialize.go:41-46](../internal/store/postgres/materialize.go)、[materialize.go:88-99](../internal/store/postgres/materialize.go)）。
</details>

6. **场景题：attempt 1 已因 ACK 超时被回收并安排重试，此时 worker-a 的 ACK 和结果先后到达，系统分别怎么处理？如果 worker-a 的回调已产生副作用呢？**

<details><summary>参考答案</summary>

- ACK 到达：`MarkAcked` 条件 `WHERE fence_token=$1 AND status='pending_ack'` 不命中（attempt 1 已是 `ack_timeout`），返回 `false, nil`；dispatcher 增加 `stale_results_total` 并直接结束该流（[dispatch.go:156-165](../internal/store/postgres/dispatch.go)、[dispatcher.go:223-227](../internal/dispatcher/dispatcher.go)）。结果到达即使进入 `ApplyResult`，第一步 `WHERE fence_token=$1 AND status='running'` 也命中 0 行，返回 `Applied=false`，无审计、无 execution 变更（[result.go:57-68](../internal/store/postgres/result.go)）。
- 此时 `ReclaimExpired` 已把 execution 置回 `pending` 并设 `next_attempt_at`（退避），随后重新认领为 attempt 2、获得更大 `fence_token`（[reclaim.go:47-55](../internal/store/postgres/reclaim.go)）；若 `max_attempts=1`，attempt 1 的 ACK 超时直接把 execution 置 `failed`（[store_test.go:557-583](../test/integration/store_test.go)）。
- 副作用：旧 Worker 的 HTTP 回调可能已打到下游，数据库拒绝结果也挡不住副作用，之后 attempt 2 还可能再执行一次；这是 at-least-once 的必然结果。回调只带用户配置的 `callback_headers`（[worker.go:82-84](../internal/worker/worker.go)），不会自动带 `execution_id` 或幂等头，需要业务下游按业务键幂等，或在演进中注入 execution 级幂等标识（见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）。
</details>

7. **同一 Idempotency-Key 并发创建 schedule、同一个 once key 重复物化，分别会发生什么？cron 带 key 为什么不会出现同样的问题？**

<details><summary>参考答案</summary>

- 并发创建：两个 `INSERT ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING` 竞争 `schedules_idem_key_uq`；先提交者插入成功返回 201；后到者等待冲突事务结束后冲突、`RETURNING` 无行（`pgx.ErrNoRows`），再 `GetScheduleByIdempotencyKey` 取回同一行，返回 `replayed=true` → 200 + `Idempotent-Replayed: true`；先到者若回滚，后到者正常插入返回 201（[schedules.go:94-117](../internal/store/postgres/schedules.go)）。same once key 重复物化时，execution 继承 key 撞 `executions_idem_key_uq`，`ON CONFLICT DO NOTHING` 计 `Duplicates++` 不产生第二条；直接 INSERT 同 key 报 `23505 executions_idem_key_uq`（[store_test.go:139-161](../test/integration/store_test.go)、[store_test.go:192-199](../test/integration/store_test.go)）。
- cron 带 key：修复前每次触发都继承 key，第 2 次触发撞 `executions_idem_key_uq` 被吞掉（只增 Duplicates，不产生 execution），是演练 04 发现的真实缺陷。修复后只有 `sc.Kind == domain.KindOnce` 才传 key（[materialize.go:78-87](../internal/store/postgres/materialize.go)）；cron schedule 创建层仍幂等，每次触发的 execution 独立；回归测试断言两轮触发各 `Created=1, Duplicates=0`、总 execution 为 2（[store_test.go:162-190](../test/integration/store_test.go)）。
</details>

8. **计算题：`backoff_base_ms=100`、`backoff_max_ms=1000`、`max_attempts=3`。第 2 次尝试失败后下次重试延迟范围和 base 是多少？第 3 次失败后呢？Go 与 SQL 公式一致吗？**

<details><summary>参考答案</summary>

第 2 次尝试失败时 `attempt_count=2`，base = `min(1000, 100 * 2^(2-1)) = 200ms`；Equal Jitter 延迟 `200 * (0.5 + random*0.5) ∈ [100, 200)` ms。因为 `attemptCount=2 < maxAttempts=3`，`ApplyResult` 写 `next_attempt_at = now() + 延迟`（[result.go:108-115](../internal/store/postgres/result.go)）；`ReclaimExpired` 对超时路径用同一公式 `power(2, attempt_count - 1)`（[reclaim.go:50-53](../internal/store/postgres/reclaim.go)）。第 3 次失败时 `attempt_count=3`，`3 < 3` 不成立，execution 直接置 `failed`，不再计算退避（`ApplyResult` 终结分支不修改 `next_attempt_at`；回收路径把它置 NULL）。两边公式一致：`min(max_ms, base_ms * 2^(attempt_count - 1)) * (0.5 + random() * 0.5)`，均以毫秒为基准、用 DB `random()` 与 DB `now()`；区别只是 `ApplyResult` 的 base 在 Go 算、`ReclaimExpired` 全部在 SQL 算。注意上界小于 base（`random() ∈ [0,1)`），下界刚好 `base/2`。
</details>

相关文档：[02 架构设计与核心流程](02-architecture.md) · [04 核心代码走读](04-code-walkthrough.md) · [05 高可用机制与故障演练](05-high-availability-drills.md) · [06 性能基线、可观测性与审计](06-performance-observability.md) · [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) · [10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md) · [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)
