# 07 测试、CI/CD 与部署交付

> 一句话结论：这个项目的正确性靠「19 个单元测试 + 10 个跑在真实 PostgreSQL 15 / etcd v3.5.17 上的集成测试」守住，靠 4 个并行 CI job 做门禁，靠 `v*` tag 触发 Release 构建并推送 GHCR，靠 Kustomize + Argo CD 清单（**仅渲染校验，未上真实集群**）表达部署顺序。本文所有数字、行号均以仓库源码、配置与 `hack/drills/evidence/` 为准。

## 读完这篇你能回答什么

- 测试金字塔每一层在本项目里具体有哪些测试、分别验证什么不变量。
- 为什么这个小系统不靠 mock，而是起真实 PostgreSQL 与 etcd 做集成测试。
- 面试官问「CI 怎么防回归」时，能讲清 4 个 job 各自的命令、失败含义，以及首轮 CI 真实抓出的可执行位问题。
- 能完整讲出 `v0.1.1` 从提交到镜像再到 prod overlay 的交付链，并诚实说明 Argo CD 哪一步没有真的执行。
- 能解释 Dockerfile 每一层在做什么、镜像为什么是非 root、Kustomize base 的 8 个资源各自解决什么问题。
- 能回答多副本迁移、滚动更新 Leader 切换、Secret 管理、回滚、集成测试防 flaky 等工程化追问。

---

## 1. 测试策略总览

### 1.1 测试金字塔：单元 19 个 + 集成 10 个

```mermaid
flowchart TD
    A["集成测试 10 个 Test（//go:build integration）<br/>真实 PostgreSQL 15 + etcd v3.5.17 + httptest 回调 + 真实 gRPC Worker"] --> B["单元测试 19 个 Test（无构建标签）<br/>api 4 / backoff 3 / dispatcher 2 / domain 2 / materializer 4 / schedule 4"]
    B --> C["静态检查：gofmt、go vet、go build<br/>CI unit job 每轮必跑"]
```

| 层 | 文件 | Test 函数数 | 依赖 | 怎么跑 |
|---|---|---:|---|---|
| 单元 | `internal/api/api_test.go` | 4 | 无 | `go test -count=1 ./...` |
| 单元 | `internal/backoff/backoff_test.go` | 3 | 无 | 同上 |
| 单元 | `internal/dispatcher/pick_test.go` | 2 | 无 | 同上 |
| 单元 | `internal/domain/domain_test.go` | 2 | 无 | 同上 |
| 单元 | `internal/materializer/plan_test.go` | 4 | 无 | 同上 |
| 单元 | `internal/schedule/schedule_test.go` | 4 | 无（内嵌 `time/tzdata`） | 同上 |
| 集成 | `test/integration/store_test.go` | 5 | PG + etcd 环境变量（经 `newEnv`） | `go test -tags=integration -count=1 ./...` |
| 集成 | `test/integration/election_test.go` | 1 | PG + etcd（经 `newEnv`） | 同上 |
| 集成 | `test/integration/e2e_test.go` | 2 | PG + etcd + httptest 回调 + 真实 Worker gRPC | 同上 |
| 集成 | `internal/registry/registry_integration_test.go` | 2 | 仅 etcd（直接读 `TICK_TEST_ETCD_ENDPOINT`） | 同上 |

- 合计 **29 个 Test 函数**（单测 19 + 带 `//go:build integration` 标签的集成 10）；仓库中没有 `Benchmark*`、`Fuzz*`、`t.Run` 子测试（`grep` 核对）；`test/bench/materialize` 是独立 `main` 包压测工具，不是 Go benchmark。
- 集成测试的公共 helper 是 `test/integration/helpers_test.go`，它本身没有 Test；`internal/registry` 的 2 个集成测试带同一构建标签但不在 `test/integration` 目录，`./...` 会跑到，按目录找容易漏。

### 1.2 为什么用真实 PG/etcd，而不是大量 mock

- **是什么**：mock（替身）是用假实现替换真实依赖，只验证调用顺序；集成测试直接连真实数据库与真实 etcd。
- **为什么这么设计**：本项目的正确性核心几乎全在数据库与 etcd 的语义里——部分唯一索引 `attempts_one_active_uq`、`fence_token` 的 `IDENTITY` 单调、attempts 表的 8 条 CHECK（3 条字段级 + 5 条状态-时间对应）、`FOR UPDATE SKIP LOCKED` 认领、单条 CTE 回收、`ON CONFLICT DO NOTHING` 物化、etcd 租约过期与 Watch compact。mock 无法证明这些约束「真的会拒绝非法状态」，只能证明代码「调用了某个方法」。
- **不这样会怎样**：如果只 mock store，SQL 写错一个 WHERE 条件、少加一个约束，单测照样全绿，故障演练里才会暴露。
- **面试怎么答**：「关键不变量下沉到 PostgreSQL 约束与 SQL 里，测试就对着真实 PG/etcd 断言这些不变量；只有纯函数（cron 计算、退避、选 Worker、Plan 决策、请求校验）和 HTTP 回调用 httptest 这种进程内真实服务代替。」唯一可控注入点是 `registry_integration_test.go:56-68` 用 `reg.watchFn` 钩子喂入一个真实形状的 compacted WatchResponse，其余全走真 etcd。
- **诚实边界**：`internal/worker` 的 `Executor` 错误分类、`internal/dispatcher` 的 `handleAttempt`、`internal/config` 的校验解析都没有独立单测；`api_test.go` 只测 `buildCreateInput`，HTTP handler 只被 e2e 覆盖。这是缺口，见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)。

### 1.3 race、vet、gofmt 各管什么

| 工具 | 是什么 | 抓什么问题 | 本仓库怎么用 |
|---|---|---|---|
| `go test -race` | Go 竞态检测器（race detector），给内存访问插桩，发现未同步的并发读写 | 四个循环共享的 registry、metrics、channel 的并发读写冲突 | CI `race` job 跑 `go test -race -count=1 ./...`（`ci.yml:46`）；`integration` job 也带 `-race`（`ci.yml:90`）；Windows 本地需要 gcc（README.md:206、347） |
| `go vet` | 静态分析器，检查格式化串、可疑锁拷贝、不可达代码等 | 低级但真实的错误 | CI `unit` job（`ci.yml:30`）；Makefile `vet` |
| `gofmt -l .` | 格式检查 | 格式不一致导致的 diff 噪音 | CI `unit` job：非空就 `exit 1`（`ci.yml:21-28`）；**Makefile 的 `fmt` 只格式化不检查** |
| `go build ./...` | 全量编译 | 编译错误、未使用的导入 | CI `unit` job（`ci.yml:32`）；Makefile 的 `ci` 目标不含它 |

---

## 2. 单元测试清单

| 测试文件:行 | Test 函数 | 测什么 | 关键断言 |
|---|---|---|---|
| [api_test.go:23](../internal/api/api_test.go) | `TestBuildCreateInputCronDefaults` | 合法 cron 请求的默认值与校验 | `CallbackMethod=POST`；默认 `TimeoutMS=30000`、`MaxAttempts=3`、`BackoffBaseMS=1000`、`BackoffMaxMS=60000`；`Asia/Shanghai` 的 `0 9 * * *` 在 `2026-12-28T00:00Z` 算出 `NextRunAt=2026-12-28T01:00Z`；`RunAt=nil` |
| [api_test.go:45](../internal/api/api_test.go) | `TestBuildCreateInputOnce` | once 请求显式字段 | `Kind=once`、`RunAt==NextRunAt==run_at`；method 归一为大写 `PUT`；`timeout_ms=1234`、`max_attempts=5`、backoff 50/500 原样保留；`CallbackBody` 保留 `{"x":1}` |
| [api_test.go:75](../internal/api/api_test.go) | `TestBuildCreateInputValidation` | 14 个非法输入表驱动 | 每例都报错且错误文本含指定子串：空 `name`、`kind=weekly`、cron 缺 `cron_expr`、cron 带 `run_at`、`99 * * * *`、`Mars/Olympus`、`ftp://` 与相对回调地址、`TRACE`、`timeout_ms=-1`、`max_attempts=-1`、`max<base`、once 缺 `run_at`、once 带 `cron_expr` |
| [api_test.go:114](../internal/api/api_test.go) | `TestBuildCreateInputRejectsInvalidBody` | `callback.body` 是坏 JSON `{"broken"` | 必须报错 |
| [backoff_test.go:8](../internal/backoff/backoff_test.go) | `TestBaseDelay` | 指数退避上界，9 组表驱动 | `100/1000` 下 attempt 1..4 = 100/200/400/800ms，attempt 5 与 60 封顶 1000ms；attempt 0 夹到 1；`base=0` 返回 0；`base==max=50` 返回 50ms |
| [backoff_test.go:31](../internal/backoff/backoff_test.go) | `TestEqualJitterBounds` | Equal Jitter 区间 | `r=0/0.5/1` 分别得 500ms/750ms/1000ms（`base/2` 到 `base` 线性） |
| [backoff_test.go:44](../internal/backoff/backoff_test.go) | `TestDelayWithinEqualJitterRange` | 随机抖动不出界 | attempt 1..8 各采样 50 次，结果都落在 `[BaseDelay/2, BaseDelay]` |
| [pick_test.go:9](../internal/dispatcher/pick_test.go) | `TestPickWorkerDeterministicAndBounded` | rendezvous 选 Worker 的确定性与分布 | 3 个 Worker、execution id 1..1000：`ok=true`；同 id 两次结果一致；3 个 Worker 都有命中；每个命中 200..500 次 |
| [pick_test.go:39](../internal/dispatcher/pick_test.go) | `TestPickWorkerEmpty` | 空 Worker 列表 | 返回 `ok=false` |
| [domain_test.go:5](../internal/domain/domain_test.go) | `TestAttemptStatusHelpers` | attempt 状态辅助函数 | `pending_ack`/`running` 为 active 非终态；`succeeded`/`failed`/`ack_timeout`/`exec_timeout` 非 active 为终态 |
| [domain_test.go:24](../internal/domain/domain_test.go) | `TestExecutionStatusHelpers` | execution 状态辅助函数 | `pending`/`running` 非终态；`succeeded`/`failed` 终态 |
| [plan_test.go:14](../internal/materializer/plan_test.go) | `TestPlanOnce` | once 物化决策 | `ScheduledAt=runAt`、`NextRunAt=nil`、`NewStatus=completed` |
| [plan_test.go:32](../internal/materializer/plan_test.go) | `TestPlanCron` | cron 逾期 30 分钟 | `ScheduledAt` 保留被认领的 `next_run_at`（不提前到 now）；`NextRunAt` 推进到上海 09:00（`01:00Z`）；状态仍 `active` |
| [plan_test.go:55](../internal/materializer/plan_test.go) | `TestPlanCronSkipsMissedOccurrences` | misfire 策略 skip（漏 3 天） | 只物化被认领的那一次，`NextRunAt` 直接跳到 `2026-12-28T09:00Z`，不补跑 |
| [plan_test.go:71](../internal/materializer/plan_test.go) | `TestPlanErrors` | 5 个非法 schedule | once 无 `RunAt`、cron 无 `CronExpr`、坏表达式 `bad`、坏时区 `Bad/Zone`、未知 `kind=weekly` 全部报错 |
| [schedule_test.go:8](../internal/schedule/schedule_test.go) | `TestNextCronUsesIANATimezone` | IANA 时区语义 | `Asia/Shanghai` 的 `0 9 * * *` 得到当地 09:00（UTC 01:00）且 `Location()=Asia/Shanghai`；同样输入按 UTC 会晚 8 小时 |
| [schedule_test.go:38](../internal/schedule/schedule_test.go) | `TestNextCronDSTTransitions` | 美国夏令时切换 | 2026-03-08 09:00 = `13:00Z`（EDT），距前一天 23h；2026-11-01 09:00 = `14:00Z`（EST），距前一天 25h |
| [schedule_test.go:73](../internal/schedule/schedule_test.go) | `TestNextCronDescriptor` | 描述符 `@every 1s` | 下一次落在 `(now, now+2s]` 内 |
| [schedule_test.go:84](../internal/schedule/schedule_test.go) | `TestNextCronErrors` | 非法 cron | 空表达式、`not a cron`、6 段 `* * * * * *`、坏时区、空时区全部报错 |

> 注意：`TestNextCronErrors` 明确把 6 段表达式判为非法，`schedule.go:19` 的 parser 也没有 `cron.Second`；旧版 README.md:120 曾误写「支持带秒的 6 段（如 `*/5 * * * * *`）」，已于 2026-12-28 修正为「只支持标准 5 段与描述符，不支持含秒的 6 段」（README.md:100 的示例也改为 `"cron_expr": "@every 5s"`）。面试不要讲错：不支持 6 段，秒级用 `@every`，按 `@every 1s` 讲即可。

---

## 3. 集成测试清单

### 3.1 机制：构建标签、环境变量与 helper

- 共有 5 个文件第 1 行带 `//go:build integration`（build tag，构建标签）：`test/integration` 下的 `store_test.go`、`election_test.go`、`e2e_test.go`、`helpers_test.go`（无 Test 的 helper，但缺它 `-tags=integration` 也编译不过），以及 `internal/registry/registry_integration_test.go`。所以默认 `go test ./...` 不会编译它们；必须加 `-tags=integration`。含 Test 函数的是其中 4 个文件、共 10 个集成测试。
- 环境变量：`TICK_TEST_PG_DSN`（回退 `TICK_DATABASE_URL`，都为空则 `t.Skip`，`helpers_test.go:29-39`）与 `TICK_TEST_ETCD_ENDPOINT`（为空 `t.Skip`，`helpers_test.go:41-48`）。
- `newEnv(t)`（`helpers_test.go:56-95`）每个测试都做四件事：连 PG 并 `Ping` → `store.Migrate`（第 70 行，跑真实迁移）→ `TRUNCATE audit_events, attempts, executions, schedules RESTART IDENTITY CASCADE`（第 74 行）→ 连 etcd 并生成唯一前缀 `/tick-test/<测试名>/<UnixNano>/`（第 84 行）；`t.Cleanup` 删除 etcd 前缀、关 client、关 pool（第 87-93 行）。
- 因为共享同一个库并 TRUNCATE，这些测试**不能并行**（没有 `t.Parallel`）；隔离靠「清表 + 唯一 etcd 前缀」。
- 运行命令：`go test -tags=integration -count=1 ./...`（`Makefile:30-31`）；CI 额外加 `-race`（`ci.yml:90`）。

### 3.2 清单

| 文件:行 | Test 函数 | 场景 | 关键断言 | 使用的真实依赖 |
|---|---|---|---|---|
| [store_test.go:47](../test/integration/store_test.go) | `TestMaterializeConsistencyAndIdempotency` | 1000 条到期 schedule（偶 once / 奇 cron），4 goroutine 并发 `MaterializeBatch(50, now, Plan)`；再跑一轮；再造 once/cron 的 `Idempotency-Key` 场景 | 见 3.3 | PG + etcd（经 `newEnv`） |
| [store_test.go:203](../test/integration/store_test.go) | `TestDatabaseConstraints` | 绕过应用直接 SQL 插 attempts | 第二个活跃 attempt 报 `23505 attempts_one_active_uq`；`pending_ack` 带 `ack_at`、`succeeded` 缺 `finished_at` 均报 `23514` CHECK；合法 `ack_timeout` 可插入；两次插入 `fence_token` 严格递增 | PG |
| [store_test.go:273](../test/integration/store_test.go) | `TestReclaimCTE` | once、`max_attempts=2`：先 ACK 超时回收，再执行超时回收 | 第一轮 `AckTimeouts=1, Retried=1, Failed=0`，execution 回 `pending`、`attempt_count=1`，attempt1 `ack_timeout` 且三个时间/时长字段为 NULL，重试延迟约 `[50,100]ms`，审计 `actor_id=sched-A`、`reason=ack_timeout`；第二轮 `ExecTimeouts=1, Failed=1`，execution `failed`、`last_error=exec_timeout`，attempt2 `duration_ms>=1500`，`actor_id=sched-B`；`CountActiveAttemptsPerExecution` 为空；再回收是 no-op | PG |
| [store_test.go:427](../test/integration/store_test.go) | `TestApplyResultFencingAndBackoff` | `max_attempts=3`、backoff 200/1000：ACK、重复 ACK、未知 token、失败重试、旧 token 迟到结果、新 token 成功、重放结果 | 第二次 `MarkAcked` 返回 `false,nil`；`fence1+1000` 被拒（`Applied=false`）；失败后 execution 回 `pending`、`RetryBaseMS=200`、延迟约 `[100,200]ms`；`fence2>fence1`；旧 token `Applied=false`；新 token 成功且 execution `finished_at` 非空、`last_error=nil`；重放 `Applied=false`；审计出现 6 类事件 | PG |
| [store_test.go:557](../test/integration/store_test.go) | `TestReclaimExhaustedImmediately` | `max_attempts=1`，ACK 超时后回收 | 直接 `AckTimeouts=1, Failed=1, Retried=0`，execution `failed`、`last_error=ack_timeout` | PG |
| [election_test.go:22](../test/integration/election_test.go) | `TestElectionFailoverCancelsTerm` | 两个真实 elector（TTL 2s）竞争，删除 leader key 模拟故障 | 见 3.6 | PG + etcd |
| [e2e_test.go:99](../test/integration/e2e_test.go) | `TestEndToEndAPI` | 真实 API Handler + 真实 Scheduler + 真实 Worker + httptest 回调，5 段场景 | 见 3.8 | PG + etcd + httptest |
| [e2e_test.go:361](../test/integration/e2e_test.go) | `TestSchedulerFailover` | 两个真实 Scheduler + 1 个 Worker + 每 20ms 轮询不变量，删除 leader key | 见 3.9 | PG + etcd + httptest + gRPC |
| [registry_integration_test.go:29](../internal/registry/registry_integration_test.go) | `TestRegistrySnapshotWatchAndCompactionResync` | 首次 Watch 注入 compacted/canceled 响应，之后走真实 Watch | 见 3.7 | 仅 etcd |
| [registry_integration_test.go:164](../internal/registry/registry_integration_test.go) | `TestRegistryPicksUpPreExistingWorkers` | etcd 里已有 worker，再启动 registry | 5s 内 `Count()==1` 且 `Get` 得到 `127.0.0.1:9100`；初始快照不计入 resync（`RegistryResync==0`） | 仅 etcd |

### 3.3 重点一：物化幂等与 cron + Idempotency-Key 回归

- 断言：并发物化 1000 条得到 `claimed=1000, created=1000, duplicates=0`（`store_test.go:93-101`）；SQL 核对 `executions=1000`、重复 `(schedule_id, scheduled_at)` 组为 0、500 条 once 为 `completed` 且 `next_run_at IS NULL`、cron 中没有 `status<>'active' OR next_run_at<=now()` 的行（103-128）；再跑一轮 `0/0`（130-137）。
- once 幂等重放：同 key 第二次创建返回 `replayed=true` 且是同一个 schedule ID；物化后该 key 只有 1 条 execution（139-160）。
- **cron + key 回归**（演练 04 发现的真实缺陷的回归测试，162-190）：cron 调度创建时带 key，但每次触发的 execution 不能继承 key，否则第二次起被 `executions_idem_key_uq` 吞掉。修复点在 [materialize.go:78-91](../internal/store/postgres/materialize.go)：

```go
// materialize.go:78-87（节选）
// Cron schedules fire many times, so their executions must NOT inherit the key -
// otherwise executions_idem_key_uq would swallow every firing after the first.
var keyArg any
if sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil {
    keyArg = *sc.IdempotencyKey
}
```

- 测试把 `schedules.idempotency_key` 手动改成 `cron-idem-key`，把 `next_run_at` 拨到期并物化两轮：每轮都 `claimed=1, created=1, duplicates=0`，两轮共 2 条 execution（`store_test.go:172-190`）；最后直接 SQL 插同 key 必须报 `23505` + 约束名 `executions_idem_key_uq`（194-199）。
- **面试口径**：这个用例证明两件事——重复物化安全靠 `executions` 的 `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING`；`Idempotency-Key` 只属于 once 调度，cron 的每次触发不能被它吞掉。被追问「为什么 cron 不继承 key」时，直接指向 `materialize.go:78-91` 和这段回归测试。

### 3.4 重点二：约束测试

`TestDatabaseConstraints` 不只测应用行为，而是直接用 SQL 试探数据库自己的底线：同一 execution 第二条 `pending_ack` 或 `running` 都被 `attempts_one_active_uq` 拒绝（`store_test.go:224-236`）；状态与时间字段的 CHECK 把非法组合挡在 `23514`（239-250）；合法 `ack_timeout` 能插入（253-256）；`fence_token` 是 `IDENTITY` 列，后插入的严格更大（259-266）。

- **面试口径**：约束不是装饰。应用层条件更新是第一道闸，数据库约束是最后兜底；测试绕过应用直接用 SQL 证明非法状态「真的插不进去」，而不是只证明代码「调用了某个方法」。

### 3.5 重点三：结果栅栏与迟到结果

`TestApplyResultFencingAndBackoff` 按时间顺序验证「只有当前活跃 attempt 能写结果」：

1. `fence1` ACK 后重复 `MarkAcked` 返回 `false,nil`（`store_test.go:451-453`）——ACK 本身也被栅栏保护。
2. `fence1+1000` 的结果 `Applied=false`（456-461）。
3. `fence1` 报 HTTP 500 失败：`Applied=true`，attempt `failed`，execution 回 `pending`，算出退避 `RetryBaseMS=200` 且 `NextAttemptAt` 非空（464-480）。
4. `fence2` 认领并 ACK 后，用旧 `fence1` 迟到成功结果 → `Applied=false`（508-513）；用 `fence2` 成功 → attempt 与 execution 都 `succeeded`（515-527）；同一结果重放 → `Applied=false`（530-535）。
5. 审计里出现 `attempt.dispatched/acked/failed/succeeded`、`execution.retry_scheduled/succeeded` 六类事件（543-552）。

- **面试口径**：结论是「只有当前活跃 attempt 的 `fence_token` 能改结果」——写入语句带 `WHERE fence_token = $1` 与状态条件，所以旧 token 迟到不会覆盖新结果，同一结果重放也不会二次生效（`Applied=false`）。

### 3.6 重点四：回收 CTE 各分支

`TestReclaimCTE` 覆盖回收单条 CTE 的四个结果字段与两条分支：

- **ACK 超时 → 重试**：把 `dispatched_at` 拨早、`ack_deadline` 拨到过去，`ReclaimExpired(sched-A)` 返回 `AckTimeouts=1, ExecTimeouts=0, Retried=1, Failed=0`（`store_test.go:301-303`）；attempt1 被标 `ack_timeout`、`ack_at/exec_deadline/duration_ms` 为 NULL、`finished_at` 非空（312-315）；重试延迟落在约 `[50,100]ms`（317-323）；审计含 `attempt.ack_timeout` 与 `execution.retry_scheduled`，`actor_id=sched-A`，detail 里 `reason=ack_timeout`、`backoff_base_ms=100`（326-350）。
- **执行超时 → 终结**：`sched-B` 回收 `running` 过期的 attempt2，返回 `ExecTimeouts=1, Failed=1, Retried=0, AckTimeouts=0`（378-380）；execution `failed`、`last_error=exec_timeout`；attempt2 `exec_timeout` 且四个时间/时长字段齐全，`duration_ms>=1500`（约 3000，389-395）；两次回收 `actor_id` 不同（401-412）；回收后无活跃 attempt，再回收是 no-op（415-421）。
- **重试耗尽**：`TestReclaimExhaustedImmediately`（`max_attempts=1`）一次回收直接 `Failed`，不排重试。

- **面试口径**：回收是一条数据修改 CTE（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)）：`FOR UPDATE SKIP LOCKED` 取出到期的 `pending_ack`/`running` attempt，按超时类型关 attempt，再按 `attempt_count >= max_attempts` 决定把 execution 置 `failed` 还是回 `pending`（并按 Equal Jitter 算 `next_attempt_at`），最后写 `attempt.*` 与 `execution.retry_scheduled/failed` 审计，整个动作在一个事务里；测试覆盖了「ACK 超时→重试」「执行超时→终结」「重试耗尽」三条路径。

### 3.7 重点五：选主故障切换（核实「17–18ms」）

- `TestElectionFailoverCancelsTerm`：两个 `election.New`（TTL 2s）竞争真实 etcd；leader 回调在 `termCtx.Done()` 后上报 `canceled`；删除 leader key 后，测试断言：旧 leader 被 cancel、另一实例 acquire，**`takeover <= 3s`**（`election_test.go:106-108`）；旧 key 消失但前缀下仍有候选 key（112-119）；新 leader 的 `Leader` gauge 3s 内为 1（126-128）；cancel 后两个 elector 5s 内退出（131-138）。
- **口径核实**：旧版 README.md:215 曾写「~17–18ms 取消任期」，在仓库的测试断言、日志、证据里都找不到，已于 2026-12-28 改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」（`election_test.go:105` 只 `t.Logf` 实测 takeover，不写死毫秒）。面试仍不要背 17–18ms，请说「测试断言 3s 内接管」，或引用演练 01 的实测 **1.060s** 接管（[05 高可用机制与故障演练](05-high-availability-drills.md)）。
- **面试口径**：不背 17–18ms；讲「删除 leader key 或租约过期后，旧任期 context 被取消、另一实例在 3s 断言内接管；演练 01 实测 1.060s」。再补一句：取消任期靠 `termCtx` 传播给循环与 registry，接管由 etcd 租约与竞选产生。

### 3.8 重点六：注册表 compact 重同步

`TestRegistrySnapshotWatchAndCompactionResync` 用 `reg.watchFn` 钩子让第一次 Watch 返回 `Canceled=true, CompactRevision=rev-1` 的响应（`registry_integration_test.go:56-68`），之后走真实 Watch：断言 5s 内 `RegistryResync>=1`（76-81）、注入确实被使用（82-84）、快照按 ID 排序（112-114）、更新地址可见（117-128）、删除 w1 后只剩 w2（132-138）、坏 JSON 与无地址 value 被忽略且 gauge=1（141-149）、cancel 后 `Run` 3s 内返回 nil（151-159）。另一个测试确认启动前已存在的 Worker 会被初始快照加载，且初始快照不算 resync（`registry_integration_test.go:189-202`）。

- **面试口径**：Watch 收到 `Canceled` 或 `CompactRevision != 0` 时不放弃，而是回到循环开头重新 `Get` 全量快照并 `replace` 覆盖本地 map，`RegistryResync` 计数加一（初始快照不算 resync）。测试唯一可控注入点是 `watchFn`，只注入一次 compacted 响应，其余全走真实 etcd。

### 3.9 重点七：端到端 API 五段场景

`TestEndToEndAPI` 启动真实 Scheduler（配置见 `e2e_test.go:32-50`：物化 25ms、派发 20ms、回收 50ms、ACK 超时 500ms、选举 TTL 2s）、真实 Worker gRPC、`api.New(...).Handler()` 的 httptest 服务，等 `Leader==1 && Registry().Count()==1`（145-147）后依次验证：

| 段 | 行号 | 场景 | 关键断言 |
|---|---|---|---|
| 1 | 149-229 | once 成功 + `Idempotency-Key: e2e-key-1` 重放 + 回调头/体校验 | 首次 201；同 key 不同 body 重放返回 200 + `Idempotent-Replayed: true` 且仍是原任务；8s 内 execution `succeeded`、回调命中 1 次；attempt 字段齐全（`HTTPStatus=200` 等）；审计 4 类事件 `actor_id=sched-e2e-1` |
| 2 | 231-264 | 回调 `/fail` 返回 500，`max_attempts=2` | execution `failed`、2 个 attempt 都是 `failed` 且 `HTTPStatus=500`、`error_code=http_non_2xx`；`fence_token` 递增；回调命中 2 次 |
| 3 | 266-288 | `timeout_ms=200` 打 `/slow`（睡 2s） | execution `failed`，唯一 attempt 错误码 `timeout`，`duration_ms<=1500`（证明截止时间真的生效） |
| 4 | 290-329 | cron `@every 1s` 多次触发 + pause | 8s 内至少 2 条 `succeeded`；pause 后等 1.2s 再等 1.6s 总数不变；重复 pause 返回 409 |
| 5 | 331-343 | 输入校验 | 缺 `run_at` → 400；坏 JSON → 400；不存在的 schedule → 404 |

- **面试口径**：e2e 不 mock 任何组件：真实 Scheduler 循环、真实 Worker gRPC 流、真实 PostgreSQL 与 etcd，只有回调服务是进程内 `httptest`；它验证的是「API 创建 → 物化 → 派发 → 回调 → 结果与重试 / pause」整条链路。

### 3.10 重点八：双 Scheduler 切换与「至多一个活跃 attempt」

`TestSchedulerFailover`（`e2e_test.go:361`）同时跑两个真实 Scheduler（`sched-A`/`sched-B`）和一个 Worker，创建 `@every 1s` cron；后台 goroutine 每 20ms 调一次 `CountActiveAttemptsPerExecution`，累计「同一 execution 出现多个活跃 attempt」的违例次数（428-443）。删除 leader 的选举 key 后断言：

- 初始两实例 `Leader` gauge 之和为 1（385-387），leader 注册表看到 1 个 worker（397-399）；
- 接管 `<= 4s`（470-471）；旧 leader 三个循环 gauge 归零且 `Leader==0`（475-482）；
- 新 leader 继续产出至少 2 条成功（485-487）；cancel 后两个实例 8s 内退出（489-496）；
- **违例数 = 0**（498-500）；`failed` execution = 0（506-511）；成功执行 `>=3`（512-518）；写 `execution.succeeded` 审计的 `DISTINCT actor_id` 恰为 2（523-529）。

- **面试口径**：这是「数据库约束 + 系统层不变量轮询」的双保险：`attempts_one_active_uq` 保证同一条 execution 不可能同时存在两条活跃 attempt；运行时每 20ms 轮询 `CountActiveAttemptsPerExecution` 要求违例恒为 0，且切换期间 `failed=0`、两个 Scheduler 都各写出过成功审计。

---

## 4. 本地复现

### 4.1 单元测试与静态检查

```bash
go vet ./...
go test -count=1 ./...                # 只跑单元测试（集成测试有 build tag）
go test -race -count=1 ./...          # Linux/macOS；Windows 需要 gcc（cgo），否则会报 race 不支持
go build ./...
```

- `-count=1` 关闭测试结果缓存，确保真的重跑。
- Windows 上 `go test -race` 依赖 C 编译器；没有 gcc 就只跑不带 `-race` 的版本，race 交给 CI 的 Linux runner 验证（README.md:206、347）。

### 4.2 集成测试依赖与命令

```bash
# 1) 起真实 PostgreSQL 15 与 etcd v3.5.17（与 CI 相同）
docker run -d --name tick-test-pg \
  -e POSTGRES_USER=tick -e POSTGRES_PASSWORD=tick -e POSTGRES_DB=tick \
  -p 5432:5432 postgres:15
docker run -d --name tick-test-etcd -p 2379:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd \
  --name=test --data-dir=/etcd-data \
  --listen-client-urls=http://0.0.0.0:2379 \
  --advertise-client-urls=http://127.0.0.1:2379

# 2) 注入环境变量并运行（CI 同款命令）
export TICK_TEST_PG_DSN='postgres://tick:tick@127.0.0.1:5432/tick?sslmode=disable'
export TICK_TEST_ETCD_ENDPOINT='127.0.0.1:2379'
go test -tags=integration -count=1 ./...
```

- 也可以用 `deploy/compose/docker-compose.yml` 里的 `postgres-primary`（宿主机端口 `55433`，`docker-compose.yml:97`）当 PG，再单独 `docker run` 一个 etcd 暴露 2379。
- **两个坑**：
  1. **旧版** README.md:210-211 曾写 `127.0.0.1:55432` 与 `127.0.0.1:52379`，和本仓库 compose 对不上：compose 的主库是 `55433`、备库 `55434`，且 etcd0/1/2 没有把 2379 映射到宿主机（`docker-compose.yml:14-70`）。已于 2026-12-28 把示例改为 `55433` 并加注「compose 未把 etcd 映射到宿主机，需另起本地 etcd 或自行映射」；按 README 用 compose 跑集成测试时，etcd 仍需另外准备。
  2. `newEnv` 会执行 `TRUNCATE ... RESTART IDENTITY CASCADE`（`helpers_test.go:74`），**绝不能指向有数据的库**。
- 集成测试环境中没有设置两个环境变量时会 `t.Skip`，退出码仍为 0——所以本地「全绿」不等于集成测试真的跑过，要看是否出现 skip 或直接加 `-v`。
- 压测工具在 `test/bench/materialize`（不是 `hack/bench/materialize`）：`go run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json`；结果断言在 `test/bench/materialize/main.go:186-190`，仓库提交的是 `hack/bench/results/local.json`（`latest.json` 被 `.gitignore:4` 忽略）。

### 4.3 Makefile 目标

`make test`、`make test-race`、`make test-integration`、`make validate`（kustomize 渲染 + promtool + dashboard 校验）、`make ci`（`vet test test-race test-integration validate`）。注意 `make ci` 与 GitHub CI **并不等价**：没有 `gofmt -l` 检查、没有 `go build ./...`，且 `test-integration` 不带 `-race`（`Makefile:30-31, 55` 对比 `ci.yml:21-32, 90`）。

---

## 5. CI 门禁（`.github/workflows/ci.yml`）

### 5.1 触发、权限与并发

- 触发：`push` 到 `main`、任意 `pull_request`（`ci.yml:3-6`）；权限只有 `contents: read`（`ci.yml:8-9`）。
- 4 个 job 之间没有任何 `needs`，**并行执行**；没有 `concurrency` 取消旧运行；Go 缓存由 `actions/setup-go@v5` 的 `cache-dependency-path: go.sum` 提供（`ci.yml:17-20`）。

### 5.2 四个 job 逐个看

| job | runs-on | 外部服务 | 步骤 / 命令 | 行号 | 失败意味着什么 |
|---|---|---|---|---|---|
| `unit`（`vet + unit tests`） | `ubuntu-latest` | 无 | checkout → setup-go（读 `go.mod`）→ `gofmt -l .` 非空即失败 → `go vet ./...` → `go build ./...` → `go test -count=1 ./...` | 12-34 | 格式/静态问题/编译失败/单测挂 |
| `race` | `ubuntu-latest` | 无 | checkout → setup-go → `go test -race -count=1 ./...` | 36-46 | 单元测试路径上的数据竞争 |
| `integration` | `ubuntu-latest` | service 容器 `postgres:15`（healthcheck `pg_isready` 2s×30）；`docker run` 起 `quay.io/coreos/etcd:v3.5.17`，最多等 30s `etcdctl endpoint health` | 起 etcd → `go test -tags=integration -race -count=1 ./...` | 48-90 | 与真实 PG/etcd 的集成语义被破坏（约束、回收、选主、端到端），或集成路径有竞态 |
| `manifests` | `ubuntu-latest` | 无 | 装 kustomize `v5.8.3` → 装 Prometheus `v3.17.0` 的 `promtool` → 渲染 dev/prod overlay 并 grep 4 个 Argo 注解 → `promtool check rules` → `promtool check config` → `./scripts/ci/validate-dashboards.sh` | 92-126 | 清单渲染失败、Argo 注解丢失、PromQL 规则语法错、Dashboard 引用了不存在的指标或坏 JSON |

补充细节：

- `integration` job 的 env：`TICK_TEST_PG_DSN=postgres://tick:tick@127.0.0.1:5432/tick?sslmode=disable`、`TICK_TEST_ETCD_ENDPOINT=127.0.0.1:2379`（`ci.yml:65-67`）。
- `manifests` job 的 grep 只覆盖 4 个注解：`hook: PreSync`、`sync-wave: "-5"`（迁移 Job）、`"1"`（scheduler）、`"2"`（worker）（`ci.yml:116-119`）；wave `-1`/`0`/`3` 的注解没有被 CI 断言。
- Dashboard 校验脚本 `validate-dashboards.sh` 找 `python`/`python3` 后执行 `validate_dashboards.py`：它从 `internal/observability/metrics.go` 正则抽取 23 个指标名，要求每个 dashboard 的 `tick_*` 指标都在目录里（允许 `_bucket/_sum/_count` 后缀）、每个 `$var` 都在模板变量或内置变量白名单里、datasource uid 为 `prometheus`、gridPos 在 24 列内（`validate_dashboards.py:19-40, 47-124`）。本机实跑输出：`dashboard validation OK: 4 dashboards, 23 catalog metrics`。
- 不跑什么：`bench`、`proto`、`drills`、`make build` 都不在 CI 里（`Makefile:33-70`）。

### 5.3 「CI 真的在门禁」的真实例子

首轮 CI 在 `manifests` job 的 dashboard 校验步骤失败：`./scripts/ci/validate-dashboards.sh: Permission denied`——脚本在 git 里被记录为 `100644`（没有可执行位）。修复提交 `0e95abd`（`fix(ci): mark scripts executable and clarify release tag format`）把 9 个脚本改成 `100755`：`deploy/compose/pg-init/replica-entrypoint.sh`、4 个演练脚本、`hack/drills/lib.sh`、`run-all.sh`、`scripts/ci/validate-dashboards.sh`、`validate_dashboards.py`（README.md:300；提交说明可离线核验）。这件事的价值：说明门禁不是摆设——本地 `bash script.sh` 能跑，CI 的 `./script.sh` 就会暴露权限问题。

---

## 6. 发布：Release 工作流与 Dockerfile

### 6.1 `release.yml` 流程

| 项 | 事实 | 行号 |
|---|---|---|
| 触发 | push tag `v*` | `release.yml:3-6` |
| 权限 | `contents: read`、`packages: write` | 8-10 |
| job | `image`（`build and push image to GHCR`），`ubuntu-latest`，无测试前置 job | 12-15 |
| 步骤 | checkout → `docker/setup-buildx-action@v3` → `docker/login-action@v3` 登录 `ghcr.io`（`github.actor` + `GITHUB_TOKEN`）→ `docker/metadata-action@v5` → `docker/build-push-action@v6` | 17-48 |
| 镜像名 | `ghcr.io/tokaiteio666/tick-scheduler`（GHCR：GitHub Container Registry） | 33 |
| tag 规则 | `type=ref,event=tag`（tag 原名）+ `type=sha,format=short`（`sha-<短 SHA>`） | 34-36 |
| 构建参数 | `VERSION=${{ github.ref_name }}`，传入 Dockerfile 的 `ARG VERSION` | 45-46 |
| 缓存 | `cache-from/to: type=gha` | 47-48 |

- **digest**（镜像内容摘要，`sha256:...`）：workflow 没有把 digest 写回仓库；README 的已验证记录给出了 `sha256:5a35619a...b70`，但仓库内无法离线复核，只有 GitHub 运行日志/GHCR 能证明。
- **`:latest` 的诚实口径**：`release.yml` 的 `tags` 只有 `type=ref,event=tag` 与 `type=sha,format=short` 两条，没有任何显式 `latest` 规则，也没有配置 `flavor`。README.md:289、301 的记录说推送了 `:latest`——既然 workflow 里没有显式的 latest 规则，它只能来自 `docker/metadata-action` 的默认 flavor（`latest=auto`）随 tag 事件产生，这与 README 已验证记录一致；但 action 的实际行为属外部事实，仓库内无法离线复核，以 README/GHCR 记录为准。面试说「tag 名 + sha 短哈希两个 tag 由 workflow 显式配置；`:latest` 来自 metadata-action 的默认行为，workflow 未显式声明，以 README 已验证记录为准」即可，不要把 latest 说成显式配置。
- **release 不跑测试**：workflow 没有 `needs`/测试步骤，正确性完全依赖 main 上的 CI 已经在 `3e83a6a` 这类提交上全绿。

### 6.2 Dockerfile 多阶段构建逐 stage

```dockerfile
# Dockerfile:1-16
# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ ./cmd/scheduler ./cmd/worker ./cmd/migrate

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 tick
COPY --from=build /out/scheduler /out/worker /out/migrate /usr/local/bin/
USER tick
EXPOSE 8080 9090 9091
CMD ["/usr/local/bin/scheduler"]
```

| stage | 做什么 | 为什么 |
|---|---|---|
| `build`（`golang:1.27-alpine`） | 先拷 `go.mod/go.sum` 下载依赖（利用层缓存），再拷源码；`ARG VERSION=dev`；一次编译产出 `scheduler`、`worker`、`migrate` 三个二进制 | 三组件同镜像，用 `command` 切换入口（K8s 清单正是这么做的）；`CGO_ENABLED=0`（纯 Go、不依赖 glibc）、`-trimpath`（去掉构建机路径）、`-s -w`（去符号表与 DWARF 调试信息）让二进制静态且更小 |
| 运行 stage（`alpine:3.21`） | 装 `ca-certificates`（HTTPS 回调、连 TLS 数据库需要根证书）；建 UID 10001 的 `tick` 用户；只拷 3 个二进制；`USER tick`；暴露 8080/9090/9091；默认起 scheduler | 只读运行、非 root、最小运行层；`.dockerignore` 排除 `.git`、`bin`、`.tmp`、`hack/drills/evidence`、`hack/bench/results` 等（`.dockerignore:1-8`） |

- **精确表述**：镜像是「Alpine 精简镜像 + 静态 Go 二进制」，**不是** `scratch`/distroless；Alpine 里仍有 `/bin/sh` 和 apk 元数据。时区能正常工作是因为 `internal/schedule/schedule.go:11-12` 内嵌了 `time/tzdata`。
- 端口含义：`8080` Scheduler API/指标，`9090` Worker 指标/健康，`9091` Worker gRPC（`internal/config/config.go:64, 92, 94`）。
- `-X main.version` 只对 `cmd/scheduler/main.go:28` 与 `cmd/worker/main.go:26` 的 `var version` 生效；`cmd/migrate/main.go` 没有 `version` 变量。
- 安全缺口（主动承认）：基础镜像未固定 digest；没有 Trivy/Grype/govulncheck、无 SBOM/provenance、无镜像签名、无多平台构建。

### 6.3 已验证记录（README.md:295-301，2026-12-28）

| 项 | 值 | 仓库内可离线核验的部分 |
|---|---|---|
| CI（`main` @ `3e83a6a`） | run #52253883862，4 个 job 全绿 | `3e83a6a` 提交存在；workflow 内容一致 |
| 首轮 CI | dashboard 脚本 `Permission denied`，`0e95abd` 修复 | `0e95abd` 的 9 个 `100644 => 100755` 模式变更 |
| Release（tag `v0.1.1`） | run #52253893450 成功；镜像 `:v0.1.1`、`:sha-3e83a6a`、`:latest`；digest `sha256:5a35619a588b6c157c708fd3eb273cf29b62fe946a0974620a48ac2f6d0ddb70` | tag `v0.1.1` 指向 `3e83a6a`；`release.yml` 配置；run 链接、digest、GHCR tag 列表属于外部事实 |
| `v0.1.0` | 指向 `b0f6084`（可执行位修复之前），tag push 未产生 workflow run | 提交说明写明从修复后的提交切 `v0.1.1`，不改写已发布 tag |

---

## 7. 部署：Compose 演练栈、Kustomize 与 Argo CD

### 7.1 Docker Compose 演练栈（`deploy/compose/docker-compose.yml`）

项目名 `tick-drills`；共 11 个 service；演练脚本每次都 `down -v && up --build -d` 重置（第 1-4 行）。`x-tick` 锚点让 `migrate`、`scheduler-a/b`、`worker-a/b` 复用镜像 `tick-scheduler:${TICK_IMAGE_TAG:-dev}` 与 `build.context: ../..`（第 6-12 行）。

| service | 镜像 | 宿主端口 | 依赖 / 命令要点 | 健康检查 |
|---|---|---|---|---|
| `etcd0/1/2` | `quay.io/coreos/etcd:v3.5.17` | 无 | 3 节点 `--initial-cluster=etcd0:2380,etcd1:2380,etcd2:2380`，`--initial-cluster-state=new`（14-70） | `etcdctl endpoint health`，2s×30 |
| `postgres-primary` | `postgres:15` | `127.0.0.1:55433:5432` | env `tick/tick/tick`；`wal_level=replica`、`max_wal_senders=10`、`wal_keep_size=256MB`、`hot_standby=on`、`hba_file=/pg-init/pg_hba.conf`（72-92） | `pg_isready -U tick -d tick` |
| `postgres-replica` | `postgres:15` | `127.0.0.1:55434:5432` | `depends_on` 主库 healthy；entrypoint `replica-entrypoint.sh` 首次 `pg_basebackup -R`，之后直接起 postgres（104-118） | `pg_isready -h 127.0.0.1`，2s×60 |
| `callback` | `python:3.11-slim` | `127.0.0.1:18080:18080` | 挂载 `hack/callback-server.py`，`SLOW_SECONDS=30`、`SLOW_ONCE_SLOW_CALLS=1`（125-139） | 请求 `/stats` |
| `migrate` | `tick-scheduler:*` | 无 | 命令 `/usr/local/bin/migrate`；多主机 DSN 带 `target_session_attrs=read-write&connect_timeout=3`；`TICK_MIGRATE_TIMEOUT=120s`；`restart: "no"`；依赖主库 healthy（141-150） | 无 |
| `scheduler-a/b` | `tick-scheduler:*` | `127.0.0.1:18081:8080` / `18082:8080` | 多主机 DSN；`TICK_ETCD_ENDPOINTS=etcd0:2379,etcd1:2379,etcd2:2379`；`ELECTION_TTL=3s`、`ACK_TIMEOUT=2s`、物化 50ms、派发 20ms、回收 200ms；依赖 `migrate` 成功完成 + 3 个 etcd healthy（152-200） | 无 |
| `worker-a/b` | `tick-scheduler:*` | `127.0.0.1:19101:9090` / `19102:9090` | **不连 DB**；`TICK_WORKER_ADVERTISE_ADDR=worker-a:9091`、`TICK_WORKER_LEASE_TTL=5s`；依赖 3 个 etcd healthy（202-240） | 无 |

PostgreSQL 复制配置：

- `pg-init/01-replication.sql`：创建 `replicator` 复制角色（仅首次初始化执行）。
- `pg-init/pg_hba.conf:2-6`：本地 `trust`；`host all` 与 `host replication` 走 `scram-sha-256`。
- **同步复制不在 compose 里开**：注释说明 `synchronous_commit / synchronous_standby_names` 由 `hack/drills/04-postgres-primary-switch.sh` 在副本开始流复制后设置（`docker-compose.yml:88-90`），脚本执行 `ALTER SYSTEM SET synchronous_commit='on'`、`synchronous_standby_names='*'` 并轮询 `pg_stat_replication.sync_state='sync'`（`04-postgres-primary-switch.sh:21-32`）。所以「生产是同步复制」是运维建议，不是 compose 默认状态。
- `replica-entrypoint.sh:29-33` 的注释说要把带密码的 `primary_conninfo` 写进 `postgresql.auto.conf`，但第 32 行 `echo` 没有重定向，实际只打印到日志；流复制能建立是因为 `pg_basebackup -R` 已写好连接信息且进程环境里仍带着 `PGPASSWORD`。面试别把它当复制机制讲。

### 7.2 Kustomize base（`deploy/kustomize/base/`）

| 资源 | 文件 | 关键配置 | Argo 注解 |
|---|---|---|---|
| Namespace `tick-scheduler` | `namespace.yaml` | 标签 `app.kubernetes.io/part-of: tick-scheduler` | `sync-wave: "-1"` |
| ConfigMap `tick-config` | `configmap.yaml` | 17 个键；除 `TICK_ETCD_ENDPOINTS=etcd.tick-infra.svc.cluster.local:2379` 外，其余 16 个都等于 `internal/config/config.go` 默认值；Scheduler 与 Worker 都 `envFrom` 它 | `sync-wave: "-1"` |
| Secret `tick-secrets` | `secret.yaml` | `stringData.TICK_DATABASE_URL` 是占位值 `CHANGE_ME`；已于 2026-12-28 修正为多主机占位 DSN（`postgres-primary` / `postgres-replica` 占位主机名），带 `target_session_attrs=read-write&connect_timeout=3`，与注释一致；主机/凭据仍是占位、未在真实集群验证，生产必须替换（ExternalSecret/SealedSecret） | `sync-wave: "-1"` |
| Service `tick-scheduler` | `services.yaml:1-17` | 默认 ClusterIP；端口 80 → 容器 `http`(8080) | `sync-wave: "0"` |
| Service `tick-worker` | `services.yaml:19-41` | **headless**（`clusterIP: None`，无头服务，让每个 Pod 有稳定 DNS 名）；端口 grpc 9091、metrics 9090 | `sync-wave: "0"` |
| Job `tick-migrate` | `migration-job.yaml` | `PreSync` hook + `hook-delete-policy: BeforeHookCreation` + `sync-wave: "-5"`；`backoffLimit: 3`、`ttlSecondsAfterFinished: 3600`；`restartPolicy: Never`；命令 `/usr/local/bin/migrate`；`TICK_MIGRATE_TIMEOUT=120s`；requests 50m/64Mi、limits 500m/256Mi；容器安全上下文同下；Pod 级只有 `runAsNonRoot: true`、`runAsUser/runAsGroup: 10001`（**没有 `fsGroup`**，两个 Deployment 另有 `fsGroup: 10001`） | PreSync，wave -5 |
| Deployment `tick-scheduler` | `scheduler-deployment.yaml` | 见 7.3 | `sync-wave: "1"` |
| Deployment `tick-worker` | `worker-deployment.yaml` | 见 7.3 | `sync-wave: "2"` |
| PDB `tick-scheduler-pdb` / `tick-worker-pdb` | `pdb.yaml` | 各 `minAvailable: 1`，按 name+component 选择；PDB（PodDisruptionBudget，自愿驱逐时至少要保留的 Pod 数）保证节点排空时不会同时赶走全部实例 | `"1"` / `"2"` |

### 7.3 两个 Deployment 的 probes、resources、securityContext

| 字段 | `tick-scheduler` | `tick-worker` |
|---|---|---|
| replicas（base） | 2 | 2 |
| Pod 注解 | `prometheus.io/scrape: "true"`、port `8080`、path `/metrics`（21-24） | port `9090`（21-24） |
| Pod securityContext | `runAsNonRoot: true`、`runAsUser/runAsGroup/fsGroup: 10001`（26-30） | 同左 |
| env | `TICK_INSTANCE_ID` ← `metadata.name`（44-48）；`envFrom` ConfigMap + Secret（39-43） | `POD_NAME` ← `metadata.name`；`TICK_INSTANCE_ID=$(POD_NAME)`；`TICK_WORKER_ADVERTISE_ADDR=$(POD_NAME).tick-worker.tick-scheduler.svc.cluster.local:9091`（46-55）；`envFrom` ConfigMap + Secret |
| readinessProbe（就绪探针） | `GET /readyz` on `http`，initialDelay 2s、period 5s（49-54） | `GET /healthz` on `metrics`，2s/5s（56-61） |
| livenessProbe（存活探针） | `GET /healthz` on `http`，5s/10s（55-60） | `GET /healthz` on `metrics`，5s/10s（62-67） |
| 容器 securityContext | `allowPrivilegeEscalation: false`、`readOnlyRootFilesystem: true`、`capabilities.drop: ["ALL"]`（61-65） | 同左（68-72） |
| resources | requests 100m/128Mi，limits 1 CPU/512Mi（66-72） | requests 100m/64Mi，limits 1 CPU/512Mi（73-79） |

- 探针与代码对应：Scheduler `/healthz` 固定 200（`internal/api/api.go:339-341`），`/readyz` 2s 超时 ping DB，失败返回 503（`api.go:343-351`）——所以 `readyz` 只证明数据库可达，不检查 etcd 或是否 leader。Worker 在 9090 的 mux 上同时暴露 `/metrics` 与 `/healthz`（`cmd/worker/main.go:59-65`），探针打在 9090 而不是 gRPC 9091。
- Pod 用 headless Service 的稳定域名 `$(POD_NAME).tick-worker...:9091` 注册到 etcd，任意 Scheduler 副本都能拨到指定 Worker。
- 没有 `startupProbe`、没有显式 `terminationGracePeriodSeconds`、没有 `topologySpreadConstraints`/`affinity`、没有 ServiceAccount/RBAC/NetworkPolicy。

### 7.4 overlays 差异（`deploy/kustomize/overlays/`）

| overlay | resources | 镜像 tag | 副本数 | 说明 |
|---|---|---|---|---|
| `dev` | `../../base` + `../../../observability` | `dev` | scheduler 2 / worker 2 | 与 base 相同副本数；只换 tag |
| `prod` | 同上 | `v0.1.1` | scheduler 3 / worker 3 | 唯一实质差异是 tag 与 3 副本；两个 overlay 都没有 patch、没有额外 Secret |

### 7.5 Argo CD Application 与边界

`deploy/argocd/application.yaml`：`repoURL` 指向 `https://github.com/TokaiTeio666/tick-scheduler.git`，`targetRevision: main`，`path: deploy/kustomize/overlays/prod`，destination 是集群内 `kubernetes.default.svc` 的 `tick-scheduler` namespace；`syncPolicy.automated` 开启 `prune: true`（删除 Git 里已移除的资源）与 `selfHeal: true`（集群漂移自动拉回 Git 状态）；`syncOptions` 为 `PruneLast=true`、`ApplyOutOfSyncOnly=true`。同步顺序完全写在清单注解里（`application.yaml:24-30`）：PreSync `tick-migrate`（wave -5）→ wave -1 Namespace/ConfigMap/Secret → wave 0 Services → wave 1 Scheduler + PDB → wave 2 Worker + PDB → wave 3 可观测性 ConfigMap。

**诚实边界**：README.md:313、346 明确写着 Argo CD 仅提供清单与渲染校验，**没有在真实 Kubernetes 集群部署过**；CI 也只做 `kustomize build` + 4 个注解 grep。没有 `syncPolicy.retry`、`CreateNamespace`、`ignoreDifferences`。

### 7.6 可观测性在 Kubernetes 里的方式

- `deploy/observability/kustomization.yaml` 用 `configMapGenerator` 生成两个 ConfigMap：`tick-prometheus-rules`（规则文件，标签 `tick.dev/prometheus-rules: "1"`）与 `tick-grafana-dashboards`（4 个 Dashboard JSON，标签 `grafana_dashboard: "1"`），都带 `sync-wave: "3"`；kustomize 会给名字追加内容哈希后缀。
- 集群内抓取靠 Deployment Pod 上的 `prometheus.io/scrape/port/path` 注解（或生产中改用 ServiceMonitor，但仓库里没有 ServiceMonitor 资源）。
- `deploy/observability/prometheus/prometheus.yml` 是给 compose/VM 用的静态抓取配置（`scheduler-a/b:8080`、`worker-a/b:9090`，文件头注释说明 K8s 用注解/ServiceMonitor），**不在 kustomization 资源里**；仓库没有 Prometheus/Grafana 的 Deployment/Service，也没有把它们放进 compose。规则与 Dashboard 的指标对齐由 `internal/observability/metrics.go` 的 23 个指标名 + CI 校验脚本保证（详见 [06 性能基线、可观测性与审计](06-performance-observability.md)）。

---

## 8. 一次变更的完整交付故事

以仓库里真实发生的「`v0.1.1` 落地」串起来（提交 `419364b` → `b0f6084` → `0e95abd` → `3e83a6a` → `dbf8e8d`）：

```mermaid
flowchart LR
    A["本地改代码<br/>make fmt / vet / test"] --> B["本地集成测试<br/>真实 PG + etcd"]
    B --> C["commit 并 push 到 main<br/>含 3e83a6a：prod overlay newTag v0.1.1"]
    C --> D["CI 4 jobs 并行<br/>unit / race / integration / manifests"]
    D -->|首轮失败| E["0e95abd 修脚本可执行位"]
    E --> D
    D -->|3e83a6a 全绿| F["打 tag v0.1.1<br/>指向 3e83a6a"]
    F --> G["release.yml:<br/>Buildx 构建 Dockerfile<br/>推送 GHCR v0.1.1 / sha-3e83a6a"]
    G --> I["Argo CD 渲染 overlays/prod<br/>PreSync 迁移 wave -5 → wave -1..3"]
    I -.->|仓库内未执行| J["真实集群同步<br/>（README 自述未部署）"]
```

| 步 | 实际做了什么 | 证据/命令 | 是否真实执行过 |
|---:|---|---|---|
| 1 | 本地改代码（例如修 cron 幂等 key 透传，`materialize.go:78-91`） | `make fmt`、`make vet`、`make test` | 是 |
| 2 | 本地集成测试 | `go test -tags=integration -count=1 ./...` 或 CI | 是（CI） |
| 3 | 提交到 `main`：`419364b`（初始实现）→ `b0f6084`（演练证据）→ `0e95abd`（修脚本可执行位）→ `3e83a6a`（提交标题即 `cut v0.1.1 with the CI fix; update prod overlay image tag`） | `3e83a6a` 已把 `overlays/prod/kustomization.yaml` 的 `newTag` 从 `v0.1.0` 改为 `v0.1.1`；所以「更新 prod overlay」发生在打 tag 之前、tag 指向的提交里本来就包含它 | 是 |
| 4 | CI 4 job 并行 | `ci.yml`；`main` @ `3e83a6a` run #52253883862 全绿 | 是（README 记录） |
| 5 | 打 tag `v0.1.1` 并 push | tag 指向 `3e83a6a`；`v0.1.0`（`b0f6084`）因在权限修复之前、tag push 未产生 workflow run，故不重写旧 tag 而切 `v0.1.1` | 是（本地 tag；远端 run #52253893450 为 README 记录） |
| 6 | release 构建并推 GHCR | `release.yml`；镜像 `:v0.1.1`、`:sha-3e83a6a`（README 另记录 `:latest` 与 digest） | 是（README 记录） |
| 7 | Argo CD 渲染/同步 | `kustomize build deploy/kustomize/overlays/prod`；CI 的 manifests job 只验证渲染与注解 | 渲染校验：是；集群同步：**否** |

- **面试怎么答**：「代码合入 main 由 CI 四个 job 门禁；发布是 tag 驱动，`v*` tag 触发 release 构建多阶段镜像推 GHCR；部署意图写在 prod overlay 的 `newTag`，Argo CD 负责按 sync-wave 先跑 PreSync 迁移 Job 再滚动更新；要诚实说明 Argo CD 只做了清单和渲染校验，没有真实集群演练。回滚就是把 prod overlay 的 tag 改回上一个版本再提交（GitOps 回滚），数据库迁移只向前、需要向后兼容。」
- 注意仓库所有提交、实测与演练证据都产生于 2026-12-28 这一天；`v0.1.0` → `0e95abd` → `v0.1.1` 的先后关系直接来自提交说明，不要编造按月推进的进度。

---

## 9. 工程化面试常问

### 9.1 60 秒口述稿：测试与交付

> 测试分三层：19 个单元测试覆盖 API 入参校验、退避公式、rendezvous 选 Worker、状态辅助函数和 cron 时区；10 个带 `integration` 构建标签的集成测试直连真实 PostgreSQL 15 与 etcd（registry 的 2 个只依赖 etcd），覆盖物化幂等与约束、回收 CTE、结果 fencing、选主切换、registry compact 重同步、端到端 API 和双 Scheduler 切主；再加 4 个真实容器的故障演练、1 个物化压测，以及 4 条不变量 SQL。CI 有 4 个并行 job：`unit`（gofmt / vet / build / 单测）、`race`、`integration`（PG 15 + etcd v3.5.17，带 `-race`）、`manifests`（Kustomize 渲染 dev/prod、promtool 检查规则与配置、Dashboard 校验）。发布由 `v*` tag 触发 Buildx 构建多阶段 Dockerfile 并推送 GHCR。K8s 侧迁移是独立的 PreSync Hook Job（`sync-wave: "-5"`），迁移代码用 `pg_advisory_lock` 串行。边界：Argo CD 只做了清单和渲染校验，没有在真实集群部署；`-race` 在 CI 的 Ubuntu runner 上验证（`race` 与 `integration` 两个 job 都带），Windows 本地需要 gcc。

### 9.2 工程化追问速答

1. **多副本迁移怎么保证幂等？**
   - `internal/store/migrate.go:19` 固定 advisory lock（PostgreSQL 会话级咨询锁）`0x7469636b`（"tick"）；`Migrate` 先从 pool 独占一条连接（`pool.Acquire`），`SELECT pg_advisory_lock($1)` 串行化并发迁移，defer 释放（`migrate.go:27-38`）；维护 `schema_migrations` 表按文件名排序逐个迁移，每个迁移在事务里执行 SQL 并写入版本记录（40-80）。K8s 上迁移是独立的 PreSync Job（`migration-job.yaml`），`backoffLimit: 3`，`cmd/migrate` 在 120s 内每 500ms 重试连库（`cmd/migrate/main.go:37-64`）。注意：只向前迁移（只读 `*.up.sql`），`0001_init.down.sql` 不会被 `Migrate` 执行。
2. **滚动更新时 Leader 怎么切换？**
   - 非 leader 副本启动后只是参选；旧 leader Pod 终止时 etcd 会话/租约结束或 leader key 消失，Watch 到后取消 term context，物化/回收/派发循环与 registry watch 全部退出（`scheduler.go` 等 wg）；另一副本拿到租约成为新 leader。测试断言接管 `< 3s`（election）与 `< 4s`（双 Scheduler e2e）；演练 01 实测 `scheduler-b` 1.060s 接管。PDB `minAvailable: 1` 避免自愿驱逐时两个副本同时下线。注意：没有「先停循环再交权」的复杂协议，但 term 结束后会 best-effort `el.Resign`（2s 超时）并关闭 session 让健康退出立即交接（`election.go:128-132`）；被强杀时最多等一个选举租约 TTL（`TICK_ELECTION_TTL`，默认 10s）空窗；在途 attempt 由新 leader 按 `ack_deadline`/`exec_deadline` 回收。
3. **为什么用 Kustomize 不用 Helm？**
   - 资源只有 8 个 base 文件 + 1 个 observability kustomization，差异只有镜像 tag 与副本数；Kustomize 是纯 YAML 叠加（overlay 覆盖 base），没有模板语言和 values 文件，`kustomize build` 可直接在 CI 渲染并 grep 注解，Argo CD 原生支持；`configMapGenerator` 自动做内容哈希。代价：没有参数化逻辑/版本化 chart 包，prod 升 tag 必须改文件提交（这正是 `3e83a6a` 做的事）。仓库里没有 Helm chart。
4. **Secret 怎么管？**
   - 现状：base 里 `tick-secrets` 是 `CHANGE_ME` 占位值（DSN 已于 2026-12-28 补成多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位写法，但主机名只是占位命名、未在真实集群验证），README 明确生产应替换为 ExternalSecret（External Secrets Operator 从 Vault/云 KMS 拉取）或 SealedSecret（加密后可以安全进 Git）；仓库里没有这两类清单。compose 用明文 `tick/tick`。部署时 Secret 通过 `envFrom` 注入 Scheduler 与 Job；Worker 也 `envFrom` 了它但不读 DB 配置。面试时说明「Git 里只有占位符，真实值走集群侧密钥管理；回调 headers 与 DB 密码当前没有加密/脱敏」。
5. **镜像怎么最小化与安全？**
   - 多阶段构建；`CGO_ENABLED=0` 静态二进制；`-trimpath -s -w`；运行层 `alpine:3.21` 只装 `ca-certificates` 并创建 UID 10001 的 `tick` 用户；`USER tick`；K8s 上 `runAsNonRoot`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、drop ALL。不足：Alpine 不是 distroless/scratch（仍有 shell）；基础镜像未锁 digest；无漏洞扫描/SBOM/签名。
6. **集成测试怎么不 flaky？**
   - 真实依赖先健康检查就绪才跑；每个测试 `newEnv` 清表 + 生成唯一 etcd 前缀并在 `t.Cleanup` 清理；用 `waitUntil` 轮询到条件成立（而不是睡固定时间），超时上限给得宽松（3s-10s）；退避等时间断言带容差：容差窗口是 `[-50,150]`（期望约 `[50,100]ms`，`store_test.go:321`）与 `[-50,250]`（期望约 `[100,200]ms`，`store_test.go:478`）；租约 TTL 在测试里缩短（2s），循环间隔调快（20-25ms）；CI 用 `-count=1` 禁用缓存。仍有少量固定 `time.Sleep`（e2e pause 场景 1.2s/1.6s、registry 坏数据 150ms）和紧时间断言，最稳妥的改进是注入时钟与可配置的时间窗口。
7. **回滚怎么做？**
   - 镜像不可变：tag `v0.1.1` + `sha-3e83a6a` + digest，回滚只需把 `overlays/prod/kustomization.yaml` 的 `newTag` 改回上一版本并提交/回退提交，Argo CD 检测 drift 后同步；在 Argo CD 里 `selfHeal` 会把手工 `kubectl rollout undo` 拉回 Git 状态，所以 Git revert 才是正道。数据库迁移只向前，回滚应用依赖 schema 向后兼容（可加列、不要立刻删列）；`0001_init.down.sql` 存在但 `migrate` 不执行它。当前没有版本化发布记录/自动回滚策略。
8. **CI 慢怎么优化？**
   - 现状已是 4 job 并行、无 `needs`；Go 依赖/构建缓存由 `setup-go` 的 `go.sum` key 提供；release 用 `type=gha` 缓存。可做的改进（尚未做）：manifests job 用官方 action 或缓存 kustomize/promtool 二进制（现在每次 curl 下载并 `sudo install`，没有校验 sha256）；按路径过滤（只有 `deploy/`、`internal/observability/` 变化才跑 manifests）；把 integration 按 `store_test`/`e2e_test`/`registry` 拆分并行；用 service container 起 etcd 代替 `docker run` + 30 次循环；`go test -short` 跳过慢用例；`race` 只测受影响的包。
9. **怎么用可控手段测试并发竞态？**
   - 现状：已有的并发证据是 `TestMaterializeConsistencyAndIdempotency`（4 个 goroutine 并发物化 1000 条，断言 `claimed=created=1000, duplicates=0`）、`TestSchedulerFailover`（双 Scheduler 运行时每 20ms 轮询 `CountActiveAttemptsPerExecution`，要求违例为 0，见 §3.10）以及 `TestDatabaseConstraints` 直接用 SQL 试探约束；CI 的 `race` 与 `integration` 两个 job 都带 `-race`。但「回收与 `ApplyResult` 并发」「`MarkAcked` 与回收交错」这类竞态没有专门的确定性用例，e2e 里还有少量固定 sleep（见第 6 条），要主动承认。
   - 可以讲的做法（**当前仓库未实现**）：一是注入可控时钟（fake clock），把物化、deadline、回收的时间窗口变成确定值（与 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) 的时钟统一演进一致）；二是在 store 层留测试钩子，或用另一个事务先对目标 attempts / executions 行 `SELECT ... FOR UPDATE` 占住、再用 `pg_sleep` 控制提交时机，把两个事务固定成「先回收、后提交结果」或反向的顺序（注意 `SKIP LOCKED` 的路径遇到被锁的行会直接跳过，这本身就可以用来构造期望分支）；三是用 barrier 让两边同时起跑并重复多轮，最后用约束与 `hack/drills/verify-invariants.sql` 的 4 条不变量 SQL 断言最终状态。
   - 面试怎么说：「有并发冒烟、不变量轮询和 `-race`，但没有把每个交错固定下来的确定性测试；关键不变量由 PostgreSQL 的唯一索引、CHECK 与条件更新兜底。如果要补，我会先注入时钟，再在 store 层加 hook 用行锁与 `pg_sleep` 固定交错，并对每种交错重复跑。」

---

## 10. 自测清单

**Q1：仓库里一共有多少个单元测试、多少个集成测试？集成测试为什么默认不跑？**

<details><summary>参考答案</summary>

单元 19 个 Test 函数（api 4、backoff 3、dispatcher 2、domain 2、materializer 4、schedule 4），集成 10 个（store 5、election 1、e2e 2、registry 2），合计 29。共有 5 个文件第 1 行带 `//go:build integration`：`test/integration` 下的 `store_test.go`、`election_test.go`、`e2e_test.go`、`helpers_test.go`（helper，无 Test），以及 `internal/registry/registry_integration_test.go`；不加 `-tags=integration` 它们不会被编译。此外 `test/integration` 的 helper 在缺少 `TICK_TEST_PG_DSN`/`TICK_TEST_ETCD_ENDPOINT` 时会 `t.Skip`，而 `registry_integration_test.go` 只读 `TICK_TEST_ETCD_ENDPOINT`。

</details>

**Q2：怎么验证「同一 execution 至多一个活跃 attempt」不是靠应用自觉？**

<details><summary>参考答案</summary>

两层：数据库层 `attempts_one_active_uq` 部分唯一索引（`WHERE status IN ('pending_ack','running')`），`TestDatabaseConstraints` 直接用 SQL 插第二条活跃 attempt 并断言 `23505` + 约束名；系统层 `TestSchedulerFailover` 在删 leader key 前后每 20ms 轮询 `CountActiveAttemptsPerExecution`，要求违例数为 0，同时要求 failed=0、成功 >=3、成功审计的 actor 恰为 2 个。

</details>

**Q3：集成测试里的「cron + Idempotency-Key」回归在防什么？**

<details><summary>参考答案</summary>

防演练 04 发现的真实缺陷：cron 每次触发都插 execution，如果继承 schedule 的 `Idempotency-Key`，第二次起会被 `executions_idem_key_uq` 吞掉。修复是只有 `once` 才把 key 传给 execution（`materialize.go:78-91`）；测试手动把 cron 的 `idempotency_key` 改成 key 并物化两轮，要求每轮 `claimed=1, created=1, duplicates=0`、两轮共 2 条 execution（`store_test.go:162-190`）。

</details>

**Q4：CI 有哪 4 个 job？首轮 CI 抓出过什么问题、怎么修的？**

<details><summary>参考答案</summary>

`unit`（gofmt、vet、build、单测）、`race`（`go test -race`）、`integration`（postgres:15 service + etcd v3.5.17 容器 + `-tags=integration -race`）、`manifests`（kustomize v5.8.3 渲染 dev/prod 并 grep 4 个 Argo 注解、promtool 校验规则与配置、dashboard 校验脚本）。首轮在 dashboard 校验步骤报 `Permission denied`，因为脚本缺少可执行位；`0e95abd` 把 9 个脚本改成 100755；之后从修复提交切 `v0.1.1`，保留 `v0.1.0` 不动。

</details>

**Q5：`v0.1.1` 的镜像 tag 有哪些？digest 和 `:latest` 能离线验证吗？**

<details><summary>参考答案</summary>

workflow 明确配置的只有 `type=ref,event=tag`（`v0.1.1`）和 `type=sha,format=short`（`sha-3e83a6a`）；镜像名 `ghcr.io/tokaiteio666/tick-scheduler`。README 的已验证记录还列了 `:latest` 与 digest `sha256:5a35619a...b70`（run #52253893450）。`release.yml` 没有显式配置 `latest`，也没有配置 `flavor`；按 README 记录它只能来自 `docker/metadata-action` 的默认行为（`latest=auto`）。digest/run/`:latest`/GHCR 状态属于外部事实，仓库内只能核验提交 `3e83a6a`、tag `v0.1.1`、workflow 与 Dockerfile。

</details>

**Q6：Dockerfile 怎么构建、镜像为什么是非 root？**

<details><summary>参考答案</summary>

两阶段：`golang:1.27-alpine` 里先下载依赖再 `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}"` 一次产出 scheduler/worker/migrate；运行层 `alpine:3.21` 只装 `ca-certificates`、建 UID 10001 的 `tick` 用户、拷三个二进制、`USER tick`、`CMD ["/usr/local/bin/scheduler"]`。K8s 上再叠加 `runAsNonRoot`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、drop ALL。注意它仍是 Alpine 精简镜像而非 scratch/distroless。

</details>

**Q7：Kustomize base 里迁移 Job 为什么是 PreSync Hook？多副本迁移安全靠什么？**

<details><summary>参考答案</summary>

`migration-job.yaml` 注解 `argocd.argoproj.io/hook: PreSync`、`hook-delete-policy: BeforeHookCreation`、`sync-wave: "-5"`，保证在任何常规资源同步前先成功执行迁移，新 Pod 启动时 schema 已就绪。并发安全靠 `internal/store/migrate.go` 的会话级 `pg_advisory_lock(0x7469636b)` + `schema_migrations` 表，每个迁移在事务中执行；Job 失败 `backoffLimit: 3`。

</details>

**Q8：Argo CD 的清单里已经配置了 auto-sync，`prod overlay` 也指向 `v0.1.1`，那是不是说明已经部署到集群了？**

<details><summary>参考答案</summary>

不是。仓库只有 `deploy/argocd/application.yaml` 与 Kustomize 清单，README.md:313、346 自述「仅清单与渲染校验，未在真实集群部署」；CI 只做 `kustomize build` 与 4 个注解 grep，没有任何集群、Argo CD 安装或同步证据。面试要区分「清单/渲染验证过」与「已在集群运行」。

</details>
