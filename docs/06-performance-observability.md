# 06 性能基线、可观测性与审计

> 结论先行：这个项目只有一组 2026-12-28 的本机实测回答「物化（materialization，把到期的 schedule 转成 execution 记录的动作）有多快」——50,000 条到期 schedule、4 个 materializer（物化器）、每批 200 条，24.08 s、2,076.69 exec/s、单条物化 P99（99 分位，99% 的样本不超过该值）5.23 ms、重复 0。可观测性由 23 个 `tick_*` Prometheus 指标、3 条 recording rule（记录规则）、12 条 alert（告警规则）、4 个 Grafana dashboard（仪表盘）、9 种审计事件（audit events）和 slog（Go 标准结构化日志库）JSON 日志组成；**没有**分布式追踪（tracing），也**没有** API 访问日志。

## 读完这篇你能回答什么

- 24.08 s / 2,076.69 exec/s / 5.23 ms 分别怎样测、怎样算出来的？为什么物化是这个量级，怎么用指标判断瓶颈在数据库（database，DB）而不是 Go 进程？
- 23 个 `tick_*` 指标各自是什么、在哪里打点、线上异常时先看哪几个？
- 12 条告警在防什么？阈值是怎么定的？从告警到根因的第一步查什么？
- 4 个 Dashboard 和 `validate_dashboards.py` 如何做到配置即代码、指标名不漂移？
- `audit_events` 记了什么、不记什么？怎样用真实演练的指标、时间线、审计记录讲清楚一次排障？

## 1. 性能基线实验：50,000 条到期 schedule 的物化压测

### 1.1 测试目标与假设

目标是回答一个问题：**当大量 schedule 同时到期时，单个 Leader（领导者，由 etcd 选主产生；etcd 是分布式键值存储，也用于 Worker 注册）的物化循环能以多快的速度、在不产生重复的前提下把它们变成 execution**。压测工具是 [test/bench/materialize/main.go](../test/bench/materialize/main.go)（命令名 `bench-materialize`），不是 `hack/bench/` 下的独立程序。

本文沿用项目术语：schedule 是调度计划，execution 是一次计划触发，attempt 是一次向 Worker（执行 HTTP 回调的工作进程）的派发尝试。

| 负载假设 | 取值 | 代码依据 |
|---|---|---|
| 到期 schedule 总数 | 50,000 条，全部 `status='active'` 且 `next_run_at <= now()` | [main.go:82-96](../test/bench/materialize/main.go) |
| once / cron 与到期分布 | 各半：偶数行 `once`，奇数行 `cron` + `* * * * *`；到期时间 `now() - 1s - g 毫秒`，按 g 均匀错开 1 ms | [main.go:88-92](../test/bench/materialize/main.go) |
| 任务参数 | `timezone=UTC`、`timeout_ms=5000`、`max_attempts=1`、`backoff=100/1000`、`callback_url=http://127.0.0.1:9/bench` | [main.go:89-93](../test/bench/materialize/main.go) |
| 并发与批量 | 4 个 materializer × 每批 200 条，轮询间隔写死 200 ms | [main.go:103](../test/bench/materialize/main.go) |
| 不测什么 | 不经 API 创建（种子是直接 SQL INSERT）；不派发、不回调、不回收 | [main.go:84-96](../test/bench/materialize/main.go)、[main.go:99-108](../test/bench/materialize/main.go) |

面试时先讲清楚「这是一个物化微基准，不是端到端吞吐」。种子直接写库，回调 URL 指向 `127.0.0.1:9`（压测只物化，不真的回调），系统在压测里只执行 materializer 这一条路径。

### 1.2 如何运行

```bash
# DSN（数据库连接串）优先取 TICK_TEST_PG_DSN，为空回退 TICK_DATABASE_URL；也可显式传 -dsn
export TICK_TEST_PG_DSN='postgres://tick:tick@127.0.0.1:5433/tick?sslmode=disable'
go run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json
```

- `make bench` 就是上面这条命令（[Makefile:33-34](../Makefile)）。
- 工具启动时会 `TRUNCATE audit_events, attempts, executions, schedules`（[main.go:78](../test/bench/materialize/main.go)），**不要指向有业务数据的库**。
- 仓库里提交的结果文件是 [hack/bench/results/local.json](../hack/bench/results/local.json)；`-out` 写的 `latest.json` 被 `.gitignore` 忽略。README 目录树曾把压测写成 `hack/bench/`（路径笔误，源码在 `test/bench/materialize`），已于 2026-12-28 改为 `bench/results/` 并注明源码位置。
- 工具最后做 5 项断言，任一项失败就非零退出：执行数 = n、重复组 = 0、`duplicates_metric` = 0、重放的 schedule ID 相同、重放 key 只产生 1 条 execution（[main.go:186-189](../test/bench/materialize/main.go)）。**没有耗时阈值断言**，慢也能「通过」。

### 1.3 指标口径

| 字段 | 定义 | 依据与边界 |
|---|---|---|
| `elapsed_seconds` | 从 `mat.Run` 启动前的 `time.Now()` 到轮询观察到 `count(*) >= n` 的耗时 | [main.go:107-127](../test/bench/materialize/main.go)；含 10 ms 轮询粒度、最后一次 count 查询；不含造数时间 |
| `throughput_per_sec` | `n / elapsed_seconds` | [main.go:137](../test/bench/materialize/main.go)；口径是「到期 schedule 数 / 总耗时」，不是纯 SQL 吞吐，也不是端到端吞吐 |
| `p99_item_materialize_ms` | 进程内 Prometheus 经典直方图 `tick_scheduler_materialize_item_seconds` 的 99 分位；计时区间是每行 `plan(...)` → `UPDATE schedules` → `INSERT executions` | [main.go:138](../test/bench/materialize/main.go)、[main.go:212-245](../test/bench/materialize/main.go)、[materialize.go:68-100](../internal/store/postgres/materialize.go)；用 `rank = 0.99 × sample_count` 在命中的 bucket 内线性插值（秒转毫秒），**不含**领取查询、`BEGIN/COMMIT`、锁等待 |
| `executions_count` | 轮询最后一次读到的 `SELECT count(*) FROM executions` | [main.go:112-117](../test/bench/materialize/main.go) |
| `created_metric` | `tick_scheduler_executions_created_total` 终值 | [main.go:141](../test/bench/materialize/main.go) |
| `duplicate_groups` | SQL 统计 `(schedule_id, scheduled_at)` 分组大小 > 1 的组数 | [main.go:143-146](../test/bench/materialize/main.go)；这是「重复物化」的直接证据 |
| `duplicates_metric` | `tick_scheduler_materialize_duplicates_total` 终值（`ON CONFLICT DO NOTHING` 吞掉的条数） | [main.go:140](../test/bench/materialize/main.go) |
| `idempotency_replay_*` | 用同一 `Idempotency-Key` 创建两次，再物化两轮：第二次 `replayed=true` 且返回同一 schedule、该 key 只产生 1 条 execution | [main.go:148-173](../test/bench/materialize/main.go) |

直方图的桶边界是 `fineBuckets = [0.0005, 0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10]` 秒（[metrics.go:28](../internal/observability/metrics.go)）。实测 P99 5.23 ms 落在 5 ms–10 ms 的桶里，是在该桶内插值得到的估算值，不是精确分位数。

### 1.4 完整结果（[local.json](../hack/bench/results/local.json)，2026-12-28 实测）

| 字段 | 值 | 说明 |
|---|---|---|
| `timestamp` | `2026-12-28T07:07:38Z` | 写报告时的 UTC 时间 |
| `schedules` | `50000` | 到期 schedule 数，once/cron 各半 |
| `materializers` | `4` | 并发物化 worker 数 |
| `batch_size` | `200` | 每批条数 |
| `elapsed_seconds` | `24.0767812` | 24.08 s |
| `throughput_per_sec` | `2076.6895535022763` | 2,076.69 exec/s（= 50000 / 24.0767812） |
| `p99_item_materialize_ms` | `5.23121387283237` | 单条物化 P99 5.23 ms |
| `executions_count` | `50000` | 实际插入的 execution 数 |
| `duplicate_groups` | `0` | 重复 `(schedule_id, scheduled_at)` 组数 |
| `duplicates_metric` | `0` | 重复计数指标 |
| `created_metric` | `50000` | 创建计数指标，与 `executions_count` 一致 |
| `idempotency_replay_executions` | `1` | 重放 key 后该 key 的 execution 数 |
| `idempotency_replay_returned_same_schedule` | `true` | 第二次创建返回同一 schedule |

### 1.5 测试环境与口径边界

- 环境：README 记录为「Docker Desktop / WSL2，16 逻辑核」（[README.md:223](../README.md)）。`local.json` 本身**不含**硬件、PostgreSQL 版本、Go 版本字段，无法从该文件单独核实；同日演练容器的 `/metrics` 中 `go_sched_gomaxprocs_threads 16`（[metrics_leader_after.prom:90](../hack/drills/evidence/02-worker-kill/20261228T074452Z/metrics_leader_after.prom)）与 16 逻辑核吻合，但那是另一个进程。Go 版本为 `go 1.27.5`（[go.mod:3](../go.mod)）。
- 可宣称的结论只有：「在这个环境、这个负载模型、只跑物化路径的前提下，24.08 s 完成 50,000 条，0 重复」。
- 不能宣称：「系统吞吐 2,076/s」「端到端 P99 5.23 ms」「线上也能达到」。派发、结果写入、回收路径没有基准；回调耗时、网络往返完全不在结果里。
- 更早版本/更早环境下的基线数字与本次实测的口径差异集中写在 [01 项目速览](01-project-overview.md) 的「口径说明」里，本文不引用那些数字。

## 2. 性能分析：2,076.69 exec/s 是怎么来的

### 2.1 为什么是这个量级

先看一批 200 条在数据库里做了什么（[materialize.go:40-103](../internal/store/postgres/materialize.go)）：

1. 一个事务里先 `SELECT ... FROM schedules WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at, id LIMIT 200 FOR UPDATE SKIP LOCKED`（锁住候选行并跳过已被其他事务锁住的行），读出整行（含 JSONB 的 headers/body）；
2. 对每一行：`plan(sc, now)`（cron 会调用 `NextCron` → `ParseCron` + `LoadLocation`，[schedule.go:48-57](../internal/schedule/schedule.go)）→ 一条 `UPDATE schedules` → 一条 `INSERT INTO executions ... ON CONFLICT DO NOTHING`（遇到唯一冲突就跳过）；
3. 200 行全部完成后提交一次事务（[store.go:34-44](../internal/store/postgres/store.go)）。

由此带来的量级约束：

- **语句数**：50,000 条 → 50,000 次 UPDATE + 50,000 次 INSERT = 100,000 次逐行写语句，外加 250 次批量 SELECT（每批一次）。每条都是独立的 round trip（往返），批内无法合并。
- **索引写放大**：`executions` 上有主键、`UNIQUE (schedule_id, scheduled_at)`、`executions_idem_key_uq`、`executions_dispatch_idx`、`executions_schedule_idx`（[0001_init.up.sql:54,60-63](../internal/store/migrations/0001_init.up.sql)）；每次 INSERT 都要维护这些索引。`schedules` 每次 UPDATE 要维护 `schedules_due_idx`（[0001_init.up.sql:38](../internal/store/migrations/0001_init.up.sql)）。
- **平均单条耗时**：24.0767812 s × 4 个并发 worker ÷ 50,000 条 ≈ **1.93 ms/条**（每个 worker 视角）。反过来验证：`4 ÷ 1.93 ms ≈ 2,076 exec/s`，与实测 2,076.69 吻合；每批 200 条 × 1.93 ms ≈ 385 ms，也等于 24.08 s × 4 ÷ 250 批 ≈ **385 ms/批/worker**。这是从实测数字做的算术反推（平均意义）。
- **等待与空转**：`Claimed >= batch` 时 worker 立即领下一批（[materializer.go:114-116](../internal/materializer/materializer.go)）；不足 200 时才睡 200 ms（[materializer.go:117-119](../internal/materializer/materializer.go)）。50000 = 250 个满批，所以 200 ms 休眠几乎不拖慢主段，尾批可能多等一次。
- **容器虚拟化**：Docker Desktop/WSL2 下本机 PostgreSQL 与压测进程的 loopback 网络、文件系统（WAL（Write-Ahead Log，预写日志）落盘）都有额外开销，这是环境噪声，不是代码缺陷。
- **cron 解析**：25,000 条 cron 每条都重新 `ParseCron` 并 `LoadLocation`，这部分计时也在 item 区间内；它是本地 CPU，与两次 SQL 往返相比，属于次要项（推断，未单独测量）。

### 2.2 P99 与吞吐的关系

- 吞吐 = 并发数 ÷ 每条的服务时间。这里 4 个 materializer 并行处理相互独立的事务，所以整体吞吐 ≈ 4 ÷ 平均单条耗时。
- P99 5.23 ms 描述的是「某一条 schedule 从 plan 到 INSERT 完成」的尾部延迟，约是单个 worker 平均单条耗时 1.93 ms 的 2.7 倍；它可能来自索引页分裂、锁等待、Go GC、WAL 刷盘背压等。
- P99 **不包含**：领取查询、`BEGIN/COMMIT`、事务提交等待、200 ms 休眠、压测的 10 ms 轮询。所以「P99 5.23 ms」不能拿来当「用户看到的最大延迟」。
- 由于是单事务批处理，事务提交成本在 `elapsed_seconds` 里体现、但不在 item 直方图里。真正影响吞吐的是「每条 2 次往返 + 索引维护」的总工作量；把单条 P99 降下来（例如缓存解析结果）不会等比例提升吞吐，除非真的减少了 SQL 往返或索引写入。

### 2.3 怎么判断系统是不是被 DB 限制

压测数字给出的直接线索：item 计时区间几乎覆盖了整批墙钟时间（每批约 385 ms，其中 200 × 1.93 ms ≈ 385 ms 都花在 `plan + UPDATE + INSERT` 里），超出的只是领取、提交与调度开销——所以**绝大多数时间在逐个 SQL 语句上**，Go 侧 CPU 与轮询开销不是主因。

线上/接入 Prometheus 后，按下面的顺序确认：

| 步骤 | 看什么 | 判读 |
|---|---|---|
| 1 | `tick_scheduler_db_tx_seconds{op="materialize"}` 的 P99 与 `tick_scheduler_materialize_batch_seconds` 的 P99 | 两者接近且都高 → 时间在 DB 事务里 |
| 2 | `tick_scheduler_materialize_item_seconds` 的 P50/P99 与 `tick_scheduler_db_tx_seconds` 同步升高 | 逐条 SQL 变慢（CPU、锁、IO），不是批调度问题 |
| 3 | `tick_scheduler_due_schedules` / `tick_scheduler_pending_executions` 持续上涨 | 消费速度跟不上到达速度 |
| 4 | `go_*`、`process_cpu_seconds_total` 不高，数据库侧 `pg_stat_activity` 的 wait event、慢查询、锁等待、WAL/IO | 排除客户端 CPU 瓶颈后定位到 DB 的 CPU、锁、IO；项目没有暴露 pgxpool 等待指标，连接池排队是盲区 |

面试时把「DB 限制」说成有证据的判断而不是口号：按平均值估算，单条计时之和约等于整批墙钟时间，且每批是 200 次 UPDATE + 200 次 INSERT 的逐行 SQL 往返。

### 2.4 有依据的优化清单

| 方向 | 状态 | 依据 | 预期收益 / 代价 |
|---|---|---|---|
| 单批一个事务 + `SKIP LOCKED` 认领 | **已做** | [materialize.go:40-46](../internal/store/postgres/materialize.go)、[store.go:34-44](../internal/store/postgres/store.go) | 正确性与并发安全：多个 materializer 不重复领同一行；代价是长事务 |
| `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` | **已做** | [materialize.go:88-91](../internal/store/postgres/materialize.go)、[0001_init.up.sql:54](../internal/store/migrations/0001_init.up.sql) | 重复物化被数据库兜底；代价是每次 INSERT 多一次唯一索引检查 |
| 回收用单条 CTE（公用表表达式，一条 SQL 里完成多步） | **已做** | [reclaim.go:25-78](../internal/store/postgres/reclaim.go) | 回收路径只有一次往返；不直接影响物化基线 |
| 多行 INSERT（`INSERT ... SELECT`/`UNNEST`）或 `COPY`（PostgreSQL 批量导入命令） | **未做** | 当前每行一条 INSERT，[materialize.go:88-91](../internal/store/postgres/materialize.go) | 预期收益最大：200 次 INSERT 往返 → 1 次；代价：要保留逐行 `ON CONFLICT` 去重语义并重写 `Created/Duplicates` 统计 |
| 批量 UPDATE schedules（`UPDATE ... FROM (VALUES ...)`） | **未做** | 当前每行一条 UPDATE，[materialize.go:73-77](../internal/store/postgres/materialize.go) | 再省 200 次往返；代价是每行 `next_run_at/status` 不同，需要把 plan 结果作为数组传入 |
| 调大 `-batch` / `TICK_MATERIALIZER_BATCH` | **未做** | 默认 200（[config.go:56](../internal/config/config.go)）；压测只测了 200 | 事务次数变少、提交摊薄；代价是锁持有更久、回滚更贵、内存更大；需实测拐点，本文不给数字 |
| 缓存 cron 解析结果 / 时区 | **未做** | [schedule.go:48-57](../internal/schedule/schedule.go) 每次 `NextCron` 都重新解析 | 省本地 CPU；在 I/O 主导的场景收益有限，未测 |
| 显式配置连接池 | **未做** | `pgxpool.New(ctx, cfg.DatabaseURL)` 直接用默认（[cmd/scheduler/main.go:48](../cmd/scheduler/main.go)） | 多副本/高并发时才可能受益；当前没有连接池等待指标，需先补观测再调 |
| 表分区、归档与保留策略 | **未做** | 4 张表无清理、无分区（[0001_init.up.sql:9-105](../internal/store/migrations/0001_init.up.sql)） | 长期容量方案：控制索引深度与 VACUUM（PostgreSQL 清理旧行版本的后台过程）压力；对 5 万条短压测不是瓶颈 |
| 精简索引 | **未做评估** | executions 4 个索引 + 唯一约束（[0001_init.up.sql:54,60-63](../internal/store/migrations/0001_init.up.sql)） | 需要按真实查询模式评估；两个唯一索引与 dispatch 部分索引属于正确性/核心路径，不能随意删 |
| 读写分离 | **未做** | 物化是写重路径 | 对写路径帮助有限；只读 API/报表可分流 |
| 异步物化 / 预生成 / 按 schedule 分片多 Leader | **未做** | 当前只有一个 Leader 跑物化（[scheduler.go:61-83](../internal/scheduler/scheduler.go)） | 架构级展望：突破单 Leader 上限的方向，见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) |
| 审计写放大治理（减少每任务审计行） | **未做** | 物化路径本身**不写**审计（[materialize.go:38-108](../internal/store/postgres/materialize.go) 无 `insertAudit`）；派发路径每个 attempt 写 2 行、一次成功执行共 4 行审计 | 对物化基线无影响；做派发压测时才会成为写放大来源，可考虑合并事件或异步归档 |

### 2.5 面试怎么答

> 「我们只测了物化路径：50,000 条到期 schedule，4 个并发物化器、每批 200 条，24.08 秒，平均 2,076.69 exec/s，单条计时 P99 5.23 ms（直方图插值），重复 0。每条 schedule 在一个事务里做一次 UPDATE、一次 INSERT，所以瓶颈在数据库的逐行往返和索引维护，不是 Go 进程。派发、回调、回收没有基准，我不会拿这个数字当系统端到端吞吐。优化上最直接的是把逐行 INSERT/UPDATE 改成批量语句或 COPY，其次是调 batch、缓存 cron 解析、显式连接池；这些都还没做。」

## 3. 可观测性总览：metrics、logs、traces

| 支柱 | 本项目现状 | 落在哪 | 不足 |
|---|---|---|---|
| Metrics（指标，Prometheus 定期拉取的数值序列） | 23 个 `tick_*` 指标 + Go/进程标准采集器；两个进程都暴露 `/metrics`；Prometheus 配置 5 s 抓取 | [metrics.go:16-20](../internal/observability/metrics.go)、[prometheus.yml](../deploy/observability/prometheus/prometheus.yml)、[api.go:44](../internal/api/api.go)、[cmd/worker/main.go:60](../cmd/worker/main.go) | 无 HTTP 请求/延迟指标；无连接池指标；无 pgxpool 等待；规则只校验语法不校验指标名 |
| Logs（日志，结构化事件记录） | `log/slog` JSON 写到 stdout，Info 级别，带 `service/instance_id/version` | [cmd/scheduler/main.go:42-43](../cmd/scheduler/main.go)、[cmd/worker/main.go:40-41](../cmd/worker/main.go) | 无日志聚合/轮转/采样配置；API 层 `logger` 从未使用（无访问日志）；etcd 客户端日志被 `zap.NewNop()` 静默 |
| Traces（分布式追踪，把一次请求跨服务串起来） | **没有**。全仓无 OpenTelemetry/trace 依赖，也没有 trace ID 透传 | 全仓搜索 `opentelemetry`、`otel`、`trace_id`、`traceparent` 无结果 | 无法跨 Scheduler → Worker → HTTP 回调串联；逻辑上只能靠 `execution_id/fence_token` 和审计表关联 |

```mermaid
flowchart LR
  S["Scheduler :8080<br/>/metrics + /v1/* + /healthz /readyz"] -->|"scrape 5s"| P["Prometheus<br/>rules + alerts"]
  W["Worker :9090<br/>/metrics + /healthz"] -->|"scrape 5s"| P
  P --> G["Grafana<br/>4 dashboards"]
  S -->|"slog JSON"| L["stdout / 日志系统"]
  W -->|"slog JSON"| L
  S -->|"写库（同一事务）"| A[("audit_events")]
  A -->|"GET /v1/executions/{id}/audit"| S
```

要点：仓库只交付可观测性的**配置与代码**（规则、Dashboard、校验脚本、provisioning 文件），没有一键可跑的 Prometheus/Grafana 服务：compose 的 11 个 service 不含它们（[docker-compose.yml](../deploy/compose/docker-compose.yml)），K8s kustomize 也只生成两个 ConfigMap（[kustomization.yaml](../deploy/observability/kustomization.yaml)）。面试时先说明这一点，不要演示成已经部署好的监控栈。

## 4. 指标目录：23 个 `tick_*` 指标

`observability.NewMetrics(reg)` 在一个包里构造全部 23 个指标，Scheduler 和 Worker 都调用同一个构造函数（[cmd/scheduler/main.go:67-68](../cmd/scheduler/main.go)、[cmd/worker/main.go:56-57](../cmd/worker/main.go)）。先说类型：Gauge（可增可减的瞬时值）、Counter（只增的累计计数）、Histogram（按预设桶边界累计计数的直方图）；带 label 的 `Vec` 会按 label 取值拆成多条序列。因此**两个二进制的 `/metrics` 都暴露全部 23 个指标名**，只是各自只写自己那一半；其余简单的 Gauge/Counter 以 0 暴露，带 label 的 Vec 在第一次 `WithLabelValues` 前不出现。这解释了一个常见误读：Scheduler 的 `/metrics` 里也能看到 `tick_worker_registered 0`（[metrics_leader_after.prom:299](../hack/drills/evidence/02-worker-kill/20261228T074452Z/metrics_leader_after.prom)）。

### 4.1 Scheduler（18 个）

| 指标（类型、labels） | 含义 | 打点位置 | 异常时的排查含义 |
|---|---|---|---|
| `tick_scheduler_leader`（Gauge） | 本实例是否持有 Leader（领导者）任期：1 是，0 否 | [election.go:84](../internal/election/election.go) Set(1)、[election.go:125](../internal/election/election.go) Set(0) | 全集群求和应为 1；为 0 查 etcd 与选主日志；若旧 Leader 循环退出较慢，切换瞬间可能短暂出现两个 1（推理） |
| `tick_scheduler_term_changes_total{reason}`（CounterVec） | 任期变化次数，`reason=acquired/lost` | [election.go:85](../internal/election/election.go)、[election.go:126](../internal/election/election.go) | `acquired` 10 分钟内突增 = 选主抖动；正常关闭也会让 `lost` +1 |
| `tick_scheduler_loop_running{loop}`（GaugeVec） | 当前任期里 Leader 循环是否在运行，`loop=materializer/reclaimer/dispatcher` | [materializer.go:75-76](../internal/materializer/materializer.go)、[reclaimer.go:37-38](../internal/reclaimer/reclaimer.go)、[dispatcher.go:85-86](../internal/dispatcher/dispatcher.go) | Leader=1 时三个都应为 1；出现 0 说明任期结束或循环卡在退出；**没有 `registry-watch`** |
| `tick_scheduler_materialize_batch_seconds`（Histogram，直方图） | 一次物化批的耗时（仅 `Claimed>0` 时记录） | [materializer.go:132](../internal/materializer/materializer.go) | 和 batch 大小一起看；空批不产生样本 |
| `tick_scheduler_materialize_item_seconds`（Histogram） | 单条 schedule 的物化耗时（plan + UPDATE + INSERT） | [materializer.go:134](../internal/materializer/materializer.go) | 压测 P99 5.23 ms 来自这里；升高先查 DB 延迟与锁 |
| `tick_scheduler_executions_created_total`（Counter） | materializer 插入的 execution 数 | [materializer.go:138](../internal/materializer/materializer.go) | 速率约等于物化吞吐；突降对照 `due_schedules` 与物化失败日志 |
| `tick_scheduler_materialize_duplicates_total`（Counter） | 被唯一约束吞掉的重复物化，Help 写明期望 0 | [materializer.go:141](../internal/materializer/materializer.go) | 任何 +1 都异常：查带 `idempotency_key` 的 cron（旧版本回归，已修复）、时钟回拨/手工改库、重叠任期 |
| `tick_scheduler_due_schedules`（Gauge） | 到期的 active schedule 数 | [materializer.go:110](../internal/materializer/materializer.go)（`Stats` 查询，最多 500 ms 一次） | 持续高 = 物化跟不上或 schedule 数据异常；只有 Leader 更新 |
| `tick_scheduler_pending_executions`（Gauge） | 等待派发的 pending execution 数 | [materializer.go:111](../internal/materializer/materializer.go)、[dispatcher.go:135](../internal/dispatcher/dispatcher.go) | 持续上升 = 无 Worker、派发慢、回调慢或 DB 慢 |
| `tick_scheduler_dispatch_attempts_total{result}`（CounterVec） | 派发批次结果，`result=ok/no_worker/error` | [dispatcher.go:121](../internal/dispatcher/dispatcher.go)、[dispatcher.go:123](../internal/dispatcher/dispatcher.go)、[dispatcher.go:144](../internal/dispatcher/dispatcher.go) | `no_worker` = 注册表为空；`error` = DB/内部错误；`ok` 是派发吞吐 |
| `tick_scheduler_reclaims_total{reason}`（CounterVec） | 被回收的 attempt 数，`reason=ack_timeout/exec_timeout` | [reclaimer.go:63](../internal/reclaimer/reclaimer.go)、[reclaimer.go:66](../internal/reclaimer/reclaimer.go) | 突增 = Worker 慢/死、ACK（确认帧）太慢或超时过紧；按 reason 区分阶段 |
| `tick_scheduler_retries_scheduled_total`（Counter） | 回到 pending 的重试次数 | [reclaimer.go:69](../internal/reclaimer/reclaimer.go)、[dispatcher.go:275](../internal/dispatcher/dispatcher.go) | 结果路径与回收路径都会加；与失败原因一起看 |
| `tick_scheduler_executions_terminal_total{status}`（CounterVec） | 进入终态的 execution 数，`status=succeeded/failed` | [dispatcher.go:272](../internal/dispatcher/dispatcher.go)、[dispatcher.go:278](../internal/dispatcher/dispatcher.go)、[reclaimer.go:72](../internal/reclaimer/reclaimer.go) | `failed` 突增查回调目标、错误码、重试耗尽 |
| `tick_scheduler_stale_results_total`（Counter） | 被 `fence_token` 条件拒绝的旧 ACK/旧结果数：`MarkAcked`（`WHERE fence_token = $1 AND status = 'pending_ack'`）或 `ApplyResult`（`WHERE fence_token = $1 AND status = 'running'`）命中 0 行时 +1。`fence_token` 是 attempts 表的 `GENERATED ALWAYS AS IDENTITY` 主键，写路径只用「token 等值 + 当前状态」做条件更新，**不是**比较 token 大小的经典 fencing token 协议（[dispatch.go:156-160](../internal/store/postgres/dispatch.go)、[result.go:57-62](../internal/store/postgres/result.go)、[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)） | [dispatcher.go:224](../internal/dispatcher/dispatcher.go)（ACK 未命中）、[dispatcher.go:255](../internal/dispatcher/dispatcher.go)（结果未命中） | 大于 0 说明 attempt 已回收或离开活跃态之后结果才到（回收与结果赛跑、超时过紧、DB 停顿），是重复回调与重复下游副作用的先兆；被拒的是过期写入，不代表数据库状态被旧结果覆盖 |
| `tick_scheduler_attempt_duration_seconds{outcome}`（HistogramVec） | 单次回调耗时，`outcome=succeeded/failed` | [dispatcher.go:269](../internal/dispatcher/dispatcher.go) | 旧 Help 曾写「from ACK to finish」，已于 2026-12-28 修正为回调耗时（`Result.DurationMs`）；实际是 Worker 上报的回调耗时，别当端到端耗时 |
| `tick_scheduler_registry_workers`（Gauge） | 当前注册表里的 Worker 数 | [registry.go:171](../internal/registry/registry.go)、[registry.go:179](../internal/registry/registry.go)、[registry.go:189](../internal/registry/registry.go) | 为 0 = 无可派发目标；任期结束后旧值不清零（见 4.3） |
| `tick_scheduler_registry_resync_total`（Counter） | Watch（etcd 的 key 变更监听）异常后重新做全量快照的次数（首次不计） | [registry.go:114](../internal/registry/registry.go) | 频繁增长 = etcd compact（日志压缩）、Watch 断流、网络抖动 |
| `tick_scheduler_db_tx_seconds{op}`（HistogramVec） | DB 事务耗时，`op=materialize/dispatch/result/reclaim` | [materializer.go:127](../internal/materializer/materializer.go)、[dispatcher.go:115](../internal/dispatcher/dispatcher.go)、[dispatcher.go:249](../internal/dispatcher/dispatcher.go)、[reclaimer.go:58](../internal/reclaimer/reclaimer.go) | 判断 DB 是否瓶颈的第一入口；按 op 看 P99 |

### 4.2 Worker（5 个）

| 指标（类型、labels） | 含义 | 打点位置 | 异常时的排查含义 |
|---|---|---|---|
| `tick_worker_registered`（Gauge） | Worker 当前是否持有有效 etcd 租约注册（1/0） | [registrar.go:55](../internal/worker/registrar.go)、[registrar.go:95](../internal/worker/registrar.go)、[registrar.go:100](../internal/worker/registrar.go)、[registrar.go:103](../internal/worker/registrar.go) | 1 分钟为 0 会告警；进程被杀时序列消失，指标读不到 |
| `tick_worker_lease_keepalive_failures_total`（Counter） | 注册失败或租约丢失的次数（不是每次 KeepAlive RPC 失败） | [registrar.go:65](../internal/worker/registrar.go) | >0 时看日志 `worker registration lost; re-registering` 和 etcd 健康 |
| `tick_worker_inflight`（Gauge） | 正在执行的 HTTP 回调数 | [worker.go:145-146](../internal/worker/worker.go) | 持续高 = 回调慢或并发过大；Worker 没有并发上限 |
| `tick_worker_callback_seconds{outcome}`（HistogramVec） | HTTP 回调耗时，`outcome=http_2xx/http_non_2xx/timeout/network_error` | [worker.go:154](../internal/worker/worker.go) | 区分回调本身慢、网络错、超时；与 `attempt_duration` 同源 |
| `tick_worker_callback_total{outcome}`（CounterVec） | 按结果分类的回调次数 | [worker.go:153](../internal/worker/worker.go) | 看失败率与失败类型分布 |

### 4.3 读指标时最容易踩的六个坑

1. **`loop_running` 只有三个 loop**：`registry-watch` 没有打点（[scheduler.go:74-77](../internal/scheduler/scheduler.go) 启动了四个 loop，但只有三个写 `LoopRunning`）。不能说「四个循环都有 gauge」。
2. **`registry_workers` 等 Leader 本地 Gauge 任期结束后不清零**：演练 01 中旧 Leader `scheduler-a` 失去任期后 `tick_scheduler_leader 0`、三个 loop 全 0，但 `tick_scheduler_registry_workers` 仍是 2（[metrics_a_after.prom:240](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_a_after.prom)），新 Leader `scheduler-b` 也是 2（[metrics_b_after.prom:281](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_b_after.prom)）。此时跨实例 `sum(tick_scheduler_registry_workers)` 会是 4，而真实 Worker 只有 2。`pending_executions`、`due_schedules` 同样只在 Leader 任期内由 materializer / dispatcher 的 `Stats` 更新，退任后保持最后值。后果有两层：看面板时先筛 `tick_scheduler_leader == 1` 的实例，不能把跨实例 `sum()` 当真实值；告警 `TickSchedulerNoWorkers`（`(sum(tick_scheduler_leader) == 1) and on() (sum(tick_scheduler_registry_workers) == 0)`）和 `TickSchedulerPendingBacklog`（`sum(pending_executions) > 1000`）恰好都对跨实例求和，旧 Leader 的残值会让前者漏报、让后者虚高（见 §5.2）。当前代码没有在退任时清零这些 Gauge，规则也没有按 Leader 实例过滤，这是已知缺口，不要当成已解决。
3. **`tick_worker_registered == 0` 会匹配到 Scheduler**：Scheduler 也暴露全部 23 个指标且 `tick_worker_registered` 恒为 0（[metrics_leader_after.prom:299](../hack/drills/evidence/02-worker-kill/20261228T074452Z/metrics_leader_after.prom)）。`TickWorkerNotRegistered` 的表达式（规则文件第 109 行）没有按 job/`component` 过滤，按 PromQL（Prometheus 查询语言）语义会同时对 Scheduler target 告警。
4. **`attempt_duration_seconds` 的 Help 曾与实现不一致（已修正），口径仍要讲清**：旧 Help 写「Execution duration from ACK to finish」，已于 2026-12-28 修正为「HTTP callback duration reported by the worker (Result.DurationMs).」（[metrics.go:109](../internal/observability/metrics.go)）；实际 Observe 的是 Worker 上报的 `DurationMs`（[dispatcher.go:246](../internal/dispatcher/dispatcher.go)、[dispatcher.go:269](../internal/dispatcher/dispatcher.go)、[worker.go:59](../internal/worker/worker.go)），即回调 `Do` 的耗时，不含落库、也不含 ACK 前等待；label 取值是 `succeeded/failed`，不是 `http_2xx` 那组。
5. **`retries_scheduled_total` 与 `executions_terminal_total{status="failed"}` 有多个写入者**：结果路径（dispatcher）和回收路径（reclaimer）都会加（[dispatcher.go:275-278](../internal/dispatcher/dispatcher.go)、[reclaimer.go:69-72](../internal/reclaimer/reclaimer.go)），排查时别只查一边。
6. **`due_schedules` / `pending_executions` 只有 Leader 在写**：follower 上它们是 0；Dashboard 用 `instance=~"$instance"` 选到 follower 会看到假的 0。先筛 `tick_scheduler_leader == 1` 的实例再看，不要简单用跨实例 `sum()`（旧 Leader 残值会计入，见第 2 条）。

## 5. 告警与记录规则

规则文件只有一个：[deploy/observability/prometheus/rules/tick-scheduler.rules.yaml](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)，被 `promtool check rules` 与 CI 校验（[Makefile:46-48](../Makefile)、[ci.yml:121-124](../.github/workflows/ci.yml)）。

### 5.1 记录规则（3 条，[规则文件:4-9](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）

| 记录名 | 表达式（摘要） | 用途 |
|---|---|---|
| `tick:scheduler_materialize_executions:rate1m` | `sum(rate(tick_scheduler_executions_created_total[1m]))` | 物化吞吐速率 |
| `tick:scheduler_dispatch_rate:rate1m` | `sum by (result) (rate(tick_scheduler_dispatch_attempts_total[1m]))` | 按结果分组的派发速率 |
| `tick:scheduler_attempt_duration_seconds:p99` | `histogram_quantile(0.99, sum by (le, outcome) (rate(tick_scheduler_attempt_duration_seconds_bucket[5m])))` | 回调耗时的 P99 |

注意：这 3 条记录规则在仓库内**没有被任何 Dashboard 或告警引用**（按 git 跟踪文件全仓 grep，只在规则文件自身出现），属于给外部查询/后续复用的预计算。

### 5.2 12 条告警（[规则文件:13-115](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）

| # | 告警 | 表达式（摘要） | for | severity | 在防什么 / 可能原因 | 第一步排查 |
|---|---|---|---|---|---|---|
| 1 | `TickSchedulerNoLeader` | `sum(tick_scheduler_leader) == 0` | 30s | critical | 没有 Scheduler 持有 Leader：etcd 不可达、租约丢失、选主失败循环；物化/派发/回收停滞。注意：所有 Scheduler 进程都挂了或抓不到时序列不存在，`sum` 返回空向量，这条规则不会触发（见 5.4） | 查 `sum(tick_scheduler_leader)` 与 `up{job="tick-scheduler"}`、各实例日志（`etcd session failed`/`campaign failed`）、etcd 健康 |
| 2 | `TickSchedulerLeaderFlapping` | 10 分钟内 `acquired` 次数 `> 3` | 1m | warning | 选主抖动：etcd 延迟/租约续不上/网络抖动/Leader key 被删 | 看 `term_changes_total{reason}`、etcd 延迟、`acquired leadership`/`leader key lost` 日志 |
| 3 | `TickSchedulerNoWorkers` | `(sum(tick_scheduler_leader) == 1) and on() (sum(tick_scheduler_registry_workers) == 0)` | 1m | critical | 当前没有 Worker 在注册表里：Worker 全挂、etcd 租约过期、Watch 异常，execution 只进不出。注意表达式是跨实例 `sum`：旧 Leader 未清零的 `registry_workers` 会让它漏报（见 4.3） | 先按实例看 `tick_scheduler_registry_workers`（只信 `leader==1` 的实例）、Worker `/healthz`、etcd 的 Worker 前缀、`up{job="tick-worker"}`、`TickWorker*` 指标 |
| 4 | `TickSchedulerRegistryResyncSpike` | 10 分钟内 `registry_resync_total` 增长 `> 3` | 1m | warning | Watch 被 compact/断流频繁重同步：etcd 压缩过频、网络断连 | 看日志 `registry watch closed or compacted; resyncing`、etcd compaction 配置 |
| 5 | `TickSchedulerReclaimSpike` | 按 `reason` 分组，5 分钟内回收 `> 10` | 1m | warning | 回收变多：Worker 挂了、回调太慢、`timeout_ms` 太小、ACK 慢、DB 停顿 | 按 reason 分 `ack_timeout`/`exec_timeout`，查 Worker、`registry_workers`、`stale_results_total`、`db_tx_seconds` |
| 6 | `TickSchedulerStaleResults` | 5 分钟内 `stale_results_total` 增长 `> 0` | 无 | warning | 旧 ACK/旧结果被栅栏条件（`WHERE fence_token = $1 AND status = ...`）拒绝：回收与结果竞争、超时过紧、DB 停顿 | 看 dispatcher 日志 `stale result rejected`/`ack fenced out`、审计里 attempt 终态、`db_tx_seconds` |
| 7 | `TickSchedulerDuplicateMaterialization` | 5 分钟内 `materialize_duplicates_total` 增长 `> 0` | 无 | warning | 物化插入被唯一约束吞掉：带 `idempotency_key` 的 cron（旧版本回归，已修复）、时钟回拨/手工改库让同一次到期再次物化、重叠任期 | 查 `(schedule_id, scheduled_at)`、`schedules` 的 `kind/idempotency_key/next_run_at`、物化日志 `materialize batch failed`、审计/执行记录 |
| 8 | `TickSchedulerDispatchErrors` | 5 分钟内 `dispatch_attempts_total{result="error"}` 增长 `> 0` | 无 | warning | `ClaimForDispatch` 失败：DB 不稳定、连接问题、内部错误 | 看日志 `claim for dispatch failed`、PG 日志与连接数 |
| 9 | `TickSchedulerPendingBacklog` | `sum(tick_scheduler_pending_executions) > 1000` | 10m | warning | pending 堆积超 1000 且 10 分钟不消：无 Worker、回调慢、DB 慢、Worker 不够。`sum` 同样包含旧 Leader 未清零的残值，多副本时会虚高（见 4.3） | 在 `leader==1` 的实例上看 `pending_executions`，对照 DB `status='pending'` 计数、`dispatch_attempts_total` 的 `no_worker`/`ok` 占比、`registry_workers`、Worker in-flight、回调延迟 |
| 10 | `TickSchedulerHighFailureRate` | 10 分钟内终态失败 `> 5` | 5m | warning | 终态失败变多：回调目标故障、重试次数耗尽 | 看 `tick_worker_callback_total{outcome}` 分布、审计 `execution.failed` 的 `reason` |
| 11 | `TickWorkerLeaseFailures` | 5 分钟内 `increase(lease_keepalive_failures_total) > 0`（按实例） | 无 | warning | Worker 注册失败或租约丢失：etcd 抖动、网络、Worker 重启 | 看 Worker 日志 `worker registration lost; re-registering`、etcd 健康 |
| 12 | `TickWorkerNotRegistered` | `tick_worker_registered == 0` | 1m | warning | 某 Worker 存活但注册失效 | 看该 Worker `/metrics`、`/healthz`、日志、etcd key；注意 Scheduler target 也会命中（见 4.3） |

### 5.3 阈值是怎么定的

- 12 条告警的阈值全部**写死在规则文件里**，仓库内没有阈值推导文档或基于历史分位的标定；面试时应诚实说「这是初版经验阈值，需要拿真实基线和 SLO（服务水平目标）重新标定」。
- 能讲出理由的几条：`NoLeader` 的 30 s 对应默认选主 TTL 10 s（[config.go:53](../internal/config/config.go)）和演练 compose 的 3 s，正常换届应在秒级完成；`StaleResults`、`DuplicateMaterialization`、`DispatchErrors` 用 `> 0`，因为它们是「不该发生的事」（Help 也写明 duplicates 期望为 0，[metrics.go:85](../internal/observability/metrics.go)）；`PendingBacklog` 的 1000、`HighFailureRate` 的 5、`ReclaimSpike` 的 10、`Flapping` 的 3 则是规则注释里的经验语义，没有更深的数学依据。
- `for` 的差异：6、7、8、11 没有 `for`，会在第一次评估命中（5 s 周期）就告警，误报/抖动风险更高；1、3 是 critical。
- 表达式本身的盲区（比阈值更值得讲）：`NoLeader` 在所有 Scheduler 都抓不到时是空向量、不会触发；`NoWorkers` 与 `PendingBacklog` 用跨实例 `sum()` 聚合了旧 Leader 未清零的 Gauge；`WorkerNotRegistered` 没有按 job 过滤会命中 Scheduler target。三条都应在面试里主动指出，并说明改法（`absent()`/`up` 兜底、按 Leader 实例过滤、加 job 标签），见 §4.3 与 §5.4。

### 5.4 告警 runbook（排障手册）

**A. `TickSchedulerNoLeader`（critical）**

1. 确认范围：`sum(tick_scheduler_leader)` 和 `up{job="tick-scheduler"}`。如果 `up == 0` 或序列不存在（整个进程没被抓到），`sum(...) == 0` 会返回空向量，**这条告警不会触发**——需要额外的 `up`/`absent()` 告警兜底；先人工确认 Scheduler 进程是否在跑。
2. 看各实例日志：`etcd session failed; retrying`（[election.go:64](../internal/election/election.go)）、`campaign failed; retrying`（[election.go:76](../internal/election/election.go)）、`leader key lost; canceling term`（[election.go:113](../internal/election/election.go)）、`acquired leadership`（[election.go:86](../internal/election/election.go)）。如果日志里完全没有 `acquired leadership`，说明从未当选。
3. 查 etcd 健康：`etcdctl endpoint health`、`endpoint status` 看 Raft leader 与 term；查 `TICK_ETCD_ENDPOINTS` 是否可达、端口是否被策略拦截。
4. 查 `/readyz` 与重启：`/readyz` 只 ping PostgreSQL（[api.go:343-351](../internal/api/api.go)），返回 503 只说明 DB 不可达；选主不依赖 DB，NoLeader 与 DB 故障要分开看。同时看 `scheduler starting` 日志次数、K8s 重启计数，排除 OOM、liveness 失败、配置错误。
5. 恢复动作：先恢复 etcd 多数派；如果 etcd 正常但某实例卡死，重启该实例。不要手工删 Election 下其他候选 key，等租约过期（`TICK_ELECTION_TTL`）即可。

**B. `TickSchedulerReclaimSpike`（warning，带 `reason`）**

1. 先分原因：`sum by (reason) (increase(tick_scheduler_reclaims_total[5m]))`，看是 `exec_timeout` 还是 `ack_timeout`。
2. `exec_timeout`：attempt 已 ACK 但执行超过 `exec_deadline`。查 Worker 是否被杀/重启（`up{job="tick-worker"}`、`tick_worker_lease_keepalive_failures_total`、`registry_workers`）、回调是否变慢（`tick_worker_callback_seconds` P99 与任务 `timeout_ms` 对比）、以及本次是否发生过选主（`term_changes_total`）。
3. `ack_timeout`：attempt 从未收到 ACK。查 gRPC（Scheduler 调用 Worker 的 RPC 协议）连通性、日志 `ack not received`/`stream closed before result`、注册表里 Worker 地址是否可达（Pod 重建后旧地址）。
4. 查 `tick_scheduler_stale_results_total` 是否同时增长：旧结果后来回来了，说明是超时后迟到，而不是 Worker 消失。
5. 查 `tick_scheduler_db_tx_seconds` 与 PostgreSQL 延迟：若 DB 停顿超过 `ack_timeout`，会批量产生 `ack_timeout`。
6. 下钻单条 execution：`GET /v1/executions/{id}`（看每次 attempt 的 fence token、deadline、终态），再 `GET /v1/executions/{id}/audit`（看谁在什么时间回收并重试）。
7. 缓解：恢复/扩容 Worker；回调确实慢的调大 `timeout_ms`；确保 `timeout_ms` 明显大于 `TICK_WORKER_LEASE_TTL` + Watch 传播时间；DB 侧处理慢查询与锁。

**C. `TickSchedulerNoWorkers`（critical）**

1. 先排除表达式口径：规则是 `(sum(tick_scheduler_leader) == 1) and on() (sum(tick_scheduler_registry_workers) == 0)`，对全部实例求和。旧 Leader 退任后 `registry_workers` 不清零（§4.3 第 2 条），只要旧残值还在，即使当前 Leader 的注册表为空，`sum` 也不为 0，这条 critical 会漏报。所以先逐实例看 `tick_scheduler_registry_workers`，只信 `tick_scheduler_leader == 1` 的实例。
2. 查 Worker 侧：`up{job="tick-worker"}`、Worker `/healthz`（默认 9090）、`tick_worker_lease_keepalive_failures_total`、日志 `worker registration lost; re-registering`（[registrar.go:66](../internal/worker/registrar.go)）；etcd 里 `etcdctl get --prefix /tick-scheduler/workers/` 是否为空（前缀默认 `TICK_WORKER_KEY_PREFIX=/tick-scheduler/workers/`，[config.go:54](../internal/config/config.go)）。
3. 区分「Worker 没起来 / 被杀」与「etcd 故障」：Worker 被 SIGKILL 后进程消失，`tick_worker_registered` 序列也消失（不是 0），要 `up == 0` 才能看见；etcd 整体不可用时 Scheduler 自己的任期也保不住，先看 `tick_scheduler_leader`、`term_changes_total{reason="lost"}` 并按 NoLeader runbook 处理。
4. 影响：Dispatcher 每轮拿到空快照就直接跳过认领（[dispatcher.go:100-107](../internal/dispatcher/dispatcher.go)），既不派发也不计 `dispatch_attempts_total{result="error"}`；配套信号是 `pending_executions` 只涨不降。
5. 缓解：恢复/启动 Worker；注册循环每 500 ms 重试一次（[registrar.go:68-74](../internal/worker/registrar.go)），etcd 恢复后会自动重新注册。规则文件里没有专门的 `up` 告警，这是监控空白。

**D. `TickSchedulerPendingBacklog`（warning）**

1. 先确认真实积压：规则是 `sum(tick_scheduler_pending_executions) > 1000` 持续 10m。该 Gauge 只在 Leader 任期里刷新（materializer 的 `Stats` 最多每 500 ms 一次，[materializer.go:107-111](../internal/materializer/materializer.go)；dispatcher 空批时也刷新，[dispatcher.go:133-136](../internal/dispatcher/dispatcher.go)），退任不清零。先在 `leader==1` 的实例上看数值，再用 SQL `SELECT count(*) FROM executions WHERE status='pending'` 复核，排除旧 Leader 残值造成的虚高。
2. 先排除没有消费者：`tick_scheduler_registry_workers` 为 0 或下降 → 转 NoWorkers runbook；此时 `dispatch_attempts_total{result="ok"}` 停止增长，而 `result="no_worker"` 不会增加（空快照直接跳过）。
3. 有 Worker 但消费慢：对照 `rate(tick_scheduler_executions_created_total[5m])` 与 `rate(tick_scheduler_dispatch_attempts_total{result="ok"}[5m])`；看 `db_tx_seconds{op="dispatch"}` / `{op="result"}` 的 P99（DB 慢）、`tick_worker_callback_seconds` P99 与 `tick_worker_inflight`（回调慢/并发打满，Worker 无并发上限）、`reclaims_total`（超时回收→重试会放大 pending）。
4. 下钻：`GET /v1/executions?status=pending&limit=500`（[api.go:291-320](../internal/api/api.go)，按 id 倒序，[queries.go:66-85](../internal/store/postgres/queries.go)）挑最老的 pending，看 `next_attempt_at` 与 `attempt_count`；再 `GET /v1/executions/{id}` 与 `/audit` 判断是卡在派发前，还是在 `exec_timeout` 重试循环里。
5. 缓解：恢复/扩容 Worker；回调慢调 `timeout_ms`；改 `TICK_DISPATCH_BATCH`（默认 100）/`TICK_DISPATCH_CONCURRENCY`（默认 64）前先确认瓶颈不在 DB 与回调；DB 慢查锁和慢查询。告警消失不等于积压清零，以 SQL count 与 Leader 实例的 Gauge 为准。

**E. `TickSchedulerStaleResults`（warning）**

1. 确认命中哪条路径：`tick_scheduler_stale_results_total` 在 Ack 未命中（[dispatcher.go:224](../internal/dispatcher/dispatcher.go)）与结果未命中（[dispatcher.go:255](../internal/dispatcher/dispatcher.go)）都会 +1；对应日志是 `ack fenced out: attempt already reclaimed`（[dispatcher.go:225](../internal/dispatcher/dispatcher.go)）与 `stale result rejected by fencing guard`（[dispatcher.go:256](../internal/dispatcher/dispatcher.go)）。按实例看 `increase(tick_scheduler_stale_results_total[5m])`，再在 Scheduler 日志里按 `fence_token`/`execution_id` 找。
2. 对照回收：同一时间段 `sum by (reason) (increase(tick_scheduler_reclaims_total[5m]))` 是否同步增长；典型顺序是 attempt 先被回收（`ack_timeout` 或 `exec_timeout`），旧 ACK 或旧结果随后才到，`WHERE fence_token = $1 AND status = ...` 命中 0 行被拒。常见原因是 `timeout_ms`/`ack_timeout` 太紧、回调慢、选主任期切换、DB 停顿让 `MarkAcked`/`ApplyResult` 迟到。
3. 排除 DB 慢：看 `tick_scheduler_db_tx_seconds{op="result"}` 与 `{op="reclaim"}` 的 P99。注意这里不是比较 token 大小：`fence_token` 是 attempt 的 IDENTITY 主键，被拒说明该 attempt 已离开 `pending_ack`/`running` 状态（已回收或已终态），不是「token 小的写入被大的挡掉」。
4. 影响：被拒只保护数据库状态，**不撤回外部回调已经产生的副作用**；与 `reclaims_total` 同步增长时，按 at-least-once 预期核查下游是否幂等（同一条 execution 可能被再次派发）。
5. 缓解：调大 `timeout_ms`（须明显大于 `TICK_WORKER_LEASE_TTL` + Watch 传播时间）或 `ack_timeout`，处理 DB 慢与选主抖动；不要靠关告警掩盖。

**F. `TickSchedulerDuplicateMaterialization`（warning）**

1. 含义：`materialize_duplicates_total` 增长表示有 `INSERT INTO executions ... ON CONFLICT DO NOTHING` 被唯一约束吞掉（`RowsAffected() == 0`，[materialize.go:88-99](../internal/store/postgres/materialize.go)）。唯一约束仍然守住了「没有重复行」，但说明同一 `(schedule_id, scheduled_at)` 或同一个 once `idempotency_key` 又被物化了一次。
2. 定位：指标没有 `schedule_id` 标签，也没有逐条日志；先查 `schedules` 中 `status='active' AND next_run_at <= now()` 的行及它们的 `kind`、`idempotency_key`、`next_run_at`，重点看带 `idempotency_key` 的 cron（旧版本曾把 key 透传给每次 cron execution，[materialize.go:78-87](../internal/store/postgres/materialize.go) 已改为只给 once）和被手工改过/时钟回拨的 once。再用 `SELECT schedule_id, scheduled_at, count(*) FROM executions GROUP BY 1, 2 HAVING count(*) > 1;` 确认库里确实没有重复行（应为空）。
3. 看是否有多个物化者在跑：各实例 `tick_scheduler_leader`、`term_changes_total`、日志 `acquired leadership` / `leader key lost; canceling term`，排除任期重叠或手工操作。
4. 处理：修异常 schedule 数据使其恢复合理状态；确认部署的是修复后的版本；结束后用四条不变量 SQL 复核为 0。

**G. `TickSchedulerLeaderFlapping`（warning）**

1. 看 `sum(increase(tick_scheduler_term_changes_total{reason="acquired"}[10m])) > 3` 持续 1m；分实例看 `acquired` 与 `lost`，结合 `tick_scheduler_leader` 是否在 0/1 之间抖。
2. 查日志：`acquired leadership`（[election.go:86](../internal/election/election.go)）、`leader key lost; canceling term`（[election.go:113](../internal/election/election.go)）、`etcd session failed; retrying`（[election.go:64](../internal/election/election.go)）、`campaign failed; retrying`（[election.go:76](../internal/election/election.go)）、`leadership term ended; re-campaigning`（[election.go:137](../internal/election/election.go)）。
3. 查 etcd 与重启：`etcdctl endpoint health`、`endpoint status` 的 Raft leader/term；Scheduler 重启或崩溃循环也会让新 Leader 记一次 `acquired`（被杀的旧 Leader 来不及记 `lost`，其序列随进程消失；正常关闭会记 `lost`，见 §4.1），看 `scheduler starting` 日志次数与 K8s 重启计数。
4. 影响与缓解：每次换任期会取消 `termCtx`、退出四个循环，可能连带 `reclaims_total`/`stale_results_total` 上升；优先修 etcd 延迟/多数派与网络，避免频繁滚动重启，按 etcd 延迟重新评估 `TICK_ELECTION_TTL`（默认 10 s）。

**H. `TickWorkerNotRegistered`（warning）**

1. 先排除误报：规则是裸 `tick_worker_registered == 0`，没有按 job/component 过滤；Scheduler 也暴露全部 23 个指标且这个 Gauge 恒为 0（§4.3 第 3 条）。先按 `tick_worker_registered{job="tick-worker"}` 过滤（job 名见 [prometheus.yml:16-20](../deploy/observability/prometheus/prometheus.yml)），确认命中的是 Worker target。
2. 看 Worker 自身：`/healthz` 与 `/metrics`（默认端口 9090，[cmd/worker/main.go:59-65](../cmd/worker/main.go)）、`tick_worker_lease_keepalive_failures_total`、日志 `worker registration lost; re-registering`（[registrar.go:66](../internal/worker/registrar.go)）与 `worker registered`（[registrar.go:96](../internal/worker/registrar.go)）。
3. 查 etcd：`etcdctl get --prefix /tick-scheduler/workers/` 是否有该 Worker 的 key；etcd 健康、租约配置 `TICK_WORKER_LEASE_TTL`（默认 5 s，最小 1 s）。
4. 边界：Worker 进程被杀时指标序列消失，这个告警不会触发（需要 `up{job="tick-worker"} == 0` 兜底），所以「没告警」不代表 Worker 都在。
5. 缓解：etcd/网络恢复后 Worker 每 500 ms 自动重试注册；进程在但注册失败时先看 etcd 连通性与 lease 日志。

## 6. Grafana：Dashboard、provisioning 与防漂移校验

### 6.1 四个 Dashboard

公共属性：`schemaVersion 39`、`version 1`、`refresh 5s`、时间范围 `now-1h` 到 `now`、tags 含 `tick-scheduler`、每个 Dashboard 一个名为 `instance` 的 query 模板变量、datasource 统一是 `{type: prometheus, uid: prometheus}`。

| 文件 / 标题 / uid | 面板（按顺序） | 对应指标 | 适合场景 |
|---|---|---|---|
| [01-scheduler-overview.json](../deploy/observability/grafana/dashboards/01-scheduler-overview.json) / `tick-scheduler / Scheduler overview` / `tick-scheduler-overview` | Leaders；Leadership terms (10m)；Registered workers；Registry resyncs (1h)；Leader loops running (term-bound)；Worker registry size；Backlog: due schedules & pending executions；Term changes by reason | `leader`、`term_changes_total`、`registry_workers`、`registry_resync_total`、`loop_running`、`due_schedules`、`pending_executions` | 值班第一屏：有没有 Leader、有没有 Worker、积压、选主是否稳定 |
| [02-dispatch-recovery.json](../deploy/observability/grafana/dashboards/02-dispatch-recovery.json) / `tick-scheduler / Dispatch & recovery` / `tick-scheduler-dispatch-recovery` | Dispatch results /s；Reclaims by reason /s；Retries scheduled /s；Terminal executions /s；Stale results rejected by fencing guard；Attempt duration P99 by outcome；Database transaction P99 by operation | `dispatch_attempts_total`、`reclaims_total`、`retries_scheduled_total`、`executions_terminal_total`、`stale_results_total`、`attempt_duration_seconds`、`db_tx_seconds` | 排查失败/重试/回收/fencing，判断 DB 是否慢 |
| [03-materialize-bench.json](../deploy/observability/grafana/dashboards/03-materialize-bench.json) / `tick-scheduler / Materialization baseline` / `tick-scheduler-materialize-bench` | Throughput (items/s)；Item latency P99；Executions created (1h)；Duplicates (must stay 0)；Executions created /s；Item latency quantiles (p50/p99)；Batch latency P99；DB tx P99: materialize vs dispatch | `materialize_item_seconds`、`executions_created_total`、`materialize_duplicates_total`、`materialize_batch_seconds`、`db_tx_seconds` | 物化基线、压测回放、回归对比 |
| [04-worker-runtime.json](../deploy/observability/grafana/dashboards/04-worker-runtime.json) / `tick-scheduler / Worker runtime` / `tick-worker-runtime` | Registered workers；In-flight callbacks；Lease failures (5m)；Callback rate by outcome /s；Callback latency P99 by outcome；In-flight callbacks per worker；Worker registered gauge | `worker_registered`、`worker_inflight`、`worker_lease_keepalive_failures_total`、`worker_callback_total`、`worker_callback_seconds` | Worker 变慢、失联、回调失败率升高 |

### 6.2 provisioning 与「配置即代码」

- provisioning 文件：[datasources/prometheus.yaml](../deploy/observability/grafana/provisioning/datasources/prometheus.yaml)（`name: Prometheus`、`uid: prometheus`、`type: prometheus`、`access: proxy`、`url: http://prometheus:9090`、`isDefault: true`、`editable: false`）与 [dashboards.yaml](../deploy/observability/grafana/provisioning/dashboards/dashboards.yaml)（provider `tick-scheduler`、`folder: tick-scheduler`、`type: file`、`allowUiUpdates: false`、`updateIntervalSeconds: 30`、`options.path: /var/lib/grafana/dashboards`）。UI 上改 Dashboard 不会被保存，只能改仓库 JSON——这就是「配置即代码」。
- K8s 交付（[deploy/observability/kustomization.yaml](../deploy/observability/kustomization.yaml)）：用 `configMapGenerator` 生成 `tick-prometheus-rules`（规则文件）和 `tick-grafana-dashboards`（4 个 JSON），带 `sync-wave: "3"` 注解和 `grafana_dashboard: "1"` / `tick.dev/prometheus-rules: "1"` 标签；configMapGenerator 默认会给名字追加内容哈希后缀，内容一改 ConfigMap 名就变、触发滚动。
- [prometheus.yml](../deploy/observability/prometheus/prometheus.yml)：`scrape_interval: 5s`、`evaluation_interval: 5s`、`rule_files: /etc/prometheus/rules/*.yaml`；job `tick-scheduler` 抓 `scheduler-a:8080`、`scheduler-b:8080`（label `component: scheduler`），job `tick-worker` 抓 `worker-a:9090`、`worker-b:9090`（`component: worker`）。仓库里没有 Prometheus、Grafana、ServiceMonitor 的部署资源；K8s 侧靠 Pod 注解 `prometheus.io/scrape: "true"` / `prometheus.io/port` / `prometheus.io/path`（[scheduler-deployment.yaml:21-24](../deploy/kustomize/base/scheduler-deployment.yaml)、[worker-deployment.yaml:21-24](../deploy/kustomize/base/worker-deployment.yaml)）。

### 6.3 `validate_dashboards`：防止指标名漂移

[scripts/ci/validate-dashboards.sh](../scripts/ci/validate-dashboards.sh) 找到可用的 `python`/`python3` 后执行 [scripts/ci/validate_dashboards.py](../scripts/ci/validate_dashboards.py)：

1. 用正则 `Name:\s*"([a-z][a-z0-9_]*)"` 从 `internal/observability/metrics.go` 抽出全部指标名作为「目录」，并自动允许其 `_bucket`/`_sum`/`_count` 后缀（[validate_dashboards.py:29-40](../scripts/ci/validate_dashboards.py)）。
2. 对 `deploy/observability/grafana/dashboards/*.json` 逐个检查：JSON 可解析；`uid/title/schemaVersion/panels/templating` 存在；uid 跨文件唯一；`tags` 含 `tick-scheduler`；每个 panel 的 id 唯一、有 type/title、`gridPos` 在 24 列网格内、datasource uid 为 `prometheus`、至少一个 target；每个 target 的 `expr` 非空、有 `refId`。
3. 最关键的一条：扫描 `expr` 中所有以 `tick_` 开头的 token，必须出现在第 1 步的目录里；所有 `$var` 必须在 templating 中声明或属于内置变量白名单（[validate_dashboards.py:118-123](../scripts/ci/validate_dashboards.py)）。
4. 通过时打印 `dashboard validation OK: 4 dashboards, 23 catalog metrics, uids=[...]`；失败时返回 1。`make dashboards` 与 CI 的 `manifests` job 都会跑它（[Makefile:50-51](../Makefile)、[ci.yml:125-126](../.github/workflows/ci.yml)）。

它**不检查**：panel 重叠、嵌套 row panel；也不检查告警规则里的指标名——`promtool check rules` 只校验 PromQL 语法，不校验指标是否存在于 `metrics.go`。所以改名一个指标，Dashboard 会挂 CI，但规则里若写错只会在运行时静默（查询返回空）。

## 7. 审计：`audit_events`

### 7.1 表字段与写入机制

表定义在 [0001_init.up.sql:95-105](../internal/store/migrations/0001_init.up.sql)，写入统一走 [audit.go:10-21](../internal/store/postgres/audit.go) 的 `insertAudit`（回收路径则写在同一句 CTE 里，[reclaim.go:64-77](../internal/store/postgres/reclaim.go)）：

| 字段 | 含义 | 注意 |
|---|---|---|
| `id` | 自增主键 | 查询按 `id ASC` 即时间顺序 |
| `occurred_at` | 事件时间，数据库 `now()` 默认值 | 与业务状态同一事务提交 |
| `actor_id` | 做决策的 Scheduler 实例 ID（`cfg.InstanceID`，[scheduler.go:43-44](../internal/scheduler/scheduler.go)） | 不是 API 调用者；无用户身份体系 |
| `execution_id` | 所属 execution，NOT NULL 外键 | 因此无法记录 schedule 级事件（创建/暂停/取消） |
| `fence_token` | 本次 attempt 的 `fence_token`（attempts 表的 IDENTITY 主键，用来唯一标识一次 attempt；不是靠比较大小拦截写入的经典 fencing token）；execution 级事件也带做决定那次 attempt 的 token | 可空（表上可空，当前 9 种事件都带值） |
| `event_type` | 9 种事件之一 | 见 7.2 |
| `detail` | JSONB 详情 | 不同事件字段不同 |

关键点：审计行和状态变更在**同一个数据库事务**里写入（`withTx`，[store.go:34-44](../internal/store/postgres/store.go)）。这带来一个不变量：只要业务状态提交了，对应审计一定也在；反之事务回滚，不会留下「改了但没审计」的中间态。四类不变量 SQL 中专门有一项 `terminal_attempt_missing_audit` 检查终态 attempt 必须有对应审计（[verify-invariants.sql](../hack/drills/verify-invariants.sql)）。

### 7.2 9 种事件

| 事件 | 写入位置 | detail 字段 | 触发条件 |
|---|---|---|---|
| `attempt.dispatched` | [dispatch.go:114-118](../internal/store/postgres/dispatch.go) | `attempt_no`、`worker_id`、`ack_deadline` | 认领并插入新 attempt |
| `attempt.acked` | [dispatch.go:168-172](../internal/store/postgres/dispatch.go) | `attempt_no`、`ack_at`、`exec_deadline` | 收到首帧 ACK 且 `WHERE fence_token = $1 AND status = 'pending_ack'` 命中 |
| `attempt.succeeded` | [result.go:95-97](../internal/store/postgres/result.go) | `attempt_no`、`worker_id`、`http_status`、`error_code`、`duration_ms`（有 `error_message` 时附带） | 回调成功且 `WHERE fence_token = $1 AND status = 'running'` 命中 |
| `attempt.failed` | [result.go:118-120](../internal/store/postgres/result.go)、[result.go:138-140](../internal/store/postgres/result.go) | 同上 | 回调失败（无论进入重试还是终态失败） |
| `attempt.ack_timeout` | [reclaim.go:64-77](../internal/store/postgres/reclaim.go) | `timeout_kind`、`attempt_no` | `pending_ack` 超过 `ack_deadline` |
| `attempt.exec_timeout` | 同上 | 同上 | `running` 超过 `exec_deadline` |
| `execution.retry_scheduled` | [result.go:121-124](../internal/store/postgres/result.go)、[reclaim.go:71-74](../internal/store/postgres/reclaim.go) | 结果路径：`attempt_no`、`reason`、`base_delay_ms`、`next_attempt_at`；回收路径：`reason`、`attempt_no`、`next_attempt_at`、`execution_status`、`backoff_base_ms` | execution 回到 `pending` |
| `execution.succeeded` | [result.go:98-102](../internal/store/postgres/result.go) | `attempt_no` | execution 成功终态 |
| `execution.failed` | [result.go:141-145](../internal/store/postgres/result.go)、[reclaim.go:71-74](../internal/store/postgres/reclaim.go) | 结果路径：`attempt_no`、`reason`；回收路径：`reason`、`attempt_no`、`next_attempt_at`、`execution_status`、`backoff_base_ms` | execution 失败终态 |

**没有**的审计（面试被问「审计是否完整」时要主动说）：无 `execution.created`（物化不写审计，[materialize.go:38-108](../internal/store/postgres/materialize.go) 只 INSERT execution）；无 schedule 的创建/暂停/取消审计（`execution_id NOT NULL` 限制）；无 Worker 注册/注销审计；被 `fence_token` 条件拒绝的 stale result 只有计数器和日志、没有审计行（[dispatcher.go:224-226](../internal/dispatcher/dispatcher.go)、[dispatcher.go:254-257](../internal/dispatcher/dispatcher.go)）。一条 execution 的审计行数：成功或 ACK 后失败为 4 行，`ack_timeout` 为 3 行；`max_attempts` 上限 100，最多约 400 行。

### 7.3 查询方式

- HTTP：`GET /v1/executions/{id}/audit` → [api.go:322-337](../internal/api/api.go) 调 `ListAudit(ctx, id, 500)`；SQL 为 `ORDER BY id ASC LIMIT 500`（[queries.go:103-108](../internal/store/postgres/queries.go)），无分页；执行不存在时返回空数组 `[]`，不是 404。
- 配套：`GET /v1/executions/{id}` 返回 execution 及其 attempts（按 `fence_token` 升序，[queries.go:40-62](../internal/store/postgres/queries.go)）；`GET /v1/executions?schedule_id=&status=&limit=` 列出 execution（limit 1–500，默认 100，[api.go:291-320](../internal/api/api.go)）。
- 直接查库：`SELECT id, occurred_at, actor_id, fence_token, event_type, detail FROM audit_events WHERE execution_id = $1 ORDER BY id;`。

### 7.4 一次执行的完整审计链（演练 01 证据）

来源：[sql_audit_events.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_audit_events.txt)（8 行，UTC 时间只保留到毫秒；detail 做了摘要）。

| id | 时间 | actor_id | fence | event_type | detail 摘要 |
|---|---|---|---|---|---|
| 1 | 07:44:12.042 | scheduler-a | 1 | `attempt.dispatched` | worker-a，ack_deadline 07:44:14.043 |
| 2 | 07:44:12.115 | scheduler-a | 1 | `attempt.acked` | exec_deadline 07:44:36.115 |
| 3 | 07:44:36.186 | scheduler-b | 1 | `attempt.exec_timeout` | timeout_kind=exec_timeout |
| 4 | 07:44:36.186 | scheduler-b | 1 | `execution.retry_scheduled` | reason=exec_timeout，base_delay_ms=500，next_attempt_at 07:44:36.582 |
| 5 | 07:44:36.586 | scheduler-b | 2 | `attempt.dispatched` | worker-a，attempt_no=2 |
| 6 | 07:44:36.634 | scheduler-b | 2 | `attempt.acked` | exec_deadline 07:45:00.634 |
| 7 | 07:44:36.637 | scheduler-b | 2 | `attempt.succeeded` | http_status 200，duration_ms 2 |
| 8 | 07:44:36.637 | scheduler-b | 2 | `execution.succeeded` | attempt_no=2 |

从这 8 行就能还原完整故事：attempt 1 由旧 Leader 派发并 ACK，Leader 在 07:44:16 失主后，新 Leader 在 `exec_deadline` 后 70 ms 回收并重试，attempt 2 成功。`actor_id` 的切换（1-2 是 scheduler-a，3-8 是 scheduler-b）是判断「谁做的决策」的直接证据。注意审计链从 `attempt.dispatched` 开始，没有 `execution.created`；execution 的创建时间要看 `executions.created_at`（[materialize.go:88-91](../internal/store/postgres/materialize.go) 只 INSERT execution，不写审计）。

### 7.5 审计 vs 日志 vs 指标

| 维度 | 审计（`audit_events`） | 日志（slog JSON） | 指标（Prometheus） |
|---|---|---|---|
| 粒度 | 每次状态变更一行，绑定 `execution_id/fence_token` | 每个组件事件一行，部分带 `execution_id/fence_token` | 聚合值/直方图，无单条上下文 |
| 持久化 | 存在 PostgreSQL，与业务状态同事务 | stdout，仓库不管采集/轮转 | Prometheus 时序库（不在仓库） |
| 查询 | API 或 SQL | 依赖外部日志系统（本仓库只有容器 stdout） | PromQL、Dashboard、告警 |
| 典型用途 | 事后追责、对账、还原状态机、回答「谁在什么时候做了什么」 | 现场调试、看错误栈/错误信息、看开关与配置 | 监控、告警、趋势、判断哪里出问题 |
| 保留 | **无清理策略**，永久增长 | 由部署环境决定 | 由 Prometheus 保留策略决定 |
| 主要缺口 | 无 schedule 生命周期、无 `execution.created`、无访问审计 | API 层不打日志、无请求 ID、级别写死 Info | 无 API 指标、无连接池指标、无 tracing |

一句话：**指标告诉你「出事了」，日志告诉你「当时报了什么错」，审计告诉你「这个 execution 被谁按什么顺序改成了什么状态」**。

## 8. 日志与健康检查

### 8.1 slog 输出格式

两个进程都用 `slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))`，并附加固定字段 `service`、`instance_id`、`version`（[cmd/scheduler/main.go:42-43](../cmd/scheduler/main.go)、[cmd/worker/main.go:40-41](../cmd/worker/main.go)）。级别写死 Info，无法通过环境变量调整；日志只写 stdout（无文件、无轮转）。etcd 客户端显式用 `zap.NewNop()` 关掉了内部日志（[cmd/scheduler/main.go:60](../cmd/scheduler/main.go)、[cmd/worker/main.go:49](../cmd/worker/main.go)）。

一条真实日志（[leader_logs.txt:1](../hack/drills/evidence/02-worker-kill/20261228T074452Z/leader_logs.txt)，删去部分字段）：

```json
{"time":"2026-12-28T07:45:08.343Z","level":"INFO","msg":"scheduler starting","service":"scheduler","instance_id":"scheduler-a","version":"dev","election_prefix":"/tick-scheduler/election","election_ttl":"3s","materializers":4,"materializer_batch":200,"ack_timeout":"2s","recovery_interval":"200ms"}
```

注意：API 层 `Server.logger` 只在 [api.go:27](../internal/api/api.go) 与 [api.go:34](../internal/api/api.go) 赋值，之后从未调用——创建/暂停/取消/查询都没有访问日志；API 返回的 500 与 `/readyz` 错误会直接回显 `err.Error()`（[api.go:346-348](../internal/api/api.go)）。

### 8.2 关键日志事件

| 场景 | `msg` | 级别 | 关键字段 | 位置 |
|---|---|---|---|---|
| Scheduler 启动 | `scheduler starting` | INFO | election_prefix, election_ttl, materializers, materializer_batch, ack_timeout, recovery_interval | [cmd/scheduler/main.go:91-94](../cmd/scheduler/main.go) |
| 选主事件 | `acquired leadership` / `leader key lost; canceling term` / `etcd session failed; retrying` / `campaign failed; retrying` | INFO/WARN | term_key, term_rev, err | [election.go:86](../internal/election/election.go)、[election.go:113](../internal/election/election.go)、[election.go:64](../internal/election/election.go)、[election.go:76](../internal/election/election.go) |
| 任期循环 | `term started: ...` / `loop exited` / `term context canceled: ...` / `all four loops exited` | INFO | term_key, term_rev, loop | [scheduler.go:63](../internal/scheduler/scheduler.go)、[scheduler.go:71](../internal/scheduler/scheduler.go)、[scheduler.go:80](../internal/scheduler/scheduler.go)、[scheduler.go:82](../internal/scheduler/scheduler.go) |
| 注册表 | `registry snapshot loaded` / `registry resynced` / `registry watch closed or compacted; resyncing` / `worker registered` / `worker removed` | INFO/WARN | revision, workers, worker_id, grpc_addr | [registry.go:115-119](../internal/registry/registry.go)、[registry.go:135-140](../internal/registry/registry.go)、[registry.go:180](../internal/registry/registry.go)、[registry.go:190](../internal/registry/registry.go) |
| 物化失败 | `materialize batch failed` | WARN | worker, err | [materializer.go:100](../internal/materializer/materializer.go) |
| 派发/结果 | `claim for dispatch failed`；`stream closed before result; relying on exec-timeout recovery`；`ack not received; relying on ack-timeout recovery`；`ack fenced out`；`stale result rejected by fencing guard` | WARN/INFO | execution_id, fence_token, worker_id, attempt_no, err | [dispatcher.go:124](../internal/dispatcher/dispatcher.go)、[dispatcher.go:213](../internal/dispatcher/dispatcher.go)、[dispatcher.go:225](../internal/dispatcher/dispatcher.go)、[dispatcher.go:232](../internal/dispatcher/dispatcher.go)、[dispatcher.go:256](../internal/dispatcher/dispatcher.go) |
| 执行结果 | `execution succeeded` / `execution failed terminally` / `attempt failed; retry scheduled` | INFO | duration_ms, next_attempt_at, base_delay_ms | [dispatcher.go:273-279](../internal/dispatcher/dispatcher.go) |
| 回收 | `reclaimed expired attempts` / `reclaim failed` | INFO/WARN | ack_timeouts, exec_timeouts, retried, failed, actor_id / err | [reclaimer.go:75-77](../internal/reclaimer/reclaimer.go)、[reclaimer.go:48](../internal/reclaimer/reclaimer.go) |
| Worker 注册 | `worker registered` / `worker registration lost; re-registering` | INFO/WARN | key, lease_ttl / err | [registrar.go:96](../internal/worker/registrar.go)、[registrar.go:66](../internal/worker/registrar.go) |
| Worker 回调 | `callback finished` | INFO | execution_id, fence_token, outcome, http_status, duration_ms | [worker.go:155-158](../internal/worker/worker.go) |
| 关停 | `shutdown requested: ...` / `scheduler stopped cleanly` / `timed out waiting for scheduler loops to exit` / `worker stopped` | INFO/WARN | — | [cmd/scheduler/main.go:97-105](../cmd/scheduler/main.go)、[cmd/worker/main.go:127](../cmd/worker/main.go) |

排查时按 `execution_id` + `fence_token` 在 Scheduler 日志和 Worker 日志之间对照；因为两个进程日志里都带这两个字段，但没有 trace ID，所以这是唯一的跨进程线索。

### 8.3 健康检查与 K8s 探针

| 进程 | 端点 | 端口 | 实现 | 返回 | K8s 探针 |
|---|---|---|---|---|---|
| Scheduler | `GET /healthz` | 8080（`TICK_API_ADDR`） | 固定返回 | 200 `{"status":"ok"}`（[api.go:339-341](../internal/api/api.go)） | livenessProbe，initialDelay 5s，period 10s（[scheduler-deployment.yaml:55-60](../deploy/kustomize/base/scheduler-deployment.yaml)） |
| Scheduler | `GET /readyz` | 8080 | 2 s 超时内 `store.Ping` 数据库 | 200 `{"status":"ready"}`；失败 503 `{"status":"unavailable","error":"..."}`（[api.go:343-351](../internal/api/api.go)） | readinessProbe，initialDelay 2s，period 5s（[scheduler-deployment.yaml:49-54](../deploy/kustomize/base/scheduler-deployment.yaml)） |
| Scheduler | `GET /metrics` | 8080 | `promhttp.HandlerFor` | Prometheus 文本 | Pod 注解 `prometheus.io/scrape=true`、port 8080、path `/metrics`（[scheduler-deployment.yaml:21-24](../deploy/kustomize/base/scheduler-deployment.yaml)） |
| Worker | `GET /healthz` | 9090（`TICK_METRICS_ADDR`） | 固定返回 | 200 `{"status":"ok"}`（[cmd/worker/main.go:61-64](../cmd/worker/main.go)） | readinessProbe 与 livenessProbe 都用它（[worker-deployment.yaml:56-67](../deploy/kustomize/base/worker-deployment.yaml)） |
| Worker | `GET /metrics` | 9090 | `observability.Handler` | Prometheus 文本 | Pod 注解 port 9090、path `/metrics`（[worker-deployment.yaml:21-24](../deploy/kustomize/base/worker-deployment.yaml)） |

需要主动讲清的边界：

- Scheduler 的 `/readyz` **只检查 PostgreSQL**，不检查 etcd 连通性，也不要求自己是 Leader（任意副本都能服务 API，设计如此，[api.go:1-3](../internal/api/api.go)）。所以 etcd 全挂时 `/readyz` 可能仍是 200，但 NoLeader 告警已经在响。
- Worker 的 readiness 和 liveness 都是固定的 `/healthz`（没有 `/readyz`），不检查 etcd 注册和 gRPC 端口（[cmd/worker/main.go:59-64](../cmd/worker/main.go)），可能出现「K8s 认为 Ready，但 Scheduler 的注册表里没有它」的状态。

## 9. 用指标讲一次排障故事：Worker 被强杀（演练 02）

> 说明：演练 02 只有 1 个任务、1 次回收，达不到 `ReclaimSpike` 的 `> 10` 阈值；这里假装你是被「回收数变化 / 注册表少了一个 Worker」这条线索叫醒的，推理链与真实告警到达后完全一致。证据全部来自 [hack/drills/evidence/02-worker-kill/20261228T074452Z/](../hack/drills/evidence/02-worker-kill/20261228T074452Z/)，事件背景见 [05 高可用机制与故障演练](05-high-availability-drills.md)。

**第 1 步：先排除选主问题。** 看 `metrics_leader_after.prom`：`tick_scheduler_leader 1`（第 223 行）、三个 `tick_scheduler_loop_running` 均为 1（第 226-228 行）、`tick_scheduler_term_changes_total{reason="acquired"} 1` 且没有 `lost`（第 290 行）。结论：Leader 一直是 `scheduler-a`，没有发生选举切换。

**第 2 步：发现少了一个 Worker。** `tick_scheduler_registry_workers 1`（第 281 行）；而脚本在故障前记录的是 `workers=2`（[timeline.log:7](../hack/drills/evidence/02-worker-kill/20261228T074452Z/timeline.log)）。Scheduler 日志在 07:45:20.127 打出 `worker removed worker_id=worker-a`（[leader_logs.txt:7](../hack/drills/evidence/02-worker-kill/20261228T074452Z/leader_logs.txt)）。脚本测得 kill 后 6.546 s etcd key 过期、7.076 s 注册表降到 1（timeline.log:9-10）。

**第 3 步：确认影响面。** `tick_scheduler_reclaims_total{reason="exec_timeout"} 1`（第 275 行）、`tick_scheduler_retries_scheduled_total 1`（第 284 行）、`tick_scheduler_dispatch_attempts_total{result="ok"} 2`（第 211 行）、`tick_scheduler_executions_terminal_total{status="succeeded"} 1`（第 220 行）、`tick_scheduler_pending_executions 0`（第 272 行）、`tick_scheduler_stale_results_total 0`（第 287 行）。读法：一个 attempt 执行超时被回收，随后重试成功，没有迟到结果，没有积压，没有重复。

**第 4 步：用审计还原时间线。** [sql_audit_events.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/sql_audit_events.txt) 的 8 行（全部 `actor_id=scheduler-a`）：

| # | 时间 | fence | 事件 | 关键 detail |
|---|---|---|---|---|
| 1 | 07:45:11.063 | 1 | `attempt.dispatched` | worker-a，ack_deadline 07:45:13.063 |
| 2 | 07:45:11.127 | 1 | `attempt.acked` | exec_deadline 07:45:21.127 |
| 3 | 07:45:21.164 | 1 | `attempt.exec_timeout` | 在 exec_deadline 后 37 ms 回收（[sql_attempts.txt:1](../hack/drills/evidence/02-worker-kill/20261228T074452Z/sql_attempts.txt)） |
| 4 | 07:45:21.164 | 1 | `execution.retry_scheduled` | reason=exec_timeout，backoff_base_ms=300，next_attempt_at 07:45:21.328 |
| 5 | 07:45:21.343 | 2 | `attempt.dispatched` | **worker-b**，attempt_no=2 |
| 6 | 07:45:21.398 | 2 | `attempt.acked` | exec_deadline 07:45:31.398 |
| 7 | 07:45:21.402 | 2 | `attempt.succeeded` | http_status 200，duration_ms 1 |
| 8 | 07:45:21.402 | 2 | `execution.succeeded` | attempt_no=2 |

**第 5 步：用日志确认根因。** Scheduler 日志：07:45:15.169 `stream closed before result; relying on exec-timeout recovery`，err 是 `rpc error: code = Unavailable desc = error reading from server: EOF`（[leader_logs.txt:6](../hack/drills/evidence/02-worker-kill/20261228T074452Z/leader_logs.txt)）；07:45:21.165 `reclaimed expired attempts ack_timeouts=0 exec_timeouts=1 retried=1 failed=0 actor_id=scheduler-a`（第 8 行）。Worker 侧：`worker-a` 的日志停在 `worker registered`（另有启动两行），没有关停日志；`worker-b` 有 `callback finished execution_id=1 fence_token=2 outcome=http_2xx http_status=200 duration_ms=1`（[worker_survivor_logs.txt:4](../hack/drills/evidence/02-worker-kill/20261228T074452Z/worker_survivor_logs.txt)）。直接证据是：演练脚本执行的是 `docker compose kill worker-a`（SIGKILL，容器退出码 137，[summary.md:5](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md)）。

**第 6 步：结论与边界。** 根因是 `worker-a` 在回调执行中被强杀，不是 Leader/etcd/DB 的问题：租约 5 s 到期后注册表摘掉它，`attempt 1` 在 `exec_deadline`（ACK + `timeout_ms=10000`）到期后 37 ms 被回收，重试以更大的 `fence_token=2` 派给仍存活的 `worker-b` 并成功；4 项不变量全为 0（[sql_invariants.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/sql_invariants.txt)）。

两个容易被追问的细节：

- **时间余量很小。** attempt 1 的 `exec_deadline` 是 07:45:21.127，回收发生在 21.164，早于脚本观测到的 etcd key 过期时间 21.297（133 ms）；attempt 2 在 21.343 派发时，Scheduler 日志已经在 20.127 记了 `worker removed`，所以命中了存活的 worker-b。脚本时间戳包含 `docker exec`、轮询延迟和容器时钟差，判断先后应以 SQL/审计时间与容器日志为准。工程含义：`timeout_ms` 必须明显大于 `TICK_WORKER_LEASE_TTL` + Watch 传播时间，否则回收可能发生在注册表摘除死 Worker 之前，重试会又选中它（[README.md:321](../README.md) 记录了早期 `timeout_ms=6000` 的教训，但仓库没有那次失败运行的证据）。
- **现有告警看不到「少一个 Worker」**：`TickWorkerLeaseFailures` 依赖 Worker 自己还在运行并暴露指标，进程被 SIGKILL 后序列消失、不会触发；最直接的信号其实是 `up{job="tick-worker"} == 0`（抓不到 target）或 `registry_workers` 从 2 降到 1，但规则文件里没有这两条。反过来，`TickWorkerNotRegistered` 因为缺少 job 过滤，会命中 Scheduler 自己暴露的 `tick_worker_registered 0`（见 4.3）。这正是「用指标排障」时要能指出的监控空白。

### 9.1 两个推演故事（非演练证据，用来练第一屏判断）

> 下面两段是按现有指标、规则、日志和审计结构推演的排障剧本，**不是** `hack/drills/evidence/` 里的演练记录；文中出现的 1000 / 10m / 5m 等只是规则阈值，不是实测结果，不要当证据说。素材与步骤全部对应仓库现有代码。

**故事 A：`TickSchedulerPendingBacklog` 持续 10 分钟不消。** 先看 `leader==1` 实例的 `tick_scheduler_pending_executions` 是否仍 `> 1000`，并用 SQL `SELECT count(*) FROM executions WHERE status='pending'` 复核，排除旧 Leader 残值造成的虚高（§4.3 第 2 条）。再看 `tick_scheduler_registry_workers` 与 `dispatch_attempts_total`：如果注册表掉到 0、`result="ok"` 停止增长，就是没有 Worker（转 NoWorkers runbook）；如果注册表正常但 `result="ok"` 的速率低于 `executions_created_total`，依次看 `db_tx_seconds{op="dispatch"}` / `{op="result"}` 的 P99（DB 慢）、`tick_worker_callback_seconds` P99 与 `tick_worker_inflight`（回调慢或并发打满）、`reclaims_total{reason="exec_timeout"}`（超时回收→重试把 pending 放大）。最后用 `GET /v1/executions?status=pending&limit=500` 找最老的 pending，结合 `GET /v1/executions/{id}/audit` 判断它卡在派发前还是卡在 `exec_timeout` 重试循环。

**故事 B：`TickSchedulerStaleResults` 突增同时伴随 `TickSchedulerReclaimSpike`。** 先用 `sum by (reason) (increase(tick_scheduler_reclaims_total[5m]))` 看回收原因；若 `exec_timeout`（或 `ack_timeout`）先增多、`stale_results_total` 随后增长，说明 attempt 先被回收，旧结果或旧 ACK 之后才到，被 `WHERE fence_token = $1 AND status = ...` 条件拒绝。按 `fence_token` 在 Scheduler 日志找 `ack fenced out: attempt already reclaimed`（[dispatcher.go:225](../internal/dispatcher/dispatcher.go)）或 `stale result rejected by fencing guard`（[dispatcher.go:256](../internal/dispatcher/dispatcher.go)），再看 `db_tx_seconds{op="result"}` / `{op="reclaim"}` P99 判断是 DB 停顿让结果迟到，还是 `timeout_ms` 相对回调耗时太紧、或刚发生过选主。注意两点：被拒的 stale result 不写审计行（§7.2），审计里能看到的只是回收侧的 `attempt.ack_timeout`/`attempt.exec_timeout`/`execution.retry_scheduled` 等事件；被拒只保护数据库状态，不撤销外部回调已经产生的副作用，要按 at-least-once 提醒下游检查幂等。

### 9.2 60 秒可观测性口述稿

> 「可观测性分三块：指标、日志、审计，没有分布式追踪。指标是 23 个自定义 Prometheus 指标（Scheduler 18 个、Worker 5 个），两个进程都暴露 `/metrics`，桶分 `fineBuckets`（物化与 DB 事务）和 `callbackBuckets`（回调）两套；排障先看 5 个：`leader`、`loop_running`、`registry_workers`、`pending_executions`、`db_tx_seconds`。告警规则 12 条，critical 只有 `NoLeader` 和 `NoWorkers`，其余 warning 覆盖选主抖动、registry resync、回收突增、stale/duplicate、dispatch error、积压、终态失败率、Worker 租约失败和未注册。Dashboard 4 个：Scheduler 总览、派发与回收、物化基线、Worker 运行时；CI 用 `validate_dashboards.py` 校验 Dashboard 引用的指标名都在 `metrics.go` 的目录里，但 `promtool check rules` 只校验 PromQL 语法、不校验指标是否存在。审计是 `audit_events` 表，和状态变更在同一事务提交，覆盖 9 种 attempt/execution 事件，能回答哪个 Scheduler 实例在什么时候对哪个 execution 的哪次 attempt 做了什么；回答不了 schedule 创建/暂停/取消、execution 创建和 API 调用者。日志是 slog JSON，只写 stdout、级别写死 Info，API 没有访问日志。最后主动说边界：仓库只有配置和代码，没有部署 Prometheus/Grafana；规则有几条已知盲区——全挂时 `NoLeader` 空向量不触发、`NoWorkers`/`PendingBacklog` 跨实例 sum 会聚合旧 Leader 残值、`WorkerNotRegistered` 没有 job 过滤会命中 Scheduler。」

### 9.3 延伸设计题：如果让你给派发与回调路径做压测（未实现）

仓库只有 §1 的物化压测（`test/bench/materialize`），派发、回调、结果落库、回收没有基准，也没有 Go `Benchmark`。面试被追问「那派发怎么测」时，把它当设计题回答，明确说「还没实现，下面是设计方案」：

| 维度 | 设计要点 | 用到的现有组件 / 指标 |
|---|---|---|
| 负载造数 | 先造 N 条到期 schedule（或直接构造 pending execution），启动 k 个 Worker；回调指向自己控制的 mock HTTP 服务，按固定延迟或分布延迟响应，可切换成慢响应/超时/非 2xx | 现有 API 或 SQL 种子；Worker 的 `Executor` 回调；不依赖外部互联网 |
| 控制变量 | 分别扫 `k`、回调延迟分布、`timeout_ms`、`TICK_DISPATCH_BATCH`（100）/`TICK_DISPATCH_CONCURRENCY`（64）、`TICK_ACK_TIMEOUT`（5s）；`timeout_ms` 必须明显大于 `TICK_WORKER_LEASE_TTL`（5s）+ Watch 传播时间，否则测到的是超时回收而不是正常派发 | [config.go:53-63](../internal/config/config.go)、[worker.go:140-165](../internal/worker/worker.go) |
| 观测指标 | 吞吐：`dispatch_attempts_total{result="ok"}`、`executions_terminal_total`；质量：`reclaims_total`、`stale_results_total`、`materialize_duplicates_total`、`db_tx_seconds{op="dispatch"/"result"/"reclaim"}` P99、`worker_callback_seconds` P99、`worker_inflight`、`pending_executions`、`registry_workers` | 23 个指标中的派发/回收/Worker 相关部分（§4） |
| 端到端口径 | 不能只看 `dispatch_attempts_total`：要确认 mock 回调实际被调用的次数，并用 `attempts.dispatched_at`/`finished_at` 或审计的 `attempt.dispatched`→`execution.succeeded/failed` 时间差算单条执行延迟；同时统计重复回调次数，验证 at-least-once 的实际重复率 | `audit_events`、`executions`/`attempts` 表、[queries.go:40-62](../internal/store/postgres/queries.go) |
| 成功标准 | 吞吐达到目标、P99 达标、错误率低；积压收敛（`pending_executions` 不持续上涨，`executions_created_total` 与终态速率相抵）；四条不变量 SQL 全为 0（无重复物化、无双活跃 attempt 等）；超时回收/`stale_results` 在可接受范围 | [verify-invariants.sql](../hack/drills/verify-invariants.sql) |

关键提醒：不要把物化压测的数字（2,076.69 exec/s、P99 5.23 ms）当派发路径的基线外推；两条路径的 SQL 数、网络往返和锁行为不同，必须单独测。

## 10. 自测清单

> 面试提示：先说明仓库只交付可观测性配置与代码，没有一键可跑的 Prometheus/Grafana 服务（§3），不要演示成已部署监控栈。

**Q1. 2,076.69 exec/s 是怎么算出来的？能代表系统端到端吞吐吗？**

<details><summary>参考答案</summary>

`throughput_per_sec = n / elapsed_seconds`，即 50000 / 24.0767812 ≈ 2076.69（[main.go:137](../test/bench/materialize/main.go)）；`elapsed_seconds` 从 `mat.Run` 启动前计时到轮询 `SELECT count(*) FROM executions >= 50000` 为止（[main.go:107-127](../test/bench/materialize/main.go)），包含 10 ms 轮询粒度。它只代表物化路径、只代表这一个负载模型和环境，不能代表派发/回调/回收的端到端吞吐。种子直接 SQL 写入、回调不执行。
</details>

**Q2. 单条物化 P99 5.23 ms 是怎么得到的？它包含和不包含哪些阶段？**

<details><summary>参考答案</summary>

来自进程内 Prometheus 经典直方图 `tick_scheduler_materialize_item_seconds`（fineBuckets 见 [metrics.go:28](../internal/observability/metrics.go)），由 `histogramQuantileMS` 按 `rank = 0.99 × count` 在命中桶内线性插值（[main.go:212-245](../test/bench/materialize/main.go)）；5.23 ms 落在 5 ms–10 ms 桶，是估算值。计时区间是单条 schedule 的 `plan` + `UPDATE schedules` + `INSERT executions`（[materialize.go:68-100](../internal/store/postgres/materialize.go)）；不包含批量 SELECT 领取、事务 `BEGIN/COMMIT`、锁等待、200 ms 轮询休眠和压测的 10 ms count 轮询。
</details>

**Q3. 为什么说物化瓶颈在 DB？哪些优化已做、哪些未做？**

<details><summary>参考答案</summary>

实测反推：总耗时 24.08 s × 4 个 worker ÷ 50000 条 ≈ 1.93 ms/条，`4 ÷ 1.93 ms ≈ 2076/s`，与实测吞吐吻合；每批 200 条约 385 ms，而 200 × 1.93 ms 的 item 计时区间（plan + 2 次逐行 SQL）已经占满整批时间，说明时间几乎都在逐条 DB 语句与索引维护上。线上用 `tick_scheduler_db_tx_seconds{op="materialize"}`、`tick_scheduler_materialize_item_seconds` 的 P99 是否同步升高、`due_schedules/pending_executions` 是否堆积、数据库 wait event、Go/进程 CPU 是否不高来确认；项目没有暴露 pgxpool 等待指标。已做：单事务 + `FOR UPDATE SKIP LOCKED`、`UNIQUE` + `ON CONFLICT DO NOTHING`、回收单条 CTE；未做：多行 INSERT / COPY、批量 UPDATE、调大 batch、缓存 cron 解析、显式连接池、分区/归档、读写分离、多 Leader 分片。未做项没有实测收益数字，不能编。
</details>

**Q4. `loop_running` 与 `registry_workers` 有哪些口径坑？`NoLeader`/`NoWorkers`/`PendingBacklog`/`WorkerNotRegistered` 告警各有什么盲区？**

<details><summary>参考答案</summary>

`loop_running` 只有 materializer、reclaimer、dispatcher 三个，`registry-watch`（[scheduler.go:77](../internal/scheduler/scheduler.go)）没写（[materializer.go:75-76](../internal/materializer/materializer.go)、[reclaimer.go:37-38](../internal/reclaimer/reclaimer.go)、[dispatcher.go:85-86](../internal/dispatcher/dispatcher.go)）。旧 Leader 失去任期后 `leader` 置 0、三个 loop 置 0，但 `RegistryWorkers` 不清零，仍是 2（[metrics_a_after.prom:240](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_a_after.prom)）；新 Leader 也报 2（[metrics_b_after.prom:281](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_b_after.prom)），跨实例求和虚高成 4；`pending_executions`、`due_schedules` 同样只在 Leader 任期里更新、退任不清零。告警方面：`NoLeader` 的 `sum(tick_scheduler_leader) == 0` 在进程在跑但无人当选时能触发，但所有 Scheduler 都挂了、序列不存在时 `sum` 返回空向量，不会触发；`NoWorkers`（`(sum(tick_scheduler_leader) == 1) and on() (sum(registry_workers) == 0)`）和 `PendingBacklog`（`sum(pending_executions) > 1000`）都对跨实例 Gauge 求和，旧 Leader 的残值会让前者漏报、后者虚高；`TickWorkerNotRegistered` 的 `tick_worker_registered == 0` 没按 job/component 过滤，会匹配到 Scheduler（它也暴露全部指标且该值恒为 0，[metrics_leader_after.prom:299](../hack/drills/evidence/02-worker-kill/20261228T074452Z/metrics_leader_after.prom)），而 Worker 进程被杀时序列消失，它也拦不住。改法分别是用 `up`/`absent()` 兜底、按 Leader 实例过滤或退任清零、给规则加 job 标签。
</details>

**Q5. 收到 `TickSchedulerReclaimSpike` 后你的前几步是什么？**

<details><summary>参考答案</summary>

先按 reason 分组看 `increase(reclaims_total[5m])`；`exec_timeout` 查 Worker 是否死/慢（`up`、`registry_workers`、`callback_seconds`、`timeout_ms`）、是否发生选主（`term_changes_total`）；`ack_timeout` 查 gRPC 连通性、日志 `ack not received`/`stream closed before result`、Worker 地址是否有效。再看 `stale_results_total` 是否有迟到结果，`db_tx_seconds` 是否显示 DB 停顿。然后拿一条具体 execution 调 `GET /v1/executions/{id}` 与 `/audit`，对照 `attempt.*` 事件的 `fence_token`、deadline、`actor_id` 和时间。
</details>

**Q6. 审计能回答什么问题、不能回答什么？为什么审计必须和状态变更同一事务？**

<details><summary>参考答案</summary>

能回答：某个 execution 的每次 attempt 在什么时间被派给哪个 Worker、由哪个 Scheduler 实例 ACK/回收/写入结果、重试原因和退避基数是什么——即状态机全链路和「谁做的决策」。不能回答：schedule 何时创建/暂停/取消、execution 何时被物化（无 `execution.created`）、谁调用了 API（`actor_id` 只是 Scheduler 实例 ID）、被 `fence_token` 条件拒绝的迟到结果（只有计数器和日志）。同一事务保证「状态变了必有审计、审计在状态没变时不会出现」，四类不变量中的 `terminal_attempt_missing_audit` 就是在校验这一点。
</details>

**Q7. 如果让你给派发与回调路径设计一组压测，你会怎么造数、看哪些指标、怎么定成功标准？**

<details><summary>参考答案</summary>

先声明仓库没有派发/回调压测，物化数字不能外推。设计要点：造 N 条到期 schedule 或 pending execution，启动 k 个 Worker，回调指向可控延迟/可切慢响应的 mock HTTP；控制变量包括 Worker 数、回调延迟分布、`timeout_ms`（必须明显大于 `TICK_WORKER_LEASE_TTL` + Watch 传播时间）、`TICK_DISPATCH_BATCH`/`TICK_DISPATCH_CONCURRENCY`。观测用 `dispatch_attempts_total{result="ok"}`、`executions_terminal_total` 算吞吐，`reclaims_total`、`stale_results_total`、`db_tx_seconds{op="dispatch"/"result"/"reclaim"}`、`worker_callback_seconds`、`worker_inflight`、`pending_executions` 看瓶颈与回收；端到端看 mock 实际被调用次数和 `attempts.dispatched_at`→`finished_at` 或审计时间差，并统计重复回调验证 at-least-once。成功标准：吞吐/P99/错误率达标、积压收敛（`pending_executions` 不持续上涨）、四条不变量 SQL 全 0、重复回调在可接受范围（详见 §9.3）。
</details>
