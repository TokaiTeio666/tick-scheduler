# 09 面试问答（下）：数据库、Go 与工程细节

> 本篇是面试问答下半部，覆盖数据库与 SQL、Go 并发、gRPC、etcd、可观测性、测试与工程、行为面、现场题，共 68 题；上半部见 [08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md)。
> 用法：先看「一句话回答」口述一遍，再看「展开」补细节；「追问与加分点」用来接连环追问；「陷阱」是容易被证据打脸的地方。
> 优先级：标题前的 `[P0]` 是面试前必须能脱口而出的 31 题，`[P1]` 是常见追问，`[P2]` 是加分或选学。P0 清单：A1、A2、A4、A5、A6、A7、A9；B1、B2、B3、B4、B7；C1、C2、C4；D1、D2、D3、D4；E1、E2、E4；F1、F2、F3；G1、G2、G3；H1、H4、H5。时间不够时先背这 31 题。
> 口径：所有数字与行为以仓库 2026-12-28 的实测与已验证记录为准（[local.json](../hack/bench/results/local.json)、[演练汇总](../hack/drills/evidence/run-all-20261228T074331Z/summary.md)、源码、测试、CI 配置）；README/SKELETON 与代码的旧版出入已于 2026-12-28 修正，现行口径以代码与证据为准，文末汇总。简历原始基线数字不在本篇出现，口径对比只在 [01 项目速览](01-project-overview.md)。

| 模块 | 题号 | 题数 | 考点 |
|---|---|---:|---|
| A 数据库与 SQL | A1-A18 | 18 | 部分唯一索引、SKIP LOCKED、回收 CTE、MVCC、fencing、幂等冲突、CHECK、索引、事务与审计、归档分页、主从切换、pgx DSN、迁移锁、PG/MySQL 对照、索引与 EXPLAIN、隔离级别、读写分离、分库分表与连接池 |
| B Go 语言与并发 | B1-B12 | 12 | context、goroutine 模型、数据竞争、select/ticker、连接缓存、HTTP client、错误与日志、分层、GMP、channel/select、map/defer/panic、内存模型与 pprof |
| C gRPC 与协议 | C1-C4 | 4 | 服务端流、Ack/Result 帧、断流判定、超时传递 |
| D etcd | D1-D4 | 4 | Lease/KeepAlive、Watch/Revision/Compact、Campaign/Session、CAP 与故障影响 |
| E 可观测性 | E1-E4 | 4 | metrics/logs/traces、指标类型与基数、告警阈值、审计 vs 日志 |
| F 测试与工程 | F1-F6 | 6 | 测试金字塔、真实 PG/etcd、切换与并发测试、CI 门禁、发布回滚、配置校验 |
| G 行为面 | G1-G9 | 9 | 挑战、排查、不变量思维、重做、学习、协作、失败经历、缺点与压力、选择与规划 |
| H 现场题 | H1-H11 | 11 | 手写 SQL/Equal Jitter/rendezvous、找 bug、读 SQL 结果、容量估算、有界并发、HTTP 回调、goroutine 泄漏、SQL 统计、EXPLAIN |

---

## A. 数据库与 SQL

### [P0] A1. partial unique index 怎么保证「至多一个活跃 attempt」？
- **一句话回答**：在 `attempts (execution_id)` 上建只对活跃状态生效的唯一索引 `WHERE status IN ('pending_ack','running')`，同一 execution 同时只允许一行处于这两个状态，由数据库在写入时强制，应用绕不过去。
- **展开**：[0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql) 定义 `CREATE UNIQUE INDEX attempts_one_active_uq ON attempts (execution_id) WHERE status IN ('pending_ack', 'running');`。活跃集合与 `domain.IsActiveAttempt`（[domain.go:140-142](../internal/domain/domain.go)）、[verify-invariants.sql:3-10](../hack/drills/verify-invariants.sql) 三处一致。认领在同一事务里把 execution 置 `running` 并插一条 `pending_ack` attempt（[dispatch.go:45-112](../internal/store/postgres/dispatch.go)）；回收把过期 attempt 改成 `ack_timeout`/`exec_timeout`（离开活跃集合）并把 execution 改回 `pending`（[reclaim.go:36-63](../internal/store/postgres/reclaim.go)），之后才能插入下一次 attempt。`TestDatabaseConstraints` 直接 SQL 插第二条活跃 attempt 得到 SQLSTATE `23505`、约束名 `attempts_one_active_uq`（[store_test.go:203-236](../test/integration/store_test.go)）。
- **追问与加分点**：为什么不用应用层「先查再插」——并发下是 check-then-act 窗口；部分索引（partial index，只索引满足 WHERE 的行）比全局唯一索引小且语义准确；同类不变量还有 `UNIQUE (execution_id, attempt_no)`（[0001_init.up.sql:80](../internal/store/migrations/0001_init.up.sql)）。
- **陷阱**：唯一索引保证的是「至多一个**活跃** attempt」，历史 attempt 可以有很多条（`max_attempts` 最大 100）。

### [P0] A2. FOR UPDATE SKIP LOCKED 是什么，为什么通常不会死锁/重复？如何兜底？
- **一句话回答**：`FOR UPDATE` 给选中的行加锁到事务结束，`SKIP LOCKED` 让并发事务直接跳过别人锁住的行、不排队等待；提交后行状态被推进，后续快照不再选中它，所以这两条路径互不阻塞也通常不会重复处理。注意这不是「绝对不会死锁」：只是当前锁顺序一致，极端情况仍可能由 PostgreSQL 检测回滚并重试。
- **展开**：三处用法：物化 [materialize.go:41-46](../internal/store/postgres/materialize.go)、认领 [dispatch.go:45-59](../internal/store/postgres/dispatch.go)、回收 [reclaim.go:26-35](../internal/store/postgres/reclaim.go)，都是 `ORDER BY ... LIMIT $n FOR UPDATE SKIP LOCKED`。不重复：行锁持有到提交；提交后 `next_run_at` 推进、execution 变 `running`、attempt 变终态，新语句快照不再命中。重复兜底：物化靠 `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING`，认领靠 `attempts_one_active_uq`（[dispatch.go:35-38](../internal/store/postgres/dispatch.go)）。不死锁的边界：SKIP LOCKED 消除了对已锁行的等待，且这两条事务路径锁顺序一致——`ApplyResult` 先锁 attempts 行再 `FOR UPDATE OF e` 锁 execution（[result.go:57-78](../internal/store/postgres/result.go)），回收也是先 attempts（`expired`）再 executions（[reclaim.go:26-63](../internal/store/postgres/reclaim.go)）；PostgreSQL 仍可能因其他并发报 `40P01`，应用循环下一轮重试。
- **追问与加分点**：4 goroutine 并发 `MaterializeBatch(50)` 处理 1000 条，`claimed=1000, created=1000, duplicates=0`（[store_test.go:47-137](../test/integration/store_test.go)）；`TestSchedulerFailover` 切主全程每 20ms 轮询活跃 attempt 越界，违例为 0（[e2e_test.go:427-443](../test/integration/e2e_test.go)）；`ClaimForDispatch` 插入 attempt 撞唯一索引（23505）会让整批事务回滚；PostgreSQL 检测到真死锁会以 `40P01` 回滚一侧，循环下一轮重试；默认隔离级别是 READ COMMITTED（`pool.Begin` 未指定选项，[store.go:34-44](../internal/store/postgres/store.go)）。
- **陷阱**：不要说「绝对不会死锁」；准确说是「当前锁顺序一致 + SKIP LOCKED 消除主要等待，极端死锁由 PG 检测回滚并重试」。

### [P1] A3. 单条 CTE 回收怎么讲（三句话 + 易错点）？
- **一句话回答**：`ReclaimExpired` 用一条带 4 个 CTE 的 SQL 完成「选中过期 attempt → 关闭 attempt → 决定 execution 重试或失败并算退避 → 写两条审计 → 返回结果」，一条语句即一个原子事务、一次 DB 往返（[reclaim.go:18-78](../internal/store/postgres/reclaim.go)）。
- **展开**：完整 SQL 与逐句走读见 [03 数据模型与正确性不变量](03-data-model-correctness.md) §5.6（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)），这里只记能脱口而出的三句话：
  1. `expired`：按 `status='pending_ack' AND ack_deadline <= now()` 或 `status='running' AND exec_deadline <= now()` 选过期 attempt，`ORDER BY fence_token LIMIT $1 FOR UPDATE SKIP LOCKED`（批大小默认 `TICK_RECOVERY_BATCH=100`）。
  2. `closed_attempts` + `decided`：先把 attempt 关闭为 `ack_timeout`/`exec_timeout`（只有 `exec_timeout` 计算 `duration_ms = now - ack_at`），再按 `attempt_count >= max_attempts` 把 execution 置 `failed` 或回到 `pending`，并用 SQL 计算等抖动退避（指数 `attempt_count-1`）；`decided` 带 `AND x.status='running'` 防误改。
  3. `audited`：对每个 `decided` 行用 `CROSS JOIN LATERAL (VALUES ...)` 写两条审计（`attempt.<timeout_kind>` 与 `execution.failed`/`execution.retry_scheduled`）；`audited` 没有被外层引用，但 PostgreSQL 保证数据修改 CTE 会执行一次。
- **追问与加分点**：为什么能一条 SQL——数据修改 CTE 在同一个语句、同一个事务、同一个快照里按顺序执行，Go 侧只收外层 `SELECT` 的 `(execution_id, status, timeout_kind)`（[reclaim.go:78-103](../internal/store/postgres/reclaim.go)）；命中部分索引 `attempts_reclaim_ack_idx`/`attempts_reclaim_exec_idx`（[0001_init.up.sql:91-92](../internal/store/migrations/0001_init.up.sql)）；Go 统计满足 `AckTimeouts+ExecTimeouts == Retried+Failed`（[reclaim.go:85-103](../internal/store/postgres/reclaim.go)），重复调用无过期项是 no-op（[store_test.go:418-421](../test/integration/store_test.go)）；代价是退避公式在 Go（[backoff.go:15-33](../internal/backoff/backoff.go)）和 SQL 两处维护。
- **陷阱**：退避指数是 `attempt_count - 1`，而 `attempt_count` 就是刚过期 attempt 的序号：第 1 次 attempt 超时后延迟在 `[base/2, base)`；`duration_ms` 只有 `exec_timeout` 有值，`ack_timeout` 为 NULL；`audited` 未被外层引用仍会执行，不要答「不执行所以没写审计」。

### [P0] A4. MVCC 与 READ COMMITTED 下，这条 UPDATE 的条件为什么安全？
- **一句话回答**：READ COMMITTED 下 UPDATE 遇到被并发事务锁住的行会等待，对方提交后用最新版本重查 WHERE，不满足就跳过该行；所以 `WHERE fence_token=$1 AND status='running'` 在回收先提交时命中 0 行，不会覆盖回收结果。
- **展开**：MVCC（多版本并发控制）让读写互不阻塞，每行有多个版本；READ COMMITTED（读已提交，PostgreSQL 默认隔离级别）下每条语句取语句开始时的快照。`ApplyResult` 第一条 SQL 是 `UPDATE attempts SET ... WHERE fence_token = $1 AND status = 'running' RETURNING execution_id, attempt_no, worker_id`（[result.go:57-60](../internal/store/postgres/result.go)）。回收事务已把 `status` 改成 `exec_timeout` 时，UPDATE 阻塞解除后重评条件不成立 → 跳过 → `pgx.ErrNoRows` → 返回 `Applied=false, nil`（[result.go:63-66](../internal/store/postgres/result.go)），Dispatcher 计 `StaleResults.Inc()` 并返回（[dispatcher.go:254-258](../internal/dispatcher/dispatcher.go)）。若结果事务先拿到行锁，回收的 `SKIP LOCKED` 跳过该行。在 REPEATABLE READ 下并发更新会报序列化失败 `40001`（需重试），本项目依赖默认 READ COMMITTED 且没有重试逻辑。
- **追问与加分点**：`Applied=false` 是正常业务分支（栅栏拒绝），不是错误；旧 attempt 在第二次 attempt 已运行时迟到成功被拒（[store_test.go:507-513](../test/integration/store_test.go)），未知/未来 fence 被拒（[store_test.go:455-461](../test/integration/store_test.go)）；回收与结果同时发生时谁先拿到 attempts 行锁谁赢——结果即使晚于 `exec_deadline`，只要在回收之前先锁到行仍会被接受，deadline 是回收扫描判定线而非硬截止。
- **陷阱**：不要说「READ COMMITTED 保证读到的总是最新数据」——它保证每条语句新快照；安全来自「条件写在 UPDATE 里 + 行锁 + 提交后重查」。

### [P0] A5. fence 校验为什么用 UPDATE ... WHERE fence_token，而不是先 SELECT 再 UPDATE？
- **一句话回答**：先 SELECT 再 UPDATE 是两步，中间可能被回收插队，导致过期结果覆盖新状态（TOCTOU）；把 `fence_token` 和 `status` 条件写进 UPDATE 这一条语句里，判断与修改原子完成，还能用 `RETURNING` 拿到后续字段。
- **展开**：TOCTOU（检查时与使用时不一致）：`SELECT status` 看到 `running` 后，回收提交把 attempt 改成 `exec_timeout`，再执行不带状态条件的 `UPDATE ... WHERE fence_token=$1` 就会把终态 attempt 改回 `succeeded`。本项目写法 [result.go:57-62](../internal/store/postgres/result.go)：`UPDATE attempts SET ... WHERE fence_token = $1 AND status = 'running' RETURNING execution_id, attempt_no, worker_id`；`MarkAcked` 同构 `WHERE fence_token=$1 AND status='pending_ack'`（[dispatch.go:156-159](../internal/store/postgres/dispatch.go)）。`fence_token` 是 attempts 表的 `GENERATED ALWAYS AS IDENTITY` 主键（[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)）：单库内唯一、通常递增（允许跳号；跨库/异步切换主库后不可比）。它不是经典 fencing token 协议里「资源端比较 `token > last_token`」的写法——SQL 里没有 `fence_token >` 比较；旧结果被拒是因为该 attempt 已离开活跃态（被回收/被终态化）或 token 不匹配。也不能栅栏外部 HTTP 副作用。
- **追问与加分点**：`MarkAcked` 返回 `applied=false` 时 Dispatcher 记 `StaleResults`、打日志「ack fenced out」并返回（[dispatcher.go:223-227](../internal/dispatcher/dispatcher.go)）；Worker 回传的 `Result.fence_token` 不被校验，Dispatcher 用本地 `it.FenceToken`（[dispatcher.go:240-248](../internal/dispatcher/dispatcher.go)），不信任回传值；同一结果重放也被拒（[store_test.go:529-535](../test/integration/store_test.go)）。
- **陷阱**：被问「fencing token 是不是单调编号比较大小」：答不是，这里靠「attempt 唯一标识 + 状态条件」条件更新，不比较大小；单库 IDENTITY 保证每次尝试编号唯一、通常递增，但允许跳号，也不能栅栏外部 HTTP 副作用。

### [P0] A6. 幂等唯一索引在并发插入时怎么表现（ON CONFLICT / 23505）？
- **一句话回答**：schedule 创建用 `ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`，冲突时拿不到 `RETURNING` 行，再按 key 查已有行返回 `replayed=true`；物化插入 execution 用不带目标的 `ON CONFLICT DO NOTHING`，冲突计入 `Duplicates`；不带 `ON CONFLICT` 的直接重复插入会抛 SQLSTATE `23505`（unique_violation）。
- **展开**：[schedules.go:94-100](../internal/store/postgres/schedules.go) 的 `INSERT ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING RETURNING ...`；空 key 归一化为 NULL（[schedules.go:90-92](../internal/store/postgres/schedules.go)），不进部分索引，所以不传 key 每次都是新行。并发时序：事务 A 插入未提交；B 撞到 A 的未提交索引项会等待；A 提交后 B 的 `DO NOTHING` 返回 0 行，随后 `GetScheduleByIdempotencyKey`（另一条自动提交 SELECT）看到 A 的行并返回 `replayed=true`；A 回滚则 B 正常插入。API 据此返回 200 + `Idempotent-Replayed: true`（[api.go:105-116](../internal/api/api.go)），首次返回 201。`CreateSchedule` 无显式事务（[schedules.go:102-118](../internal/store/postgres/schedules.go)）。物化 `INSERT INTO executions ... ON CONFLICT DO NOTHING`，`RowsAffected()==1` → `Created++`，否则 `Duplicates++`（[materialize.go:88-99](../internal/store/postgres/materialize.go)），同时覆盖 `UNIQUE (schedule_id, scheduled_at)` 与 `executions_idem_key_uq`。
- **追问与加分点**：直接 SQL 重复插 key 报 `23505`、约束名 `executions_idem_key_uq`（[store_test.go:192-199](../test/integration/store_test.go)）；once 重放只产生 1 条 execution，cron 带 key 两轮产生 2 条（[store_test.go:139-190](../test/integration/store_test.go)）；`ON CONFLICT` 的推断必须匹配部分唯一索引谓词；同 key 不同 body 会静默返回旧任务（[e2e_test.go:169-179](../test/integration/e2e_test.go)），生产建议存请求指纹不一致返回 409。
- **陷阱**：`23505` 不是所有幂等冲突的唯一表现：schedule/execution 插入都有 `ON CONFLICT DO NOTHING` 兜底，只有未兜底的插入（测试或未来新路径）或 `ClaimForDispatch` 撞 `attempts_one_active_uq` 才会冒 23505（并回滚整批）。

### [P0] A7. attempts 的 CHECK 约束有哪些，防什么脏数据？
- **一句话回答**：attempts 表共 8 条 CHECK（3 条字段级 + 5 条状态-时间对应）加 2 个唯一约束，把「状态与时间字段的对应关系」钉死：`pending_ack` 没有 `ack_at`/`exec_deadline`，`running` 必须有二者，终态必须有 `finished_at`，deadline 必须晚于基准时间，防止状态机和带时间戳的脏数据进表。
- **展开**（[0001_init.up.sql:65-90](../internal/store/migrations/0001_init.up.sql)）：

| 约束（行号） | 类型 | 防什么脏数据 |
|---|---|---|
| `attempt_no >= 1`（68）；`status IN (6 值)`（69-70）；`duration_ms IS NULL OR duration_ms >= 0`（79） | 字段级 CHECK（3 条） | 第 0 次尝试、未知状态、负耗时 |
| `UNIQUE (execution_id, attempt_no)`（80） | 唯一约束 | 同一 execution 的重复 attempt 编号 |
| `ack_deadline > dispatched_at`（81） | 状态-时间 CHECK（5 条之一） | 派发即过期（如 `ack_timeout<=0`） |
| `(status IN ('pending_ack','ack_timeout')) = (ack_at IS NULL)`（82） | 状态-时间 CHECK | 没收到 ACK 却有 `ack_at`，或已 ACK 回退 |
| `(status IN ('running','succeeded','failed','exec_timeout')) = (exec_deadline IS NOT NULL)`（83） | 状态-时间 CHECK | 未 ACK 就带执行截止时间 |
| `exec_deadline IS NULL OR ack_at IS NULL OR exec_deadline > ack_at`（84） | 状态-时间 CHECK | 执行超时为 0/负 |
| `(status IN ('succeeded','failed','ack_timeout','exec_timeout')) = (finished_at IS NOT NULL)`（85） | 状态-时间 CHECK | 终态缺结束时间、非终态有结束时间 |

- **追问与加分点**：活跃态 `pending_ack/running`、终态 `succeeded/failed/ack_timeout/exec_timeout`；各 UPDATE 都要求活跃态，所以终态不可变；`TestDatabaseConstraints` 验证非法行报 `23514`（[store_test.go:238-256](../test/integration/store_test.go)）；API 层校验业务范围（`max_attempts` 1..100、`timeout_ms<=86400000`），DB CHECK 只做结构性兜底；`executions` 也有同类约束（[0001_init.up.sql:55-57](../internal/store/migrations/0001_init.up.sql)）。
- **陷阱**：`executions.next_attempt_at` 没有被约束要求终态为空——`ApplyResult` 终态失败不清空它（[result.go:133-135](../internal/store/postgres/result.go)），只有 `ReclaimExpired` 终结时置 NULL（[reclaim.go:50](../internal/store/postgres/reclaim.go)）。

### [P1] A8. 索引设计：关键索引、对应查询，有没有多余索引？
- **一句话回答**：索引按四类热查询建——物化拿到期 schedule、派发拿到期 pending execution、回收拿过期 attempt、按 execution 查审计与 attempt，部分索引谓词与查询 WHERE 对齐；`executions_schedule_idx` 与唯一约束 `(schedule_id, scheduled_at)` 前缀重复，可视为冗余候选；`ListExecutions` 的 status 过滤没有索引。
- **展开**：

| 索引 | 定义 | 服务的查询 |
|---|---|---|
| `schedules_due_idx` | `(next_run_at) WHERE status='active'` | 物化 `WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at, id`（[materialize.go:41-46](../internal/store/postgres/materialize.go)） |
| `schedules_idem_key_uq` / `executions_idem_key_uq` | UNIQUE `(idempotency_key) WHERE idempotency_key IS NOT NULL` | 创建 `ON CONFLICT` 推断、按 key 回查、once 幂等（[schedules.go:94-133](../internal/store/postgres/schedules.go)、[materialize.go:78-91](../internal/store/postgres/materialize.go)） |
| `executions_dispatch_idx` | `(next_attempt_at) WHERE status='pending'` | 认领（[dispatch.go:45-53](../internal/store/postgres/dispatch.go)） |
| `executions_schedule_idx` | `(schedule_id, scheduled_at DESC)` | 与 `UNIQUE (schedule_id, scheduled_at)` 前缀相同；`ListExecutions` 实际按 `id DESC` 排序（[queries.go:80-85](../internal/store/postgres/queries.go)），当前查询用不上 |
| `attempts_one_active_uq` | UNIQUE `(execution_id) WHERE status IN ('pending_ack','running')` | 不变量约束 |
| `attempts_reclaim_ack_idx` / `attempts_reclaim_exec_idx` | `(ack_deadline) WHERE status='pending_ack'` / `(exec_deadline) WHERE status='running'` | 回收 `expired` CTE（[reclaim.go:26-35](../internal/store/postgres/reclaim.go)） |
| `attempts_execution_idx` | `(execution_id, fence_token)` | `GetExecution` 的 `ORDER BY fence_token`（[queries.go:49](../internal/store/postgres/queries.go)）；改按 `attempt_no` 排序可复用 `UNIQUE (execution_id, attempt_no)` |
| `audit_events_execution_idx` | `(execution_id, id)` | `ListAudit`（[queries.go:107-108](../internal/store/postgres/queries.go)） |

- **追问与加分点**：部分索引谓词必须匹配查询才行；唯一约束自动建索引，看前缀和排序方向判断冗余（B-tree 可反向扫）；缺口：`ListExecutions` 按 `status`/`schedule_id` 过滤无复合索引，`Stats` 的 `count(*)` 在大表上是热点，`executions_dispatch_idx` 不含排序列 `id`；改进是 keyset 分页 + `(schedule_id, id DESC)`/`(status, id DESC)` 索引。
- **陷阱**：每个索引都拖慢 INSERT（executions 一次插入维护 PK、唯一约束和两个部分索引），改索引需重测物化 P99。

### [P0] A9. 事务边界为什么这么切？审计写在事务里还是事务外？
- **一句话回答**：凡「一次业务决策要同时改多行/多表」就进一个 `withTx` 事务（物化整批、认领整批、Ack、结果写入），单条 SQL 天然原子的不开显式事务（pause/cancel、回收 CTE）；审计写在**同一个事务里**，与状态变更同生共死。
- **展开**：`MaterializeBatch` 整批一个事务（[materialize.go:40-103](../internal/store/postgres/materialize.go)），`SELECT FOR UPDATE` 锁 + 推进 schedule + 插 execution 原子，任一 `plan` 出错整批回滚；`ClaimForDispatch` 整批一个事务（[dispatch.go:44-141](../internal/store/postgres/dispatch.go)），选 Worker 失败返回 `ErrNoWorker` 整批回滚，不会卡在 `running` 无 attempt；`MarkAcked`（[dispatch.go:153-175](../internal/store/postgres/dispatch.go)）与 `ApplyResult`（[result.go:40-148](../internal/store/postgres/result.go)）各一个事务；`CreateSchedule`/pause/cancel/查询是单条语句自动提交；回收是单条 CTE 语句（隐式事务）。审计：`insertAudit` 的参数类型就是 `pgx.Tx`（[audit.go:10](../internal/store/postgres/audit.go)），编译期就不能在事务外调；回收的审计是 CTE 的一部分（[reclaim.go:64-77](../internal/store/postgres/reclaim.go)）。原因：不变量 `terminal_attempt_missing_audit` 要求每个终态 attempt 都有同 `fence_token` 的终态审计行（[verify-invariants.sql:28-35](../hack/drills/verify-invariants.sql)），事务外写会在崩溃窗口破坏它。
- **追问与加分点**：代价是整批事务锁持有时间长、回滚成本高、坏数据 `plan` 出错会毒化整批；审计写失败会回滚业务状态（一致性优先，未用 outbox）；`withTx` 的 `defer tx.Rollback(ctx)` 在 ctx 已取消时可能回滚失败（连接被丢弃）。
- **陷阱**：审计不是「异步写到日志/队列」——是同步写 `audit_events` 表且在同一事务；日志（slog）是另一套非事务记录。

### [P1] A10. 数据量大了，执行记录怎么归档/分页？
- **一句话回答**：现状是**没有**分页游标、没有归档、没有分区，只有 `GET /v1/executions` 的 `schedule_id/status/limit`（上限 500）按 `id DESC LIMIT`，审计固定 `LIMIT 500`；改进方向是 keyset 分页、按时间分区 + 保留窗口、终态归档与统计解耦。
- **展开**：现状：`ListExecutions` 是 `ORDER BY id DESC LIMIT`，无 offset/cursor，`limit<=0||>500` 回落 100（[queries.go:66-100](../internal/store/postgres/queries.go)、[api.go:291-320](../internal/api/api.go)）；`ListAudit` 固定 500、`ORDER BY id ASC`（[api.go:328](../internal/api/api.go)、[queries.go:103-108](../internal/store/postgres/queries.go)），不存在的 execution 返回空数组 200；4 张表都没有清理/分区/TTL，业务代码无 `DELETE`；一次成功的单 attempt execution 留下 1 行 execution、1 行 attempt、4 行 audit。
- **追问与加分点（改进思路，均未实现）**：keyset pagination（键集分页）用 `id < $before ORDER BY id DESC LIMIT $n`，走 PK、不随页码变慢，审计可加 `after_id`；按 `created_at` 范围分区（月/周），`audit_events` 跟随分区，旧分区 `DETACH` 导出对象存储后 `DROP`，避免大 DELETE 与 vacuum 压力；注意外键先导出子表再删父表；`Stats` 改增量计数；规模感可按实测 2,076.69 exec/s 外推量级（仅示意）。
- **陷阱**：不要讲成已实现；被追问代码位置时如实说「当前没有，这是演进建议」，并说明不用 `OFFSET` 的原因（深翻页慢、并发写入时漏行重行）。

### [P1] A11. PostgreSQL 同步复制与切主数据存活（演练 04 实测）？
- **一句话回答**：演练 04 在流复制建立后**手工**开启同步复制（`synchronous_commit=on`、`synchronous_standby_names='*'`），确认 `sync_state=sync` 后停主库并 `pg_promote(wait => true)`；实测切换 8.313s、停机后 10.131s 恢复产出成功执行、failed=0，故障时刻 6 条已提交 execution 在备库完整存在。注意这是「同步提交 + 确认同步备库 + 手工提升那个同步备库」这一演练配置下的结果，不是代码保证，也不是自动 failover。
- **展开**（证据 [timeline.log](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/timeline.log)、[summary.md](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md)）：① 前置 `ALTER SYSTEM SET synchronous_commit='on'`、`synchronous_standby_names='*'`、`pg_reload_conf()`，轮询 `pg_stat_replication.sync_state` 到 `sync`（[replication_before.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/replication_before.txt)：`streaming|sync|1`）；② `docker compose stop -t 5 postgres-primary`，`SELECT pg_promote(wait => true)`；③ 应用侧靠 pgx 多主机 DSN 自动重连，无需人工操作；④ 结果：切换（停主库→备库可写）8.313s；停机后 10.131s 恢复成功执行（exec id 34、35）；故障时刻从 replica 读 total/succeeded=6/6、failed=0；07:46:55 快照 12/12、failed=0、in-flight=0；4 项不变量全 0；Scheduler 全程 `scheduler-a` 未切主。
- **追问与加分点**：在本演练配置下（主库提交等列出的同步备库确认、确认 `sync_state=sync`、手工提升同步备库），已提交事务在备库存在、切主不回退；代价是提交延迟与备库慢拖累主库，且同步备库不可用/配置被会话覆盖/提升的是异步备库时都不能承诺不丢；8.313s 含 `docker stop -t 5` 优雅关停等待与轮询开销（replica 日志 `received promote request`→`ready` 约 0.986s），不要说成 PG 切换本身耗时；12/12 是快照（cron `@every 1s` 仍在跑，其他证据文件采集时刻更晚）；恢复后错过的 cron tick 按 misfire=skip 跳过（先补出积压的 `scheduled_at=07:46:43` 与 `07:46:50`，随后 52 起继续，51 也被跳过）；同步复制不消除客户端重复，系统仍是 at-least-once。
- **陷阱**：不要说「代码保证切主不丢数据」或「生产已是同步复制」：同步复制是演练脚本运行时开启，compose 默认异步（[docker-compose.yml:88-90](../deploy/compose/docker-compose.yml)），K8s 清单没有 PG 配置；这是手工注入而非自动 failover。

### [P1] A12. pgx 多主机 DSN 的 target_session_attrs 与 connect_timeout=3 踩坑？
- **一句话回答**：多主机 DSN 让 pgx 按序尝试主机，`target_session_attrs=read-write` 要求只连可写节点（只读备库被拒），`connect_timeout=3` 限制单主机连接等待，避免主库已停时卡在很长的 TCP 超时上不切备库；两者缺一，切主后应用都不能自动恢复。
- **展开**：compose 三个 DSN 都是 `postgres://tick:tick@postgres-primary:5432,postgres-replica:5432/tick?sslmode=disable&target_session_attrs=read-write&connect_timeout=3`（[docker-compose.yml:145,157,182](../deploy/compose/docker-compose.yml)）。演练 04 日志中备库提升前一直报 `ValidateConnect failed: read only connection`，提升后同一 DSN 自动连上（[scheduler_logs.txt:18](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/scheduler_logs.txt)）；停库日志 07:46:42.943 后约 2.8s（07:46:45.743）出现 `dial error: timeout: context deadline exceeded`，随后是 `lookup postgres-primary: no such host`，失败循环快速返回。README/SKELETON 记载「未设 `connect_timeout` 时连已停主库等约 2 分钟 TCP 超时」，这是文档叙述、无修复前历史日志可复核；可复核的是当前 DSN 参数与演练 04 的 2.8s 级 dial timeout、10.131s 恢复。
- **追问与加分点**：只多主机不带 `target_session_attrs` 可能连只读备库写失败；只带属性不带多主机切主后备库地址不在列表里；应用恢复期不崩溃因为物化/派发/回收都是「出错记 WARN 等下一轮」（[materializer.go:96-104](../internal/materializer/materializer.go)、[dispatcher.go:116-131](../internal/dispatcher/dispatcher.go)、[reclaimer.go:47-49](../internal/reclaimer/reclaimer.go)），演练 04 共 45 条 WARN；K8s [secret.yaml:12](../deploy/kustomize/base/secret.yaml) 已于 2026-12-28 修正为多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位 DSN（原为单主机且无 `target_session_attrs`）；仍是 `CHANGE_ME` 占位值、未在真实集群验证，生产必须替换为真实主机/凭据。
- **陷阱**：切主不是代码实现的，代码只配了 DSN 参数，重试依赖 pgx 多主机逻辑与各循环重试；不要把「2 分钟」说成自己实测。

### [P1] A13. 迁移 Job 用 advisory lock 怎么保证多副本安全？
- **一句话回答**：`Migrate` 先从连接池独占一条连接，执行 `SELECT pg_advisory_lock(0x7469636b)` 拿会话级咨询锁（advisory lock，应用自定义 64 位 key 的 PostgreSQL 锁）并持有到迁移结束，并发迁移者阻塞在同一 key 上；拿到锁后查 `schema_migrations` 跳过已应用版本，每个文件在事务内执行 SQL 并插入版本记录，最后解锁。
- **展开**：

```go
// internal/store/migrate.go:19,27-38（节选，保留错误检查，省略日志与部分错误上下文）
const migrationLockID int64 = 0x7469636b // "tick"
conn, err := pool.Acquire(ctx)
if err != nil { return fmt.Errorf("acquire connection: %w", err) }
defer conn.Release()
if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
    return fmt.Errorf("acquire migration lock: %w", err)
}
defer func() { _, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLockID) }()
```

  锁是会话级的，必须同连接加锁/解锁，连接断开自动释放；解锁用 `context.Background()` 防传入 ctx 已取消。锁内流程：`CREATE TABLE IF NOT EXISTS schema_migrations`（[migrate.go:40-45](../internal/store/migrate.go)）→ `fs.Glob("*.up.sql")` 按文件名排序（[migrate.go:47-51](../internal/store/migrate.go)）→ 已应用跳过 → 每个文件各自 `conn.Begin` → `tx.Exec(整份 SQL)` → 同事务 `INSERT INTO schema_migrations` → `Commit`，失败回滚（[migrate.go:53-82](../internal/store/migrate.go)），PostgreSQL DDL 可事务回滚；文件之间不是一个事务，`CREATE TABLE schema_migrations` 与 advisory lock 在事务外。部署侧迁移 Job `tick-migrate` 是 Argo CD `PreSync` hook、`sync-wave: -5`、`backoffLimit: 3`、`TICK_MIGRATE_TIMEOUT=120s`（[migration-job.yaml:5-40](../deploy/kustomize/base/migration-job.yaml)），`cmd/migrate` 在超时内每 500ms 重试连库后调 `store.Migrate`。
- **追问与加分点**：为什么不用 `pg_advisory_xact_lock`——每个迁移文件各开事务，而「查版本→执行→记录」跨多个事务需会话级串行；局限：无 checksum、无 dirty 状态、无 down 执行入口（`0001_init.down.sql` 被 embed 但只 glob `*.up.sql`）、无锁等待超时（靠 `cmd/migrate` 整体 timeout 取消）；不是 golang-migrate，是自研 ~60 行 runner；`migrations` 用 `//go:embed *.sql` 编进二进制（[embed.go:8-9](../internal/store/migrations/embed.go)）。
- **陷阱**：事务只保证单个迁移文件的原子性，跨副本串行化靠 advisory lock；不要声称有版本号校验或自动 down。

### [P1] A14. 为什么选 PostgreSQL 而不是 MySQL？项目直接依赖了 PG 的哪些特性？
- **一句话回答**：不是「MySQL 做不了定时任务」，而是项目把正确性压在 PostgreSQL 的几项能力上：部分唯一索引、数据修改 CTE、`RETURNING`、`GENERATED ALWAYS AS IDENTITY`、`FOR UPDATE SKIP LOCKED`、READ COMMITTED 下的 UPDATE 重查、`jsonb`、`TIMESTAMPTZ`、advisory lock；MySQL 8 也有 `SKIP LOCKED`、CTE、窗口函数和 JSON，选型要按依赖点讲，不能把 MySQL 说成一无是处。
- **展开**：

| 项目依赖的 PG 特性 | 项目里用在哪 | MySQL 8 对照 |
|---|---|---|
| 部分唯一索引（partial unique index，只对满足 WHERE 的行建唯一索引） | `schedules_idem_key_uq`、`executions_idem_key_uq`、`attempts_one_active_uq`（[0001_init.up.sql:39-40,60-61,89-90](../internal/store/migrations/0001_init.up.sql)） | MySQL 8 没有部分索引；只能用生成列 + 唯一索引（或函数索引）模拟，语义和可读性都绕 |
| 数据修改 CTE（data-modifying CTE，`WITH` 里直接包 UPDATE/INSERT） | `ReclaimExpired` 一条语句串起关闭 attempt、推进 execution、写两条审计（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)） | MySQL 8 的 CTE 不能像 PG 一样把多步数据修改串成一条语句；要拆多条 SQL 或存储过程 |
| `RETURNING` | 认领时 `INSERT attempts ... RETURNING fence_token`（[dispatch.go:106-110](../internal/store/postgres/dispatch.go)）、结果路径 `UPDATE attempts ... RETURNING ...`（[result.go:57-62](../internal/store/postgres/result.go)） | MySQL 8 不支持 DML 的 `RETURNING`；要再查一次或依赖 `LAST_INSERT_ID()` |
| `FOR UPDATE SKIP LOCKED` | 物化、认领、回收三处（[materialize.go:41-46](../internal/store/postgres/materialize.go)、[dispatch.go:45-52](../internal/store/postgres/dispatch.go)、[reclaim.go:26-34](../internal/store/postgres/reclaim.go)） | MySQL 8.0+ 也支持 `SKIP LOCKED`，不是 PG 独有 |
| `GENERATED ALWAYS AS IDENTITY` | 各表主键与 `fence_token`（[0001_init.up.sql:10,43,66](../internal/store/migrations/0001_init.up.sql)） | MySQL 用 `AUTO_INCREMENT`，语义相近 |
| `JSONB` / `TIMESTAMPTZ` | `callback_headers`/`callback_body`、审计 `detail` 是 JSONB（[0001_init.up.sql:22-23,102](../internal/store/migrations/0001_init.up.sql)）；时间列带时区 | MySQL 是 JSON 类型；`TIMESTAMP`/`DATETIME` 的时区与范围语义不同，迁移要逐列核对 |
| 会话级 advisory lock | 迁移 Job 串行化（[migrate.go:33-38](../internal/store/migrate.go)） | MySQL 用 `GET_LOCK`/`RELEASE_LOCK` 命名锁，做法类似但 API 不同 |
| READ COMMITTED 下 UPDATE 等锁后重查 WHERE | `ApplyResult` 的条件更新与回收竞争时靠它判定 stale（[result.go:57-67](../internal/store/postgres/result.go)、A4） | InnoDB 默认 REPEATABLE READ；MVCC + 当前读/间隙锁的语义不同，迁过去要重新验证并发行为 |

- **追问与加分点**：如果面试官追问「MySQL 能不能做」——能，但要改实现：用生成列唯一索引模拟部分唯一索引，回收拆成事务内多条语句（失去 PG 单条数据修改 CTE 的原子简洁），迁移锁换成 `GET_LOCK`；MySQL 8 也有 `SKIP LOCKED`、CTE、窗口函数，选型取舍不是「MySQL 不能调度」。项目没有做 PG/MySQL 基准对比，不要编「PG 比 MySQL 快 N 倍」。
- **陷阱**：不要把「本项目用 PostgreSQL」说成「MySQL 做不到」；也要诚实说 `pool.Begin` 未指定隔离级别，项目依赖的是 PG 默认的 READ COMMITTED（[store.go:34-44](../internal/store/postgres/store.go)）。

### [P1] A15. InnoDB 索引、最左前缀、覆盖索引与 EXPLAIN 怎么看？
- **一句话回答**：InnoDB 表按主键聚簇存储（聚簇索引），二级索引叶子存主键值，查非索引列就要回表；联合索引按最左前缀匹配，范围条件之后的列通常不能再用于索引定位；`EXPLAIN` 重点看 `type`/`key`/`rows`/`Extra`，能走覆盖索引最好（`Extra: Using index`）。
- **展开**：
  1. **聚簇索引与回表**：InnoDB 主键索引的叶子就是整行数据；二级索引叶子是「索引列 + 主键」，所以通过二级索引查其他列要再按主键查一次聚簇索引（回表）。如果查询列都在二级索引里（含主键），就是覆盖索引（covering index），不回表。InnoDB 二级索引天然带主键值。PG 是堆表 + 索引指向行位置（tid），不是聚簇索引（除非 CLUSTER），但有 Index Only Scan（可见性映射满足时）。
  2. **最左前缀**：联合索引 `(a, b, c)` 可支持 `a=?`、`a=? AND b=?`、`a=? AND b=? AND c=?`；`a=? AND b>? AND c=?` 中 `c` 不能继续缩小索引扫描范围（可被索引条件下推送 ICP 做过滤，但范围仍由 `a,b` 决定）；不写 `a` 直接从 `b` 查通常用不上该索引。`ORDER BY` 也遵循同样顺序：`WHERE a=? ORDER BY b` 可利用索引顺序，`WHERE b=? ORDER BY c` 不行。
  3. **常见索引失效/低效场景**：对列做函数或运算（`WHERE date(created_at)=...`）、隐式类型转换（字符串列传数字）、前导 `%` 的 `LIKE`、`OR` 把有索引和无索引列混在一起、`!=`/`NOT IN` 在某些选择性下退化、联合索引不从最左列开始、列选择性太差、统计信息过期；不一定是「绝对不走」，要看优化器成本。
  4. **EXPLAIN 看什么**：MySQL 的 `type` 常见取值从好到差大致是 `const` > `eq_ref` > `ref` > `range` > `index`（全索引扫描）> `ALL`（全表扫描）；`key` 是实际选的索引，`rows` 是预估扫描行数，`Extra` 里 `Using index` 表示覆盖索引、`Using filesort` 表示额外排序、`Using temporary` 表示临时表；MySQL 8 可用 `EXPLAIN ANALYZE` 看实际耗时与行数。PG 用 `EXPLAIN (ANALYZE, BUFFERS)`，关注 Seq Scan / Index Scan / Index Only Scan / Bitmap Heap Scan、估行 vs 实际行、Buffers。
  5. **排序与深分页**：索引顺序能消除 `filesort`；`LIMIT offset, n` 的深分页会扫描并丢弃前面 `offset` 行（以及回表/生成大量临时结果），越翻越慢。改进是 keyset pagination（键集分页）：`WHERE (sort_col, id) < ($last_sort, $last_id) ORDER BY sort_col DESC, id DESC LIMIT $n`；MySQL 常见还有「延迟关联」（先用覆盖索引查出主键再 join 回表）。本项目当前 `ListExecutions` 是 `ORDER BY id DESC LIMIT`，无 cursor（[queries.go:66-100](../internal/store/postgres/queries.go)），A10 已列改进方向。
- **结合本项目**（按 DDL 推演，仓库没有 EXPLAIN 输出，不能当实测）：

| 索引 | 可服务的查询形态 | 结论 |
|---|---|---|
| `executions_schedule_idx (schedule_id, scheduled_at DESC)` | `WHERE schedule_id=$1 ORDER BY scheduled_at DESC LIMIT n` | 当前 `ListExecutions` 实际按 `id DESC` 排序，所以这个索引当前用不上（见 A8） |
| `attempts_execution_idx (execution_id, fence_token)` | `GetExecution` 的 `WHERE execution_id=$1 ORDER BY fence_token`（[queries.go:49](../internal/store/postgres/queries.go)） | 可走索引；若改按 `attempt_no` 排序可复用唯一约束索引 |
| `executions_dispatch_idx (next_attempt_at) WHERE status='pending'` | 认领 `WHERE status='pending' AND next_attempt_at <= now()` | 部分索引匹配谓词；`ORDER BY next_attempt_at, id` 的 `id` 次序还需排序或复合索引 |
| `audit_events_execution_idx (execution_id, id)` | `ListAudit` 的 `WHERE execution_id=$1 ORDER BY id ASC LIMIT n`（[queries.go:107-108](../internal/store/postgres/queries.go)） | 覆盖过滤与排序 |

- **追问与加分点**：面试官问「这条 SQL 会走哪个索引」时，先说「按索引定义推断候选」，再补「有没有真的走要看 `EXPLAIN (ANALYZE, BUFFERS)` 的估算行数、cost 与实际行数；仓库没保留 EXPLAIN，所以我不能报一个具体 `type=ref, rows=123`」。如果让写优化：先看 `WHERE`/`ORDER BY`/`GROUP BY` 与索引列是否匹配，再看选择性、覆盖索引、是否需要部分索引或复合索引。
- **陷阱**：有索引不等于走索引；最左前缀看的是索引定义顺序，不是 SQL 里列写的顺序；覆盖索引在 InnoDB 二级索引里自动带主键；本项目的 `executions_schedule_idx` 当前就是「建了但 ListExecutions 用不上」的例子。

### [P1] A16. 四种隔离级别对比：为什么本项目用 READ COMMITTED + 条件更新？
- **一句话回答**：SQL 标准四种隔离级别按严格程度是 READ UNCOMMITTED（可能脏读）< READ COMMITTED（每条语句新快照，可能不可重复读/幻读）< REPEATABLE READ（同一事务快照一致）< SERIALIZABLE（可串行化）；本项目用 PostgreSQL 默认的 READ COMMITTED，靠「条件 UPDATE 在等锁后重查 WHERE」得到确定结果，而不是靠提高隔离级别。
- **展开**：

| 隔离级别 | 防什么 | 仍可能出现 | 本项目/常见引擎 |
|---|---|---|---|
| READ UNCOMMITTED（读未提交） | 几乎不防 | 脏读、不可重复读、幻读 | PG 实际把 READ UNCOMMITTED 当 READ COMMITTED 处理；InnoDB 的 MVCC 也基本不产生脏读 |
| READ COMMITTED（读已提交） | 脏读 | 同一事务两次读可能不同（不可重复读）、幻读 | **PG 默认**；`withTx` 的 `pool.Begin` 未指定隔离级别，走默认（[store.go:34-44](../internal/store/postgres/store.go)） |
| REPEATABLE READ（可重复读） | 不可重复读；PG 的快照隔离还防幻读（比标准更严格） | 标准允许幻读；PG 下主要是写偏斜；InnoDB 用 MVCC + next-key lock 处理当前读幻读 | MySQL InnoDB 默认 |
| SERIALIZABLE（可串行化） | 脏读、不可重复读、幻读；更强的一致性 | 冲突时报序列化错误需要重试 | PG 用 SSI（可串行化快照隔离）；本项目的 `ApplyResult`/`ReclaimExpired` 没有重试 `40001` 的逻辑 |

- **展开（PG 关键点）**：
  - READ COMMITTED 下每条语句取语句开始时的快照；`SELECT ... FOR UPDATE`、`UPDATE`、`DELETE` 是当前读：遇到被并发事务锁住的行会等待，对方提交后**重读最新版本并重评 WHERE**（A4 的 `ApplyResult` 就依赖这个：回收先提交时 `WHERE fence_token=$1 AND status='running'` 命中 0 行，返回 `Applied=false, nil`，而不是覆盖终态）。
  - 如果升到 PG 的 REPEATABLE READ，事务内快照固定，并发更新同一行会报序列化失败（SQLSTATE `40001`，`could not serialize access due to concurrent update`），需要应用重试；本项目没有这类重试，所以用 RC + 条件更新把冲突变成可判定的「命中 0 行」更简单。
  - `FOR UPDATE SKIP LOCKED` 在当前读下工作，与 RC/RR 的快照读不同；它解决的是领取时的锁等待，不替代条件更新的正确性。
  - MySQL InnoDB 对照：默认 RR；普通 `SELECT` 是快照读，`SELECT ... FOR UPDATE`/`UPDATE`/`DELETE` 是当前读并加 next-key lock（记录锁 + 间隙锁）来防幻读；RC 下通常关闭 gap lock（外键检查/唯一性检查除外）。间隙锁也会带来更多死锁可能，迁到 MySQL 要重新验证并发 UPDATE 和 `SKIP LOCKED` 的行为。
  - SERIALIZABLE 的代价：SSI 需要追踪读写依赖，冲突时中止事务；对高并发领取路径来说重试成本高，而本项目的唯一索引、条件更新、单条 CTE 已经把不变量推到了数据库，不需要最高隔离级别。
- **追问与加分点**：被问「RC 会幻读，为什么还敢用」——要区分「读一致性的幻觉」与「写路径的不变量」：写路径靠唯一索引（`attempts_one_active_uq`、`UNIQUE (schedule_id, scheduled_at)`）、当前读行锁和条件 UPDATE 保证；读路径的 `Stats` 等是近似指标，不承担强一致决策。如果业务读需要事务内一致快照，可以在该查询单独用 REPEATABLE READ 并处理 `40001`，但项目没有实现。
- **陷阱**：不要把「READ COMMITTED」简化成「每次读都是最新数据」——它只是每条语句取新快照，事务内两次读之间可能看到别人提交的变化；也不要说「隔离级别越高越好」。

### [P1] A17. 主从复制、读写分离与“读己之写”？
- **一句话回答**：异步复制主库提交不等备库，主库故障切换可能丢还没复制的事务；半同步/同步复制让主库提交等备库确认，但增加延迟、可用性受备库影响；本项目**没有做读写分离**，所有查询仍走主库，演练 04 用手工同步复制 + 手工 `pg_promote` 验证切换后 6/6 已提交数据仍在备库、10.131s 恢复产出成功执行。
- **展开**：

| 模式 | 主库提交何时返回 | 故障切换的数据风险 | 代价 | 本项目 |
|---|---|---|---|---|
| 异步复制 | 本地 WAL 落盘/提交即返回，不等备库 | 主库故障时未复制的已提交事务可能丢 | 延迟最低 | compose 默认（未开同步配置，[docker-compose.yml:88-90](../deploy/compose/docker-compose.yml)） |
| 半同步（如 MySQL semi-sync） | 等至少一个备库确认收到（不一定 apply） | 比异步小，仍取决于配置/确认级别 | 延迟受最慢确认影响 | 项目是 PG，不适用 |
| 同步复制（PG `synchronous_commit=on` + `synchronous_standby_names`） | 等同步备库确认（本演练 `sync_state=sync`） | 在本演练配置下已提交数据在备库存在 | 提交延迟；同步备库不可用可能阻塞/降级 | 演练 04 脚本运行时手工开启（见 A11） |

- **为什么本项目不做读写分离**：4 张表的读写都围绕调度主链路（物化、认领、回收、结果写入），API 的 `GET /v1/executions`、`/audit`、`readyz` 更像排障/管理读；从库延迟会让「刚创建就查」「刚失败就查审计」读到旧数据，`Stats` 指标也可能滞后；保持单主读写让不变量校验和演练断言简单。多主机 DSN 里的 `target_session_attrs=read-write`（[docker-compose.yml:145,157,182](../deploy/compose/docker-compose.yml)）是为了**故障切换时拒绝只读备库**，不是读写分离——它只把连接打到可写节点，不把读路由到副本。
- **如果要做读写分离**：① 只读副本承接 `GET /executions`、`GET /audit` 等；② 处理 read-your-writes（读己之写）：写后短时间内强制走主库，或按 LSN/GTID 等待副本追上，或对用户会话做 sticky-primary；③ 监控复制延迟，设置回退主库阈值；④ 接受副本的最终一致语义，不让不变量关键查询读副本。
- **追问与加分点**：演练 04 的切换是手工 `pg_promote`，不是自动 failover；生产要 Patroni 之类的组件。K8s 的 base Secret 已于 2026-12-28 修正为多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位 DSN（原为单主机、缺 `target_session_attrs`，[secret.yaml:12](../deploy/kustomize/base/secret.yaml)）；仍是 `CHANGE_ME` 占位、未在真实集群验证，生产必须替换（A12）。如果被问「半同步是不是不丢」——半同步只保证至少一个备库收到/确认，配置、复制延迟和提升哪个备库都影响结果，不能当无条件承诺。
- **陷阱**：不要说「项目已经读写分离/主从负载均衡」；不要把演练 04 的同步复制说成默认配置；不要说「有主从就一定不丢」。

### [P2] A18. 分库分表与连接池：现在需要吗？多大合适？
- **一句话回答**：现在不需要分库分表：单库 + 索引 + 唯一约束是当前正确性模型的基石，50,000 条到期 schedule 的物化基线（24.08s、2,076.69 exec/s，仅物化路径）也没有暴露单库瓶颈；连接池先用 `pgxpool` 默认配置，仓库没有显式设 `MaxConns`/statement timeout，要按「副本数 × 单实例上限 ≤ PG `max_connections` 预算」估算，不能背一个拍脑袋的数字。
- **展开（分库分表）**：
  - **什么时候才考虑**：单表数据量/索引维护/vacuum/写入 QPS/存储接近瓶颈，且索引、归档、分区、读写分离都不够用；不是「到几百万行就必须分」。本项目没有真实流量和容量测试，5 万条物化基线和 4 张演练表不能用来宣布容量上限。
  - **怎么拆（如果将来做）**：按 `schedule_id` 哈希分片，让同一 schedule 的 `executions`、`attempts`、`audit_events` 共置（否则事务和不变量校验跨库）；`schedules` 也按 `schedule_id` 分片。但当前 API 的 `GET /v1/executions/{id}` 只有 execution id（[api.go:40](../internal/api/api.go)），分片后需要路由表或把接口改成带 `schedule_id`。
  - **唯一性与 ID**：`GENERATED ALWAYS AS IDENTITY` 只在单库内唯一，跨分片要雪花/UUID/号段/中心序列；分片内 `UNIQUE (schedule_id, scheduled_at)` 可保留；`Idempotency-Key` 的全局唯一要么按 key 路由到固定分片，要么维护全局去重表。
  - **跨分片查询**：`Stats` 的 `count(*)`、`ListExecutions`、全局 pending 积压、审计列表需要汇总表、异步聚合或 scatter-gather；多 Leader 还要按分片协调；扩容要双写 + 回填 + 校验（和 11 §4.2 的分片演进对应）。
  - **面试说法**：我会先做分区/归档、补索引、显式连接池、压测；只有在单库确实成为瓶颈且分片键选对（`schedule_id`）时才上分片，并接受跨分片查询和全局幂等的复杂度。
- **展开（连接池）**：
  - 代码现状：`pgxpool.New(ctx, cfg.DatabaseURL)`（[cmd/scheduler/main.go:48-52](../cmd/scheduler/main.go)、[cmd/migrate/main.go:39](../cmd/migrate/main.go)）没有用 `ParseConfig` 显式设置 `MaxConns`/`MinConns`/`MaxConnLifetime`/`MaxConnIdleTime`，也没有 statement timeout。`pgxpool` 的默认值取决于库版本和运行环境，面试不要背具体默认数字，要说「仓库未配置，实际以 pgx 版本文档和运行时配置为准」。
  - 并发来源：默认 materializer 4 个 goroutine（各自一批一个事务）、dispatcher 最多 64 个在途（但大部分时间在等 Worker gRPC，不是同时占 DB）、reclaimer 1 个/秒、API 每请求短查询、`registry-watch` 不访问 DB。池要覆盖数据库并发峰值并留余量，但所有实例总和要低于 PostgreSQL 的 `max_connections` 预算；以实例实际 `SHOW max_connections` 为准，还要给超级用户/复制/监控留连接。
  - **估算方法**：`总连接预算 = scheduler 副本数 × 每个 scheduler 的 MaxConns + 迁移 Job + 运维连接`，目标 ≤ `max_connections × 70%~80%`；调整 `DispatchConcurrency` 或副本数时同步复算。单实例池大小可按「同时执行 DB 写入的并发上限 + API 并发」定，压测时看等待时间再调，不要直接按 64 或 CPU 核数拍。
  - **观测与改进**：仓库有 `tick_scheduler_db_tx_seconds{op}` 直方图（[dispatcher.go:115,249](../internal/dispatcher/dispatcher.go)、[materializer.go:127](../internal/materializer/materializer.go)、[reclaimer.go:58](../internal/reclaimer/reclaimer.go)），但没有 pgxpool 的连接使用/等待指标，也没有 statement timeout；改进是显式 `ParseConfig`、配 `MaxConns` 与超时、加池指标（未实现；见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §2.2）。
- **追问与加分点**：被问「为什么选 `schedule_id` 而不是 `execution_id` 做分片键」——因为一次执行的 attempts、审计、重试都围绕同一 schedule，共置可用本地事务保持 `attempts_one_active_uq`、`ReclaimExpired` 单条 CTE 等不变量；按 execution_id 分片会让同一 schedule 的执行、重复物化唯一约束和 Stats 都跨分片。被问「为什么不直接用 UUID」——IDENTITY 简单、连续、单库单调；代价是跨库不可比、分片要另外发号，且异步复制切换后序列边界要验证。
- **陷阱**：不要说「项目已经分库分表」；不要编造 `pgxpool` 的默认连接数或 `max_connections` 的实例值；不要把 5 万条物化基线当成容量规划依据。

---

## B. Go 语言与并发

### [P0] B1. context 如何贯穿（任期 context、请求超时）？
- **一句话回答**：根 context 来自 `signal.NotifyContext`，选主成功后在任期上派生 `termCtx`，四个 Leader 循环共享它，任一取消来源都让所有循环收到同一个取消信号；请求级超时用 `context.WithTimeout` 派生子 context，并在对应边界收紧。
- **展开**：

| 位置 | context / 超时 |
|---|---|
| 进程根 | `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`（[cmd/scheduler/main.go:45-46](../cmd/scheduler/main.go)） |
| 任期 | `termCtx, cancel := context.WithCancel(ctx)`（[election.go:88](../internal/election/election.go)）；取消源：`sess.Done()` 租约丢失、Leader Key watch 收到删除/值被改/取消（[election.go:90-120](../internal/election/election.go)）、父 ctx |
| 四循环 | `runTerm` 把同一 `termCtx` 传给 materializer/reclaimer/dispatcher/registry-watch（[scheduler.go:74-77](../internal/scheduler/scheduler.go)），`wg.Wait()` 全部退出才返回 |
| 单次 gRPC 派发 | `context.WithTimeout(ctx, ackTimeout+timeout+5s)`（[dispatcher.go:192](../internal/dispatcher/dispatcher.go)）是客户端侧上界（晚于 DB deadline、不写数据库）；但它派生自任期 ctx，任期取消或提前返回会取消 gRPC 流并把取消传到 Worker 的 `stream.Context()`，尽力中止 HTTP 回调 |
| DB 写 Ack/结果 | 用父 `ctx`（termCtx）而非 `callCtx`（[dispatcher.go:218,240](../internal/dispatcher/dispatcher.go)） |
| 回调执行 | `context.WithTimeout(stream.Context(), timeout)`（[worker.go:60-63](../internal/worker/worker.go)） |
| HTTP / 关闭 / 启动 | `r.Context()`；readyz 2s（[api.go:344](../internal/api/api.go)）；waitPing 单次 2s 总 30s；HTTP Shutdown 5s、等循环 15s（[cmd/scheduler/main.go:53,98-106](../cmd/scheduler/main.go)）；Registrar Put 3s；`Resign` 2s；migrate 默认 60s/Job 120s |

- **追问与加分点**：`MarkAcked`/`ApplyResult` 不用 `callCtx` 是因为权威超时在数据库（`ack_deadline`/`exec_deadline`）；缺口：DB 调用只带 term ctx，没有 `statement_timeout` 或单查询超时。
- **陷阱**：取消是通知，goroutine 要在阻塞点响应；`runTerm` 真正保证四循环退出靠 `wg.Wait()`，不是 context 本身。

### [P0] B2. goroutine 模型（4 materializer、dispatcher 并发 64、reclaimer、registry）？用 errgroup 了吗？
- **一句话回答**：每任期四类循环：materializer 起 `MaterializerConcurrency`（默认 4）个 worker 并行拉批；dispatcher 一个主循环 + 最多 `DispatchConcurrency`（默认 64）个在途 `handleAttempt` goroutine，由带缓冲 channel 信号量限流；reclaimer 一个 ticker goroutine；registry-watch 一个消费 goroutine。**没有用 errgroup**，只用标准库 `sync.WaitGroup`，`golang.org/x/sync` 只是间接依赖。
- **展开**：materializer `Run` 起 `concurrency` 个 `worker(ctx,i)` 并 `WaitGroup` 等全部退出（[materializer.go:74-87](../internal/materializer/materializer.go)）；dispatcher 主循环先 `sem <- struct{}{}` 再 `go handleAttempt`，goroutine 内 `defer <-sem`，`defer wg.Wait()` 等在途返回（[dispatcher.go:88-90,145-159](../internal/dispatcher/dispatcher.go)）；reclaimer 单 ticker 循环（[reclaimer.go:36-52](../internal/reclaimer/reclaimer.go)）；registry 单 `Run`（[registry.go:89-164](../internal/registry/registry.go)）；election 每任期两个 watcher goroutine + 同步 `onLeader`（[election.go:88-122](../internal/election/election.go)）；worker 每条 gRPC 流一个 goroutine 且**无并发上限**（[worker.go:140-167](../internal/worker/worker.go)），Registrar 一个，metrics HTTP server 一个；API 每请求一个 goroutine。
- **追问与加分点**：信号量让主循环在槽位满时阻塞，不会提前认领下一批，在途 ≤64；`errgroup.WithContext` 可在一个循环出错时取消其他循环，但当前设计是错误在循环内重试、只有 term 结束才退出；同步原语：`WaitGroup`（`runTerm`、`materializer.Run`、`dispatcher.Run`）、`Mutex`（dispatcher `conns`）、`RWMutex`（registry）、`sync/atomic` 只在集成测试统计违例（[e2e_test.go:427-443](../test/integration/e2e_test.go)）；Worker 无上限是已知风险，突发任务会无限起 goroutine。
- **陷阱**：`dispatcher.Run` 注释说「满批立即循环」，但代码是只要 `len(items) > 0` 就立即回循环顶部（[dispatcher.go:159-160](../internal/dispatcher/dispatcher.go)），实际节流靠信号量。

### [P0] B3. 数据竞争如何避免（RWMutex、-race 在 CI）？
- **一句话回答**：共享可变状态只有两处——Registry 的 `workers` map 用 `sync.RWMutex` 保护（读时 `RLock` 后复制排序返回快照），Dispatcher 的 `conns` map 用 `sync.Mutex` 保护；其余是 goroutine 局部或线程安全组件（pgxpool、Prometheus、slog）；CI 的 `race` job 与带 `-race` 的集成测试持续检测。
- **展开**：`Snapshot()` 在 RLock 内复制 map、按 ID 排序返回副本（[registry.go:61-70](../internal/registry/registry.go)），写方法 `replace/put/del` 用 `Lock`（[registry.go:166-191](../internal/registry/registry.go)）；`connFor` 加锁查/写 `conns`（[dispatcher.go:164-176](../internal/dispatcher/dispatcher.go)）；`PickWorker` 只读传入的快照切片；每个 materializer worker 独立查库无共享缓冲。`-race`：CI `race` job `go test -race -count=1 ./...`（[ci.yml:36-46](../.github/workflows/ci.yml)），`integration` job `go test -tags=integration -race -count=1 ./...`（[ci.yml:89-90](../.github/workflows/ci.yml)），内含双 Scheduler 并发切主；README 注明 Windows 本地无 gcc 时跳过。
- **追问与加分点**：为什么不用 `sync.Map`——需要整体替换 + 排序快照，普通 map + RWMutex 更直观；`Snapshot` 是 O(W log W)，每批派发前一次；`dispatcher.go:146` 显式 `it := it`（项目 go 1.27.5，Go 1.22 起循环变量本就是每轮独立）；`-race` 只能发现被执行到的竞争。
- **陷阱**：不要说「靠 channel 所以没有共享状态」——两个 map 确实用 mutex 保护。

### [P0] B4. select + ticker 的循环与退出？
- **一句话回答**：所有后台循环都把 `ctx.Done()` 作为唯一退出条件，ticker/timer 用 `defer Stop()` 释放；reclaimer、dispatcher 用 `time.Ticker`，materializer 与选主、registry、Registrar 的重试用可取消的 `sleepCtx`（`time.NewTimer` + select ctx）。
- **展开**：reclaimer（[reclaimer.go:36-52](../internal/reclaimer/reclaimer.go)）：`ticker := time.NewTicker(r.interval); defer ticker.Stop()`，`select { case <-ctx.Done(): return; case <-ticker.C: ... }`，启动后先等第一个 tick，失败记 Warn 下个 tick 再试。dispatcher（[dispatcher.go:92-143](../internal/dispatcher/dispatcher.go)）：ticker 只在无 Worker/认领出错/无待派发时做等待分支，拿到 items 立即进下一轮；`return` 触发 `defer wg.Wait()` 等在途结束。materializer 用 `sleepCtx`（[materializer.go:89-121,146-155](../internal/materializer/materializer.go)），返回 false 表示 ctx 取消直接退出，满批不 sleep。election 重试 1s（[election.go:65,77,141-150](../internal/election/election.go)）；registry 重试 500ms、resync 前 100ms（[registry.go:101,160,212-221](../internal/registry/registry.go)）；Registrar 500ms timer（[registrar.go:68-74](../internal/worker/registrar.go)）。
- **追问与加分点**：`time.Sleep` 不能响应取消，会让 `runTerm` 的 `wg.Wait()` 卡住；select 多 case 就绪时随机选，循环顶部还检查 `ctx.Err()`；`time.NewTicker(<=0)` 会 panic，而配置校验未覆盖 `DispatchInterval`/`MaterializerInterval`（[config.go:75-83](../internal/config/config.go)）。
- **陷阱**：不要写 `for range ticker.C`——那样无法响应 ctx 取消。

### [P1] B5. gRPC 连接缓存（connFor）与关闭？
- **一句话回答**：Dispatcher 用 `map[string]*grpc.ClientConn` 按 Worker 地址缓存，`grpc.NewClient` 惰性建连，同地址整个进程复用；代码没有过期、没有按 Worker 下线清理，也没有 `Close()`，是已知资源泄漏风险。
- **展开**：

```go
// internal/dispatcher/dispatcher.go:164-176
func (d *Dispatcher) connFor(addr string) (*grpc.ClientConn, error) {
    d.mu.Lock(); defer d.mu.Unlock()
    if c, ok := d.conns[addr]; ok { return c, nil }
    c, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
    if err != nil { return nil, err }
    d.conns[addr] = c
    return c, nil
}
```

  唯一选项是明文 `insecure.NewCredentials()`：无 TLS、无认证、无 keepalive、无 dial 超时/重试；首次 `Execute` 才真正建连（[dispatcher.go:170,195](../internal/dispatcher/dispatcher.go)）。风险：Pod 重建后地址变化，旧条目与连接永远留着；跨任期复用；进程退出也不关；地址多时泄漏 fd。改进：Worker 下线或 Term 结束时清理、加空闲超时、`conn.Close()`。
- **追问与加分点**：缓存是为了复用 TCP/TLS/HTTP2 握手与多路复用，`grpc.ClientConn` 并发安全；连接失败时 `handleAttempt` 只记 WARN 返回、不重试，交给 `ack_deadline` 回收（[dispatcher.go:180-215](../internal/dispatcher/dispatcher.go)）；服务端 `grpc.NewServer()` 也无任何 ServerOption（[worker.go:170-174](../internal/worker/worker.go)）。
- **陷阱**：不要答「Term 结束时会关闭连接」——代码里没有这段逻辑。

### [P1] B6. Worker HTTP client 配置与超时？
- **一句话回答**：Worker 共享一个 `http.Client`，自定义 `Transport` 做连接复用（`MaxIdleConns 256`、`MaxIdleConnsPerHost 128`、`IdleConnTimeout 90s`、`TLSHandshakeTimeout 10s`），`Client.Timeout` 不设，单次回调超时来自每次请求从流 ctx 派生的 `context.WithTimeout(ctx, timeout)`，`timeout` 即 schedule 的 `timeout_ms`。
- **展开**（[cmd/worker/main.go:79-86](../cmd/worker/main.go)）：`Proxy: http.ProxyFromEnvironment`（内网回调可能被环境代理接管）、`ResponseHeaderTimeout: 0`（注释：单次回调 context deadline 是权威超时）。执行路径（[worker.go:58-113](../internal/worker/worker.go)）：`timeout>0` 时 `context.WithTimeout`；`http.NewRequestWithContext`；设 headers；`client.Do`；响应体最多读 64 KiB 后丢弃（`io.LimitReader(resp.Body, 64<<10)`）；2xx 成功，否则 `http_non_2xx`。错误分类（[worker.go:115-124](../internal/worker/worker.go)）：ctx 或 err 为 `context.DeadlineExceeded`，或 `net.Error.Timeout()` → `timeout`；其余 → `network_error`。重定向走默认最多 10 次，302→200 会记为成功（与 README「非 2xx 统一失败」字面不一致），也扩大 SSRF 面。`timeout_ms` API 上限 86400000（[api.go:167-169](../internal/api/api.go)）。
- **追问与加分点**：`WorkerInflight` 在 Ack 之后才 `Inc()`（[worker.go:145-146](../internal/worker/worker.go)），Ack 只是接收确认；Worker 自己超时会回传 `timeout` 结果（记为 `attempt.failed`），Leader 的 `exec_timeout` 只在结果没回来时由回收器判定；响应体限读 64 KiB 且 `Close()` 防连接泄漏。
- **陷阱**：不能说「HTTP Client 设了 Timeout」或「Worker 有并发上限」——都没设。

### [P0] B7. 错误处理与日志：为什么用 slog？
- **一句话回答**：store 定义三个哨兵错误（`ErrNotFound`、`ErrConflict`、`ErrNoWorker`）并用 `errors.Is`/`%w` 链式判断；预期内失败（栅栏不命中、重复 Ack）返回 `false, nil` 而不是 error；日志用标准库 `log/slog` 的 JSON handler，启动带 `service/instance_id/version`，请求时用 `.With` 附加 `execution_id/fence_token/worker_id/attempt_no` 字段。
- **展开**：哨兵错误见 [store.go:14-18](../internal/store/postgres/store.go)；API 映射 `ErrNotFound`→404、`ErrConflict`→409、其他→500（[api.go:254-271](../internal/api/api.go)）；`ErrNoWorker` 只在派发认领（[dispatch.go:96](../internal/store/postgres/dispatch.go)、[dispatcher.go:120-121](../internal/dispatcher/dispatcher.go)）；包装如 `fmt.Errorf("reclaim expired: %w", err)`；fence 不命中返回 `Applied=false, nil`（[result.go:64-65](../internal/store/postgres/result.go)）；循环遇 DB 错误记 Warn 等下轮，不退出。slog：`slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).With(...)`（[cmd/scheduler/main.go:42-43](../cmd/scheduler/main.go)）；dispatcher 每次派发 `logger.With(...)`（[dispatcher.go:179](../internal/dispatcher/dispatcher.go)）；scheduler 任期日志 `With("term_key", ..., "term_rev", ...)`（[scheduler.go:62](../internal/scheduler/scheduler.go)）。为什么 slog：标准库零依赖、结构化 key-value、可换 handler、字段可被日志系统索引；`go.uber.org/zap` 只是 etcd 客户端的 `zap.NewNop()` 用来静音 etcd 自身日志（[cmd/scheduler/main.go:57-61](../cmd/scheduler/main.go)）。
- **追问与加分点**：API 的 `logger` 存了但从未使用（[api.go:27,34](../internal/api/api.go)），无访问日志与请求 ID；500 与 `/readyz` 直接回显 `err.Error()`（可能泄露内部主机/库名，演练 04 日志可见）；`_ =` 吞错的地方（`Rollback`、`Shutdown`、`Resign`、`io.Copy`）是 best-effort 清理。
- **陷阱**：不要把「日志」和「审计」混为一谈（见 E4）。

### [P1] B8. 项目分层与依赖方向？
- **一句话回答**：`cmd/` 是三个入口，`internal/` 按职责分包；依赖单向：`cmd → 业务包 → store/domain/observability`，`domain` 无内部依赖，`internal/store`（迁移器）刻意不依赖 `internal/store/postgres`，只有函数类型做扩展点，没有 DI 框架。
- **展开**：

| 层 | 包 | 内部依赖 |
|---|---|---|
| 入口 | `cmd/scheduler`、`cmd/worker`、`cmd/migrate` | config/api/scheduler/worker/store/observability |
| 组合根 | `internal/scheduler` | config、election、materializer、reclaimer、dispatcher、registry、observability、store/postgres |
| 接口层 | `internal/api` | domain、schedule、store/postgres |
| 业务循环 | materializer / dispatcher / reclaimer | store/postgres、schedule/domain、observability（dispatcher 还依赖 registry） |
| 协调 | election / registry | observability |
| 持久化 | `internal/store/postgres` | domain、backoff |
| 迁移 | `internal/store` | `internal/store/migrations`（embed FS），注释写明不依赖 postgres 以便 cmd/migrate 用普通 pgxpool（[migrate.go:1-3](../internal/store/migrate.go)） |
| 纯领域 | domain / backoff / schedule / config / observability | 无 |

  依赖通过构造函数注入（`scheduler.New` 组装全部组件，[scheduler.go:35-47](../internal/scheduler/scheduler.go)）；扩展点是函数类型 `postgres.PlanFunc`、`postgres.WorkerPicker`、`registry.watchFn`，没有为 Store 定义 Go interface；测试用真实 PG/etcd 而非 mock。
- **追问与加分点**：`api` 不需要是 Leader 因为数据库是唯一事实来源（[api.go:1-3](../internal/api/api.go)）；`store/postgres` 直接把 `domain` 结构体当行模型，少了 DTO 转换样板，代价是存储与领域耦合；换存储需要调用方定义接口。
- **陷阱**：不要描述成经典 controller-service-repository 三层；这里是「组合根 + 功能包 + store」的扁平结构。

### [P1] B9. Go 的 GMP 调度模型是什么？和项目里的并发参数有什么关系？
- **一句话回答**：G（goroutine，用户态协程）、M（machine，操作系统线程）、P（processor，逻辑处理器，数量默认 `GOMAXPROCS`）三者配合：G 挂在 P 的本地运行队列上，P 把可运行的 G 交给 M 执行，空闲 P 会从别的 P 偷一半任务（work-stealing）；goroutine 很多不等于并行度很高——同时执行 Go 代码的 P 数受 `GOMAXPROCS` 限制。
- **展开**：
  - 当 M 执行阻塞式系统调用时会与 P 解绑，P 交给其他 M 继续跑；网络 I/O 由 Go 的 netpoller 唤醒 G；Go 1.14+ 支持基于信号的异步抢占，防止某个 G 长时间霸占 P（具体时间片不要背数字）。
  - 项目的默认参数：materializer 并发 4、dispatcher 在途上限 64、worker 每条 gRPC 流一个处理 goroutine 且**没有并发上限**（B2）；这些是 goroutine 数/在途数，不是「CPU 线程数」。每个 materializer worker 的一次批次是一个 DB 事务（[materialize.go:40-103](../internal/store/postgres/materialize.go)），batch 200；dispatcher 的 64 个 goroutine 大部分时间在等 gRPC/Worker 返回，不是都在用 CPU。
  - 为什么 materializer 默认 4：物化是单库写入 + 锁竞争场景，加 goroutine 会同时争抢数据库连接和行锁；仓库只有 `materializers=4` 的 50,000 条基线（[local.json](../hack/bench/results/local.json)），没有 8/16 的对照基准，面试只能说「4 是默认值，是否加要压测」，不能说「4 是最优」。
  - 什么情况下加 goroutine 不提升吞吐：CPU 饱和、单 PostgreSQL 写入/连接池饱和、Dispatcher 主循环串行认领（每批 `ClaimForDispatch` 本身是一个事务）、锁竞争、下游 Worker/回调成为瓶颈；此时增加并发只会增加排队、内存和上下文切换。
  - 关于循环变量：项目 `go.mod` 是 Go 1.27.5（[go.mod:3](../go.mod)），Go 1.22 起 `for` 循环变量每轮独立，`dispatcher.go:146` 的 `it := it` 在新版本下是冗余但无害的写法（历史兼容写法）；如果面试官拿老版本 Go 的题问，旧版才会出现闭包捕获同一变量的问题。
- **追问与加分点**：「一个 goroutine 阻塞了会卡住整个程序吗？」——不一定，运行时会把 M/P 解绑或调度其他 G；但如果所有 P 都被同步阻塞或死循环占满，其他 G 会饿死。`runtime.GOMAXPROCS` 调大不等于 DB 吞吐线性增加。
- **陷阱**：不要把 P 说成 OS 线程、不要把 `GOMAXPROCS` 说成线程数；不要用「goroutine 很轻所以随便开」来解释 Worker 无并发上限——项目把它列为已知风险。

### [P1] B10. channel、select、context 的语义与项目里的用法？
- **一句话回答**：channel 用来在 goroutine 间传递数据或信号，无缓冲发送要等接收方、有缓冲满时阻塞；`select` 等待多个通信操作，多个 case 同时就绪时随机选一个；context 传播取消和截止时间，`WithTimeout`/`WithCancel` 产生的 cancel 必须在用完时调用。项目用带缓冲 channel 做 64 槽信号量、用 `select` 同时等 ticker/ctx、用 `wg.Wait()` 等 goroutine 真正退出。
- **展开**：
  - **channel 基础**：无缓冲 channel 的发送阻塞到有人接收；有缓冲 channel 满时发送阻塞、空时接收阻塞；`close(ch)` 表示不再发送，接收方用 `v, ok := <-ch` 或 `range` 能感知关闭（`ok=false`、返回零值）；只应由发送方关闭；向已关闭 channel 发送会 panic，向 nil channel 发送/接收会永久阻塞，`close(nil)` 会 panic。
  - **select**：`dispatcher.Run` 用 `sem := make(chan struct{}, d.concurrency)`，每个任务前 `select { case sem <- struct{}{}: case <-ctx.Done(): return }`，发送成功即占到一个槽位；goroutine 里 `defer func() { <-sem }()` 释放（[dispatcher.go:88-90,145-159](../internal/dispatcher/dispatcher.go)）。多个 case 就绪时 Go 随机选；`for { select { ... } }` 里不要在无阻塞分支里空转。
  - **time.After / ticker**：在循环里直接用 `time.After(d)` 每次都会创建新定时器，选不中时 timer 在触发前不会回收（短循环/长 duration 下会积累）；项目用 `time.NewTimer` + `defer t.Stop()` 封装 `sleepCtx`（[materializer.go:146-155](../internal/materializer/materializer.go)、[registry.go:212-221](../internal/registry/registry.go)），用 `time.NewTicker` + `defer ticker.Stop()`（[reclaimer.go:40-41](../internal/reclaimer/reclaimer.go)、[dispatcher.go:92-93](../internal/dispatcher/dispatcher.go)）。
  - **context**：`context.WithTimeout`/`WithCancel` 返回 cancel，调用 cancel 释放资源（项目里 `defer cancel()` 见 [dispatcher.go:192-193](../internal/dispatcher/dispatcher.go)、[worker.go:60-64](../internal/worker/worker.go)）；`termCtx, cancel := context.WithCancel(ctx)` 让任期取消沿派生链传给四个循环（[election.go:88](../internal/election/election.go)）；不要把 `defer cancel()` 写在一个长期运行、每轮都调 `WithTimeout` 的函数里，否则 cancel 要等函数结束才执行——应每轮显式调用或放到内层函数。
  - **为什么信号量而不是固定 worker pool**：dispatcher 需要看到每条 execution 并保留每个 attempt 的 `handleAttempt`；信号量让主循环在 64 槽满时阻塞，不会提前 `ClaimForDispatch` 下一批；固定 worker pool + jobs channel 也能实现，但需要额外的队列和关闭协调。关键底线是两者都必须保证「主循环退出后等在途完成」——`dispatcher.Run` 的 `defer wg.Wait()`（[dispatcher.go:88-90](../internal/dispatcher/dispatcher.go)）。
  - **为什么 `runTerm` 用 `wg.Wait()` 而不只靠 ctx**：ctx 取消只是通知，goroutine 只在阻塞点/检查点响应；`runTerm` 要等 materializer/reclaimer/dispatcher/registry-watch 四个循环真正退出后才返回，之后 election 才 `Resign` 并重新竞选（[scheduler.go:61-83](../internal/scheduler/scheduler.go)、[election.go:122-138](../internal/election/election.go)）。
- **追问与加分点**：多个 channel 关闭怎么等——`sync.WaitGroup` 或 `errgroup`；项目没有用 `golang.org/x/sync/errgroup`（go.mod 里只是间接依赖），原因是错误在循环内重试，不需要「一个 goroutine 出错就取消全部」；`context` 的值只放请求域元数据（如实例 ID），不放大对象；`ctx.Done()` 只被关闭一次，适合作为广播信号。
- **陷阱**：不要用 `for range ticker.C` 作为需要响应取消的循环（它无法 select ctx，退出不了）；不要用 `time.Sleep` 代替可取消等待；channel 关闭后仍可读出已缓冲的数据，不是立即返回零值。

### [P1] B11. slice、map、defer、panic/recover 的坑？
- **一句话回答**：map 并发读写会触发不可恢复的运行时 fatal error（不是普通 panic，`recover` 也救不了），必须加锁或改用 `sync.Map`；slice 共享底层数组，`append` 可能产生别名；`defer` 后进先出；某个 goroutine 里的 panic 若没有在**它自己的** deferred 函数里 recover，会拖垮整个进程。
- **展开**：
  - **map**：Registry 的 `workers` 是 `map[string]Worker`，读路径 `Snapshot` 在 `RLock` 内复制后排序返回（[registry.go:61-70](../internal/registry/registry.go)），写路径 `replace/put/del` 持 `Lock`（[registry.go:166-191](../internal/registry/registry.go)）；Dispatcher 的 `conns` 用 `sync.Mutex` 保护（[dispatcher.go:164-176](../internal/dispatcher/dispatcher.go)）。为什么不用 `sync.Map`：项目需要「整体替换 map + 复制后按 ID 排序的快照」，普通 map + `RWMutex` 更直观；`sync.Map` 适合读多写少、key 集合相对稳定的缓存场景，不自动提供快照/排序，也避免不了原子地替换一整张表。
  - **slice**：slice 是「指针 + len + cap」，传参和赋值共享底层数组；`append` 未超过 cap 时会原地写入，两个 slice 可能互相影响；要独立副本用 `make + copy` 或 `append([]T(nil), s...)`。`sort.Slice` 原地排序，所以 `Snapshot` 必须先复制再排，否则会在锁外修改共享 map 里的底层数组。API 里 nil slice 会序列化成 `null`，项目在 list 接口把 nil 换成空切片返回 `[]`（[api.go:316-318,333-335](../internal/api/api.go)）。
  - **defer**：LIFO（后进先出）；`dispatcher` 的 goroutine 先 `defer wg.Done()` 再 `defer func(){<-sem}()`，实际先释放信号量再 `wg.Done()`（[dispatcher.go:153-158](../internal/dispatcher/dispatcher.go)）；`defer rows.Close()`、`defer ticker.Stop()`、`defer conn.Release()` 都是成对出现的资源释放；`withTx` 里 `defer tx.Rollback(ctx)` 在 `Commit` 成功后返回 `ErrTxClosed` 被忽略（[store.go:34-44](../internal/store/postgres/store.go)）。注意 defer 的参数是定义时求值、函数体是返回时执行。
  - **panic/recover**：`recover` 只有在同一个 goroutine 的 deferred 函数里直接调用才有效，不能跨 goroutine 捕获；没有 recover 的 goroutine panic 会让整个进程退出。项目业务代码没有显式 `recover()`；标准库 `net/http` 的 Server 会 recover 每个请求 handler 的 panic（打日志并关闭连接），但后台 ticker goroutine 不会自动恢复；grpc-go 默认也没有内置 recovery 拦截器（要么加 stream unary interceptor 自己 recover，要么让 panic 崩掉由进程管理器重启）。项目没有加 gRPC recovery 拦截器，后台循环 panic 会让 Scheduler/Worker 进程退出。
  - **哪些边界该 recover**：对外部输入直接触发的边界（HTTP handler、gRPC stream）可以 recover + 记日志 + 返回错误，避免一个坏请求拖垮 Worker；不变量关键的后台循环（回收、派发）更适合 fail-fast，让进程重启后从数据库恢复状态，而不是带着可能半更新的内存状态继续跑。这只是取舍原则，项目当前没实现统一 recovery。
- **追问与加分点**：`defer` 修改命名返回值（`func f() (err error) { defer func(){...}() }`）是个常见考点；nil map 可以读、不能写（会 panic），`map` 的零值是 nil，需要 `make`；`copy` 只复制 `min(len(dst), len(src))`；slice 作为参数修改元素会影响调用方，但 append 后可能指向新数组。
- **陷阱**：不要说「recover 能兜住任何 goroutine 的 panic」；不要把并发 map 写报错当成可恢复的普通错误；`sync.Map` 不是「线程安全的万能替代」，它的复合操作（读-改-写）仍需 `LoadOrStore`/`CompareAndSwap` 或额外同步。

### [P2] B12. Go 内存模型、-race 与 pprof？怎么排查 goroutine 泄漏？
- **一句话回答**：Go 内存模型用 happens-before 规定跨 goroutine 的可见性，常用同步（channel、`Mutex`、`WaitGroup`、`Once`、`atomic`）都会建立先后关系；`-race` 是动态检测，只能发现实际执行到的竞争；项目没有 pprof 端点，但有 Go collector 的 `go_goroutines` 等指标，泄漏风险点是 Worker 没有并发上限、Dispatcher 的 `conns` 永不清理。
- **展开**：
  - **happens-before**：`go` 语句发生在 goroutine 开始执行之前；channel 发送发生在对应接收完成之前（带缓冲 channel 还有「第 k 次接收 happens-before 第 k+C 次发送完成」的容量规则），`close(ch)` 发生在接收方因 channel 已关闭而读到零值的接收之前；`WaitGroup.Done` 在 `Wait` 返回之前 happens-before；`Mutex.Unlock` 在之后同一把锁的 `Lock` 之前；`sync.Once.Do` 返回在任意 `Do` 返回之前。靠这些原语同步，而不是靠「加个 sleep 应该就看见了」。
  - **-race**：`go test -race -count=1 ./...`（CI `race` job，[ci.yml:36-46](../.github/workflows/ci.yml)）和 `go test -tags=integration -race -count=1 ./...`（[ci.yml:89-90](../.github/workflows/ci.yml)）；集成测试里有双 Scheduler 并发切主。它靠插桩检测实际发生的读/写竞争，不会证明「代码没有竞态」；没执行到的分支、极端时序和依赖外部服务的竞态可能漏掉；开启后吞吐下降，不适合压测性能数字。README 注明 Windows 本地无 gcc 时会跳过 `-race`。
  - **pprof**：仓库没有 `net/http/pprof` 或 `runtime/pprof` 端点（grep 无命中），不能在运行时直接 `go tool pprof http://.../debug/pprof/goroutine`；可以用 `go test -bench`/`go tool pprof` 对测试二进制分析，或临时加 debug 端点/使用 SIGQUIT 打 goroutine 栈。Prometheus 侧 `observability.NewRegistry` 注册了 Go collector（[metrics.go:16-20](../internal/observability/metrics.go)），所以 `/metrics` 里有 `go_goroutines`、`go_memstats_*` 等标准指标；另有 `tick_worker_inflight`、`tick_scheduler_registry_workers` 等业务 gauge。
  - **泄漏排查思路**：① 先看 `go_goroutines` 是否随请求/QPS 单调上升而不回落；② 对比 `tick_worker_inflight`（回调中数量）与 `tick_scheduler_dispatch_attempts_total`、Worker 流的关闭日志；③ 怀疑 Goroutine 卡在 `stream.Recv`/HTTP 回调/DB 查询时，用 pprof goroutine dump 看栈，或发送 `SIGQUIT` 获取所有 goroutine 的 stack trace；④ 看连接数/文件描述符是否同时增长。项目当前最可能的增长源：Worker 的 `Execute` 流没有并发上限（[worker.go:140-167](../internal/worker/worker.go)）且回调在流 goroutine 里同步执行；Dispatcher 的 `conns` 按地址永久缓存且没有 `Close`（[dispatcher.go:164-176](../internal/dispatcher/dispatcher.go)）；长期运行的 `time.After`/未 Stop 的 ticker 也会积累定时器（项目现有循环都用了 Stop，见 B10/B4）。⑤ 修复方向：给 Worker 加并发上限/背压、按 Worker 下线清理连接、加 pprof 或运行时 goroutine 上限指标；这些均未实现。
- **追问与加分点**：怎么在测试里固定 goroutine 泄漏——在测试前后比较 `runtime.NumGoroutine()`（会有噪声，最好配合稳定的等待/重试），或引入 `goleak` 之类工具（项目未引入）；`-race` 与 `-count=1` 为什么一起用——避免测试缓存复用结果，CI 每次都实际跑。
- **陷阱**：不要以为 `-race` 通过就没有数据竞争；不要说「项目有 pprof 端点」或「已经监控 goroutine 泄漏告警」；不要把 `go_goroutines` 的瞬时值当成泄漏，泄漏通常看长期趋势和是否回落。

---

## C. gRPC 与协议

### [P0] C1. 为什么用服务端流式 RPC？
- **一句话回答**：一次派发需要 Worker 立即回 Ack（表示接下了）和执行完再回 Result，所以用 `rpc Execute(ExecuteRequest) returns (stream ExecuteEvent)` 服务端流，让 Leader 区分「没收到任务」（ack 超时）和「收到了没跑完」（exec 超时）。
- **展开**：[worker.proto:9-36](../api/proto/tick/v1/worker.proto)：请求带 `fence_token`、`execution_id`、`HttpCallback`、`timeout_ms`；流是 `ExecuteEvent{ oneof event { Ack ack=1; Result result=2; } }`。Worker 先 `stream.Send(Ack)`，发送失败直接返回 `codes.Unavailable`、不执行回调；然后执行回调，结束后 `stream.Send(Result)`（[worker.go:140-167](../internal/worker/worker.go)）。一元 RPC 只能等回调结束一起返回，无法分开 Ack 超时与执行超时；双向流没必要，客户端只发一次请求；`execution_id` 注释写明仅用于日志/审计。
- **追问与加分点**：为什么 gRPC 不用 HTTP——强类型 proto、HTTP/2 多路复用、流式、生成代码；代价是明文且无认证，需要自己加 mTLS；Ack 与执行两阶段：`ack_deadline = dispatchedAt + ackTimeout`（默认 5s）、`exec_deadline = ackAt + timeout_ms`（[dispatch.go:101-102,156-160](../internal/store/postgres/dispatch.go)）；Ack Send 失败则不执行回调，靠 ack 超时回收。
- **陷阱**：不要说用流是为了传大文件或进度条，这里只有 Ack 与 Result 两个语义帧。

### [P0] C2. Ack 与 Result 帧如何区分？首帧不是 Ack 怎么办？
- **一句话回答**：proto 用 `oneof event` 区分，Go 用 `ev.GetAck()`/`ev.GetResult()` 取；Dispatcher 要求第一帧必须是 Ack，若 `Recv` 报错或 `ev.GetAck() == nil` 就放弃本次发送，留给 ack 超时回收。
- **展开**：`ev, err := stream.Recv(); if err != nil || ev.GetAck() == nil { log.Warn("ack not received; relying on ack-timeout recovery"); return }`（[dispatcher.go:211-215](../internal/dispatcher/dispatcher.go)）。收到 Ack 后 `MarkAcked` 写 `ack_at` 与 `exec_deadline`；然后循环 `stream.Recv()`，非 Result 帧 `continue`，拿到 Result 后 `ApplyResult`（[dispatcher.go:229-261](../internal/dispatcher/dispatcher.go)）。Dispatcher 不校验 Ack/Result 里的 `fence_token`（Worker 原样回显，却是被忽略的，[worker.go:141,160](../internal/worker/worker.go)），真正的栅栏在数据库条件 UPDATE。
- **追问与加分点**：为什么不信任 Worker 回传的 token——Worker 可能被伪造，Leader 用 `ClaimForDispatch` RETURNING 得到的本地 `it.FenceToken` 才是权威；`exec_deadline` 以 Leader 收到 Ack 时刻起算（[dispatcher.go:217-218](../internal/dispatcher/dispatcher.go)），不是 Worker 开始执行时刻；若首帧直接是 Result，当前会按 ack 失败处理，属于协议健壮性缺口。
- **陷阱**：不要说「Ack 带 token 所以 Worker 伪造不了」——Ack 的 token 实际没被校验，安全性来自数据库栅栏。

### [P1] C3. 断流 / 连接失败怎么判定？系统怎么恢复？
- **一句话回答**：建流失败、首帧读取失败、Ack 后 `stream.Recv()` 出错（EOF/断开）都算本次派发失败，Dispatcher 只记 WARN 并结束 goroutine、**不在请求内重试**；数据库里的 `ack_deadline`/`exec_deadline` 兜底，Reclaimer 到期把 attempt 标为 `ack_timeout`/`exec_timeout` 并按退避重派。
- **展开**：

| 失败点 | 遗留状态 | 恢复 |
|---|---|---|
| 地址未知/建连失败、`Execute` RPC 失败、首帧非 Ack、`MarkAcked` DB 失败（[dispatcher.go:180-222](../internal/dispatcher/dispatcher.go)） | attempt `pending_ack` | `ack_timeout` 回收 |
| Ack 后 `Recv` 报错/流关闭、`ApplyResult` DB 失败（[dispatcher.go:230-253](../internal/dispatcher/dispatcher.go)） | attempt `running` | `exec_timeout` 回收 |

  回收见 [reclaim.go:26-63](../internal/store/postgres/reclaim.go)，重派生成新 attempt 与更大 `fence_token`，`attempt_no = attempt_count + 1`。Dispatcher `defer cancel()` 取消 `callCtx`，Worker 的 `stream.Context()` 随之取消、HTTP 回调被取消，但下游可能已执行，仍是 at-least-once（演练 01 旧 Leader 失主后 Worker 日志 `outcome=network_error duration_ms=4661`，新 Leader 在 `exec_deadline` 后 70ms 回收并重试成功）。`callCtx` 超时上界 `ackTimeout+timeout+5s`，超过也走恢复路径。
- **追问与加分点**：不在 Dispatcher 内重试是因为重试要重新认领、生成新 attempt 与单调 attempt_no/fence，由回收器统一处理更简单，也不占着信号量；演练 02 Worker 被 SIGKILL 后 Leader 日志 `stream closed ... EOF`，attempt 在 `exec_deadline` 后 37ms 回收为 `exec_timeout`；断流无单独指标计数器，只能间接看 `reclaims_total{reason}`。
- **陷阱**：断流不立即触发回收——回收是轮询驱动的（默认 1s，演练 200ms），最坏等到 `deadline + 一个回收周期`。

### [P0] C4. 超时怎么传递？谁是权威？
- **一句话回答**：数据库是权威：`ack_deadline = dispatchedAt + ack_timeout`、`exec_deadline = ackAt + timeout_ms` 写入 `attempts`；Worker 用 `timeout_ms` 给 HTTP 回调设 `context.WithTimeout`；Dispatcher 的 `callCtx` 超时 `ack_timeout + timeout + 5s` 是客户端侧上界（晚于 DB deadline、不写数据库、不是回收依据），但任期取消/提前返回时会取消 gRPC 流，把取消传播到 Worker 的 `stream.Context()`，尽力中止 HTTP 回调（下游可能已执行）。
- **展开**：[dispatch.go:101-102](../internal/store/postgres/dispatch.go) 写 `dispatched_at`/`ack_deadline`；[dispatch.go:156-160](../internal/store/postgres/dispatch.go) `MarkAcked` 算 `exec_deadline = ackAt + timeout`；Reclaimer 用 DB `now()` 比较两个 deadline（[reclaim.go:30-31](../internal/store/postgres/reclaim.go)）；Worker 侧 `ExecuteRequest.timeout_ms`（[dispatcher.go:195-205](../internal/dispatcher/dispatcher.go)）→ `context.WithTimeout(ctx, timeout)`（[worker.go:60-63](../internal/worker/worker.go)）→ 超时回传 `timeout` 结果记 `attempt.failed`；`callCtx`（[dispatcher.go:192-193](../internal/dispatcher/dispatcher.go)）注释明说数据库 deadline 才是权威，但它是从任期 `ctx` 派生的，取消会传到 Worker 侧。混合时钟源：`dispatched_at`/`ack_at`/`exec_deadline` 用 Scheduler 进程 `time.Now()` 写，回收用 DB `now()` 比——Leader 时钟比 DB 快 Δ 时，deadline 相对 DB 被写晚 Δ，回收延后；Leader 时钟慢 Δ 时 deadline 被写早 Δ，回收器可能提前判超时并带来额外重试；物化到期用进程 `now()`（[materialize.go:43](../internal/store/postgres/materialize.go)），若与 `next_run_at` 的写入时钟不同也会偏移；重试 `next_attempt_at` 用 DB `now()`——依赖 NTP。
- **追问与加分点**：链路有 4 个时间：`dispatched_at→ack_deadline`（ack 超时）、`ack_at→exec_deadline`（执行超时）、Worker HTTP ctx（同 timeout_ms 但从回调开始计时）、`callCtx`（兜底 + 取消传播）；Worker 自己超时≠`exec_timeout`（前者回传结果记 `failed`，后者是结果没回来由回收器判定）；演练 01 `timeout_ms=24000`，ACK 后旧 Leader 失主，attempt 在 `exec_deadline` 后 70ms 被回收，`duration_ms=24070`；改进：统一用 DB 时间或注入时钟，并加 statement timeout。
- **陷阱**：客户端超时不触发回收，回收由 Reclaimer 按数据库 deadline 驱动；结果即使晚于 `exec_deadline`，只要回收还没先锁到行仍可能被接受。

---

## D. etcd

### [P0] D1. Lease / KeepAlive 是怎么用的？
- **一句话回答**：Worker 用 `concurrency.NewSession` 创建带 TTL（默认 5s）的租约（lease，带过期时间、需持续续约的 etcd 键），把注册 key 以 `WithLease(sess.Lease())` 绑定；Session 内部自动 KeepAlive（续约），进程崩溃或断网 × 续约停止 → TTL 到期 etcd 自动删 key → Leader 的 Watch 收到 DELETE 从注册表移除 → Registrar 收到 `sess.Done()` 后 500ms 重新注册。
- **展开**：

```go
// internal/worker/registrar.go:83-105（节选，省略日志与个别错误分支）
sess, err := concurrency.NewSession(r.client, concurrency.WithTTL(ttlSec), concurrency.WithContext(ctx))
if err != nil {
    return err
}
defer func() { _ = sess.Close() }()

putCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
defer cancel()
key := r.prefix + r.id
if _, err := r.client.Put(putCtx, key, string(r.value), clientv3.WithLease(sess.Lease())); err != nil {
    return err
}
r.metrics.WorkerRegistered.Set(1)

select {
case <-ctx.Done():
    r.metrics.WorkerRegistered.Set(0)
    return nil
case <-sess.Done():
    r.metrics.WorkerRegistered.Set(0)
    return errors.New("etcd lease lost")
}
```

- **追问与加分点**：`TICK_WORKER_LEASE_TTL` 默认 5s、必须 ≥1s（[config.go:91,105-107](../internal/config/config.go)）；value 是 JSON `{id, grpc_addr, started_at, version}`；失败时 `WorkerLeaseFailures.Inc()`、记 Warn、500ms 后重建 session 注册（[registrar.go:54-76](../internal/worker/registrar.go)）；优雅退出 ctx 取消 → `defer sess.Close()` 撤销租约立即删 key；演练 02 SIGKILL 后 etcd key **6.546s** 过期（5s 租约 + 检测延迟），注册表 **7.076s** 后降为 1；指标 `tick_worker_lease_keepalive_failures_total` 实际是「注册失败或租约丢失次数」，不是每次心跳失败；教训（README）：`timeout_ms` 应明显大于 `TICK_WORKER_LEASE_TTL`，当前演练 02 `timeout_ms=10000`，回收（21.164）比 key 过期（21.297）早约 133ms，余量很小。
- **陷阱**：不要说「Worker 优雅退出立刻从注册表消失」——`sess.Close()` 撤销租约后还要等 Watch DELETE 到达并更新快照。

### [P0] D2. Watch / Revision / Compact 在注册表里怎么用？
- **一句话回答**：Registry 先 `Get` 前缀全量快照（拿 `Header.Revision`=R），再 Watch 同前缀增量事件（PUT 覆盖、DELETE 删除）；Watch 被压缩（compaction 丢弃了旧 revision）或流断开时做全量重同步（resync）并累加 `RegistryResync`。
- **展开**：快照构造 `map[id]Worker`、`replace` 整体替换并更新 `RegistryWorkers`（[registry.go:95-119,166-172](../internal/registry/registry.go)），初次快照不计 resync（`first` 标志）；Watch 起点代码是 `rev := resp.Header.Revision; r.watchFn(ctx, rev)`（[registry.go:118-122](../internal/registry/registry.go)），默认 `Watch(..., WithRev(rev))`（[registry.go:54-56](../internal/registry/registry.go)）——旧注释曾写 `rev+1`，已于 2026-12-28 修正为 `WithRev(R)`（[registry.go:1-4,121](../internal/registry/registry.go)）；etcd 的 `WithRev` 起点包含式，所以 R 的事件可能重放一次，PUT/DELETE 幂等，不丢事件。事件处理：PUT → `parseWorker` 成功才 `put`（空 id、非法 JSON、空 `grpc_addr` 丢弃）；DELETE → `del` 去掉前缀取 id（[registry.go:145-154,174-207](../internal/registry/registry.go)）。重同步触发：通道 `!ok`、`wresp.Canceled || wresp.CompactRevision != 0`（[registry.go:129-143](../internal/registry/registry.go)）→ 等 100ms → 重新 Get、replace、`RegistryResync.Inc()`。
- **追问与加分点**：Compact 是 etcd MVCC 定期丢弃旧版本；若 Watch 起点 revision 已被压缩，etcd 取消 Watch 并返回 compact revision，注册表不续传而直接全量重取；测试 `TestRegistrySnapshotWatchAndCompactionResync` 用 `watchFn` 注入 `Canceled=true, CompactRevision=rev-1`，验证 `RegistryResync>=1`、后续 PUT/DELETE 生效、坏数据被忽略（[registry_integration_test.go:29-160](../internal/registry/registry_integration_test.go)）；`TestRegistryPicksUpPreExistingWorkers` 验证首次快照发现已存在 Worker 且 resync=0（[registry_integration_test.go:164-203](../internal/registry/registry_integration_test.go)）；Watch 只在 Leader 跑（registry-watch 是任期循环）；告警 `RegistryResyncSpike`：10 分钟增量 >3。
- **陷阱**：不要按旧注释答 `rev+1`（已修正为 `WithRev(R)`）；从 R 起 Watch 是包含式、R 的事件可能重放一次，靠 PUT/DELETE 幂等无害；重同步期间 map 保留旧快照直到新快照 `replace`。

### [P0] D3. Campaign 与 Session 的选主流程？
- **一句话回答**：每个 Scheduler 副本 `NewSession` 建租约（默认 10s TTL）自动续约，`concurrency.NewElection(sess, prefix).Campaign(ctx, instanceID)` 排队竞选，etcd Election 按候选 key 创建序先到先得；当选后拿 `el.Key()`/`el.Rev()`，启任期循环并 watch 自己的 Leader Key；租约丢失或 Leader Key 被删/改就取消 `termCtx`，四循环退出后 `Resign`、`Close` session 再重新竞选。
- **展开**（[election.go:50-138](../internal/election/election.go)）：① `ttlSec := int(e.ttl.Seconds())`，`<1` 钳到 1；`NewSession` 失败记 Warn 1s 后重试；② `NewElection(sess, prefix)` + `Campaign` 阻塞至当选，失败关 session、1s 后重试；③ 当选记录 `TermInfo{InstanceID, Key: el.Key(), Rev: el.Rev()}`，`Leader.Set(1)`、`TermChanges{reason="acquired"}.Inc()`；④ `termCtx, cancel := context.WithCancel(ctx)`，两个 goroutine：监听 `sess.Done()`→`cancel()`；`Watch(termCtx, el.Key())`，收到 EventTypeDelete 或 value 不是自己→`cancel()`（[election.go:88-120](../internal/election/election.go)）；⑤ 同步调 `onLeader(termCtx, term)`（即 `runTerm`，阻塞到协议结束）；⑥ 返回后 `Leader.Set(0)`、`TermChanges{reason="lost"}.Inc()`，2s 内尽力 `el.Resign`（让下一位立即接任），`sess.Close()`；根 ctx 未取消就无 sleep 直接重新竞选。`runTerm` 等四循环 `wg.Wait()` 全退出才返回（[scheduler.go:79-82](../internal/scheduler/scheduler.go)），旧 Leader 不会在循环没停时去 Resign。
- **追问与加分点**：取消来源包括租约丢失、Leader Key 被删/被改/ Watch 取消/关闭、根 ctx——感知失权后立即取消任期，缩短「僵尸 Leader」窗口（感知前仍可能短暂运行，数据正确性靠 DB 不变量兜底）；Leader Key 形如 `<prefix>/<hex leaseID>`，value 是 `instanceID`；演练 01 删 Leader Key 后旧 Leader 日志 `leader key lost; canceling term`，脚本测得接管 **1.060s**（含 docker exec 与 50ms 轮询），日志级 key lost（16.775324）→新 Leader acquired（16.783375）约 **8ms**；集成测试 `TestElectionFailoverCancelsTerm` 断言删 key 后 3s 内接管（[election_test.go:22-139](../test/integration/election_test.go)）；优雅关闭也计一次 `lost`（在检查 `ctx.Err()` 之前递增，[election.go:125-136](../internal/election/election.go)）；`LeaderFlapping` 告警：10 分钟 acquired >3。
- **陷阱**：选举是「先到先得」排队，不是随机；`Campaign` 失败只发生在任期开始前，任期中的失主由两个 watch goroutine 触发。

### [P0] D4. etcd 在 CAP 中的取舍、本项目用法、etcd 挂了影响什么？
- **一句话回答**：etcd 基于 Raft 是 CP 系统（网络分区时保一致性、可能牺牲可用性，需要多数派 quorum）；本项目只用它做**协调**——选主与 Worker 注册表，任务/执行记录/审计全在 PostgreSQL；etcd 整体不可用或失去 quorum 时控制面停摆：Scheduler 的 Session 续约失败会失主、四循环退出、没有新 Leader，Worker 无法续约/注册；已提交到 PostgreSQL 的状态记录不受 etcd 故障影响（其持久性取决于 PG 的复制与备份配置）。
- **展开**：3 节点 etcd 的 quorum 是 2 个**能互相通信并与 leader 达成多数派**的节点；单节点失效且其余两个互通时可容忍 1 个故障，但 2 个节点分处网络分区两侧时各自都不构成 quorum；失去多数派既不能续约也不能选主。故障链要分两条路径：
  1. **etcd 健康、仅 Worker 失联/被杀**（演练 02）：Worker 租约 TTL（默认 5s）到期 → etcd 删除 key → Leader 的 Watch 收到 DELETE → 注册表移除该 Worker（演练 02：key 6.546s 过期、注册表 7.076s 降为 1），Dispatcher 之后不再选它。
  2. **etcd 整体不可用或失去 quorum**：Leader 收不到 Watch 事件，本地 Registry 保持最后一次快照，**不会自动变空**；etcd 无 quorum 时也无法推进租约过期。Scheduler 自身 Session 续约失败/`sess.Done()` → `termCtx` 取消（默认选举 TTL 10s，演练 compose 3s）→ 物化/派发/回收/registry-watch 全停、无新 Leader；在失主前的时间窗里，旧 Leader 若尚未感知仍可能按陈旧注册表短暂派发。Worker 同样无法续约/注册。
  3. **恢复**：etcd 恢复 quorum 后，选主每 1s 重试（[election.go:59-81](../internal/election/election.go)）、Worker 每 500ms 重注册（[registrar.go:54-76](../internal/worker/registrar.go)），新 Leader 按 DB 中 deadline 回收过期 attempt；短时抖动时 registry watch 触发 resync，election 的 Leader Key watch 若被取消/关闭会 `cancel()` 任期（宁可重选不当僵尸 Leader）。
- **追问与加分点**：演练 03 杀 3 节点 etcd 的 Raft Leader `etcd1`：新 Raft Leader `etcd0` **2.096s** 选出（term 2→3）；控制面 2.719s 后检查通过（是在等完新 Raft Leader 后才开始检查的）；故障前后创建的两个任务都 `succeeded`；resync=0；**Scheduler Leader 全程是 `scheduler-b`，没有发生 Scheduler 选主切换**——历史证据 `hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md` 仍保留旧脚本输出的 `yes (0 -> 1 acquisitions ...)`（旧脚本 `ACQ_BEFORE` 只统计 scheduler-a、after 统计 a+b，属统计口径误算；历史记录不改写），README.md:255 与 SKELETON.md:763 已更正，脚本 `hack/drills/03-etcd-raft-leader-failure.sh` 已修复，面试不要沿用「切换 1 次」的说法；为什么不用 etcd 存任务数据：etcd 适合小量元数据与协调，PG 有强事务、SQL、约束；旧版 README 曾写「~17–18ms 取消任期」但仓库无证据，已删除并改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」（测试只断言 `<3s`，演练 01 实测 1.060s），不要引用 17–18ms。另需诚实：仓库没有「etcd 整体失去 quorum / 分区」的专项演练，上面第 2 条是代码推演，不是实测秒数。
- **陷阱**：不要把「Worker 租约到期、注册表变空」当成整个 etcd 宕机的必然中间步骤；不要把演练 03 说成「etcd 故障触发 Scheduler 重新选主」；etcd 不是本项目的数据库；etcd 不可用后旧 Leader 在感知失主前可能短暂继续派发，感知后循环退出而不是继续派发。

---

## E. 可观测性

### [P0] E1. metrics、logs、traces 三者在本项目的落地与缺失？
- **一句话回答**：metrics 最完整（23 个自定义 Prometheus 指标、3 条记录规则、12 条告警、4 个 Grafana Dashboard，并有 CI 校验）；logs 只有 stdout 的 slog JSON（无采集/检索配置、API 无访问日志）；traces 完全没有（无 OpenTelemetry、无 trace_id 串联）。
- **展开**：

| 支柱 | 已落地 | 缺失/边界 |
|---|---|---|
| Metrics | 23 个自定义指标（Scheduler 18 + Worker 5，[metrics.go:33-60](../internal/observability/metrics.go)）+ Go/Process collector；`/metrics` 在 Scheduler `:8080`、Worker `:9090`；规则文件 `promtool check`；4 个 Dashboard + `validate_dashboards.py` | 仓库内无 Prometheus/Grafana 部署清单，compose 不启动它们，K8s 只有配置 ConfigMap 与 scrape 注解；无 HTTP 请求指标 |
| Logs | slog JSON 写 stdout，带 `service/instance_id/version` 及请求字段（`execution_id/fence_token/worker_id/attempt_no/term_key/term_rev/outcome/http_status/duration_ms`） | 无日志采集/检索；API logger 未使用（无访问日志/请求 ID）；日志与审计/指标无 trace_id 关联；错误响应回显底层错误 |
| Traces | 无 | 跨组件（API→Scheduler→Worker→HTTP→DB）只能靠 `execution_id/fence_token` 在日志/审计里 join |

- **追问与加分点**：校验脚本从 `metrics.go` 正则抽 `tick_*` 指标名，Dashboard 引用不存在的指标会让 CI `manifests` job 失败（[ci.yml:125-126](../.github/workflows/ci.yml)）；最低成本补齐：API 访问日志 + request_id、错误文案脱敏、Worker 回调透传 trace（改进，非现状）。
- **陷阱**：不要说「有全链路追踪」或「有集中日志平台」。

### [P0] E2. Counter / Gauge / Histogram 怎么选？label 基数怎么控制？
- **一句话回答**：Counter 记只增累计量（创建数、终态数、回收数、栅栏拒绝数），Gauge 记瞬时状态（leader、loop_running、registry_workers、backlog、inflight），Histogram 记延迟分布（DB 事务、物化、回调、attempt）；label 只用少量固定枚举值（`reason/loop/result/op/status/outcome`），不把 execution_id、worker_id 这类高基数值放标签。
- **展开**：

| 类型 | 例子 | 注意 |
|---|---|---|
| Counter | `executions_created_total`、`reclaims_total{reason}`、`stale_results_total`、`worker_callback_total{outcome}` | 只能 `Inc/Add`，带 `_total`，用 `rate()/increase()` |
| Gauge | `tick_scheduler_leader`、`loop_running{loop}`、`registry_workers`、`due_schedules`、`pending_executions`、`worker_inflight`、`worker_registered` | 当前值；无 label 的普通 Gauge 注册后即暴露为 0（未 Set 时也是 0）；带 label 的 Vec 子序列在首次 `WithLabelValues` 前不存在 |
| Histogram | `db_tx_seconds{op}`、`materialize_batch_seconds`、`materialize_item_seconds`、`attempt_duration_seconds{outcome}`、`worker_callback_seconds{outcome}` | 桶边界匹配量级：`fineBuckets` 14 个（0.5ms~10s）给 DB/物化，`callbackBuckets` 13 个（10ms~120s）给回调（[metrics.go:28-29](../internal/observability/metrics.go)） |

- **追问与加分点**：label 取值全集很小且固定：`term_changes_total` 的 `reason`=acquired/lost，`reclaims_total` 的 `reason`=ack_timeout/exec_timeout；`loop`=materializer/reclaimer/dispatcher（**无 registry-watch**）；`result`=ok/no_worker/error；`op`=materialize/dispatch/result/reclaim；`status`=succeeded/failed；`outcome`=http_2xx/http_non_2xx/timeout/network_error；基数（cardinality）=每个 label 组合一条时间序列，高基数会膨胀内存与存储；`instance` 标签由 Prometheus 抓取目标自动加；`attempt_duration_seconds` 的旧 Help 写 "Execution duration from ACK to finish"，已于 2026-12-28 修正为 "HTTP callback duration reported by the worker (Result.DurationMs)."；实际 observe 的是 Worker 上报的 `Result.DurationMs`（回调耗时，不含 Ack 前等待，[dispatcher.go:259,269](../internal/dispatcher/dispatcher.go)）；P99 是直方图桶插值，不是精确分位。
- **陷阱**：普通 Gauge（`tick_scheduler_leader`、`registry_workers`、`due_schedules`、`pending_executions`、`worker_registered`、`worker_inflight`）从进程启动就暴露、未 Set 时为 0（演练 01 的 follower 指标文件里就有 `tick_scheduler_leader 0`，[metrics_follower_before.prom:129](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_follower_before.prom)），只有 Vec 子序列在首次打点前不存在；`loop_running` 只有三个循环（无 registry-watch）；`lease_keepalive_failures_total` 是注册失败/失租次数不是每次心跳失败；不要拿「follower 没有 leader 序列」去解释 `NoLeader` 告警。

### [P1] E3. 告警阈值怎么定？如何避免告警风暴？
- **一句话回答**：12 条告警按「核心健康不变量（有 Leader、有 Worker、不重复物化/不被过期结果覆盖、无积压）」设计：缓慢恶化用 `increase(...[5m/10m])` + `for` 持续时间，瞬时异常用 `> 0` 直接告警；控制面停摆级（无 Leader、无 Worker）设 `critical`，其余 `warning`；用 3 条记录规则预计算 rate/P99 供复用。要主动说清规则本身的三个口径缺口：`NoLeader` 在全部 Scheduler 消失时是空向量、`NoWorkers`/`PendingBacklog` 跨实例 sum 会混入旧 Leader 残留 gauge、`WorkerNotRegistered` 没按 job 过滤会命中 Scheduler。
- **展开**（[tick-scheduler.rules.yaml](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）：

| 类别 | 告警（表达式要点） | for / 级别 | 已知口径缺口（诚实说明） |
|---|---|---|---|
| 选主 | `NoLeader`（`sum(tick_scheduler_leader)==0`，[rules:13-20](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）；`LeaderFlapping`（10m acquired >3，[rules:22-29](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)） | 30s critical；1m warning | 所有 Scheduler 进程挂掉/未被抓取时 `tick_scheduler_leader` 序列不存在，`sum` 返回空向量、比较也返回空，`NoLeader` 不会触发；需加 `absent(tick_scheduler_leader)` 或 `up{job="tick-scheduler"} == 0` 兜底 |
| Worker | `NoWorkers`（`(sum(leader)==1) and on() (sum(registry_workers)==0)`，[rules:31-38](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）；`WorkerLeaseFailures`（5m >0，[rules:100-106](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）；`WorkerNotRegistered`（[rules:108-115](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)） | 1m critical；无 for warning；1m warning | `registry_workers` 在 Leader 任期结束后不会清零（旧 Leader 仍报 2，见 [06 性能基线、可观测性与审计](06-performance-observability.md) 与演练证据），跨实例 `sum` 可能被旧 Leader 的非零值掩盖而漏报；`WorkerNotRegistered` 是裸 `tick_worker_registered == 0`，没有 `job` 过滤，Scheduler 也注册并暴露该指标为 0（[metrics.go:63-137](../internal/observability/metrics.go)、[metrics_leader_after.prom:295-297](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/metrics_leader_after.prom)），会误中 Scheduler target；应改成 `job="tick-worker"` 或 component 过滤 |
| 数据面异常 | `StaleResults`、`DuplicateMaterialization`、`DispatchErrors`（5m 内 >0，[rules:58-80](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)） | 无 for，warning | 直接对应「应为 0」的不变量/期望，阈值合理；不覆盖所有异常（例如 ACK 丢失但未过期前不告警） |
| 恶化趋势 | `ReclaimSpike`（5m >10，[rules:49-56](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）、`PendingBacklog`（`sum(pending_executions) > 1000` 持续 10m，[rules:82-89](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）、`HighFailureRate`（10m >5 持续 5m，[rules:91-98](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）、`RegistryResyncSpike`（10m >3，[rules:40-47](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)） | 1m-10m warning | `PendingBacklog` 同样是跨实例 `sum`，旧 Leader 的陈旧 `pending_executions` 会叠加；应改为当前 Leader 实例取值或任期结束清零 |

- **追问与加分点**：避免风暴的思路：`for` 过滤瞬时抖动；窗口累计 + 少量聚合告警不按每条 execution/每个 Worker 告警；critical 只给控制面停摆；3 条记录规则预计算 `rate1m` 与 p99；阈值来源要诚实：是基于设计与演练规模的合理默认值，无线上流量调参记录；`DuplicateMaterialization > 0`、`StaleResults > 0` 直接对应「应为 0」的不变量，不需要统计阈值；改进方向包括：用比例（失败率）代替绝对数、backlog 用斜率、按实例关联 leader 与 registry_workers（`(tick_scheduler_leader == 1) and on(instance, job) (tick_scheduler_registry_workers == 0)`）、给 `NoLeader` 加 `absent()`/`up` 兜底、`WorkerNotRegistered` 加 `job="tick-worker"` 过滤、配 runbook 与 `promtool test rules` 单测（这些均未实现，仓库只做 `promtool check rules` 语法检查）；演练 01 切主期间的 lost/exec_timeout 回收是预期现象。
- **陷阱**：不要说阈值是线上验证过的，也不要说有告警抑制/分组系统（仓库只有规则文件，通知路由在外部 Alertmanager）；更不要以为「有 NoLeader 告警就等于 Scheduler 全挂一定能报警」——空向量不会触发比较，这正是需要补兜底规则的原因。

### [P0] E4. audit_events 与日志的区别与价值？
- **一句话回答**：`audit_events` 是数据库里的业务审计表，与状态变更在**同一事务**提交，记录「哪个 Scheduler 实例、对哪个 execution/attempt、发生了什么状态事件」（9 种事件，带 `fence_token` 和 JSON detail），可按 execution 查询、可做不变量校验；日志是 stdout 的非事务文本，两者不能互相替代。
- **展开**：9 种事件（[domain.go:50-61](../internal/domain/domain.go)）：`attempt.dispatched/acked/succeeded/failed/ack_timeout/exec_timeout`、`execution.succeeded/failed/retry_scheduled`；写入点：认领、`MarkAcked`、`ApplyResult`、回收 CTE 的 `audited`。结构 `id, occurred_at, actor_id, execution_id, fence_token, event_type, detail(JSONB)`，索引 `(execution_id, id)`，API 固定返回最多 500 条按 id 升序（[api.go:322-337](../internal/api/api.go)）。价值：① 事后可还原一次 execution 的时间线与实例（演练 01 审计 actor：Ack 是 `scheduler-a`，回收/成功是 `scheduler-b`）；② `terminal_attempt_missing_audit` 不变量要求终态 attempt 必有审计行（[verify-invariants.sql:28-35](../hack/drills/verify-invariants.sql)），所以审计写在同一事务；③ 可直接通过 API/SQL 查。
- **追问与加分点**：局限：`execution_id NOT NULL` 外键决定无法记录 schedule 级事件（创建/暂停/取消/物化都不写）；`actor_id` 只是 Scheduler 实例 ID 不是 API 调用者；无 `execution.created` 事件；栅栏拒绝无审计行（只有 `stale_results_total` 与日志）；每条成功 execution 4 行且无归档；为什么不用日志当审计：stdout 会丢、会轮转、无事务性、不可结构化按 execution 查询。
- **陷阱**：SKELETON 提到的 `execution.created` 事件代码里没有；审计不记录 API 调用人。

---

## F. 测试与工程

### [P0] F1. 测试金字塔与取舍？
- **一句话回答**：函数层面是 19 个单元测试 + 10 个集成测试，加上 4 个真实容器的故障演练和 1 个独立压测程序作为验收层；取舍是纯逻辑（cron 时区、退避、Plan、rendezvous、API 入参）用快单测，依赖 PostgreSQL/etcd 语义的核心不变量用真实集成测试，端到端与故障场景用 httptest/演练；代价是集成测试依赖外部服务与 Docker。
- **展开**：单元 19 个覆盖 API 入参默认值与 14 个校验用例（[api_test.go:23-120](../internal/api/api_test.go)）、退避边界（[backoff_test.go:8-53](../internal/backoff/backoff_test.go)）、rendezvous（[pick_test.go:9-42](../internal/dispatcher/pick_test.go)）、状态辅助函数（[domain_test.go:5-31](../internal/domain/domain_test.go)）、Plan once/cron/misfire（[plan_test.go:14-84](../internal/materializer/plan_test.go)）、cron 时区/DST/描述符/错误（[schedule_test.go:8-99](../internal/schedule/schedule_test.go)）。集成 10 个（带 `//go:build integration`；含 `helpers_test.go` 共 5 个文件带该 build tag）在 `test/integration/store_test.go`（5）、`election_test.go`（1）、`e2e_test.go`（2）和 `internal/registry/registry_integration_test.go`（2）。空白：`handleAttempt`、`connFor`、RPC 失败、`Executor` 错误分类/重定向、配置解析与校验、HTTP handler 无直接单测；`pause/cancel` 不停止在途 execution 也无测试固定语义；无 `Benchmark*`/`Fuzz*`。
- **追问与加分点**：测试重点是会破坏不变量的路径（约束、锁、CTE、栅栏），不追覆盖率数字；小改进：给 `config.validate` 写表驱动单测（能立刻抓出 `DispatchInterval<=0` 不校验），给 `Executor.Do` 写 httptest 覆盖非 2xx/超时/重定向。
- **陷阱**：不要说集成测试在 `go test ./...` 里——带 build tag，默认不跑。

### [P0] F2. 为什么集成测试用真实 PostgreSQL / etcd，而不是 mock？
- **一句话回答**：被测的核心逻辑就是 PG 和 etcd 的行为本身——`FOR UPDATE SKIP LOCKED`、部分唯一索引、CHECK 约束、数据修改 CTE、IDENTITY 单调、READ COMMITTED 行锁重查、etcd 租约/Watch/compact 重同步；mock 等于自己重写一遍语义，测了也不能证明真实环境正确。
- **展开**：`newEnv`（[helpers_test.go:56-95](../test/integration/helpers_test.go)）连真实 PG、`store.Migrate`、`TRUNCATE audit_events, attempts, executions, schedules RESTART IDENTITY CASCADE`、连真实 etcd 并生成唯一前缀 `/tick-test/<测试名>/<UnixNano>/`，`t.Cleanup` 清理；`TICK_TEST_PG_DSN`、`TICK_TEST_ETCD_ENDPOINT` 未设置时 `t.Skip`（[helpers_test.go:29-48](../test/integration/helpers_test.go)）。例子：`TestDatabaseConstraints` 断言 SQLSTATE `23505`/`23514` 与约束名（[store_test.go:203-267](../test/integration/store_test.go)）；`TestMaterializeConsistencyAndIdempotency` 4 goroutine 并发物化 1000 条断言 `duplicates=0`（[store_test.go:47-137](../test/integration/store_test.go)）；`TestReclaimCTE` 拨早 deadline 验证回收、审计、duration（[store_test.go:273-422](../test/integration/store_test.go)）；registry 集成测试注入 compact 响应（[registry_integration_test.go:29-160](../internal/registry/registry_integration_test.go)）。CI `integration` job 用 `postgres:15` service 与 `quay.io/coreos/etcd:v3.5.17` 容器并 `go test -tags=integration -race`（[ci.yml:48-90](../.github/workflows/ci.yml)）。
- **追问与加分点**：集成测试靠 TRUNCATE 与独立 etcd 前缀隔离，每个测试串行；`-race` 与集成同跑能抓双 Scheduler 并发竞争；局限：没有测「回收与 ApplyResult 真正并发交错」「MarkAcked 与回收并发」，只构造了串行前后状态；不是 testcontainers，是外部服务 + 环境变量（SKELETON 旧描述已过时）。
- **陷阱**：不要答「用 mock repository + testcontainers」。

### [P0] F3. 怎么测试 Leader 切换和并发？
- **一句话回答**：切主用真实 etcd 上的两个 Elector 测「删 Leader Key → termCtx 取消 → 另一实例当选」，再在 e2e 里起两个真实 Scheduler + 一个 Worker + httptest 回调，删 key 后断言接管时间、旧 Leader 指标归零、全程无重复活跃 attempt、审计 actor 恰为 2 个实例；并发用 4 个 goroutine 并发 `MaterializeBatch` + 持续轮询不变量 + `-race`。
- **展开**：① `TestElectionFailoverCancelsTerm`（[election_test.go:22-139](../test/integration/election_test.go)）：两 Elector 同前缀（TTL 2s）竞争；删 leader key 后断言旧 term 取消、另一实例当选、接管 `<3s`、旧 key 消失、新 `Leader` gauge=1。② `TestSchedulerFailover`（[e2e_test.go:361-530](../test/integration/e2e_test.go)）：两 Scheduler（`sched-A`/`sched-B`）+ Worker + 永远 200 的回调，cron `@every 1s`；goroutine 每 20ms 调 `CountActiveAttemptsPerExecution` 统计违例；删 Leader Key 后断言接管 `<=4s`、旧 Leader 的 materializer/reclaimer/dispatcher 三个 `LoopRunning` 归 0 且 `Leader==0`、新 Leader 继续产出成功、写成功的审计 `DISTINCT actor_id` 恰为 2、违例数 = 0、`executions` 中 `failed` 数为 0。③ `TestEndToEndAPI`（[e2e_test.go:99-344](../test/integration/e2e_test.go)）：once 成功与幂等重放、重试终态失败、回调超时、cron 多次触发与 pause、校验错误。④ 并发物化：`TestMaterializeConsistencyAndIdempotency`。⑤ 演练脚本在真实 compose 栈上注入 4 类故障并跑 `verify-invariants.sql`，证据留在 `hack/drills/evidence/`。
- **追问与加分点**：切主测试必须用真实 etcd 才会覆盖 `sess.Done()`、Watch 事件、Campaign 排队语义；不变量轮询是运行时验证，切主窗口也持续盯着；测试断言的切换上界是 `<3s`/`<=4s`，不是旧版 README 曾写、无证据且已删改的「~17–18ms」；演练 01 的 1.060s 含 docker exec 与轮询开销，日志级 key lost→acquired 约 8ms。
- **陷阱**：测试断言值与实测演练值要分开讲：测试是上界断言（`<3s`/`<=4s`），演练是具体观测（接管 1.060s、日志级约 8ms）。

### [P1] F4. CI 的 4 个 job 各门禁什么？
- **一句话回答**：`unit`（gofmt、`go vet`、`go build`、`go test`）、`race`（`go test -race`）、`integration`（起 PostgreSQL 15 service 与 etcd 容器，`go test -tags=integration -race`）、`manifests`（`kustomize build` dev/prod 并 grep Argo 注解、`promtool check rules/config`、Dashboard 校验脚本）四个 job 并行，无 `needs` 依赖。
- **展开**（[ci.yml](../.github/workflows/ci.yml)）：

| job | 门禁内容 |
|---|---|
| `unit`（12-34 行） | `gofmt -l .` 非空失败；`go vet ./...`；`go build ./...`；`go test -count=1 ./...` |
| `race`（36-46 行） | `go test -race -count=1 ./...` |
| `integration`（48-90 行） | postgres:15 service（healthcheck，5432）、env 注入 `TICK_TEST_PG_DSN`/`TICK_TEST_ETCD_ENDPOINT`；docker run etcd v3.5.17 并轮询 `endpoint health`；`go test -tags=integration -race -count=1 ./...` |
| `manifests`（92-126 行） | 装 kustomize v5.8.3、promtool（Prometheus v3.17.0）；渲染 dev/prod 并 grep `hook: PreSync`、wave `"-5"`、`"1"`、`"2"`；`promtool check rules` + `check config`；`validate-dashboards.sh` |

- **追问与加分点**：触发 push `main` 与所有 PR，权限 `contents: read`；本地 `make ci` 依赖 `vet test test-race test-integration validate`（[Makefile:55](../Makefile)），与 CI 不完全等价（不含 gofmt/build，`test-integration` 不带 `-race`）；首轮 CI 暴露 `validate-dashboards.sh` 缺可执行位，在 `0e95abd` 修复；grep 只查 4 个注解，未查 wave -1/0/3；`promtool` 只查语法，指标存在性靠 Dashboard 校验脚本；缺口：无 `govulncheck`、镜像扫描、依赖更新机器人。
- **陷阱**：不要答「4 个 job 有先后依赖」或「make ci 与 GitHub CI 完全一致」。

### [P1] F5. 发布与回滚流程？
- **一句话回答**：推送 `v*` tag 触发 `release.yml`，Buildx 构建多阶段 `Dockerfile` 并推 GHCR，metadata-action 生成 `type=ref,event=tag`（如 `v0.1.1`）与 `type=sha,format=short`（如 `sha-3e83a6a`），`VERSION=${github.ref_name}` 经 `-X main.version` 注入；回滚在仓库层面是 GitOps 方式——把 `overlays/prod` 的 `newTag` 改回旧 tag/sha 再提交，由 Argo CD（auto-sync + selfHeal）同步；没有自动回滚、蓝绿、金丝雀。
- **展开**：Dockerfile（[Dockerfile:3-16](../Dockerfile)）阶段 1 `golang:1.27-alpine`，`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}"` 产出三个静态二进制（`cmd/migrate` 无 `version` 变量，`-X` 对它不生效）；阶段 2 `alpine:3.21`，装 `ca-certificates`、uid 10001 用户 `tick`、`USER tick`、`EXPOSE 8080 9090 9091`、`CMD ["/usr/local/bin/scheduler"]`。workflow（[release.yml:1-48](../.github/workflows/release.yml)）触发 `push tags ["v*"]`，权限 `contents: read`/`packages: write`，tags 只有 `type=ref,event=tag` 与 `type=sha,format=short`，**没有显式 `latest` 规则**，也**没有测试/CI 前置 job**；README 说的 `:latest` 与 digest 属于 GitHub 远端记录，仓库内不可核验。部署：[overlays/prod/kustomization.yaml:9-13](../deploy/kustomize/overlays/prod/kustomization.yaml) tag 固定 `v0.1.1`、scheduler/worker 各 3 副本；[application.yaml:17-23](../deploy/argocd/application.yaml) `automated: prune + selfHeal`、`PruneLast=true`、`ApplyOutOfSyncOnly=true`；迁移 Job 是 PreSync hook、wave -5，先迁移成功再同步其余资源；迁移器只执行 `*.up.sql`，不执行 down、不支持回退版本（前滚兼容迁移是隐含约定）。
- **追问与加分点**：探针：Scheduler readiness `/readyz`（2s ping PG，失败 503）、liveness `/healthz`（固定 200）；Worker readiness/liveness 都打 9090 的 `/healthz`，它不反映 etcd 注册状态；不可变 tag：`sha-<短SHA>` 对应确定提交，生产更稳的是按 digest 部署；CI 用 curl 下载 kustomize/promtool 未校验 sha256，无签名/扫描/SBOM。
- **陷阱**：不要说发布流程会先跑测试、workflow 会打 latest、支持一键回滚。

### [P1] F6. 配置默认值怎么定与校验？
- **一句话回答**：全部走环境变量（无 flag），默认值集中在 `internal/config/config.go`（materializer 并发 4、batch 200、interval 200ms、recovery interval 1s、ack timeout 5s、dispatch batch 100/并发 64/interval 50ms、election TTL 10s、worker lease TTL 5s 等），必需项是 `TICK_DATABASE_URL`（Scheduler/Migrate）与 `TICK_ETCD_ENDPOINTS`（Scheduler/Worker）；启动 `validate()` 只做下界校验，存在缺口。
- **展开**：默认值（[config.go:47-73,86-109](../internal/config/config.go)）：`TICK_ELECTION_PREFIX=/tick-scheduler/election`、`TICK_ELECTION_TTL=10s`、`TICK_WORKER_KEY_PREFIX=/tick-scheduler/workers/`、`TICK_MATERIALIZER_CONCURRENCY=4`、`TICK_MATERIALIZER_BATCH=200`、`TICK_MATERIALIZER_INTERVAL=200ms`、`TICK_RECOVERY_INTERVAL=1s`、`TICK_RECOVERY_BATCH=100`、`TICK_ACK_TIMEOUT=5s`、`TICK_DISPATCH_BATCH=100`、`TICK_DISPATCH_CONCURRENCY=64`、`TICK_DISPATCH_INTERVAL=50ms`、`TICK_API_ADDR=:8080`、`TICK_WORKER_LEASE_TTL=5s`（须 ≥1s）、`TICK_WORKER_GRPC_ADDR=:9091`、`TICK_METRICS_ADDR=:9090`。校验（[config.go:75-83,96-108](../internal/config/config.go)）：`MaterializerConcurrency/MaterializerBatch/RecoveryBatch/DispatchBatch >= 1`；`AckTimeout/ElectionTTL/RecoveryInterval > 0`；Worker endpoints 必填、lease TTL ≥1s、AdvertiseAddr 为空时取 GRPCAddr 并在以 `:` 开头时前置 `127.0.0.1`；Migrate `TICK_DATABASE_URL` 必填、`TICK_MIGRATE_TIMEOUT` 默认 60s（Job 设 120s）。API 层业务默认值（[api.go:163-189](../internal/api/api.go)）：`timeout_ms=30000`（`(0, 86400000]`）、`max_attempts=3`（`[1,100]`）、`backoff=1000/60000`（`max>=base>=0`）、`timezone=UTC`、`method=POST`（白名单 5 种）、url 必须 http(s) 绝对地址。
- **追问与加分点**：缺口：`MaterializerInterval/DispatchInterval/DispatchConcurrency` **未校验**——`DispatchInterval<=0` 在 `time.NewTicker` panic（[dispatcher.go:92](../internal/dispatcher/dispatcher.go)），`DispatchConcurrency<0` 在 `make(chan)` panic、0 会永久阻塞，`MaterializerInterval<=0` 变忙循环；`envInt/envDur` 解析失败静默回落默认值（[config.go:141-163](../internal/config/config.go)）；无上限校验；K8s ConfigMap 的 17 个键除 `TICK_ETCD_ENDPOINTS` 外基本等于代码默认值，会漂移；`api_test.go` 验证 API 默认值，但配置加载本身无单测；Worker 不连数据库，不需要 `TICK_DATABASE_URL`。
- **陷阱**：不要说「启动时校验所有配置」；cron 只支持标准 5 段 + 描述符（如 `@every 1s`），6 段（含秒）会被 400 拒绝；旧版 README 曾误写 6 段示例 `*/5 * * * * *`，已于 2026-12-28 修正为 `@every 5s` 并写明不支持 6 段（[README.md:100,120,155](../README.md)）。

---

## G. 行为面

> 行为面不替候选人编经历。每题给「回答框架 + 本项目真实素材 + 按你实际分工替换」的提示；没做过的不要揽。

### [P0] G1. 项目中最有挑战的问题是什么？
- **一句话回答**：讲「在 Leader 会失主、Worker 会宕机、结果可能重复/迟到的前提下，怎么保证一个 execution 同一时刻至多一个活跃 attempt、旧结果不能覆盖新状态」——这是把分布式一致性落到数据库不变量上的问题，最终用 DB 约束 + 条件更新 + 回收 CTE 解决。
- **展开**（STAR）：情境：at-least-once 系统里切主、ACK/执行超时、Worker 被杀、结果迟到都可能发生；任务：定义不变量（一个 execution 至多一个活跃 attempt、同一计划时刻只物化一次、终态不可变）并让它们在并发和故障下成立；行动：① 把不变量推到底层（部分唯一索引、`UNIQUE (schedule_id, scheduled_at)`、状态-时间 CHECK，[0001_init.up.sql:65-93](../internal/store/migrations/0001_init.up.sql)）；② 认领/回收用 `FOR UPDATE SKIP LOCKED` 批量原子认领；③ 结果路径用 `WHERE fence_token=$1 AND status='running'` 条件更新做栅栏，`RETURNING` + `FOR UPDATE OF e` 同事务决定成功/重试/失败；④ 回收用一条 CTE 同时关 attempt、推进 execution、写审计；结果：4 项不变量 SQL 在 4 个故障演练后全 0，切主测试每 20ms 轮询违例为 0，物化 50,000 条无重复；反思：仍是 at-least-once（回调副作用可能重复）、混合时钟源是边界。
- **追问与加分点**：被问「你负责哪部分」按真实分工答（约束/SQL 设计、测试、演练各自是谁）；被问「除了设计还有没有踩坑」转 G2 的 cron 幂等键缺陷。
- **陷阱**：不要背简历基线数字；不要说成「用了分布式锁所以不会重复」或「实现了 exactly-once」。

### [P0] G2. 讲一次排查 / 定位过程？
- **一句话回答**：用演练 04 中发现并修复的「cron 带 Idempotency-Key 后只触发一次」：现象是 cron 只产出第一条 execution；定位到物化把所有 kind 的 schedule key 都写进 execution，撞上 `executions_idem_key_uq` 后被 `ON CONFLICT DO NOTHING` 吞掉；修复为仅 once 继承 key 并补回归测试。
- **展开**（排查模板；修复前的失败现场没有保留在仓库，以下步骤是按当前代码 + README 记录还原的，不是当时日志）：① 现象与影响：cron 带幂等键后第二条起被唯一索引挡住（`Duplicates` 涨而非 `Created`），任务只跑一次；② 收集证据：按当前代码推演，`executions` 不会新增行且 `materialize_duplicates_total` 会涨，读 `MaterializeBatch` 插入语句与 `executions_idem_key_uq` 定义（[0001_init.up.sql:60-61](../internal/store/migrations/0001_init.up.sql)）；③ 根因：唯一索引保证「同一 key 只有一条 execution」，cron 第二次触发沿用同一 key，`ON CONFLICT DO NOTHING` 返回 0 行计 `Duplicates`（[materialize.go:88-99](../internal/store/postgres/materialize.go)）；④ 修复：仅 `once` 且 schedule 有 key 时 execution 才继承（[materialize.go:78-87](../internal/store/postgres/materialize.go)），cron execution key 为 NULL；⑤ 验证：回归测试 `cron-idem` 两轮各 `claimed=1 created=1 duplicates=0`、共 2 条 execution（[store_test.go:162-190](../test/integration/store_test.go)）；演练 04 里 cron 带 `drill-04` key 仍在持续产出 execution——截至采集时刻 `execution_id` 已到 44（[sql_audit_events.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_audit_events.txt) 含 17 个 execution_id、最后一条为 44，[sql_executions.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_executions.txt) 快照 13 行、[summary.md](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) 12/12，证据中可见的 execution 全部 succeeded；注意 44 是 ID 不是条数）；⑥ 复盘：之前只测了 once 幂等，教训是唯一索引作用域与幂等键语义要按资源生命周期设计；修复前失败证据未保留，验证依赖回归测试与演练证据。
- **追问与加分点**：备选素材 1（连接层）：pgx 多主机 DSN 未加 `connect_timeout` 主库停后连接等很久，加 `connect_timeout=3` + `target_session_attrs=read-write`，演练 04 停库后约 2.8s 出现 `dial error: timeout`、10.131s 恢复成功执行（「约 2 分钟」是 README 历史记载，无现存日志）；备选素材 2（配置边界）：演练 02 早期 `timeout_ms=6000` 与 5s 租约过近，回收早于 Worker 摘除、重试可能派给死 Worker，改 10000 后通过（同样只有 README 记载）。
- **陷阱**：不要编造不存在的日志/监控；诚实说「修复前证据未保留、靠回归测试与演练验证」比编截图可信。

### [P0] G3. 如何保证系统正确性（不变量思维）？
- **一句话回答**：先写出必须永远成立的不变量，再把它们分别推到数据库约束、条件更新和可执行校验 SQL 里，最后用测试和故障演练反复验证——不是靠代码「尽量小心」。
- **展开**：不变量 5 条（DDL 文件头 [0001_init.up.sql:1-7](../internal/store/migrations/0001_init.up.sql)）：一个 execution 至多一个活跃 attempt → `attempts_one_active_uq`；单调 fencing token（更准确地说是 attempt 唯一标识 + `WHERE fence_token=$1 AND status=...` 条件更新，不是比较大小）→ `attempts.fence_token IDENTITY` 主键；attempt 状态与时间字段绑定 → 5 条状态-时间 CHECK（attempts 表共 8 条 CHECK）；不重复物化 → `UNIQUE (schedule_id, scheduled_at)`；Idempotency-Key 永不产生第二行 → 两个部分唯一索引。可执行校验（[verify-invariants.sql:3-35](../hack/drills/verify-invariants.sql)）：活跃 attempt 越界、重复物化、running 无活跃 attempt、终态 attempt 缺审计，每次演练后必须全 0。三层防线：数据库约束（最终兜底）→ 事务内条件更新与统一锁顺序（正常并发不冲突，冲突给出可判定结果 `Applied=false`）→ 应用层循环与业务语义（misfire=skip、退避、状态机）+ 测试固定（`TestDatabaseConstraints` 直接插非法行验证约束真生效）。边界：约束保证状态不变量，不保证回调副作用 exactly-once；时钟源与 deadline 非硬截止是已知边界。
- **追问与加分点**：产品要求「回调只执行一次」怎么办——数据库约束做不到，要把 execution_id/幂等键交给下游去重（当前 proto 的 `execution_id` 注释为仅日志/审计，不会自动进回调头）；约束比「多写 if」强在全局、可测试、故障下也成立。
- **陷阱**：不要只说「我注重代码质量」，要说出具体不变量名与约束名。

### [P1] G4. 如果给你更多时间 / 重做会改什么？
- **一句话回答**：先补影响正确性与运维的 3 件事（配置校验缺口、连接池与查询超时、时钟统一），再做生产化安全（API 鉴权、TLS、SSRF 防护、mTLS）和数据保留/分页与功能缺口（resume、执行级取消、死信），最后才是多 Leader 分片或推送模型优化；重做会保留的 3 件也一并说清。完整的 P0/P1/P2 补齐路线和「3 改 3 保留」分别在 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §3.2 和 §5，这里只给面试口述版。
- **展开**（下列改动除已注明者外均未实现）：
  - **重做会保留的 3 件事**（详见 11 §5）：PostgreSQL 唯一事实来源 + 不变量下放数据库；gRPC 服务端流两段式（Ack/Result）+ at-least-once + `fence_token` 条件更新；单条 CTE 回收 + 任期 context 等四循环退出再 resign。
  - **如果只给一周先做 3 件**：① 配置 fail-fast 校验：`MaterializerInterval/DispatchInterval > 0`、`DispatchConcurrency >= 1`，`envInt/envDur` 解析失败直接报错（[config.go:75-83,141-163](../internal/config/config.go)）；② `pgxpool` 显式 `MaxConns` 与 statement timeout；K8s [secret.yaml:12](../deploy/kustomize/base/secret.yaml) 占位 DSN 已于 2026-12-28 修正为多主机 + `target_session_attrs=read-write&connect_timeout=3`，但仍需替换 `CHANGE_ME` 为真实主机/凭据（如 ExternalSecret/SealedSecret）并在真实集群验证；③ 统一时钟源：deadline 与到期判断都用 DB 时间或注入可替换时钟（现在物化用进程 `now()`、回收用 DB `now()`，[materialize.go:43](../internal/store/postgres/materialize.go)、[reclaim.go:30-31](../internal/store/postgres/reclaim.go)）。
  - **再往后**：数据保留/归档与 keyset 分页、`Stats` 改增量计数；API 鉴权/限流/TLS、访问日志与错误脱敏、回调 SSRF 防护、gRPC/etcd mTLS；`resume`、execution 级取消、4xx 不重试与死信、错误分类；默认配置约 41 个空事务/秒（推算值）可考虑 LISTEN/NOTIFY 或 outbox；单 Leader 限流点可考虑按 `schedule_id` 分片；Dispatcher 连接缓存回收、Worker 并发上限与背压；文档/注释/脚本与代码的旧版不一致已于 2026-12-28 修正（6 段 cron、演练 03 口径、registry `rev+1`、loop_running、Secret 占位 DSN、attempt_duration_seconds Help 等），`:latest` 仍只能在 GitHub 远端记录核对。安全与功能边界清单与 [08 面试问答（上）](08-interview-qa-architecture.md) Q5 对应。
- **追问与加分点**：「如果只给一周」——选上面 3 件，风险低、收益直接；「为什么不一开始做」——项目定位是正确性核心的工程样本，时间盒花在不变量、回收、选主与 4 类演练；能说清边界比假装完美好。
- **陷阱**：每条都要能说「现在代码什么样、改哪里、为什么」；不要宣称已实现；不要把 11 §3.2 的完整清单在面试里一段段背，先讲优先级和 3 件马上能做的。

### [P1] G5. 如何学习陌生技术栈？
- **一句话回答**：我的方法是「官方文档建立模型 → 最小实验验证 → 读源码关键路径 → 写测试固定理解 → 用故障/反例检验」，这个项目里 etcd 选主、pgx 多主机 DSN、robfig cron 时区都是这么搞清楚的，结论要能落到证据（测试、日志、演练记录）。
- **展开**：例 1（etcd）：读 `concurrency` 的 Election/Session 文档，看实际 key 形态（演练 01 里 Leader Key 是 `<prefix>/<hex leaseID>`，value 是 instanceID），读 `election.go` 两条取消路径，用 `TestElectionFailoverCancelsTerm` 与演练 01 验证「删 key → 取消任期 → 新 Leader」。例 2（PostgreSQL 并发语义）：确认 READ COMMITTED 下 UPDATE 行为，用 `TestDatabaseConstraints`/`TestApplyResultFencingAndBackoff` 验证约束与栅栏，用 4 协程并发物化验证 SKIP LOCKED。例 3（pgx DSN）：查 `target_session_attrs`、`connect_timeout` 文档，再用演练 04 日志里的 `ValidateConnect failed: read only connection`、`dial error: timeout` 确认参数生效。通用步骤：能回答「解决什么、不解决什么」→ 最小实验 → 读关键源码 → 写测试/文档 → 找反例边界（misfire、DST、零值 Next、租约过期）→ 讲给别人。可信度排序：源码、测试、实测证据 > README 叙述（本项目发现过 README 与代码不一致，相关旧版出入已于 2026-12-28 修正）。
- **追问与加分点**：判断真懂：能说出与替代方案的区别、失败模式、边界，以及哪行代码/哪条证据支撑；本项目实测发现的文档偏差可作为「不盲信文档」的例子（6 段 cron、演练 03 口径等，均已核实并修正文档或更正常识口径）。
- **陷阱**：不要泛泛说「看文档、看视频、多练习」。

### [P2] G6. 协作与取舍（按真实情况回答的框架）？
- **一句话回答**：这类题没有标准答案，用「情境—面对的权衡—怎么对齐—结果—反思」讲真实发生的事；如果项目是个人/学习项目，就如实说明，并用项目里真实的技术取舍展示决策过程，不要编团队冲突。
- **展开**：框架：① 情境（谁的需求、约束：时间/可靠性/复杂度/可观测性）；② 权衡（列至少两个方案及代价）；③ 对齐（用数据/实验/不变量说话）；④ 结果与反思。真实技术取舍素材：整批一个事务 vs 逐条事务（选整批换原子性与简单，代价长事务、坏数据毒化整批）；轮询 vs 消息队列（选 PostgreSQL 唯一事实来源 + 轮询 + 直推 gRPC，避免双写一致性，代价延迟与空事务，引入 MQ 也不能免费得到 exactly-once）；单 Leader 简单可靠 vs 多 Leader 扩展；约束兜底 vs 应用层检查（两层都做，以 DB 约束为准）。若被问团队分歧：按真实经历讲，没有就坦白项目主要是个人完成，并说你会怎么处理（复现问题、列选项与代价、用可验证证据对齐、必要时记录风险边界）。
- **追问与加分点**：被追问「对方坚持怎么办」：把分歧转成可验证假设，用测试/基准/演练结果决定；诚实主动说出已知不足（无鉴权、无分页、无 tracing）比被挖出来好。
- **陷阱**：不要编造团队规模、上线用户量、业务指标；本项目证据边界清楚，过度包装一问就穿。

### [P1] G7. 讲一次失败 / 做得不好的经历？
- **一句话回答**：用项目里真实发生的「早期只测了 once 幂等，cron 带 Idempotency-Key 的问题到演练 04 才暴露」：反思是只验证了 happy path 和 once 的幂等，没有按「幂等键作用域 × 资源生命周期」穷举组合，也没有在修复前保留失败证据；改进是把不变量/组合场景补进回归测试和演练。
- **展开**（STAR，可按真实分工替换）：
  - **情境**：幂等键需求只写了 once 的创建重放；cron 的 `Idempotency-Key` 语义没有单独定义。
  - **任务**：让 once 的创建与重放幂等，同时 cron 每次触发都要产生独立 execution。
  - **行动**：早期测试覆盖了 once 重放只产生 1 条 execution（[store_test.go:139-161](../test/integration/store_test.go)），但没有测「cron 带 key 两轮触发」；演练 04 给 cron 带 `drill-04` key 后问题暴露，修复为只有 once 继承 key（[materialize.go:78-87](../internal/store/postgres/materialize.go)），并补了 cron 两轮 `claimed=1 created=1 duplicates=0`、共 2 条 execution 的回归测试（[store_test.go:162-190](../test/integration/store_test.go)）。
  - **结果**：回归测试和演练 04 中 cron 持续产出成功 execution（`execution_id` 到 44，证据见 G2）；但修复前的失败现场没有保留（README 有文字记录，仓库没有当时日志/截图）。
  - **反思**：① 写测试时要按「资源生命周期 × 幂等键作用域」列组合，不只测主路径；② 发现缺陷先留证据（日志、查询结果、指标快照），再修复；③ 演练是发现「组合边界」的有效手段，但它不能替代单元/集成覆盖。
- **追问与加分点**：还可以补一个真实边界——没有更早为派发/结果路径写吞吐基准（仓库只有物化基准，H6）、没有在真实 K8s 集群部署（只有清单/渲染校验，见 11 §1）。被问「为什么没发现」——诚实说测试设计缺口 + 对幂等键语义理解不够细，不要甩锅给工具或他人。
- **陷阱**：不要编造一次没发生过的线上事故或团队冲突；不要把「失败」说成「其实我成功了」；不要说「修复前有监控截图」——仓库里没有。

### [P2] G8. 你的缺点是什么 / 如何面对压力？
- **一句话回答**：如实讲一个不影响核心职责、且已在改进的缺点：例如工程基础起步时偏弱、实现阶段有 AI 辅助，所以我把「真正理解」拆成可验证的功课——每条结论回到源码行号/测试/演练证据，每个机制能脱稿讲清「是什么、为什么、不这样会怎样、失败模式」；遇到不会的就直接说需要查，不硬编。
- **展开**：
  - 具体表现与改进动作：① 对不熟的 PostgreSQL 并发语义/etcd 行为，先用最小实验和测试验证（例如 READ COMMITTED 下 UPDATE 重查、`WithRev(R)` 与旧版注释 `rev+1` 的差异——注释已修正），再形成口述答案；② 用自测清单和「P0 必背」做暴露弱点的检查，答不顺的题回源码重读；③ 对项目里 AI 辅助写代码的部分，明确口径（实现有 AI 辅助，验收/表结构/演练/追问由我负责；关键路径我能指到文件和行号，没读过的细节不装懂；详见 [01 项目速览](01-project-overview.md) §9.3 与 [08 面试问答（上）](08-interview-qa-architecture.md) 的 AI 贡献题）。
  - 面对压力：面试被连续追问时，先重复/确认问题，按「结论 → 证据 → 边界」回答；不会的题先给思路再承认缺口，例如「这块仓库没有实现/没有实测，我的推断依据是……」。
- **追问与加分点**：面试官追问「这算缺点吗」——缺点要具体到行为和场景，不要用「我太追求完美」；也不要暴露「关键职责不能做」的硬伤。若项目是个人完成，就如实说，不要编团队冲突。
- **陷阱**：不要把「AI 写的」当成推脱；不要把「基础弱」说完就结束，要给出可验证的补法和当前能做到的证据。

### [P2] G9. 为什么选择我们 / 你的职业规划？
- **一句话回答**：把项目的技术方向投到岗位：如果面后端/基础架构/云原生/数据库，就说清你想继续做「把正确性落到数据层、把故障验证做成证据」的系统——这个项目里对应 PostgreSQL 不变量与事务、Go 并发与故障处理、etcd 选主、K8s/CI 交付；对公司的具体业务不要编，说「希望用在面试前了解到的公开信息继续学习」。
- **展开**：
  - **为什么选这个方向和岗位**：项目里最有成就感的不是功能清单，而是把 at-least-once、fencing、幂等、回收延迟这些语义落到可验证的约束与证据上（4 个演练、4 项不变量、29 个测试）；这对应基础架构/后端岗位的日常：写对并发与存储路径、能定位故障、能说清边界。
  - **能带来什么**：Go、PostgreSQL、etcd、gRPC、Prometheus、Kubernetes/Kustomize、CI/CD 的项目级实践；更重要的是不变量思维和「证据优先」的习惯（文档与代码冲突以源码/测试/证据为准）。
  - **职业规划（示例框架，按真实想法替换）**：1–2 年先把后端/存储基础打牢（SQL 与事务、Go 并发、分布式一致性、可观测性），能独立负责有状态服务的正确性与故障演练；再往基础架构/云原生或数据库方向深入。不要编「三年当总监」这种空话。
  - **如果被问「项目是 AI 写的吗」**：转口径——实现有 AI 辅助，但表结构、不变量、验收证据和每个机制的追问是我要能独立讲清的（见 [01 项目速览](01-project-overview.md) §9.3、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §6 红线）。
- **追问与加分点**：被问「为什么不去做更大规模的系统」——先把手上的 4 张表、1 个库、4 个演练做到能说清边界，再去谈分片和多租户（[11 §4](11-limitations-evolution.md)）；承认没上过生产、没在真实 K8s 部署过，但给出了可执行的验证计划。
- **陷阱**：不要编造对目标公司的具体业务/内部技术栈的了解；不要说「我什么都能做」；不要把「为什么选我们」答成「因为你们给机会」——给技术方向和岗位匹配的理由。

---

## H. 现场题

### [P0] H1. 手写物化 claim SQL 的思路
- **题目**：多个 materializer 实例并发把到期 schedule 变成 execution，写核心 SQL 并说明每一句。
- **参考答案**：

```sql
-- 一个事务内：认领到期 schedule + 推进它 + 插入 execution
SELECT <scheduleCols>
FROM schedules
WHERE status = 'active' AND next_run_at <= $1   -- $1 = 调用方传入的 now
ORDER BY next_run_at, id
LIMIT $2                                         -- batch
FOR UPDATE SKIP LOCKED;

-- 每条在 Go 里算 plan（once→completed / cron→next(now)），然后同事务：
UPDATE schedules SET next_run_at = $2, status = $3, updated_at = now() WHERE id = $1;
INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
VALUES ($1, $2, 'pending', $3, $4)
ON CONFLICT DO NOTHING;                          -- RowsAffected==1 → Created，否则 Duplicates
```

- **要点**：`FOR UPDATE SKIP LOCKED` 并发互不阻塞、不拿同一行，行锁到提交（[materialize.go:41-46](../internal/store/postgres/materialize.go)）；部分索引 `schedules_due_idx (next_run_at) WHERE status='active'` 与 WHERE 谓词对齐；`ORDER BY next_run_at, id` 确定性；同事务推进 schedule + 插 execution，保证 `plan` 出错/中途失败时整批回滚，不会留下「推进了 schedule 却没有 execution」的半状态；唯一冲突时 `ON CONFLICT DO NOTHING` 会按设计推进 schedule、不新增 execution 并计 `Duplicates`（应对重放/并发冲突，[materialize.go:88-99](../internal/store/postgres/materialize.go)）；`LIMIT` 控批，满批调用方立即拉下一批；`ON CONFLICT DO NOTHING`（无目标）同时兜住 `UNIQUE (schedule_id, scheduled_at)` 与 `executions_idem_key_uq`；幂等键只有 once 继承，cron 不继承（[materialize.go:78-87](../internal/store/postgres/materialize.go)）；`plan` 出错整批回滚（改进空间是单条事务 + 跳过坏数据）。
- **评分点**：SKIP LOCKED；行锁到提交 + 同事务推进；ON CONFLICT 与两类冲突；谓词与部分索引匹配（加分）；once/cron key 语义（加分）；坏数据毒化整批的取舍（加分）。
- **陷阱**：不加锁的 `SELECT ... LIMIT`；先 SELECT 再另开事务 UPDATE；口径说错（物化用调用方 `$1`，认领/回收用 DB `now()`）。

### [P1] H2. 手写 Equal Jitter
- **题目**：写带上限的指数退避 + Equal Jitter，说明边界。
- **参考答案**：

```go
// base = min(max, base * 2^(attempt-1))，attempt 从 1 开始
func BaseDelay(baseMS, maxMS int64, attempt int) time.Duration {
    if baseMS <= 0 { return 0 }
    if attempt < 1 { attempt = 1 }
    d := baseMS
    for i := 1; i < attempt; i++ {
        if d >= maxMS { break }        // 已封顶就停，防溢出
        d *= 2
    }
    if d > maxMS { d = maxMS }
    return time.Duration(d) * time.Millisecond
}
func EqualJitter(base time.Duration, r float64) time.Duration { // r ∈ [0,1) → [base/2, base]
    return time.Duration(float64(base) * (0.5 + r*0.5))
}
func Delay(baseMS, maxMS int64, attempt int) time.Duration {
    return EqualJitter(BaseDelay(baseMS, maxMS, attempt), rand.Float64())
}
```

- **要点**：这是仓库实现（[backoff.go:15-44](../internal/backoff/backoff.go)）；`BaseDelay(100,1000,attempt)` 对 attempt 1..5 为 100/200/400/800/1000ms；`attempt=0` 按 1；`base=0` 返回 0；`EqualJitter(1000ms, r)` 在 r=0/0.5/1 为 500/750/1000ms（[backoff_test.go:8-53](../internal/backoff/backoff_test.go)）；边界用循环 + `d>=maxMS` 提前停避免移位溢出；`maxMS<baseMS` 时被钳到 maxMS（调用方本应禁止，DB CHECK 保证 `max>=base`）。**区间口径**：`r` 来自 `rand.Float64()` / SQL `random()`，取值范围是 `[0,1)`，所以实际上界是半开区间 `[base/2, base)`（只有测试显式传 `r=1` 才能取到 `base`；仓库注释写 `[base/2, base]` 是不严谨的闭区间写法）。**生产事实**：Go 只调用 `BaseDelay` 算未抖动 base（[result.go:109](../internal/store/postgres/result.go)），抖动在 PG 用 `random()` 算（[result.go:113](../internal/store/postgres/result.go)、[reclaim.go:51-53](../internal/store/postgres/reclaim.go)）；`EqualJitter`/`Delay` 目前只被测试引用。
- **评分点**：公式；attempt 1 为基础值；封顶；防溢出/负数边界（加分）；知道生产 jitter 在 SQL 算、EqualJitter 只测试用（强加分）；Equal Jitter vs Full Jitter 取舍（加分）。
- **陷阱**：写成 `base * 2^attempt`（指数差 1）或 `rand(0, base)`。

### [P1] H3. 手写 rendezvous 选 Worker
- **题目**：N 个 Worker，给定 executionID 选一个，要求同一 ID 总选同一个，增删一个 Worker 时尽量少改映射。
- **参考答案**：

```go
func PickWorker(workers []registry.Worker, executionID int64) (string, bool) {
    if len(workers) == 0 { return "", false }
    bestIdx := 0
    var best uint64
    for i, w := range workers {
        h := fnv.New64a()
        fmt.Fprintf(h, "%d:%s", executionID, w.ID)
        x := h.Sum64()
        x ^= x >> 30; x *= 0xbf58476d1ce4e5b9   // mix64 finalizer：FNV 对短 key 分布不佳
        x ^= x >> 27; x *= 0x94d049bb133111eb
        x ^= x >> 31
        if i == 0 || x > best { best = x; bestIdx = i }
    }
    return workers[bestIdx].ID, true
}
```

- **要点**：仓库实现见 [dispatcher.go:57-81](../internal/dispatcher/dispatcher.go)；调用方传 `registry.Snapshot()`（按 ID 升序排序，保证遍历顺序确定，[registry.go:61-70](../internal/registry/registry.go)）。性质：每个 Worker 独立打分取最大；**移除**一个 Worker 时只有原本映射到它的 key 重新映射；**新增**一个 Worker 时只把原属于其他节点、但新节点分数更高的 key 迁给它（不是「只影响新节点」——新节点原本没有 key）；`hash % N` 增删都会整体重排，一致性哈希环需要虚拟节点与维护状态，rendezvous 无状态、实现简单、天然支持权重，代价是 O(W)/次。分数相同保留先遍历到的（严格 `>`）；空列表返回 `ok=false`，`ClaimForDispatch` 整批回滚返回 `ErrNoWorker`（[dispatch.go:93-99](../internal/store/postgres/dispatch.go)）。
- **评分点**：HRW 思路；确定性；最小扰动要区分「移除」和「新增」；空列表与 tie-break（加分）；与取模/一致性哈希对比（加分）；哈希输入只有 executionID 与 workerID、不含 attempt 号，所以**注册表快照的 Worker 集合不变时**重试会再选同一个（有新 Worker 上线或旧 Worker 下线则可能改变）。
- **陷阱**：写成 `hash % len(workers)`；遍历未排序 map（Go map 随机）；把「增删只影响原本映射到它的 key」当成对新增也成立。

### [P0] H4. 找出给定代码中的竞态或 bug

**题目**：看下面两段代码，指出问题、后果与修复。

```go
// 版本 A（错误写法示例，不是仓库现有代码）：记录执行结果
func recordResult(ctx context.Context, tx pgx.Tx, fence int64) error {
    var status string
    if err := tx.QueryRow(ctx, `SELECT status FROM attempts WHERE fence_token = $1`, fence).Scan(&status); err != nil {
        return err
    }
    if status != "running" { return nil }
    _, err := tx.Exec(ctx, `UPDATE attempts SET status = 'succeeded', finished_at = now() WHERE fence_token = $1`, fence)
    return err
}

// 版本 B（演练 04 修复前的真实写法简化版）：决定 execution 的 idempotency_key
var keyArg any
if sc.IdempotencyKey != nil {
    keyArg = *sc.IdempotencyKey   // 所有 kind 都继承
}
tx.Exec(ctx, `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
              VALUES ($1, $2, 'pending', $3, $4) ON CONFLICT DO NOTHING`, ...)
```

- **参考答案（版本 A）**：bug 是 TOCTOU（先查后改，非原子）。READ COMMITTED 下 `SELECT` 看到 `running` 后，回收事务可能提交把该 attempt 改成 `exec_timeout`，随后不带状态条件的 `UPDATE ... WHERE fence_token=$1` 把终态 attempt 覆盖回 `succeeded`，违反「终态不可变」，可能把已回收并重试的 execution 错标成功；并发阻塞后也不会重查 status（WHERE 没有 status）。修复：合成一条条件更新并检查命中：

```sql
UPDATE attempts SET status = 'succeeded', finished_at = now()
WHERE fence_token = $1 AND status = 'running'
RETURNING execution_id, attempt_no, worker_id
```

  `pgx.ErrNoRows` 即栅栏拒绝，返回 `Applied=false, nil`（与 [result.go:57-66](../internal/store/postgres/result.go) 一致）。加分：说出 READ COMMITTED 下 UPDATE 对锁冲突行会重查 WHERE；不要只答「加事务」——原代码已在 `tx` 里，问题是判断与修改分成了两条语句。
- **参考答案（版本 B）**：bug 是 cron 的 execution 不应继承 schedule 的 `Idempotency-Key`。`executions_idem_key_uq` 是 `WHERE idempotency_key IS NOT NULL` 的唯一索引；cron 第二次触发用同一个 key，`ON CONFLICT DO NOTHING` 返回 0 行计 `Duplicates`，后续每次触发都被吞掉，cron 只会真正执行一次。修复：仅 `once` 继承（[materialize.go:84-87](../internal/store/postgres/materialize.go)），回归测试 [store_test.go:162-190](../test/integration/store_test.go)；可指出这是演练 04 发现过的真实缺陷。
- **评分点**：A 指出竞态窗口、具体并发场景（回收先提交）、后果（终态被覆盖）、条件更新 + 命中检查（必须），READ COMMITTED 重查/隔离级别（强加分）；B 指出唯一索引 + `ON CONFLICT DO NOTHING` 交互、仅 once 继承（必须），真实缺陷来源（加分）。

### [P0] H5. 解释给定 SQL 的结果

**题目**：表数据如下（`now` 记为 T），执行 `ReclaimExpired(ctx, "sched-x", 10)`（SQL 见 [03 数据模型与正确性不变量](03-data-model-correctness.md) §5.6 与 [reclaim.go:26-78](../internal/store/postgres/reclaim.go)，要点见 A3），问：哪些 attempt 被关闭、各自变成什么状态；execution 101/103 变成什么；写了几条审计、事件类型是什么；execution 101 的 `next_attempt_at` 落在什么范围；Go 返回的 `ReclaimResult` 各字段是多少。

```
attempts:
 fence_token | execution_id | status      | ack_deadline | ack_at | exec_deadline | finished_at
 11          | 101          | pending_ack | T-1s         | NULL   | NULL          | NULL
 12          | 102          | running     | T-10s        | T-10s  | T+5s          | NULL
 13          | 103          | running     | T-20s        | T-20s  | T-1s          | NULL
 14          | 104          | succeeded   | T-10s        | T-10s  | T+5s          | T-2s

executions:
 id  | status    | attempt_count | max_attempts | backoff_base_ms | backoff_max_ms
 101 | running   | 1             | 3            | 200             | 1000
 102 | running   | 1             | 2            | 200             | 1000
 103 | running   | 2             | 2            | 200             | 1000
 104 | succeeded | 1             | 1            | 200             | 1000
```

- **参考答案**：
  1. `expired`：fence 11 命中（`pending_ack` 且 `ack_deadline=T-1s <= T`）→ `ack_timeout`；fence 12 不命中（`exec_deadline=T+5s > T`）；fence 13 命中（`running` 且 `exec_deadline=T-1s <= T`）→ `exec_timeout`；fence 14 不命中（`succeeded` 不在两种活跃态）。
  2. `closed_attempts`：11 → `status='ack_timeout'`、`finished_at=now()`、`error_code='ack_timeout'`、`duration_ms=NULL`；13 → `status='exec_timeout'`、`finished_at=now()`、`error_code='exec_timeout'`、`duration_ms=GREATEST(0, now-ack_at)` ≈ 20s ≈ 20000ms。
  3. `decided`：101 `attempt_count=1 < max_attempts=3` → `pending`，`next_attempt_at = now + LEAST(1000, 200*2^0)/1000 * (0.5+random*0.5)` 秒 = `now + [100ms, 200ms)`，`finished_at=NULL`，`last_error='ack_timeout'`，`base_delay_ms=200`；103 `attempt_count=2 >= max_attempts=2` → `failed`，`next_attempt_at=NULL`，`finished_at=now()`，`last_error='exec_timeout'`，`base_delay_ms=min(1000, 200*2^1)=400`（终态不用于调度）；102、104 不受影响。
  4. `audited`：每条 decided 行 2 条，共 **4 条**，actor 都是 `sched-x`：exec 101（fence 11）`attempt.ack_timeout` + `execution.retry_scheduled`（`reason=ack_timeout, attempt_no=1, next_attempt_at=..., execution_status=pending, backoff_base_ms=200`）；exec 103（fence 13）`attempt.exec_timeout` + `execution.failed`（`reason=exec_timeout, attempt_no=2, next_attempt_at=null, execution_status=failed, backoff_base_ms=400`）。
  5. 外层返回 2 行 `(101, pending, ack_timeout)`、`(103, failed, exec_timeout)`；Go 统计 `AckTimeouts=1, ExecTimeouts=1, Retried=1, Failed=1`。
- **追问**：审计里的 `attempt_no` 取的是 `attempt_count`（认领时它与 `attempt_no` 相等，[dispatch.go:58,108-110](../internal/store/postgres/dispatch.go)、[reclaim.go:70-72](../internal/store/postgres/reclaim.go)）；若某 fence 的 execution `status` 不是 `running`，`decided` 不输出它：attempt 已关闭但不计入返回值、不写审计。
- **评分点**：11/13 选中并分类正确；12 不选理由；101 回 pending 且 base=200、范围 `[100,200)`ms；103 终态 failed 且因 `attempt_count>=max_attempts`；4 条审计与类型；返回计数（加分）。
- **陷阱**：指数是 `attempt_count - 1`（101 的 attempt_count=1 → 指数 0 → base 200 不是 400）；`duration_ms` 只有 `exec_timeout` 才算；`audited` 未被引用仍会执行。

### [P1] H6. 估算 50,000 到期任务需要多少写入 / 多久
- **题目**：50,000 条到期 schedule 要物化，大概多少写入、多久？如果这些 execution 还要全部派发并成功回调呢？
- **参考答案**（严格区分实测与按代码估算）：
  - **实测**（[local.json](../hack/bench/results/local.json)，2026-12-28 本机）：`schedules=50000`、`materializers=4`、`batch_size=200`；耗时 **24.0767812s**，吞吐 **2,076.69 exec/s**，单条物化 P99 **5.23 ms**（直方图插值），`executions_count=50000`、`duplicate_groups=0`、`duplicates_metric=0`。批次 50,000/200=250 批，4 个 worker 约 62.5 批/worker，每批约 0.385s，平均每条约 1.93ms/worker。
  - **物化写入（按代码数）**：每条到期 schedule 一次 `UPDATE schedules` + 一次 `INSERT executions` = 2 次行写；50,000 条 ≈ **100,000 次行写**，约 4,152 行写/秒。另有索引维护：executions 有 PK、`UNIQUE(schedule_id, scheduled_at)`、`executions_dispatch_idx`（pending 态会进）、`executions_idem_key_uq`（key 为 NULL 时不进）；schedule 更新动 `schedules_due_idx`（`id` 主键不变，不动 PK 索引）。都是单行语句，无批量 VALUES。
  - **派发 + 结果（没有基准，按代码估算，面试要明说）**：一条成功 execution 从认领到结果落库约 10 次 SQL 往返（不含物化，9 次写 + 1 次 `SELECT ... FOR UPDATE` 加锁读）：认领 `UPDATE executions`、`INSERT attempts`、`INSERT audit(dispatched)`；`MarkAcked` `UPDATE attempts`、`INSERT audit(acked)`；`ApplyResult` `UPDATE attempts`、`SELECT ... FOR UPDATE executions`（加锁读，不是写）、`UPDATE executions`、`INSERT audit(attempt.succeeded)`、`INSERT audit(execution.succeeded)`。持久化行数：每条成功 execution 留 1 行 execution + 1 行 attempt + 4 行 audit = 6 行（once schedule 还会多 1 次 schedule 行的 UPDATE 置 completed，不新增行），50,000 条约 30 万行新增；失败重试更多。耗时：物化 24.08s 是实测；派发/结果路径仓库没有任何吞吐基准，不能给可信数字——瓶颈候选是单 Dispatcher 循环逐条 `INSERT attempts` + `INSERT audit`、默认并发 64；要承诺前应先写类似 `test/bench/materialize` 的 dispatch 基准。
  - 口径提醒：2,076.69 exec/s 只说明「本机单场景下物化路径」，不含网络回调、gRPC、派发、审计，不是系统端到端吞吐。
- **评分点**：直接引用实测且口径准确；算清每条物化 2 次行写/总量；区分实测与估算；派发行数估算有依据（加分）；主动指出无 dispatch 基准（强加分）。
- **陷阱**：不要把 2,076.69 exec/s 说成「系统吞吐」；不要编派发吞吐；不要遗漏审计行数。

### [P1] H7. 手写有界并发派发器（信号量 + errgroup 两种写法）
- **题目**：给定 `tasks []Task`，最多同时处理 N 个，`ctx` 取消时停止启动新任务并等已启动任务返回；分别用 channel 信号量和 `errgroup` 实现，并说明与 `dispatcher.go` 的对应关系。
- **参考答案**：

```go
// 写法 1：带缓冲 channel 当信号量（项目 dispatcher.go:88-90,145-159 用的就是这种）
func RunAll(ctx context.Context, tasks []Task, limit int, handle func(context.Context, Task)) {
    sem := make(chan struct{}, limit)
    var wg sync.WaitGroup
    defer wg.Wait() // 函数返回时等在途 goroutine 全部结束
    for _, t := range tasks {
        select {
        case sem <- struct{}{}: // 槽位满则阻塞，实现有界并发
        case <-ctx.Done():
            return // 不再启动新任务；defer wg.Wait() 等已在途任务退出
        }
        wg.Add(1)
        go func(t Task) {
            defer wg.Done()
            defer func() { <-sem }() // LIFO：先释放槽位，再 wg.Done
            handle(ctx, t)
        }(t)
    }
}

// 写法 2：golang.org/x/sync/errgroup（Go 1.20+ 有 SetLimit；项目未引入）
func RunAllErrgroup(ctx context.Context, tasks []Task, limit int, handle func(context.Context, Task) error) error {
    g, ctx := errgroup.WithContext(ctx)
    g.SetLimit(limit) // g.Go 超过上限时阻塞，等价于有界并发
    for _, t := range tasks {
        t := t // Go 1.22 前需要；go 1.27.5 可省略
        g.Go(func() error { return handle(ctx, t) })
    }
    return g.Wait()
}
```

- **要点**：信号量 = 带缓冲 channel 的发送/接收；主循环在 `sem <-` 处阻塞，不会无限起 goroutine；`defer wg.Wait()` 保证「返回前已启动的都结束」；`handle` 必须响应 ctx（在阻塞点检查或把 ctx 传下去），否则 `wg.Wait()` 会卡住。与项目的对应：`dispatcher.Run` 用 `sem := make(chan struct{}, d.concurrency)` 限制在途，每个 attempt 起一个 goroutine，`defer wg.Wait()`；`d.concurrency` 默认 64，满槽时主循环不会先去 `ClaimForDispatch` 下一批；`defer wg.Done()` 与 `defer func(){<-sem}()` 的 LIFO 顺序是先释放槽位再 wg.Done（[dispatcher.go:88-90,145-159](../internal/dispatcher/dispatcher.go)）。`errgroup` 的差异：默认一个 goroutine 返回非 nil error 会取消 `ctx` 并让 `Wait` 返回第一个错误；项目的 dispatcher 不这样做——单次派发失败只记 WARN 并返回，靠数据库 deadline 回收和重试，所以没有用 `errgroup`（`x/sync` 只在 go.mod 里是间接依赖，[go.mod](../go.mod)）。`errgroup` 不会自动 recover panic；goroutine 内 panic 仍会崩进程。
- **评分点**：有界并发（信号量或 `SetLimit`）；ctx 取消停止启动新任务；等已启动任务完成；`sem` 释放不泄漏；能说出两种写法在错误传播上的差异；能对应到 `dispatcher.go`。
- **陷阱**：在循环里 `go handle(ctx, t)` 不设上限（等于 Worker 无上限风险）；拿到 items 后不 `wg.Wait` 就退出、让 goroutine 泄漏；把 `defer wg.Wait()` 写在 `return` 之后（不可达）；忽略 `handle` 是否响应 ctx。

### [P1] H8. 手写带超时、错误分类的 HTTP 回调（以及为什么 Worker 不重试）
- **题目**：写一个函数，对给定 URL 发 HTTP 回调，单次超时由调用方控制，区分成功/非 2xx/超时/网络错误，限制响应体大小；再说明本项目为什么不在 Worker 内重试。
- **参考答案**：

```go
// 对应 internal/worker/worker.go:58-124，可简化后手写
func Do(ctx context.Context, cb Callback, timeout time.Duration, client *http.Client) Result {
    start := time.Now()
    if timeout > 0 {
        var cancel context.CancelFunc
        ctx, cancel = context.WithTimeout(ctx, timeout) // 每次回调独立超时
        defer cancel()
    }
    var body io.Reader
    if len(cb.Body) > 0 { body = bytes.NewReader(cb.Body) }
    req, err := http.NewRequestWithContext(ctx, cb.Method, cb.URL, body)
    if err != nil { return Result{Outcome: "network_error", ErrorCode: "network_error", Duration: time.Since(start)} }
    for k, v := range cb.Headers { req.Header.Set(k, v) }
    resp, err := client.Do(req)
    if err != nil {
        outcome, code := classify(ctx, err)
        return Result{Outcome: outcome, ErrorCode: code, ErrorMessage: err.Error(), Duration: time.Since(start)}
    }
    defer resp.Body.Close()
    _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // 防止恶意/超大响应体
    if resp.StatusCode >= 200 && resp.StatusCode < 300 {
        return Result{Success: true, HTTPStatus: int32(resp.StatusCode), Outcome: "http_2xx", Duration: time.Since(start)}
    }
    return Result{HTTPStatus: int32(resp.StatusCode), Outcome: "http_non_2xx", ErrorCode: "http_non_2xx",
        ErrorMessage: fmt.Sprintf("HTTP %d", resp.StatusCode), Duration: time.Since(start)}
}

func classify(ctx context.Context, err error) (outcome, code string) {
    if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
        return "timeout", "timeout"
    }
    var ne net.Error
    if errors.As(err, &ne) && ne.Timeout() { return "timeout", "timeout" }
    return "network_error", "network_error"
}
```

- **要点**：每次回调 `context.WithTimeout(ctx, timeout)` 再 `defer cancel()`；`http.NewRequestWithContext` 绑定 ctx；错误分类先看 `ctx.Err()`/`context.DeadlineExceeded`，再看 `net.Error.Timeout()`（`errors.As`），其余归 `network_error`；响应体用 `io.LimitReader(..., 64<<10)` 读完丢弃并 `Close()`，防连接泄漏/大响应；2xx 成功，其余 `http_non_2xx`（重定向默认跟随最多 10 次，302→200 会被记成功，这是已知缺口/SSRF 面）。项目 `http.Client` **没有设 `Timeout`**，`ResponseHeaderTimeout: 0`，单次超时来自每请求 ctx；Transport 复用连接（`MaxIdleConns 256`、`MaxIdleConnsPerHost 128`、`IdleConnTimeout 90s`、`TLSHandshakeTimeout 10s`、`Proxy: http.ProxyFromEnvironment`，[cmd/worker/main.go:79-86](../cmd/worker/main.go)）。
- **为什么 Worker 不重试**：重试是 attempt 级语义，由数据库状态机统一处理——失败结果经 `ApplyResult` 回到 `pending`，按 `backoff` 等抖动计算 `next_attempt_at`，最多 `max_attempts` 次；超时/断流则由 `ReclaimExpired` 回收后再派发（A3、A5、C3）。如果 Worker 在单次 attempt 内自己重试，会和 `timeout_ms` 的总预算、attempt 计数和审计事件对不上，也可能让一个 attempt 超过 `exec_deadline` 被执行超时回收；如果面试要求写「带重试的 HTTP 调用」，要明确重试次数、每次超时、总超时（`context.WithTimeout` 包住整个重试循环）以及幂等性，并说明这是额外练习、不是项目实现。
- **评分点**：ctx 超时 + cancel；错误分类；2xx 判定；响应体 LimitReader + Close；知道 Client.Timeout 未设、重定向默认跟随；知道重试在 DB attempt 层。
- **陷阱**：把 `http.Client.Timeout` 说成已设；说「无 Ack 时 Worker 肯定没执行所以可以安全重试」（ACK 可能已发出但没回到 Dispatcher，见 A4/C2）；在 Worker 内写无限重试或忽略 `timeout_ms`。

### [P1] H9. 找 goroutine 泄漏 / 竞态（代码审阅题）
- **题目**：下面代码有哪些并发/资源问题？后果是什么？怎么用工具定位、怎么修？

```go
func startWork(ctx context.Context) {
    ticker := time.NewTicker(time.Second) // A
    ch := make(chan int)                  // B
    m := map[string]int{}
    for i := 0; i < 10; i++ {
        go func() {
            m[fmt.Sprint(i)]++            // C（D：Go <1.22 的循环变量捕获）
            select {
            case <-ticker.C:
            case <-ctx.Done():
                return
            }
        }()
    }
    go func() { ch <- 1 }()               // E
}
```

- **参考答案**：
  - **A ticker 未停止**：`time.NewTicker` 没有 `defer ticker.Stop()`，函数返回后定时器资源仍未被显式释放（Go 1.23+ 对不可达 timer/ticker 有 GC 优化，但标准做法仍是 `Stop`；如果 goroutine 放在循环里持续 `select`，未停止的 ticker 会一直驱动它，`ctx` 不取消就不退出）。修复：`defer ticker.Stop()`，并确保循环/goroutine 在 `ctx.Done()` 时退出（项目 `reclaimer.go:40-41`、`dispatcher.go:92-93` 都有 `defer ticker.Stop()`）；ticker 应由拥有它的 goroutine 负责停止。
  - **B/E unbuffered channel 无接收方**：`ch := make(chan int)` 无缓冲，`go func(){ ch <- 1 }()` 会永远阻塞，造成 goroutine 泄漏（若函数里没人接收）。修复：确实要传递就提供接收方/关闭协调，或用带缓冲 channel，或者干脆不用 channel。
  - **C map 并发写**：10 个 goroutine 同时写同一个 `map`，触发运行时 fatal error（`concurrent map writes`），`recover` 也救不了，整进程退出。修复：用 `sync.Mutex` 保护（或每个 goroutine 写各自结果再合并，或 `sync.Map` 视场景）。项目里 `Registry.workers` 用 `sync.RWMutex`、`Dispatcher.conns` 用 `sync.Mutex`（B11）。
  - **D 循环变量捕获**：在 Go 1.22 之前，`go func(){ use(i) }()` 里的 `i` 是循环变量（所有 goroutine 可能都看到最后一次值）；本项目 `go.mod` 是 Go 1.27.5（[go.mod:3](../go.mod)），循环变量每轮独立，不是 bug；老版本写法要 `i := i` / 作为参数传入。项目中 `dispatcher.go:146` 的 `it := it` 就是兼容旧版的防御写法。
  - **context 与生命周期**：如果 `ctx` 是 `context.Background()` 且从未取消，示例中的 goroutine 至少会等到下一次 tick 才返回；若写成 `for { select { ... } }` 循环等待，就会永久存活。调用方必须传入可取消的 ctx 并管理生命周期；goroutine 数量不能靠「函数返回就自动回收」。
  - **工具定位**：① `go test -race` 能报出 C（如果是不同 goroutine 同时读写 map 或共享变量）；② `runtime.NumGoroutine()` 前后对比、重复调用看是否单调增长；③ goroutine dump（`SIGQUIT` 或 pprof goroutine，项目当前没有 pprof 端点，见 B12）；④ Prometheus `go_goroutines` 指标（项目 Go collector 已暴露）。修复后复查 `-race`、`go vet`、goroutine 数回落。
- **评分点**：至少指出 ticker/Stop、无接收方 channel 泄漏、map 并发写、循环变量版本差异；能给修复；能说 `-race` 和 goroutine dump 的定位方式；知道项目的 mutex/ticker Stop 惯例。
- **陷阱**：说「Go 会自动回收所有 goroutine」；以为 `recover` 能捕获并发 map 写；把 `i` 捕获在当前 go 1.27.5 项目里当成 bug（要注明版本）。

### [P1] H10. SQL 现场题：基于四张表写统计查询
- **题目**：表结构见 [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)（`schedules`、`executions`、`attempts`、`audit_events`）。写出以下查询：① 每个 schedule 最近一次成功执行；② 每个 schedule 的成功/失败数与成功率；③ 首次尝试即成功 vs 重试后成功的分布；④ 被回收（`ack_timeout`/`exec_timeout`）后又最终成功的 execution，以及它的 attempt 时间线；⑤ 最近 24 小时按小时的终态数量，以及最老的 pending 积压。这些是 SQL 练习，仓库没有这些报表的实现或性能实测。
- **参考答案**（PostgreSQL 语法）：

```sql
-- ① 每个 schedule 最近一次成功执行（DISTINCT ON 需要 ORDER BY 以 schedule_id 开头）
SELECT DISTINCT ON (e.schedule_id)
       e.schedule_id, e.id, e.scheduled_at, e.finished_at
FROM executions e
WHERE e.status = 'succeeded'
ORDER BY e.schedule_id, e.scheduled_at DESC, e.id DESC;

-- ② 每个 schedule 的成功/失败数与成功率（成功率分母用终态总数，NULLIF 防 0）
SELECT schedule_id,
       count(*) FILTER (WHERE status = 'succeeded') AS succeeded,
       count(*) FILTER (WHERE status = 'failed')    AS failed,
       round(100.0 * count(*) FILTER (WHERE status = 'succeeded')
             / NULLIF(count(*) FILTER (WHERE status IN ('succeeded', 'failed')), 0), 2) AS success_rate_pct
FROM executions
WHERE status IN ('succeeded', 'failed')
GROUP BY schedule_id;

-- ③ 首次尝试即成功 vs 重试后成功
SELECT CASE WHEN e.attempt_count = 1 THEN 'first_try' ELSE 'retried' END AS bucket,
       count(*) AS executions
FROM executions e
WHERE e.status = 'succeeded'
GROUP BY 1
ORDER BY 1;

-- ④ 曾被回收但最终成功的 execution，以及某 execution 的 attempt/fence 时间线
SELECT e.id, e.attempt_count
FROM executions e
WHERE e.status = 'succeeded'
  AND EXISTS (SELECT 1 FROM attempts a
              WHERE a.execution_id = e.id
                AND a.status IN ('ack_timeout', 'exec_timeout'));

SELECT a.execution_id, a.fence_token, a.attempt_no, a.status,
       a.dispatched_at, a.ack_at, a.exec_deadline, a.finished_at
FROM attempts a
WHERE a.execution_id = $1
ORDER BY a.fence_token;

-- ⑤ 最近 24 小时按小时终态数量；最老 pending 积压
SELECT date_trunc('hour', finished_at) AS hour,
       count(*) FILTER (WHERE status = 'succeeded') AS succeeded,
       count(*) FILTER (WHERE status = 'failed')    AS failed
FROM executions
WHERE status IN ('succeeded', 'failed')
  AND finished_at >= now() - interval '24 hours'
GROUP BY 1
ORDER BY 1;

SELECT id, schedule_id, next_attempt_at, now() - next_attempt_at AS overdue
FROM executions
WHERE status = 'pending' AND next_attempt_at <= now()
ORDER BY next_attempt_at, id
LIMIT 20;
```

- **要点**：`DISTINCT ON` 是 PostgreSQL 特有，ORDER BY 的最左列要和 DISTINCT ON 一致；`FILTER (WHERE ...)` 是标准 SQL 的聚合过滤，MySQL 可用 `SUM(CASE WHEN ... THEN 1 ELSE 0 END)` 或窗口函数替代；`100.0` 避免整数除法；`NULLIF` 防除零；`date_trunc` 按小时分桶。
- **索引与性能**：`executions_schedule_idx (schedule_id, scheduled_at DESC)` 能帮助 ① 按 schedule 取最近（但 `status` 过滤无索引，可能扫该 schedule 下较多行）；④ 的 timeline 走 `attempts_execution_idx (execution_id, fence_token)`；⑤ 的 pending 查询可部分利用 `executions_dispatch_idx (next_attempt_at) WHERE status='pending'`，但 `ORDER BY next_attempt_at, id` 的 `id` tie-break 还需排序；② 的 group by schedule 和 ⑤ 的按小时统计没有现成索引，数据量大需汇总表/索引（仓库没有这些实现与 EXPLAIN 证据，面试要说明是分析判断）。
- **MySQL 对照**：MySQL 没有 `DISTINCT ON`，用窗口函数 `ROW_NUMBER() OVER (PARTITION BY schedule_id ORDER BY scheduled_at DESC, id DESC)` 或相关子查询；没有 `FILTER` 用 `SUM(CASE ...)`；`date_trunc` 用 `DATE_FORMAT(finished_at, '%Y-%m-%d %H:00:00')`。这正是 A14/A15 的横向知识。
- **评分点**：5 个查询都能写出；指标口径（成功率分母、按 `attempt_count` 判重试）；时间线排序与索引对应；能说出 PG/MySQL 语法差异和索引缺口。
- **陷阱**：`count(*)` 不分状态直接当分母；`DISTINCT ON` 后 ORDER BY 不匹配报错；把 `attempt_count` 和 `attempt_no` 混用（前者是 execution 的尝试总数，后者是单条 attempt 序号）；声称这些查询已实现或有性能数据。

### [P1] H11. EXPLAIN 与索引选择：给定查询怎么判断走哪个索引？
- **题目**：现有表 `executions` 有 PK `id`、`UNIQUE (schedule_id, scheduled_at)`、`executions_schedule_idx (schedule_id, scheduled_at DESC)`、`executions_dispatch_idx (next_attempt_at) WHERE status='pending'`。比较下面三条查询，推断可能的索引使用与问题，必要时建议新索引：
  1. `SELECT * FROM executions WHERE schedule_id = $1 ORDER BY id DESC LIMIT 10;`
  2. `SELECT * FROM executions WHERE schedule_id = $1 ORDER BY scheduled_at DESC LIMIT 10;`
  3. `SELECT * FROM executions WHERE schedule_id = $1 AND status = 'pending' ORDER BY next_attempt_at LIMIT 10;`
- **参考答案**：
  - 查询 1：过滤 `schedule_id` + `ORDER BY id DESC`。没有 `(schedule_id, id DESC)` 复合索引；优化器可能选择按主键 `id` 反向扫描并逐行过滤 `schedule_id`（如果该 schedule 行很稀疏，会扫大量行），或者用 `executions_schedule_idx` 过滤 `schedule_id` 后在内存排序。当前 `ListExecutions` 正是按 `id DESC` 排序、且有 `schedule_id`/`status` 过滤（[queries.go:66-100](../internal/store/postgres/queries.go)），属于 A8 提到的索引缺口。高频时应加 `(schedule_id, id DESC)`（若同时按 status 过滤，再考虑 `(schedule_id, status, id DESC)` 或部分索引）。
  - 查询 2：过滤 `schedule_id` + `ORDER BY scheduled_at DESC`。`executions_schedule_idx (schedule_id, scheduled_at DESC)` 或唯一约束 `(schedule_id, scheduled_at)` 的 B-tree 反向扫描都能匹配等值 + 排序，理论上可避免排序；但 `executions_schedule_idx` 与唯一约束前缀重复，属于可删的冗余候选（A8）——`UNIQUE (schedule_id, scheduled_at)` 的索引反向扫也能服务这个顺序，删前需用 `EXPLAIN` 验证。
  - 查询 3：过滤 `schedule_id` + `status='pending'` + 排序 `next_attempt_at`。`executions_dispatch_idx (next_attempt_at) WHERE status='pending'` 只匹配 status 谓词和排序，不包含 `schedule_id`，可能扫描全局 pending 再过滤；若此查询频繁，加 `(schedule_id, next_attempt_at) WHERE status='pending'` 更合适。
  - **验证方法**：不要在面试里编 `type=ref, rows=...`；仓库没有保留 EXPLAIN 输出。正确回答是「按索引定义推断候选计划，再用 `EXPLAIN (ANALYZE, BUFFERS)` 看实际是否用了索引、估算行数与实际行数、是否出现排序/临时文件或大量 Buffers 读取」。PG 的计划还受表统计信息、数据分布、是否走 Index Only Scan（可见性映射）、小表优先 Seq Scan 影响；InnoDB 侧对应 `EXPLAIN` 的 `type/key/rows/Extra`（A15）。
- **追问与加分点**：如果面试官给出「`ORDER BY scheduled_at DESC` 的查询已经能走唯一索引反向扫，那 `executions_schedule_idx` 为什么多余」——答：唯一约束已经创建了同前缀 B-tree，PG 的 B-tree 可以反向扫描，不需要再建 DESC 索引；但这是按索引结构判断，仍应 `EXPLAIN` 验证后再删。若问「为什么 `ListExecutions` 的 `status` 过滤没有索引」——因为当前 `WHERE status=? ORDER BY id DESC` 没有对应复合索引，大表会扫描很多行，改进方向是 `(status, id DESC)` 或部分索引 + keyset 分页（A8/A10）。
- **评分点**：三条查询分别说出匹配/不匹配的索引；知道 B-tree 可反向扫、唯一约束隐含索引；知道部分索引必须谓词匹配；强调 EXPLAIN 实测而不是背 plan；能给出新增复合索引建议。
- **陷阱**：断言「一定走 `executions_schedule_idx`」；忽略 `ORDER BY id` 与 `(schedule_id, scheduled_at)` 不匹配；把 `executions_schedule_idx` 当成必须保留（可能是冗余，见 A8）；声称仓库有 EXPLAIN 证据。

---

## 自测清单

**1. `attempts_one_active_uq` 的完整定义？与 `domain.IsActiveAttempt`、`verify-invariants.sql` 的关系？**

<details><summary>参考答案</summary>

`CREATE UNIQUE INDEX attempts_one_active_uq ON attempts (execution_id) WHERE status IN ('pending_ack','running')`（[0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql)）。三处用同一活跃集合：`domain.IsActiveAttempt`（[domain.go:140-141](../internal/domain/domain.go)）、`verify-invariants.sql:3-10`（每 execution 活跃 attempt >1 组数须为 0）、`TestDatabaseConstraints`（第二条活跃 attempt 报 23505，[store_test.go:225-236](../test/integration/store_test.go)）。

</details>

**2. `ReclaimExpired` 的 4 个 CTE 分别做什么？`audited` 未被外层引用为什么也执行？**

<details><summary>参考答案</summary>

`expired` 选过期 attempt 并 `FOR UPDATE SKIP LOCKED`；`closed_attempts` 关闭 attempt（`ack_timeout`/`exec_timeout`、`finished_at`、`error_code`、仅 `exec_timeout` 算 `duration_ms`）；`decided` 把 `running` execution 改为 `pending`（抖动退避）或 `failed`；`audited` 用 `CROSS JOIN LATERAL (VALUES ...)` 写两条审计。PostgreSQL 保证数据修改 CTE 即使不被外层引用也执行一次（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)，完整逐句见 [03 数据模型与正确性不变量](03-data-model-correctness.md) §5.6）。

</details>

**3. 为什么 `ApplyResult` 第一条 SQL 是 `UPDATE attempts ... WHERE fence_token=$1 AND status='running'` 而不是先 SELECT？READ COMMITTED 起了什么作用？**

<details><summary>参考答案</summary>

避免 TOCTOU：条件更新一条语句原子完成加锁与重检。READ COMMITTED 下 UPDATE 遇到被并发事务锁住的行会等待，对方提交后用最新版本重查 WHERE，不满足则跳过；回收先提交时 `status` 已是 `exec_timeout`，UPDATE 命中 0 行，返回 `Applied=false, nil`（[result.go:57-66](../internal/store/postgres/result.go)），不覆盖终态。注意 READ COMMITTED 是每条语句取新快照，不是「读到最新数据」的保证；安全来自条件写在 UPDATE 里 + 行锁 + 提交后重查。

</details>

**4. `CreateSchedule` 并发收到两个相同 `Idempotency-Key` 会怎样？物化时 cron 的 key 为什么不传给 execution？**

<details><summary>参考答案</summary>

`INSERT ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING RETURNING ...`；后到者等前者事务结束后返回 0 行，再按 key 回查已有行返回 `replayed=true`，API 返回 200 + `Idempotent-Replayed: true`（[schedules.go:94-118](../internal/store/postgres/schedules.go)、[api.go:110-116](../internal/api/api.go)）。cron 不继承 key 是因为 `executions_idem_key_uq` 是全局部分唯一索引，继承会让第一次之后的每次触发都被 `ON CONFLICT DO NOTHING` 吞掉（[materialize.go:78-87](../internal/store/postgres/materialize.go)）。修复前该场景没有保留失败日志，验证靠回归测试和演练 04（见 G2）。

</details>

**5. 演练 04 中同步复制、`target_session_attrs=read-write`、`connect_timeout=3` 各解决什么？实测数字？**

<details><summary>参考答案</summary>

演练脚本先手工设置 `synchronous_commit=on`、`synchronous_standby_names='*'` 并确认 `sync_state=sync`；在这个配置下（同步提交、同步备库确认、手工 `pg_promote` 提升同步备库），已提交数据在备库存在、切主不丢；它是手工演练，不是自动 failover，也不能外推为任何故障都不丢。`target_session_attrs=read-write` 让 pgx 拒绝只读备库、只连可写节点（提升前日志 `ValidateConnect failed: read only connection`）；`connect_timeout=3` 限制单主机连接等待，避免停主库后长时间卡住。实测：停主库→备库可写 8.313s（含 `docker stop -t 5`）；停机后 10.131s 恢复成功执行；故障时刻 6/6、07:46:55 快照 12/12、failed=0；不变量全 0；Scheduler 未切主。

</details>

**6. Go 并发模型用了哪些同步原语？gRPC 连接缓存有什么问题？`-race` 在哪里跑？**

<details><summary>参考答案</summary>

只用标准库：`sync.WaitGroup`（`runTerm`、`materializer.Run`、`dispatcher.Run`）、`sync.Mutex`（dispatcher `conns`）、`sync.RWMutex`（registry `workers`）；没有 `errgroup`（`x/sync` 只是间接依赖）。`connFor` 按地址永久缓存 `*grpc.ClientConn`、明文 insecure、无清理/关闭，Worker 地址变化会泄漏连接；Worker 的 `Execute` 流也没有并发上限。`-race` 在 CI `race` job（单元）与 `integration` job（`go test -tags=integration -race`）运行；只能发现执行到的竞争，不等于没有竞态。

</details>

**7. etcd 挂了会发生什么？演练 03 证明了什么、没证明什么？**

<details><summary>参考答案</summary>

分两条路径：① 仅 Worker 失联、etcd 健康：Worker 租约 TTL（默认 5s）到期 → etcd 删 key → Leader Watch 收到 DELETE → 注册表移除该 Worker（演练 02：key 6.546s 过期、注册表 7.076s 降为 1）；② etcd 整体不可用或失去 quorum：Leader 收不到 Watch DELETE，本地注册表保持旧快照、不会自动变空；Scheduler 自身 Session 续约失败 → `sess.Done()` → `termCtx` 取消（默认选举 TTL 10s，演练 compose 3s）→ 四循环退出、无新 Leader，Worker 也无法注册/续约；在失主前窗口旧 Leader 可能短暂继续派发。已提交到 PG 的状态记录不受 etcd 故障影响（持久性取决于 PG 复制/备份）；恢复 quorum 后重新选主、重新注册、按 DB deadline 回收过期 attempt。仓库没有 etcd 整体失去 quorum 的专项演练，上面第②条是代码推演。演练 03 杀了 3 节点中的 Raft Leader，2.096s 选出新 Raft Leader（term 2→3）、2.719s 后控制面检查通过、故障前后任务均成功、resync=0；**没有**发生 Scheduler 选主切换（`scheduler-b` 全程 Leader；历史证据 summary.md 里 `yes (0 -> 1 acquisitions ...)` 是旧脚本 `ACQ_BEFORE` 只统计单实例前值的误算，README/SKELETON 已更正、脚本已修复，但历史证据不改写）。

</details>

**8. `@every 1s` 和 `*/5 * * * * *` 哪个能用？还有哪些容易被打脸的「文档 vs 代码」差异？**

<details><summary>参考答案</summary>

只有 `@every 1s`（及标准 5 段）能用：`CronParser` 只开了 Minute|Hour|Dom|Month|Dow|Descriptor，没有 Second，6 段会解析失败被 API 返回 400（[schedule.go:19](../internal/schedule/schedule.go)、[schedule_test.go:84-91](../internal/schedule/schedule_test.go)）。其他易错点（多数旧版文档/注释出入已于 2026-12-28 修正，但正确口径仍要记住）：演练 03 从未发生 Scheduler 选主切换（旧证据 summary.md 的 `0 -> 1` 是旧脚本误算，README/SKELETON 已更正、脚本已修复，历史证据不改写）；README 验证记录有 `:latest` 但 release workflow 无显式 latest 规则；K8s base Secret 已改为多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位，但仍是 `CHANGE_ME`、未在真实集群验证、生产必须替换；registry 旧注释曾写 rev+1，已修正为 `WithRev(R)`（从 R 起 Watch 包含式、可能重放一次，PUT/DELETE 幂等）；`loop_running` 只有 materializer/reclaimer/dispatcher 三个循环（无 registry-watch；SKELETON 旧写四循环已同步为三循环）；`execution.created` 审计事件不存在；`attempt_duration_seconds` 的旧 Help 写 from ACK to finish，已修正为回调耗时（`Result.DurationMs`）；`connect_timeout` 的「约 2 分钟」只有叙述没有历史日志；普通 Gauge（如 `tick_scheduler_leader`）未 Set 也以 0 暴露，`NoLeader` 在全部 Scheduler 消失时是空向量不会触发；`NoWorkers`/`PendingBacklog` 的跨实例 `sum` 会混入旧 Leader 残留 gauge；`WorkerNotRegistered` 未过滤 job 会命中 Scheduler。

</details>

---

## 事实核对与文档边界

- 行号基于 2026-12-28 同步修正后的仓库状态（基线提交 `dbf8e8d`，加随后提交的同步修正）用 Read 核对；数字来自 [README.md](../README.md) §6/§7/§9、[local.json](../hack/bench/results/local.json) 与 [演练汇总](../hack/drills/evidence/run-all-20261228T074331Z/summary.md)。
- 已修正的文档/注释出入（原问题 + 现行口径，均以源码、测试、CI 配置与演练证据为准）：README 的 6 段 cron 示例 `*/5 * * * * *` 改为 `@every 5s` 并写明只支持 5 段 + 描述符（[README.md:100,120,155](../README.md)）；状态拼写 `cancelled` 改为 `canceled`；选主测试的「~17–18ms」改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」（测试断言 `<3s`、演练 01 实测 1.060s）；演练 03 的 `0 -> 1 acquisitions` 是旧脚本误算，README/SKELETON 已更正为「Scheduler 未发生选主切换」、脚本已修复（历史证据 summary.md 保留旧输出不改写）；`loop_running` 旧写四循环已同步为三循环（registry-watch 未打点，`runTerm` 仍等四个循环全退）；K8s base Secret 旧为单主机占位，现为多主机 + `target_session_attrs=read-write&connect_timeout=3` 占位（仍 `CHANGE_ME`、未在真实集群验证）；registry 注释 `rev+1` 改为 `WithRev(R)`（包含式，R 的事件可能重放一次，PUT/DELETE 幂等）；`attempt_duration_seconds` 的 Help 改为回调耗时 `Result.DurationMs`；SKELETON 的 `TestRegistryCompactionResync` / `reclaim.sql` 改为实际名 `TestRegistrySnapshotWatchAndCompactionResync` / `reclaim.go`；SKELETON.md:342 伪代码 `WithRev(R + 1)` 改为 `WithRev(R)`；README 目录树 `hack/bench/` 笔误改为 `bench/results/` 并注明源码在 `test/bench/materialize`；README.md:210-211 集成测试示例端口 `55432` 改为 `55433` 并注明 compose 未映射 etcd；`:latest` 仍只在 GitHub 远端记录可核对（release workflow 无显式 latest 规则）。
- 跨文档：架构与流程见 [02 架构设计](02-architecture.md)，不变量与表结构见 [03 数据模型与正确性不变量](03-data-model-correctness.md)，逐行代码见 [04 核心代码走读](04-code-walkthrough.md)，故障演练见 [05 高可用机制与故障演练](05-high-availability-drills.md)，性能与可观测性见 [06 性能基线、可观测性与审计](06-performance-observability.md)，测试与交付见 [07 测试、CI/CD 与部署交付](07-engineering-delivery.md)，已知不足与演进见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)。
