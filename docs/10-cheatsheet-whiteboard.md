# 10 面试速查卡与白板演练

> 面试前 30-60 分钟的高密度复习卡：结论先行、数字带出处、细节指向其他文档。事实优先级：源码 / 测试 / 演练证据 / CI 配置 > README / SKELETON；本文数字只用 2026-12-28 仓库实测与已验证记录（`hack/bench/results/local.json`、`hack/drills/evidence/`、README §6/§7/§9）。

## 怎么用这篇

- 只有 10 分钟：看 §1 数字表、§6 的 30 条、§7 的 10 个坑、§9 的 T-10 清单。
- 要练白板：按 §4 顺序，先记 §4.0 的 8 个标题，再默画四张图（架构 6 步 → 时序 10 步 → Attempt 状态机 → ER 图），边画边背 §6。
- 要现场演示：看 §10，**优先展示证据文件，不优先现场跑全套**。
- 需要讲深：回到 [01 项目速览](01-project-overview.md)、[02 架构设计](02-architecture.md)、[03 数据模型与正确性不变量](03-data-model-correctness.md)、[04 核心代码走读](04-code-walkthrough.md)、[05 高可用机制与故障演练](05-high-availability-drills.md)、[06 性能基线、可观测性与审计](06-performance-observability.md)、[07 测试、CI/CD 与部署交付](07-engineering-delivery.md)、[08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md)、[09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md)、[10 速查卡（本篇）](10-cheatsheet-whiteboard.md)、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)。

## 1. 关键数字速查

### 1.1 物化性能基线（[local.json:3](../hack/bench/results/local.json)）

| 指标 | 数值 | 口径 / 注意 |
|---|---|---|
| 到期 schedules | 50,000 | once 到期 / cron 逾期各半（bench 工具造数） |
| materializer 并发 × 批量 | 4 × 200 | 默认参数，bench 命令行显式指定 |
| 耗时 | 24.08 s | `elapsed_seconds: 24.0767812` |
| 吞吐 | **2,076.69 exec/s** | 只测物化，不含派发/回调；不要外推成「系统吞吐」 |
| 单条物化 P99 | **5.23 ms** | 直方图桶线性插值，非精确分位数 |
| 执行记录 / 重复组 | 50,000 / **0** | `duplicate_groups=0`、`duplicates_metric=0` |
| Idempotency 重放 | 返回同一 schedule、未新增 execution | `idempotency_replay_executions=1`、`returned_same_schedule=true` |

### 1.2 四个故障演练（2026-12-28 一次 `run-all` 证据）

| 演练 | 核心数字 | 结论 | 证据 |
|---|---|---|---|
| 01 Scheduler Leader 故障切换 | `scheduler-b` **1.060s** 接管；旧 attempt 在 24s `exec_deadline` 后 **70ms**（ACK 后 24.070s）被回收；attempt 2 成功，`fence_token` 1→2；`actor_id`：ACK=`scheduler-a`，回收/成功=`scheduler-b` | 旧 Leader 任期结束（`loop_running=0, leader=0`）；新 Leader 到点回收并重试 | [summary](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md) |
| 02 Worker 强杀（SIGKILL） | etcd 注册 key **6.546s** 过期（5s 租约）；注册表 **7.076s** 后降为 1；attempt 1 `exec_timeout`，attempt 2 由存活 `worker-b` 成功 | 租约过期 + 注册表摘除有秒级窗口 | [summary](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md) |
| 03 etcd Raft Leader 故障 | 新 Raft Leader `etcd0` **2.096s** 选出（term 2→3）；**2.719s** 后控制面检查通过；故障前后任务均成功 | 3 节点 etcd 容忍 1 节点故障；**本次证据未见 Scheduler 换主** | [summary](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md) |
| 04 PostgreSQL 主切换 | 停主库 → 备库可写 **8.313s**；停机后 **10.131s** 恢复产出成功执行；故障时 total/succeeded 6/6，恢复后快照 12/12，failed 0 | 同步复制 + 手工 `pg_promote` + 应用 DSN 自动重连 | [summary](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) |
| run-all | 4/4 PASS，耗时 80s / 41s / 37s / 57s | 串行跑，每个演练 `down -v` 重置栈 | [summary](../hack/drills/evidence/run-all-20261228T074331Z/summary.md) |

> 口径提醒：03 的 `0→1 acquisitions` 是旧脚本只累计单实例前值的计数 bug（历史证据 `summary.md` 仍保留旧脚本输出），metrics 显示 `acquired=1` 故障前后不变；脚本已于 2026-12-28 修正（[03 脚本:150](../hack/drills/03-etcd-raft-leader-failure.sh) 同时汇总两个 Scheduler），README.md:255 与 SKELETON.md:763 已更正，**不要说「etcd 故障导致 Scheduler 重新选主」**。04 的 8.313s 含 `docker stop -t 5` 等待与轮询开销，不要说成「PostgreSQL 自身切换耗时」；12/12 是 07:46:55 快照，之后 cron 仍在触发。四个演练都校验 4 项不变量 SQL 全为 0（[verify-invariants.sql](../hack/drills/verify-invariants.sql)）。

### 1.3 默认参数（逐一核对自源码）

| 项 | 默认值 | 出处 |
|---|---|---|
| 选主前缀 / TTL | `/tick-scheduler/election` / `10s` | [config.go:52-53](../internal/config/config.go) |
| Worker key 前缀 / 租约 TTL | `/tick-scheduler/workers/` / `5s`（校验 ≥1s） | [config.go:54](../internal/config/config.go)、[config.go:91](../internal/config/config.go)、[config.go:105-107](../internal/config/config.go) |
| materializer 并发 / 批量 / 空闲间隔 | `4` / `200` / `200ms`（满批立即继续） | [config.go:55-57](../internal/config/config.go)、[materializer.go:114-116](../internal/materializer/materializer.go) |
| recovery 间隔 / 批量 | `1s` / `100` | [config.go:58-59](../internal/config/config.go) |
| ack_timeout | `5s` | [config.go:60](../internal/config/config.go) |
| dispatch 批量 / 并发 / 间隔 | `100` / `64` / `50ms` | [config.go:61-63](../internal/config/config.go) |
| Scheduler API / Worker gRPC / Worker metrics | `:8080` / `:9091` / `:9090`（Worker advertise 默认 `127.0.0.1:9091`） | [config.go:64](../internal/config/config.go)、[config.go:92-94](../internal/config/config.go)、[config.go:98-103](../internal/config/config.go) |
| API 创建默认 | timezone `UTC`、method `POST`、`timeout_ms=30000`、`max_attempts=3`、backoff `1000`/`60000` | [api.go:129-188](../internal/api/api.go) |
| compose 演练覆盖值 | 选主 TTL `3s`、ack_timeout `2s`、物化 `50ms`、派发 `20ms`、回收 `200ms`、Worker 租约 `5s` | [docker-compose.yml:159-163](../deploy/compose/docker-compose.yml)、[docker-compose.yml:211](../deploy/compose/docker-compose.yml) |
| compose 宿主端口 | Scheduler API `18081`/`18082`；Worker metrics `19101`/`19102`；callback `18080`；PG 主 `55433`、备 `55434` | [docker-compose.yml:97](../deploy/compose/docker-compose.yml)、[docker-compose.yml:134](../deploy/compose/docker-compose.yml)、[docker-compose.yml:166](../deploy/compose/docker-compose.yml)、[docker-compose.yml:191](../deploy/compose/docker-compose.yml)、[docker-compose.yml:213](../deploy/compose/docker-compose.yml)、[docker-compose.yml:233](../deploy/compose/docker-compose.yml) |

### 1.4 测试、CI 与发布

- **测试**：共 **29 个 Test 函数** = 19 个单元测试 + 10 个 `integration` 构建标签测试（`test/integration` 8 个 + `internal/registry` 2 个）；无 `Benchmark*` / `Fuzz*` / `t.Run` 子测试。单元测试覆盖 API 校验、退避、rendezvous 选 Worker、状态辅助函数、物化 plan（含 misfire skip）、cron 时区/DST；集成测试覆盖物化一致性与幂等、数据库约束、回收 CTE、结果栅栏与退避、选主切换、注册表 compact 重同步、端到端 API、双 Scheduler 切换。
- **CI（4 个 job）**：`unit`（gofmt + vet + build + test）、`race`（`go test -race`）、`integration`（PostgreSQL 15 service + etcd v3.5.17，`-tags=integration -race`）、`manifests`（kustomize v5.8.3 渲染 dev/prod 并校验注解、promtool 3.17.0 校验规则与配置、Dashboard 校验脚本）。见 [ci.yml:12](../.github/workflows/ci.yml)、[ci.yml:36](../.github/workflows/ci.yml)、[ci.yml:48](../.github/workflows/ci.yml)、[ci.yml:92](../.github/workflows/ci.yml)。
- **已验证记录（README §9，2026-12-28）**：CI `main @ 3e83a6a` 4 job 全绿（run `#52253883862`）；首轮 CI 因脚本缺可执行位失败，`0e95abd` 修复；Release 推 tag `v0.1.1` 成功（run `#52253893450`），镜像 `ghcr.io/tokaiteio666/tick-scheduler:v0.1.1`、`:sha-3e83a6a`、`:latest`，digest `sha256:5a35619a588b6c157c708fd3eb273cf29b62fe946a0974620a48ac2f6d0ddb70`。注意：release workflow 的 `tags` 只显式写了 `type=ref,event=tag` 与 `type=sha,format=short`（[release.yml:34-36](../.github/workflows/release.yml)），`:latest` 与 digest 以 README 记录 / GHCR 为准、仓库内无法离线复核（按 README 记录，`:latest` 只能来自 `docker/metadata-action` 默认行为，workflow 未显式配置）；镜像见 [Dockerfile](../Dockerfile)：`golang:1.27-alpine` → `alpine:3.21`，非 root uid `10001`，单镜像含 scheduler/worker/migrate，`EXPOSE 8080 9090 9091`。

### 1.5 规模与可观测性

- **核心 Go 代码**：`cmd/` + `internal/` 下非生成、非测试 `.go` 共 **27 个文件、3,505 行**（统计口径 `find cmd internal -name '*.go' ! -name '*_test.go'`；不含 `gen/` 生成代码 602 行、`*_test.go` 2,030 行、`test/bench` 254 行）。
- **可观测性**：**23 个自定义 `tick_*` 指标**（Scheduler 18 + Worker 5，[metrics.go:33-60](../internal/observability/metrics.go)）；**4 个 Grafana Dashboard**；**3 条记录规则 + 12 条告警**（[rules yaml:4-9](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)、[rules yaml:13](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）；**9 种审计事件**。

## 2. 状态与枚举速查

| 对象 | 取值 | 说明 |
|---|---|---|
| Schedule（`schedules.status`） | `active` / `paused` / `completed` / `canceled` | 创建为 `active`；`active→paused`；`active/paused→canceled`；once 物化后 `active→completed`；cron 物化保持 `active` 并推进 `next_run_at`。**无 resume**。注意是 `canceled`（单 l），以代码为准；旧版 README §4 曾拼成 `cancelled`，已于 2026-12-28 修正（README.md:140）（[domain.go:15-21](../internal/domain/domain.go)、[0001_init.up.sql:18](../internal/store/migrations/0001_init.up.sql)） |
| Schedule kind | `once` / `cron` | 数据库 CHECK 绑定 `cron_expr` / `run_at` 互斥（[0001_init.up.sql:31-32](../internal/store/migrations/0001_init.up.sql)） |
| Execution（`executions.status`） | `pending` / `running` / `succeeded` / `failed` | 终态 `succeeded` / `failed`；`pending→running`（认领）；`running→pending`（失败/回收后重试）；`running→succeeded/failed`（结果或回收到期） |
| Attempt（`attempts.status`） | `pending_ack` / `running` / `succeeded` / `failed` / `ack_timeout` / `exec_timeout` | **活跃态**：`pending_ack`、`running`（部分唯一索引守护）；**终态**：其余 4 个（[domain.go:31-39](../internal/domain/domain.go)、[domain.go:138-151](../internal/domain/domain.go)） |
| 错误码（`error_code` / `last_error`） | `http_non_2xx` / `timeout` / `network_error` / `ack_timeout` / `exec_timeout` | 前三个由 Worker 判定，后两个由回收 CTE 写入（[domain.go:41-48](../internal/domain/domain.go)） |
| Worker 指标 outcome 标签 | `http_2xx` / `http_non_2xx` / `timeout` / `network_error` | 只用于指标/日志，不是 `error_code` 枚举（[worker.go:98-124](../internal/worker/worker.go)） |
| 回调 method | `GET` / `POST` / `PUT` / `PATCH` / `DELETE` | 默认 `POST`（[api.go:136-144](../internal/api/api.go)） |

**审计事件 9 种**（[domain.go:50-61](../internal/domain/domain.go)）：`attempt.dispatched`、`attempt.acked`、`attempt.succeeded`、`attempt.failed`、`attempt.ack_timeout`、`attempt.exec_timeout`、`execution.succeeded`、`execution.failed`、`execution.retry_scheduled`。没有 `execution.created`，也没有 schedule 级审计；每条被回收的 execution 写 2 条（attempt + execution）。

## 3. 数据库速查

4 张核心表（另有迁移元数据表 `schema_migrations`，见 [migrate.go:40](../internal/store/migrate.go)）：

| 表 | 一句话 | 关键字段 |
|---|---|---|
| `schedules` | 任务定义与下次触发时间 | `kind`、`cron_expr`/`run_at`、`next_run_at`、`status`、回调配置、`timeout_ms`、`max_attempts`、backoff、`idempotency_key` |
| `executions` | 一次计划触发（`schedule_id` + `scheduled_at` 唯一） | `status`、`attempt_count`、`next_attempt_at`、`last_error`、`finished_at`、`idempotency_key` |
| `attempts` | 一次派发尝试，主键即 attempt 栅栏令牌 `fence_token` | `fence_token`（IDENTITY PK）、`execution_id`、`attempt_no`、`worker_id`、`ack_deadline`、`ack_at`、`exec_deadline`、`http_status`、`error_code`、`duration_ms` |
| `audit_events` | 状态变更审计（谁在哪个任期做了什么） | `actor_id`、`execution_id`（FK）、`fence_token`（逻辑关联，无 FK）、`event_type`、`detail` |

**约束与索引（按作用记）**：

| 名称 | 定义 | 作用 |
|---|---|---|
| `schedules_due_idx` | `(next_run_at) WHERE status='active'` | 物化扫描到期任务 |
| `schedules_idem_key_uq` | `UNIQUE(idempotency_key) WHERE idempotency_key IS NOT NULL` | 创建接口幂等，`ON CONFLICT DO NOTHING` 去重 |
| `executions UNIQUE(schedule_id, scheduled_at)` | 表级唯一 | 同一时刻至多物化一次 |
| `executions_idem_key_uq` | `UNIQUE(idempotency_key) WHERE idempotency_key IS NOT NULL` | 仅 once 继承 key，防重复执行 |
| `executions_dispatch_idx` | `(next_attempt_at) WHERE status='pending'` | 认领待派发执行 |
| `attempts_one_active_uq` | `UNIQUE(execution_id) WHERE status IN ('pending_ack','running')` | 同一 execution 至多一个活跃 attempt（最后防线） |
| `attempts_reclaim_ack_idx` / `attempts_reclaim_exec_idx` | `(ack_deadline) WHERE status='pending_ack'` / `(exec_deadline) WHERE status='running'` | 回收扫描 |
| 其他查询索引 / 唯一约束 | `attempts_execution_idx (execution_id, fence_token)`、`audit_events_execution_idx (execution_id, id)`、`executions_schedule_idx (schedule_id, scheduled_at DESC)`、`UNIQUE(execution_id, attempt_no)` | 查 attempts、审计时间线、按任务查执行、尝试序号唯一 |
| 关键 CHECK | `ack_deadline > dispatched_at`；`exec_deadline > ack_at`；attempt 状态 ↔ `ack_at`/`exec_deadline`/`finished_at`（attempts 共 8 条 CHECK）；execution `pending` 必有 `next_attempt_at`、`running` 必有 `attempt_count>0`、终态 ↔ `finished_at` | 状态与时间字段自洽（[0001_init.up.sql:55-57](../internal/store/migrations/0001_init.up.sql)、[0001_init.up.sql:81-85](../internal/store/migrations/0001_init.up.sql)） |

**5 段核心 SQL 一句话**（均在 `internal/store/postgres/`）：

| 逻辑 | 一句话 | 位置 |
|---|---|---|
| 物化 | `SELECT ... FROM schedules WHERE status='active' AND next_run_at <= $1 ORDER BY ... LIMIT $2 FOR UPDATE SKIP LOCKED` → 逐条 `UPDATE schedules` 推进 → `INSERT executions ... ON CONFLICT DO NOTHING` | [materialize.go:38-108](../internal/store/postgres/materialize.go) |
| 认领 | CTE 锁 `executions`（`pending AND next_attempt_at <= now()`，`FOR UPDATE SKIP LOCKED`）→ `UPDATE executions SET status='running', attempt_count+1 RETURNING` → 选 Worker → `INSERT attempts(...pending_ack...) RETURNING fence_token` → 写 `attempt.dispatched` 审计 | [dispatch.go:39-146](../internal/store/postgres/dispatch.go) |
| Ack | `UPDATE attempts SET status='running', ack_at=$2, exec_deadline=$3 WHERE fence_token=$1 AND status='pending_ack'`，0 行即被 fence 拒绝；写 `attempt.acked` | [dispatch.go:151-177](../internal/store/postgres/dispatch.go) |
| 结果 | `UPDATE attempts ... WHERE fence_token=$1 AND status='running'`（0 行=stale）→ 锁 execution → 成功置 `succeeded`，失败且 `attempt_count < max_attempts` 回 `pending` + 退避，否则 `failed`；写 attempt + execution 审计 | [result.go:38-153](../internal/store/postgres/result.go) |
| 回收 | 单条 CTE：`expired`（ack 或 exec 过期，`FOR UPDATE SKIP LOCKED`）→ `closed_attempts`（置 `ack_timeout`/`exec_timeout`）→ `decided`（重试或失败，SQL 内算退避）→ `audited`（每次 2 条审计） | [reclaim.go:23-104](../internal/store/postgres/reclaim.go) |

## 4. 白板演练

### 4.0 从 0 设计：如果题目是「设计一个分布式定时任务系统」

不是所有面试都让你讲本项目。被要求「从 0 设计」时，先在白板写下 8 个标题，再逐块填本项目已验证的做法与边界（延伸设计见 [08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) §F 与 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4）；讲的时候每块只说「做法 → 为什么 → 代价 / 边界」，不要把延伸设计说成已实现。

| # | 标题 | 一句话要点 | 本项目对应 / 证据 |
|---|---|---|---|
| 1 | 需求与语义 | 一次 / 周期；at-least-once 而非 exactly-once；misfire 策略要显式选 | cron / once、misfire=skip、重试预算 `max_attempts`（§2） |
| 2 | 容量估算 | 到期扫描速率 = schedule 数 × 触发频率；写放大 = 每次尝试 3–4 条审计 | 只测物化：50,000 条 / 24.08s ≈ 2,076.69 exec/s；派发 / 回调 / 回收无基准（§1.1、§7 第 7 条） |
| 3 | API | 资源建模：schedule / execution / audit；幂等头；状态码 201 / 200 / 400 / 404 / 409 | `POST /v1/schedules`、`Idempotency-Key`、`Idempotent-Replayed`、pause / cancel |
| 4 | 数据模型 | 任务定义 / 一次触发 / 一次尝试三层；约束和索引下放数据库 | 4 张表 + 5 类核心 SQL（§3） |
| 5 | 调度模型 | 扫到期 → 物化 → 认领 → 派发；多副本如何选主；防重复物化 | materializer / dispatcher / reclaimer / registry-watch（§4.1） |
| 6 | 执行模型 | 推还是拉；Ack 与结果分离；超时归属；重试退避 | gRPC 服务端流先 Ack 后 Result；`ack_timeout` / `exec_timeout`；Equal Jitter（§4.2） |
| 7 | 一致性 / 高可用 | 唯一索引、状态条件、租约、回收；数据库主从 | `attempts_one_active_uq`、`fence_token` 条件更新、单条 CTE 回收、演练 01–04（§1.2、§3、§4.3） |
| 8 | 可观测与演进 | 指标 / 告警 / 审计；下一步扩什么、不改什么 | 23 个指标、12 条告警、9 种审计事件；[11](11-limitations-evolution.md) §4–§5 |

### 4.1 架构图 6 步画法

| 步 | 画什么 | 标注什么 | 口诀 |
|---|---|---|---|
| 1 | 底部画 PostgreSQL（主从） | 「唯一事实来源」、4 张表：schedules / executions / attempts / audit_events | 一库 |
| 2 | 左上画 Scheduler ×N，内部 4 个循环 + API | 无状态、任一副本可服务 API `:8080`；循环：materializer、reclaimer、dispatcher、registry-watch | 二主 |
| 3 | 中间画 etcd ×3，连 Scheduler 与 Worker | 选主前缀 `/tick-scheduler/election`；Worker 前缀 `/tick-scheduler/workers/`；Campaign + Watch + 租约 | 三协调 |
| 4 | 右侧画 Worker ×N | 5s etcd 租约自注册、gRPC `:9091`、metrics `:9090`；Scheduler 经 gRPC 流推 `ExecuteRequest` | 四工 |
| 5 | Worker 向右下画业务 HTTP 回调 | 回调 method/URL/headers/body、`timeout_ms`、Ack 先于回调、Result 回传 | 五回调 |
| 6 | 横切箭头/虚线补全 | 任期 `termCtx`、`fence_token` 栅栏、at-least-once、Prometheus 抓取、迁移 Job PreSync + sync-wave | 六横切 |

一句话口诀：**库 → 主 → 协调 → 工 → 回调 → 横切**。讲图时只强调一句：控制面由 Leader 跑四类循环（感知失权前的短暂窗口内旧 Leader 可能仍在动），正确性由数据库不变量兜底。

### 4.2 一次任务时序 10 步

| 步 | 一句话 | 写哪张表 / 关键函数 |
|---|---|---|
| 1 | 客户端 `POST /v1/schedules`（可带 `Idempotency-Key`）创建任务 | `schedules`（`CreateSchedule`，[schedules.go:71-119](../internal/store/postgres/schedules.go)） |
| 2 | materializer 每轮领取到期任务，算下次触发时间并生成 execution | `schedules`（推进 `next_run_at`/`status`）、`executions`（INSERT pending）；`MaterializeBatch` |
| 3 | dispatcher 认领到点的 pending execution，置 running 并选 Worker | `executions`、`attempts`（pending_ack，拿 `fence_token`）、`audit_events`（`attempt.dispatched`）；`ClaimForDispatch` |
| 4 | dispatcher 用 gRPC 流调 Worker `Execute`；Worker 收到即先回 Ack | 不写表（协议见 [worker.proto](../api/proto/tick/v1/worker.proto)、[worker.go:139-167](../internal/worker/worker.go)） |
| 5 | dispatcher 收到 Ack 后写 `ack_at` 与 `exec_deadline` | `attempts`（`MarkAcked` WHERE fence + pending_ack）、`audit_events`（`attempt.acked`） |
| 6 | Worker 执行 HTTP 回调，超时为 `timeout_ms` | 不写表（回调目标为业务系统） |
| 7 | Worker 经同一条流回传 Result（成功/错误码/HTTP 状态/耗时） | 不写表（传输层） |
| 8 | dispatcher 调 `ApplyResult` 写结果并按需排重试 | `attempts`（终态）、`executions`（succeeded / pending+退避 / failed）、`audit_events`（2 条） |
| 9 | 失败的 execution 到 `next_attempt_at` 后回到第 3 步，直至 `attempt_count >= max_attempts` 变 failed | 复用 `executions`、`attempts`、`audit_events` |
| 10 | 若 Ack 或执行超时，reclaimer 每轮跑单条回收 CTE，关 attempt、退避重试或终态 | `attempts`、`executions`、`audit_events`（2 条）；`ReclaimExpired` |

### 4.3 Attempt 状态机（6 个状态）

```mermaid
stateDiagram-v2
    [*] --> pending_ack: ClaimForDispatch 插入 attempt (新 fence_token)
    pending_ack --> running: MarkAcked (WHERE fence_token AND status='pending_ack')
    pending_ack --> ack_timeout: Reclaimer (ack_deadline <= now())
    running --> succeeded: ApplyResult 成功 (WHERE fence_token AND status='running')
    running --> failed: ApplyResult 失败且 attempt_count >= max_attempts
    running --> exec_timeout: Reclaimer (exec_deadline <= now())
    ack_timeout --> [*]
    succeeded --> [*]
    failed --> [*]
    exec_timeout --> [*]
```

- 活跃态 = `pending_ack` + `running`，由 `attempts_one_active_uq` 保证同一 execution 至多 1 条；4 个终态不再变化，终态 attempt 必有一条同 `fence_token` 的终态审计（不变量 SQL 第 4 项）。
- 迟到结果（attempt 已不是 `running`）`UPDATE` 0 行，`Applied=false`，计 `stale_results_total`。

### 4.4 ER 图（4 张核心表）

```mermaid
erDiagram
    schedules ||--o{ executions : "schedule_id (1:N)"
    executions ||--o{ attempts : "execution_id (1:N)"
    executions ||--o{ audit_events : "execution_id (1:N, FK)"
    attempts ||..o{ audit_events : "fence_token (逻辑关联, 无 FK)"
```

字段速记：`schedules(id PK, next_run_at, status, idempotency_key)`；`executions(id PK, schedule_id FK, scheduled_at, status, attempt_count)`；`attempts(fence_token PK/IDENTITY, execution_id FK, attempt_no, status, ack_deadline, exec_deadline)`；`audit_events(id PK, actor_id, execution_id FK, fence_token, event_type, detail)`。两处唯一约束别忘画：`UNIQUE(schedule_id, scheduled_at)` 与 `UNIQUE(execution_id, attempt_no)`。

## 5. 术语表（28 条）

| 术语 | 一句话解释 |
|---|---|
| Schedule（任务定义） | 用户创建的一次性或周期任务，含回调配置、超时与重试预算。 |
| Execution（执行实例） | schedule 在某个 `scheduled_at` 的一次触发；可经历多次 attempt。 |
| Attempt（尝试） | 一次派发给某个 Worker 的执行尝试，存 `attempts`，主键 `fence_token`。 |
| Materialize（物化） | 把到期 schedule 变成一条 pending execution 并推进 `next_run_at`。 |
| Reclaim（回收） | 把超过 ack/exec deadline 的活跃 attempt 关闭并决定重试或终态。 |
| Dispatch（派发） | dispatcher 认领 pending execution、创建 attempt 并经 gRPC 流推给 Worker。 |
| Term（任期） | 一次成功竞选到失主/辞职的区间；绑定 `termCtx`，四类循环只在其下运行。 |
| Scheduler（控制面） | 可多副本：任一实例提供管理 API `:8080`、探针与 `/metrics`；只有 Leader 在任期内跑物化 / 派发 / 回收 / 注册表四类循环。 |
| Worker（执行面） | 可多副本：以 5s etcd 租约自注册，在 gRPC `:9091` 上收任务、执行 HTTP 回调并经同一流回传结果；自己的 `/metrics` 在 `:9090`。 |
| Leader（领袖） | `Campaign` 成功、持有 `/tick-scheduler/election/` 下自己 Leader key 的 Scheduler 实例；失权（`sess.Done()` 或 key 被删 / 改写 / Watch 取消）即取消任期。 |
| Fencing Token（栅栏令牌） | `attempts.fence_token`，`GENERATED ALWAYS AS IDENTITY` 主键，唯一标识一次 attempt；Ack / 结果用 `WHERE fence_token=$1 AND status=...` 条件更新。不是比较大小的经典 fencing token，也不栅栏外部 HTTP 副作用。 |
| Rendezvous Hashing（最高随机权重哈希） | 对 `executionID:workerID` 哈希取最大来在 Worker 快照中稳定选 Worker；移除一个 Worker 只重映射原本属于它的 key，新增一个只迁走分数更高的 key。 |
| Equal Jitter（等抖动） | 退避取 `[base/2, base)` 内的随机值：`base * (0.5 + rand*0.5)`，`rand ∈ [0,1)`；避免重试惊群。 |
| Misfire（漏触发） | cron 应触发时刻已过却未物化；本项目策略是 skip，不补跑。 |
| At-least-once（至少一次） | 已提交到数据库的 execution 会被至少尝试一次（在 `max_attempts` 预算内），失败 / 超时 / 结果不确定时可能重复回调，预算耗尽则终态 `failed`；cron 错过的周期按 skip 不补跑。 |
| Exactly-once（恰好一次） | 每个任务恰好执行一次且副作用不重复；系统做不到，因为外部 HTTP 回调不在数据库事务里，只能 at-least-once 尝试 + 下游幂等。 |
| Cron 表达式 | 5 段（分 时 日 月 周）+ 描述符（如 `@every 1s`）；`CronParser` 不支持 6 段含秒。 |
| SKIP LOCKED | PostgreSQL 行锁子句，跳过已被其他事务锁住的行，支持多 worker 并发领取。 |
| Partial Unique Index（部分唯一索引） | 只对满足 `WHERE` 条件的行生效的唯一索引，如 `attempts_one_active_uq`。 |
| CTE（Common Table Expression，公共表表达式） | `WITH ...` 子句；回收用单条 CTE 一次往返完成多步写操作。 |
| Watch / Revision / Compact | etcd 监听键变化 / 全局版本号 / 压缩历史；注册表先 Get 快照拿 revision R，再以 `WithRev(R)` 起 Watch（含 R 的事件，PUT/DELETE 幂等，故重放无害），压缩或断流时全量重同步。 |
| Lease（租约） | 带 TTL 的 etcd 会话，用于选主（默认 10s）与 Worker 注册（默认 5s）。 |
| PDB（PodDisruptionBudget，Pod 干扰预算） | K8s 预算，自愿驱逐时至少保留 `minAvailable: 1` 个 scheduler/worker。 |
| Sync Wave（同步波次） | Argo CD 注解，按数字决定同步顺序：-5 迁移 → -1 配置 → 0 Service → 1 scheduler → 2 worker → 3 可观测性。 |
| PreSync Hook（同步前钩子） | Argo CD 在普通同步前先执行并等待成功的 Job，`tick-migrate` 用它保证先迁移。 |
| Quorum（法定人数） | 多数派（3 节点需 2 个存活且互通，5 节点需 3 个）；Raft 选主与 etcd 写需要 quorum。 |
| Advisory Lock（咨询锁） | PostgreSQL 应用级锁；迁移器用 `pg_advisory_lock` 让并发迁移 Job 串行安全。 |
| Idempotency Key（幂等键） | 创建接口的 `Idempotency-Key`，唯一索引去重；once 透传到 execution，cron 不透传。 |

## 6. 30 条必背一句话

> 优先级：标 `[P0]` 的 12 条（第 1、2、3、4、5、6、7、8、9、11、15、28 条）必须能脱口而出；其余 18 条标 `[P1]`，有余力再背。详细展开见对应章节与 [08 面试问答（上）](08-interview-qa-architecture.md) / [09 面试问答（下）](09-interview-qa-code-database.md)。

1. [P0] Scheduler 无状态多副本 + etcd 选主：quorum 正常时至多一个有效 Leader 跑物化、派发、回收、注册表四类循环；旧 Leader 感知失权后停循环，感知前的窗口由数据库不变量兜底。
2. [P0] PostgreSQL 是唯一事实来源；etcd 只做选主和 Worker 发现，不存任务状态。
3. [P0] 选主用 etcd Session + Campaign；`sess.Done()`（租约丢失）或自身 Leader Key 被删 / 改写 / Watch 取消时取消 `termCtx`；这是协作式取消，感知前仍有短暂窗口。
4. [P0] `runTerm` 等四个循环全部退出后才重新竞选，避免感知失权后继续派发。
5. [P0] 物化用 `FOR UPDATE SKIP LOCKED` 认领到期 schedule，`UNIQUE(schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 防重复。
6. [P0] 同一 execution 同时至多一个活跃 attempt，由部分唯一索引 `attempts_one_active_uq` 兜底。
7. [P0] 认领与建 attempt 在同一事务：execution 置 running、`attempt_count+1`、插入 `pending_ack` 并拿到 `fence_token`。
8. [P0] `fence_token` 是单库内 `GENERATED ALWAYS AS IDENTITY` 主键（序列可跳号），不是每个 execution 单独计数；它标识一次 attempt，不是比较大小的 fencing token。
9. [P0] Ack 守卫是 `WHERE fence_token=$1 AND status='pending_ack'`；结果守卫是 `WHERE fence_token=$1 AND status='running'`。
10. [P1] 迟到结果命中 0 行 → `Applied=false`，计 `stale_results_total`，不会覆盖新结果。
11. [P0] 回收是单条 CTE、一个事务：选过期 → 关 attempt → 决策 execution → SQL 算退避 → 写 2 条审计。
12. [P1] `ack_timeout` 对应 `pending_ack` 超 `ack_deadline`；`exec_timeout` 对应 `running` 超 `exec_deadline`。
13. [P1] 重试退避：`base=min(max_ms, base_ms*2^(attempt-1))`，再乘 `0.5+random*0.5`（`random ∈ [0,1)`，落点 `[base/2, base)`，Equal Jitter）。
14. [P1] 重试还是终态看 `attempt_count >= max_attempts`（含首次，默认 3）。
15. [P0] 已提交落库的 execution 是 at-least-once 的尝试语义：在 `max_attempts` 预算内至少尝试一次，失败 / 超时 / 结果不确定时可能重复回调，耗尽则终态 `failed`；cron 错过的周期按 skip 不补跑；数据库不变量防重复物化、双活跃 attempt、旧结果覆盖，防不了下游回调副作用重复。
16. [P1] `Idempotency-Key` 在 schedule 创建层全局去重；只有 once 的 execution 继承 key，cron 不继承。
17. [P1] cron 的 misfire 策略是 skip：只物化被认领的那一次，`next_run_at` 直接跳到 now 之后。
18. [P1] cron 解析器只开 5 段 + 描述符（`@every 1s`），不支持 6 段含秒。
19. [P1] dispatcher 用 rendezvous hashing 选 Worker；Worker 快照集合不变时，同一 execution 稳定落到同一 Worker。
20. [P1] 重试可能仍派给已死 Worker：注册表要等 etcd 租约过期 + Watch 删除，`timeout_ms` 应明显大于 5s 租约。
21. [P1] Worker 用 5s etcd 租约注册；注册表先 Get 快照与 revision R，再以 `WithRev(R)` Watch（R 包含式、可能重放，PUT / DELETE 幂等），压缩 / 断流时全量重同步。
22. [P1] Worker 收到 `Execute` 流先回 Ack 再执行 HTTP 回调，回调超时用 schedule 的 `timeout_ms`。
23. [P1] 管理 API 可打任一 Scheduler 副本，不需要 Leader；`/readyz` 做数据库 ping。
24. [P1] 演练 01：删 Leader Key 后 1.060s 接管；旧 attempt 在 24s `exec_deadline` 后 70ms 被回收并重试成功。
25. [P1] 演练 02：强杀 Worker 后 etcd key 6.546s 过期、注册表 7.076s 降为 1，attempt 2 由存活 Worker 成功。
26. [P1] 演练 03：etcd Raft Leader 被杀后 2.096s 选出新 Raft Leader（term 2→3），2.719s 后控制面检查通过；本次未见 Scheduler 换主。
27. [P1] 演练 04：同步复制 + 手工 `pg_promote`，停主到备库可写 8.313s，停机后 10.131s 恢复产出成功执行，failed=0。
28. [P0] 物化基线：50,000 条 / 4×200 / 24.08s / 2,076.69 exec/s / P99 5.23ms / 0 重复；只覆盖物化，不含派发和回调。
29. [P1] 可观测性：23 个自定义 `tick_*` 指标、4 个 Grafana Dashboard、3 条记录规则 + 12 条告警；审计 9 种事件带 `actor_id`。
30. [P1] CI 4 个 job（unit / race / integration / manifests）；推 `v*` tag 触发镜像发布，v0.1.1 对应 `sha-3e83a6a`；Argo CD 只做了清单与渲染校验。

## 7. 最容易被问倒的 10 个点 + 一句话化解

| # | 追问 | 一句话化解 | 详解 |
|---|---|---|---|
| 1 | 做到 exactly-once 了吗？ | 没有，是 at-least-once 的尝试语义（预算耗尽会 `failed`，miss 会 skip）；数据库只保证不变量，副作用去重要靠下游幂等。 | [03](03-data-model-correctness.md)、[08](08-interview-qa-architecture.md) |
| 2 | cron 支持带秒的 6 段吧？ | 不支持，只支持 5 段 + `@every`；旧版 README quickstart 曾误写 6 段示例，已修正为 `@every 5s`（README.md:100/120），演示用 `@every 5s`。 | [11](11-limitations-evolution.md) |
| 3 | 演练 03 里 Scheduler 换主了吗？ | 证据显示没有，`scheduler-b` 一直是 Leader；旧证据 summary 的 0→1 是旧脚本统计口径 bug（summary 属历史记录未改写，脚本已修复，README/SKELETON 已更正）。 | [05](05-high-availability-drills.md) |
| 4 | 回收和结果同时到达谁生效？ | 先拿到 attempts 行锁的生效；结果若晚于回收则 0 行计 stale；deadline 是回收判定线不是硬截止。 | [09](09-interview-qa-code-database.md) |
| 5 | Leader 在 ACK 后挂了，正在跑的任务怎么办？ | execution 已是 running，新 Leader 到 `exec_deadline` 后由 reclaimer 回收并重试（演练 compose 间隔 200ms，默认 1s）；过期条数超过 `recovery_batch`（默认 100）或 DB 慢会顺延，没有固定上界；旧 Worker 回调可能仍在跑。 | [05](05-high-availability-drills.md)、[08](08-interview-qa-architecture.md) |
| 6 | `pause` / `cancel` 会停掉在途任务吗？ | 不会，只停止后续物化；已生成的 pending/running 照常派发、重试和写结果。 | [11](11-limitations-evolution.md) |
| 7 | 单 Leader 吞吐上限多少？ | 只实测物化 2,076.69 exec/s；dispatch/result/reclaim 没有基准，不能外推。 | [06](06-performance-observability.md) |
| 8 | 别人能创建任务让 Worker 打内网吗？ | 能；API 无鉴权、回调 URL 只校验 http(s)，存在 SSRF；当前定位是 demo。 | [11](11-limitations-evolution.md) |
| 9 | 表会一直涨吗？ | 会；没有 retention、分区或 DELETE，`audit_events` 每次尝试约 3-4 行。 | [11](11-limitations-evolution.md) |
| 10 | 同步复制等于自动切主吗？ | 不是；演练是手工 `pg_promote` + 应用 DSN 自动重连；K8s base Secret 已改为多主机 + `target_session_attrs=read-write` + `connect_timeout=3` 的占位（仍是 `CHANGE_ME`、未在真实集群验证，生产必须替换）。 | [05](05-high-availability-drills.md)、[07](07-engineering-delivery.md) |

## 8. 连环追问 20 问快问快答

> 用法：考前快刷，答不上来按「对应」列回查 [08 面试问答（上）](08-interview-qa-architecture.md) 或 [09 面试问答（下）](09-interview-qa-code-database.md) 的完整展开。

| # | 问题 | 一句话答案 | 对应 |
|---|---|---|---|
| 1 | 为什么不用 Kafka / RabbitMQ？ | 用 PostgreSQL 行锁 + SKIP LOCKED 当队列，避免「写 DB + 发 MQ」双写不一致；代价是轮询延迟与空事务。 | 08 Q14 |
| 2 | 两个 Scheduler 同时派发怎么办？ | 设计上只有 Leader 跑四类循环；失权后取消任期并等循环退出；即使感知失权前的窗口内两个实例都访问 DB，`FOR UPDATE SKIP LOCKED` + 状态条件 + `attempts_one_active_uq` 保证不破坏数据不变量。 | 08 Q17 |
| 3 | Leader 故障切换多久？ | 演练 01 删 Leader Key 后实测 `scheduler-b` 1.060s 接管（compose 的 Election TTL 是 3s；演练删的是 key，没有等租约过期）。 | 08 Q22 |
| 4 | 旧 Leader 会不会继续派发？ | 感知失权后不会：`termCtx` 取消，`runTerm` 等四个循环全部退出才重新竞选；感知前的窗口内仍可能短暂派发，但不破坏数据库不变量。 | 08 Q17 |
| 5 | 同一 execution 会并行两个 attempt 吗？ | 数据库层面不会同时有两条活跃 attempt（`attempts_one_active_uq`）；但旧 Worker 的物理回调可能仍在新 attempt 开始时运行，防重复副作用要靠下游幂等。 | 08 Q30 / 09 A1 |
| 6 | 旧 Worker 晚到的结果会覆盖新结果吗？ | 已回收后不会：`ApplyResult` 用 `fence_token=$1 AND status='running'` 守卫，命中 0 行即 stale；若旧 attempt 仍是唯一活跃 attempt，它的结果仍有效。 | 08 Q27 / 09 A5 |
| 7 | `fence_token` 是局部还是全局？ | 单库内 `BIGINT GENERATED ALWAYS AS IDENTITY` 主键，每次插入 attempt 由序列分配（可能跳号，不是比较大小的 fencing token）；不保证跨库，异步复制切主可能回退（推断）。 | 08 Q27 |
| 8 | ack_timeout 和 exec_timeout 区别？ | 派发→Ack 超 `ack_deadline`（默认 5s）；Ack→结果超 `exec_deadline`（= ack_at + `timeout_ms`）。 | 08 Q35 |
| 9 | 重试退避公式？ | `base=min(max_ms, base_ms*2^(attempt-1))`，再乘 `0.5+random*0.5`，落点 `[base/2, base)`。 | 08 Q31 / 09 H2 |
| 10 | 最多重试几次？ | `max_attempts` 含首次，默认 3，范围 1-100。 | 08 Q31 |
| 11 | 同一 Idempotency-Key 换 body 再提交？ | 直接返回第一次的 schedule（200 + `Idempotent-Replayed: true`），不比对请求体（`e2e_test.go` 有专门验证）。 | 08 Q26 / 09 A6 |
| 12 | cron 带 Idempotency-Key 会怎样？ | 创建层去重；execution 不透传 key，否则唯一索引会吞掉后续触发（已修复并有回归测试）。 | 08 Q26 / 09 A6 |
| 13 | 漏触发会补跑吗？ | 不补，skip；`scheduled_at` 保留旧时刻，`next_run_at` 跳到 now 之后。 | 08 Q32 |
| 14 | 回收为什么写成一条 CTE？ | 一次数据库往返完成分类、关闭、决策、退避、双审计，避免中间状态暴露。 | 08 Q28 / 09 A3 |
| 15 | 回收一次写几条审计？ | 每条被回收的 execution 2 条：`attempt.<timeout_kind>` + `execution.retry_scheduled` 或 `execution.failed`。 | 09 A3 |
| 16 | 指标、看板、告警各多少？ | 23 个自定义指标、4 个 Dashboard、3 条记录规则、12 条告警。 | [06](06-performance-observability.md) §4–§6 |
| 17 | 测试有多少、怎么分层？ | 29 个 Test 函数：19 单测 + 10 integration；无 Benchmark / Fuzz。 | 09 F1 |
| 18 | CI 有哪些门？ | 4 个 job：unit（gofmt/vet/build/test）、race、integration（PG15 + etcd v3.5.17）、manifests（kustomize/promtool/dashboard）。 | 09 F4 |
| 19 | 发布怎么走？ | 推 `v*` tag → Buildx 多阶段镜像 → GHCR；workflow 显式产生 `v0.1.1` 与 `sha-3e83a6a`，README 记录另有 `:latest` 与 digest（未显式配置，仓库内无法离线复核）。 | 09 F5 |
| 20 | 这个项目最大的短板？ | 单 Leader、无鉴权/SSRF、无数据保留、无 resume/分页、dispatch/reclaim 无基准。 | 08 Q5 / [11](11-limitations-evolution.md) §2 |

## 9. 面试前 60 分钟复习清单

| 时间 | 看什么 | 自检产出 |
|---|---|---|
| T-60 | §1 数字表、§2 状态枚举；把不熟的 3 个数写下来 | 不看稿说出 bench 与 4 个演练各至少 2 个数字 |
| T-45 | 默画 §4.1 架构 6 步和 §4.4 ER 图 | 2 分钟内在白板画完架构与 4 张表关系 |
| T-30 | 复述 §4.2 时序 10 步、§4.3 Attempt 状态机、§3 的 5 段 SQL | 能说清 `fence_token` 在 Ack 和 Result 两处的 WHERE 条件 |
| T-20 | 过 §6 的 30 条（先背 12 条 `[P0]`），重点第 9/11/15/28 条 | 30 条顺出 25 条以上 |
| T-10 | 过 §7 的 10 个坑、§8 的 20 问、§10 的演示命令 | 记住三句：at-least-once；5 段 + @every；演练 03 未换主 |
| T-5 | 打开 [local.json](../hack/bench/results/local.json) 与 4 个演练 `summary.md`，过一遍 [01 项目速览](01-project-overview.md) 介绍稿 | 证据路径在手边，知道先讲什么 |

## 10. 现场演示命令清单

> 原则：**默认不跑 `run-all` 或 bench，优先展示仓库证据与代码行**；面试现场只在面试官明确要求时跑单个演练（`run-all` 和 bench 都会重置 / 清空数据）。以下命令在仓库根目录的 Git Bash（或 Linux/macOS）执行，PowerShell 不支持 `<` 重定向。

| 演示项 | 耗时（预计；注明实测者来自证据） | 风险 / 提醒 |
|---|---|---|
| 展示证据（推荐，先做） | 预计 <5s | 零风险：`local.json`、`run-all` 与 4 个 `summary.md`、`sql_attempts.txt`、`sql_audit_events.txt`、`sql_invariants.txt` |
| 启动演练栈 | 首次需构建镜像（视本机而定），再次启动较快 | 占用 18080 / 18081 / 18082 / 19101 / 19102 / 55433 / 55434；失败多为端口冲突或 Docker 资源不足 |
| 创建任务 | 预计 <1s | 必须用 `@every 5s` 或 5 段 cron；6 段 `*/5 * * * * *` 会被 400 拒绝 |
| 查执行与审计 | 预计 <1s | 首次执行需等下一个触发时刻（5s 周期）和物化/派发轮询 |
| 查指标 | 预计 <1s | Scheduler 指标打 18081 / 18082，Worker 指标打 19101 / 19102 |
| 不变量 SQL | 预计 1-2s | 4 行 `violations` 必须全为 0 |
| 单演练 01 | 约 80s（run-all 记录） | 脚本会 `down -v` 重置栈并 `up --build`；会重建镜像；证据写到 `hack/drills/evidence/01-.../<UTC>/` |
| 全演练 `run-all` | 约 4 分钟（四段 80/41/37/57s，合计 215s，另加脚本开销） | 会串行重置栈 4 次，面试现场不建议 |
| 物化压测 bench | 约 25s + 造数（实测 24.08s） | **高风险**：执行 `TRUNCATE audit_events, attempts, executions, schedules`（[main.go:78](../test/bench/materialize/main.go)）；不要指向共享库；`latest.json` 被 `.gitignore` 忽略 |

```bash
# 启动演练栈（仓库根目录）并查看状态
docker compose -f deploy/compose/docker-compose.yml up --build -d
docker compose -f deploy/compose/docker-compose.yml ps

# 创建任务：用 @every 5s（不要用 6 段 cron）；再查执行与审计
curl -sS -X POST http://127.0.0.1:18081/v1/schedules -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-1' \
  -d '{"name":"demo-every-5s","kind":"cron","timezone":"Asia/Shanghai","cron_expr":"@every 5s","callback":{"method":"POST","url":"http://callback:18080/ok"},"timeout_ms":5000,"max_attempts":3,"backoff":{"base_ms":1000,"max_ms":30000}}'
curl -sS 'http://127.0.0.1:18081/v1/executions?schedule_id=1&limit=10'
curl -sS http://127.0.0.1:18081/v1/executions/1/audit

# 指标：Scheduler 打 18081/18082，Worker 打 19101/19102
curl -sS http://127.0.0.1:18081/metrics | grep -E '^tick_scheduler_(leader|executions_created_total|reclaims_total|stale_results_total)'
curl -sS http://127.0.0.1:19101/metrics | grep -E '^tick_worker_'

# 不变量 SQL（4 行 violations 全 0）；单个故障演练（约 80s，会重置栈）
docker compose -f deploy/compose/docker-compose.yml exec -T postgres-primary psql -U tick -d tick -At -f - < hack/drills/verify-invariants.sql
bash hack/drills/01-scheduler-leader-failover.sh

# 物化压测（高风险：会 TRUNCATE 四张表）；收尾
TICK_TEST_PG_DSN='postgres://tick:tick@127.0.0.1:55433/tick?sslmode=disable' go run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json
docker compose -f deploy/compose/docker-compose.yml down -v
```

## 11. 自测清单

1. **问：物化基线的四个核心数字和口径边界是什么？**

<details><summary>参考答案</summary>

答：50,000 条到期 schedule、4 并发 × 200 批量、24.08s、2,076.69 exec/s、P99 5.23ms、重复 0；只测物化路径，不含派发 / 回调，不能当系统端到端吞吐。

</details>

2. **问：`fence_token` 为什么能拦住迟到结果？**

<details><summary>参考答案</summary>

答：`fence_token` 是 attempts 的 `BIGINT GENERATED ALWAYS AS IDENTITY` 主键（单库序列）；`ApplyResult` 用 `WHERE fence_token=$1 AND status='running'` 更新，旧 attempt 被回收后状态已变（或 token 不匹配），命中 0 行返回 `Applied=false` 并计 `stale_results_total`。它靠的是「等值 + 状态条件」，不是比较 token 大小，也不栅栏外部 HTTP 副作用。

</details>

3. **问：四个演练的关键数字各是什么？**

<details><summary>参考答案</summary>

答：01 接管 1.060s / 回收在 exec_deadline 后 70ms；02 key 过期 6.546s / 注册表降为 1 用 7.076s；03 新 Raft Leader 2.096s（term 2→3）/ 控制面检查通过 2.719s；04 切换 8.313s / 停机后 10.131s 恢复产出成功执行。

</details>

4. **问：cron 支持 6 段含秒表达式吗？怎么演示每秒任务？**

<details><summary>参考答案</summary>

答：不支持；`CronParser` 只开了分钟 / 时 / 日 / 月 / 周 + 描述符（[schedule.go:17-19](../internal/schedule/schedule.go)），测试明确断言 6 段报错（[schedule_test.go:84-99](../internal/schedule/schedule_test.go)）。用 `@every 1s` 或 `@every 5s`。

</details>

5. **问：回收和结果写入同时发生会怎样？**

<details><summary>参考答案</summary>

答：都先锁 attempts 行：结果先到则回收跳过；回收先提交则结果 UPDATE 0 行、计 stale。这两条路径加锁顺序一致（attempts → executions），因此不会因彼此的锁顺序形成环形等待；PostgreSQL 仍可能因其他并发报 `40P01`，应用循环下一轮重试。deadline 只是回收判定线，不是硬截止。

</details>

6. **问：演练 03 能证明 etcd 故障会触发 Scheduler 重新选主吗？**

<details><summary>参考答案</summary>

答：不能。证据显示故障前后 Leader 都是 `scheduler-b`，`acquired` 计数前后都是 1；`0→1` 是旧脚本只累计单实例前值的口径 bug（历史证据 `summary.md` 仍保留旧脚本输出，脚本已修复，README.md:255 / SKELETON.md:763 已更正）。能证明的是 3 节点 etcd 在 2.096s 内选出新 Raft Leader，两个任务都成功。

</details>

7. **问：etcd 选主能保证任意时刻只有一个 Scheduler 在写数据库吗？**

<details><summary>参考答案</summary>

答：不能绝对保证。etcd 在 quorum 正常时保证至多一个有效 Leader key；旧 Leader 在网络分区、进程挂起或处理缓慢时，在观察到 `sess.Done()` 或自身 Key Watch 事件之前可能短暂继续运行；感知失权后取消 `termCtx`，`runTerm` 等四个循环退出才重新竞选。数据库没有 leader epoch，防的是数据不变量（`attempts_one_active_uq`、唯一物化、状态条件更新），不是阻止所有旧 Leader 写入。

</details>

8. **问：at-least-once 具体保证什么、不保证什么？**

<details><summary>参考答案</summary>

答：只保证已提交到数据库的 execution 在 `max_attempts` 预算内至少被尝试一次；失败 / 超时 / 结果不确定时会重复回调，预算耗尽进入终态 `failed`；cron 错过的周期按 misfire=skip 不产生 execution；已提交记录不因 Scheduler 重启而丢，持久性取决于数据库复制 / 备份。不保证端到端副作用不重复，去重要靠下游幂等。

</details>
