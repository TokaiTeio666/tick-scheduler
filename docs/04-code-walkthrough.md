# 04 核心代码走读
> 一句话：**先顺着执行链路读「谁调用谁、写哪张表、靠什么锁和约束兜底」，再回头读每个函数为什么这么写；面试官点到任何文件，你都能说出职责、入口、关键 SQL/条件与设计意图。**

本文代码片段均摘自仓库源码（可删减，标注文件与行号），链接以 `docs/` 为基准写成相对路径（如 [dispatch.go:158](../internal/store/postgres/dispatch.go)）；注释、README 与代码的出入已于 2026-12-28 同步修正（原问题与现行口径见 §20），一律以代码为准。
## 读完这篇你能回答什么
- 30 秒内说出 `cmd/scheduler`、`cmd/worker`、`cmd/migrate` 的职责、启动顺序、强依赖与失败行为。
- 拿到 `internal/` 下任意包，说出它的职责、输入输出、被谁调用、出错时谁来兜底。
- 逐行解释 5 条关键 SQL：物化领取、派发认领、Ack 更新、结果写入、单语句回收 CTE（Common Table Expression，公用表表达式，即 `WITH ... AS (...)`）。
- 讲清选举的 `termCtx` 有哪几种取消来源、注册表如何在 Watch 被 compact（etcd 历史版本被压缩，旧 revision 不可再读）后恢复、`runTerm` 为什么必须等四个循环全退。
- 讲清 rendezvous hashing（最高随机权重哈希，按「execution 与 worker」的哈希值选最大者）为什么用 `executionID` 做 key、`fence_token`（attempt 表的 IDENTITY 主键，唯一标识一次 attempt）为什么以 `WHERE fence_token=$1 AND status=...` 的等值 + 状态条件写在 `WHERE` 里而不是查出来再比较（它不是比较 token 大小的经典 fencing token，见 §11–§12）、退避公式在 Go 与 SQL 两侧如何保持一致。
- 面对「会不会重复物化 / 双派发 / 迟到结果覆盖」「哪里有竞态」「怎么改」的看代码题，按锁、条件更新与约束逐条作答。
## 阅读路线
### 第一遍：30 分钟，只看 7 个关键点
| 顺序 | 读哪里 | 只问自己一个问题 |
|---|---|---|
| 1 | [scheduler.go:61-83](../internal/scheduler/scheduler.go) `runTerm` | 一个任期启动了哪四个循环？`termCtx` 取消后它在等什么？ |
| 2 | [election.go:50-139](../internal/election/election.go) | 谁会取消任期？为什么有 `sess.Done()` 和 key watch 两条路径？ |
| 3 | [registry.go:89-164](../internal/registry/registry.go) | 快照与 Watch 怎么衔接？Watch 断了/被压缩了怎么办？ |
| 4 | [materialize.go:38-108](../internal/store/postgres/materialize.go) + [materializer.go:43-70](../internal/materializer/materializer.go) | 多副本同时物化为什么不会重复？cron 错过周期怎么算？ |
| 5 | [dispatch.go:39-177](../internal/store/postgres/dispatch.go) | 为什么「改 execution + 插 attempt」必须在一个事务里？`fence_token` 从哪来？ |
| 6 | [dispatcher.go:57-81](../internal/dispatcher/dispatcher.go) + [dispatcher.go:178-262](../internal/dispatcher/dispatcher.go) | Worker 怎么选？收到 Ack 和 Result 分别触发哪条 SQL？ |
| 7 | [result.go:57-68](../internal/store/postgres/result.go) + [reclaim.go:26-45](../internal/store/postgres/reclaim.go) | 迟到结果和超时回收谁赢？靠什么判定？ |
### 面试官只给 5 分钟看代码：按这条调用链演示
| 顺序 | 演示哪里 | 一句话讲什么 |
|---|---|---|
| 1 | [scheduler.go:61-83](../internal/scheduler/scheduler.go) `runTerm` | 一个任期 = 四个循环共享 `termCtx`；取消后 `wg.Wait()` 排空全部循环才返回，旧任期不会与新任期重叠 |
| 2 | [election.go:88-120](../internal/election/election.go) | `sess.Done()`、Leader Key Watch、根 ctx 怎样取消同一个 `termCtx` |
| 3 | [dispatch.go:39-177](../internal/store/postgres/dispatch.go) `ClaimForDispatch` / `MarkAcked` | 单事务「改 execution + 选 Worker + 插 attempt」；Ack 用 `fence_token` + `pending_ack` 条件更新 |
| 4 | [result.go:57-68](../internal/store/postgres/result.go) `ApplyResult` | `WHERE fence_token=$1 AND status='running'` 拒绝迟到结果；同事务决定成功/重试/失败并写审计 |
| 5 | [reclaim.go:26-78](../internal/store/postgres/reclaim.go) `ReclaimExpired` | 一条 CTE 关闭过期 attempt、决策 execution、在 SQL 里算退避、写两条审计 |
### 第二遍：分 3 次，每次 60–90 分钟，按依赖顺序完整读
这一遍覆盖全部源码包与 §20–§21，不要一口气读完：第 1 次读 #1–#5（cmd、config、domain/schedule/backoff、election、registry），第 2 次读 #6–#8（store 的 SQL 文件与 materializer/reclaimer），第 3 次读 #9–#10（dispatcher、worker、api、metrics）并做 §20–§21。
| # | 顺序 | 带着这个问题读 | 小节 |
|---|---|---|---|
| 1 | `cmd/scheduler`、`cmd/worker`、`cmd/migrate` | 进程如何组装依赖？哪些是启动硬失败，哪些是后台重试？ | §1 |
| 2 | `internal/config/config.go` | 默认值是什么？哪些参数没被校验？ | §2 |
| 3 | `internal/domain`、`internal/schedule`、`internal/backoff` | 状态集合与 DB 约束是否一一对应？cron 几段？退避公式是什么？ | §3 |
| 4 | `internal/election/election.go` | 租约、Campaign、Leader Key Watch 如何合成一个 `termCtx`？ | §4 |
| 5 | `internal/registry/registry.go`、`internal/scheduler/scheduler.go` | 锁怎么用？Watch 起点是 R 还是 R+1？为什么必须等四个循环全退？ | §5、§6 |
| 6 | `store.go`、`audit.go`、`migrate.go`、`queries.go` | 事务边界在哪？审计与迁移如何保证原子/并发安全？读路径有哪些「不保证」？ | §7、§14 |
| 7 | `schedules.go`、`materializer.go`、`materialize.go` | 幂等创建怎么判重放？once/cron 推进规则？防重复物化的三道防线？ | §8–§10 |
| 8 | `dispatch.go`、`result.go`、`reclaim.go`、`reclaimer.go` | 认领与 Ack 的守卫？结果栅栏与退避？一条 CTE 回收怎么与 ApplyResult 互斥？ | §11–§13 |
| 9 | `dispatcher.go`、`worker.go`、`registrar.go`、`worker.proto` 与 `gen/` | rendezvous 选 Worker、流式 Ack/Result、回调分类、租约、生成代码对应关系 | §15–§17 |
| 10 | `api.go`、`metrics.go` | 路由/校验/幂等键优先级/状态码映射；23 个指标的 label 与写入点 | §18、§19 |

### 按面试主题跳读
| 主题 | 先读 | 再读 |
|---|---|---|
| 选主 / 高可用 | [election.go](../internal/election/election.go)（§4） | [scheduler.go](../internal/scheduler/scheduler.go)（§6）、[registry.go](../internal/registry/registry.go)（§5）、[05 高可用机制与故障演练](05-high-availability-drills.md) |
| SQL / 锁 / 事务 | [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)、[dispatch.go](../internal/store/postgres/dispatch.go)（§11）、[result.go](../internal/store/postgres/result.go)（§12） | [materialize.go](../internal/store/postgres/materialize.go)（§10）、[reclaim.go](../internal/store/postgres/reclaim.go)（§13）、[store.go](../internal/store/postgres/store.go)（§7） |
| 幂等与不变量 | [0001_init.up.sql:37-40](../internal/store/migrations/0001_init.up.sql)、[88-93](../internal/store/migrations/0001_init.up.sql) | [schedules.go](../internal/store/postgres/schedules.go)（§8）、[materialize.go:78-87](../internal/store/postgres/materialize.go)、[03 数据模型与正确性不变量](03-data-model-correctness.md) |
| 派发 / gRPC | [dispatcher.go](../internal/dispatcher/dispatcher.go)（§15）、[worker.go](../internal/worker/worker.go)（§16） | [worker.proto](../api/proto/tick/v1/worker.proto)（§17）、[registrar.go](../internal/worker/registrar.go)（§16） |
| 并发 / 性能 | [materializer.go:74-121](../internal/materializer/materializer.go)（§9）、[dispatcher.go:84-162](../internal/dispatcher/dispatcher.go)（§15） | [registry.go](../internal/registry/registry.go)（§5）、[metrics.go](../internal/observability/metrics.go)（§19）、[06 性能基线、可观测性与审计](06-performance-observability.md) |
| HTTP API | [api.go](../internal/api/api.go)（§18） | [schedules.go](../internal/store/postgres/schedules.go)（§8）、[queries.go](../internal/store/postgres/queries.go)（§14） |
| 可观测性 | [metrics.go](../internal/observability/metrics.go)（§19） | [06 性能基线、可观测性与审计](06-performance-observability.md) |

## 1. 入口：三个二进制
### 1.1 cmd/scheduler/main.go
**职责**：控制面（control plane）装配根：读配置、连 PostgreSQL 与 etcd（分布式键值存储，此处用于选主与 Worker 注册）、启动选主循环和 HTTP API、处理优雅退出。**输入输出**：环境变量 → 监听 `TICK_API_ADDR`（默认 `:8080`）；阻塞到收到 `SIGINT`/`SIGTERM` 或 HTTP 监听失败。
```go
// cmd/scheduler/main.go:79-90
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(ctx)
	}()
	go func() {
		logger.Info("api server listening", "addr", cfg.APIAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api server failed", "err", err)
			stop()
		}
	}()
```
**逐点**：① 启动顺序硬编码（[main.go:37-96](../cmd/scheduler/main.go)）：`LoadScheduler` → JSON `slog` logger（`service/instance_id/version`）→ `signal.NotifyContext` → `pgxpool.New` → `waitPing(30s)` → `clientv3.New`（`DialTimeout: 5s`）→ metrics、`postgres.New` → `scheduler.New`（只构造不启动）→ `api.New` → 起 `sched.Run` 与 `ListenAndServe`。② `waitPing`（[110-131](../cmd/scheduler/main.go)）：单次 Ping 2s、失败间隔 500ms、总上限 30s，超时包装成 `postgres not reachable` 退出；etcd 是弱依赖，启动不 Ping，由选主循环每秒重试。③ `sched.Run` 阻塞在选主循环，退出时 `close(schedDone)`；退出流程（[96-107](../cmd/scheduler/main.go)）：`httpSrv.Shutdown` 5s → 在 `schedDone` 与 15s 间 select，超时只 Warn 仍 `return nil`；`http.Server` 只设 `ReadHeaderTimeout: 5s`。④ `version` 变量由 Dockerfile 以 `-X main.version=...` 注入（[28](../cmd/scheduler/main.go)）。 **设计意图 / 面试可讲点**：数据库是唯一事实来源，启动强依赖 PG；etcd 只管协调可短暂不可用；API 由任意副本提供、不要求 Leader（[api.go:1-3](../internal/api/api.go)）。被问「etcd 挂了会怎样」：进程能起、HTTP 可用，但拿不到领导权前没有物化/派发/回收，恢复后自动当选。
### 1.2 cmd/worker/main.go
**职责**：数据面（data plane）进程：etcd 租约自注册、监听 gRPC `:9091` 收 `Execute` 流、用 HTTP client 执行回调、在 `:9090` 暴露 `/metrics` 与 `/healthz`。**输入输出**：环境变量 → 监听 `TICK_WORKER_GRPC_ADDR`（默认 `:9091`）与 `TICK_METRICS_ADDR`（默认 `:9090`）；对外宣告地址写入 etcd。
```go
// cmd/worker/main.go:100-106
	go registrar.Run(ctx)
	go func() {
		if err := grpcServer.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("grpc server failed", "err", err)
			stop()
		}
	}()
```
**逐点**：① 先 `net.Listen("tcp", cfg.GRPCAddr)`（[74-77](../cmd/worker/main.go)），失败直接报错；registrar 与 gRPC Serve 并行，注册失败不阻塞启动（Registrar 每 500ms 重试，§16）。② 注册进 etcd 的是 `cfg.AdvertiseAddr`：未设时取 `GRPCAddr`，以 `:` 开头补 `127.0.0.1`（[config.go:99-104](../internal/config/config.go)）；K8s 中必须显式设为其他 Pod 可达地址。③ 回调 HTTP client（[79-86](../cmd/worker/main.go)）：`MaxIdleConns: 256`、`MaxIdleConnsPerHost: 128`、`IdleConnTimeout: 90s`、`TLSHandshakeTimeout: 10s`、`ResponseHeaderTimeout: 0`，`Client.Timeout` 未设——唯一权威超时是每次回调的 context（任务 `timeout_ms`）。④ 退出（[111-128](../cmd/worker/main.go)）：`GracefulStop` 最多等 5s，超时 `Stop()` 强停；`metricsSrv.Shutdown` 3s；Registrar 监听同一 ctx，`registerOnce` 返回时 `defer sess.Close()` revoke 租约，etcd 立即删除注册 key。⑤ gRPC server 无 TLS、无拦截器（[worker.go:170-174](../internal/worker/worker.go)）。 **设计意图 / 面试可讲点**：Worker 完全无状态，存活由 etcd 租约表达，任务从 gRPC 流入、结果沿同一流返回。gRPC 是明文（`insecure.NewCredentials()`，[dispatcher.go:170](../internal/dispatcher/dispatcher.go)），属于已知不足（[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）。
### 1.3 cmd/migrate/main.go
**职责**：一次性迁移工具：在超时窗口内等 PG 可达，再 `store.Migrate` 应用未执行的 `*.up.sql`；本地命令与 Argo CD PreSync hook Job 共用。**输入输出**：`TICK_DATABASE_URL`（必填）、`TICK_MIGRATE_TIMEOUT`（默认 60s）→ stdout；成功打印 `migrations up to date`。
```go
// cmd/migrate/main.go:56-63
		if ctx.Err() != nil {
			return fmt.Errorf("database not reachable within %s: %v", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database not reachable within %s: %v", timeout, lastErr)
		case <-time.After(500 * time.Millisecond):
		}
```
**逐点**：① 无命令行参数、无信号处理；`TICK_MIGRATE_TIMEOUT` 解析失败静默保留 60s（[28-33](../cmd/migrate/main.go)）。② 循环 `pgxpool.New` + `Ping`，失败记 `lastErr` 等 500ms；成功后调 `store.Migrate` 打印并返回（[37-48](../cmd/migrate/main.go)）。③ 部署清单设 `TICK_MIGRATE_TIMEOUT=120s`（[migration-job.yaml](../deploy/kustomize/base/migration-job.yaml)）。

## 2. internal/config/config.go
**职责**：只从环境变量加载并校验 scheduler/worker 配置（migrate 自己读环境变量）。**输入输出**：环境变量 → `Scheduler`（[16-33](../internal/config/config.go)）或 `Worker`（[36-44](../internal/config/config.go)）。
```go
// internal/config/config.go:75-83
func (c Scheduler) validate() error {
	if c.MaterializerConcurrency < 1 || c.MaterializerBatch < 1 || c.RecoveryBatch < 1 || c.DispatchBatch < 1 {
		return errors.New("batch sizes and concurrency must be >= 1")
	}
	if c.AckTimeout <= 0 || c.ElectionTTL <= 0 || c.RecoveryInterval <= 0 {
		return errors.New("timeouts and intervals must be > 0")
	}
	return nil
}
```
**逐点**：① 默认值（[47-65](../internal/config/config.go)）：选主前缀 `/tick-scheduler/election`、TTL 10s；Worker key 前缀 `/tick-scheduler/workers/`；materializer 4/200/200ms；recovery 1s/100；`TICK_ACK_TIMEOUT` 5s；dispatch 100/64/50ms；API `:8080`；Worker 侧 lease TTL 5s（`<1s` 报错）、gRPC `:9091`、metrics `:9090`。② `defaultInstanceID`（[111-122](../internal/config/config.go)）：`TICK_INSTANCE_ID` 非空直接用，否则 `主机名 + "-" + 2 随机字节 hex`；它同时是选主 value、审计 `actor_id`、Worker ID。③ `envInt`/`envDur` 解析失败**静默回退默认**（[141-163](../internal/config/config.go)）：`TICK_ACK_TIMEOUT=5`（缺单位）不报错、悄悄用 5s。④ **校验缺口**：`MaterializerInterval`、`DispatchInterval`、`DispatchConcurrency` 未校验；`DispatchInterval <= 0` 会让 `time.NewTicker`（[dispatcher.go:92](../internal/dispatcher/dispatcher.go)）panic，`DispatchConcurrency=0` 则信号量容量 0，主循环永久阻塞在 `sem <- struct{}{}`。⑤ Worker 侧校验顺序：`TICK_ETCD_ENDPOINTS` 非空 → 派生 `AdvertiseAddr` → `WorkerLeaseTTL >= 1s`（[96-107](../internal/config/config.go)）。 **设计意图 / 面试可讲点**：环境变量、零依赖、12-factor。主动指出「解析失败静默回落 + 三个参数未校验」是当前不足，正确做法是启动时严格解析并校验全部间隔与并发数（完整缺口清单与改进见 [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) F6「配置默认值怎么定与校验」与 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §2.2）。

## 3. 领域与纯函数：domain.go、schedule.go、backoff.go
### 3.1 internal/domain/domain.go
**职责**：集中定义全部枚举字符串、领域结构体与状态集合判定函数。**输入输出**：常量与结构体；`IsActiveAttempt` / `IsTerminalAttempt` / `IsTerminalExecution`（string → bool）。
```go
// internal/domain/domain.go:138-142
func IsActiveAttempt(status string) bool {
	return status == AttemptPendingAck || status == AttemptRunning
}
```
**逐点**：① 三套状态机（[15-39](../internal/domain/domain.go)）：schedule 为 `active/paused/completed/canceled`（单 `l`）；execution 为 `pending/running/succeeded/failed`；attempt 为 `pending_ack/running` 两个活跃态加 `succeeded/failed/ack_timeout/exec_timeout` 四个终态（`IsTerminalAttempt`，[145-151](../internal/domain/domain.go)）。② `IsActiveAttempt` 的集合必须与部分唯一索引 `attempts_one_active_uq` 的谓词 `WHERE status IN ('pending_ack','running')` 一致（[0001_init.up.sql:88-90](../internal/store/migrations/0001_init.up.sql)）；集成测试验证第二个活跃 attempt 插入报 23505（[store_test.go:223-236](../test/integration/store_test.go)）。③ 五种 `error_code`（[41-48](../internal/domain/domain.go)）：`http_non_2xx/timeout/network_error` 由 Worker 上报，`ack_timeout/exec_timeout` 由回收器写入；九种审计事件常量在 [51-61](../internal/domain/domain.go)。④ `Outcome*` 指标标签常量（[65-68](../internal/domain/domain.go)）在生产代码里是内联字面量（[worker.go:79](../internal/worker/worker.go) 等）。 **设计意图 / 面试可讲点**：枚举集中一处，与 SQL CHECK 互为镜像；所有 `UPDATE attempts` 都带活跃态前置条件，终态 attempt 在 SQL 层就不可能被修改。
### 3.2 internal/schedule/schedule.go
**职责**：解析校验 cron、加载 IANA 时区（Internet Assigned Numbers Authority 维护的时区库）、算严格晚于某时刻的下一次触发。**输入输出**：`ParseCron(expr)`；`NextCron(expr, tz, after)` → `(time.Time, error)`。
```go
// internal/schedule/schedule.go:17-19、48-58（ParseCron 略）
var CronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func NextCron(expr, tz string, after time.Time) (time.Time, error) {
	spec, err := ParseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := LoadLocation(tz)
	if err != nil {
		return time.Time{}, err
	}
	return spec.Next(after.In(loc)), nil
}
```
**逐点**：① 解析器**没有 `cron.Second`**：只支持标准 5 段（分 时 日 月 周）+ 描述符（`@hourly`、`@every 1s`），6 段解析失败（[schedule_test.go:84-100](../internal/schedule/schedule_test.go) 断言 `"* * * * * *"` 报错）；旧版 README quickstart 曾写 6 段示例、与代码矛盾，已于 2026-12-28 修正为 `"cron_expr": "@every 5s"`，README 也写明不支持含秒的 6 段表达式（现口径：不支持 6 段，秒级用 `@every`，以代码为准）。② `import _ "time/tzdata"`（[12](../internal/schedule/schedule.go)）把时区库编进二进制；`NextCron` 先 Parse 再 LoadLocation，最后 `spec.Next(after.In(loc))`，结果是目标时区的严格下一次；单测覆盖 Asia/Shanghai 与 UTC 差 8h、纽约 DST 切换日 23h/25h（[schedule_test.go:8-70](../internal/schedule/schedule_test.go)）。③ `LoadLocation`：空白串返回 `timezone is empty`，非法时区返回 `invalid timezone %q: %w`；API 未传时区默认 `UTC`（[api.go:129-135](../internal/api/api.go)）。④ 调用方：API 创建 cron 算首个 `next_run_at`（[api.go:209-214](../internal/api/api.go)）；materializer 每次物化以 `now` 为基准算下一次（§9）。 **设计意图 / 面试可讲点**：把最容易被时区和夏令时坑到的逻辑做成无状态纯函数，API 与 materializer 共用。被问「支持秒级吗」答不支持 6 段、可用 `@every 1s`；被问「时区/夏令时」答存 IANA 名、按本地墙钟计算、有 DST 单测。
### 3.3 internal/backoff/backoff.go
**职责**：定义 `base_delay = min(max_ms, base_ms * 2^(attempt-1))`、`delay = base_delay * (0.5 + rand*0.5)`（equal jitter，等抖动，把等待时间抖动到 base 的一半到 base 之间）。**输入输出**：`BaseDelay(baseMS, maxMS, attempt)` → `time.Duration`；`EqualJitter`；`Delay`。
```go
// internal/backoff/backoff.go:15-22、29-32（中间 for 循环省略）
func BaseDelay(baseMS, maxMS int64, attempt int) time.Duration {
	if baseMS <= 0 {
		return 0
	}
	if attempt < 1 {
		attempt = 1
	}
	d := baseMS
	// for i := 1; i < attempt; i++ { if d >= maxMS { break }; d *= 2 }
	if d > maxMS {
		d = maxMS
	}
	return time.Duration(d) * time.Millisecond
}
```
**逐点**：① attempt 是 1-based：`(100, 1000, 1..5)` → 100/200/400/800/1000ms；attempt<1 当 1；base ≤ 0 返回 0（[backoff_test.go:8-29](../internal/backoff/backoff_test.go)）。② `EqualJitter(base, r)` = `base * (0.5 + r*0.5)`，因 `r` 取 `[0,1)`（Go `rand.Float64()`、SQL `random()` 都是半开区间），结果落在 `[base/2, base)`，不含上界（[backoff.go:29-31](../internal/backoff/backoff.go) 的注释写成 `[base/2, base]`，上界不严谨）；`Delay` = `EqualJitter(BaseDelay(...), rand.Float64())`；**这两个函数在生产代码里没有被调用**，只有测试调用（[37-44](../internal/backoff/backoff.go)）。③ 生产实际：`ApplyResult` 只调 `BaseDelay(...).Milliseconds()` 得未抖动的 `baseMS`，再由 SQL 乘 `(0.5 + random() * 0.5)`（[result.go:109-115](../internal/store/postgres/result.go)）；`ReclaimExpired` 连 base 都写在 SQL（[reclaim.go:52-53](../internal/store/postgres/reclaim.go)）；两边数学规格一致。 **设计意图 / 面试可讲点**：Go 侧保留可单测的规范实现，SQL 侧按同一公式实现，把 `now()` 与 `random()` 放在一次 DB 语句内。为什么 jitter 在 SQL 算——时间基准用 DB `now()` 避免应用/DB 时钟偏差，一行一次随机、少一次往返；代价是公式两份，用集成测试对齐（[store_test.go:463-489](../test/integration/store_test.go)）。

## 4. internal/election/election.go：选主与任期
**职责**：用 etcd 的 Session（带租约、自动续约的会话）与 Election（etcd 选主工具）竞选 Leader；当选后把 `onLeader` 绑定到一个可取消的 `termCtx`，租约丢失或 Leader Key 被删/改写就取消它再重新竞选。**输入输出**：`Run(ctx, onLeader)`；每次当选同步调用 `onLeader(termCtx, TermInfo{InstanceID, Key, Rev})`。
```go
// internal/election/election.go:106-117
				case resp, ok := <-keyWatch:
					if !ok || resp.Canceled {
						cancel()
						return
					}
					for _, ev := range resp.Events {
						if ev.Type == clientv3.EventTypeDelete || string(ev.Kv.Value) != e.instanceID {
							e.logger.Warn("leader key lost; canceling term", "term_key", el.Key())
							cancel()
							return
						}
					}
					// ...（select/for 收尾略）
```
**逐点**：① 生命周期（[51-81](../internal/election/election.go)）：`ttlSec = int(ttl.Seconds())` 且下限 1；`NewSession(WithTTL(ttlSec), WithContext(ctx))` 失败 Warn、等 1s、重试；`NewElection(sess, prefix)` + `Campaign(ctx, instanceID)` 阻塞到当选，失败 `sess.Close()`、等 1s、重试。② 当选（[83-86](../internal/election/election.go)）：`TermInfo{InstanceID, Key: el.Key(), Rev: el.Rev()}`、`Leader.Set(1)`、`TermChanges{reason="acquired"}.Inc()`；Leader Key 形如 `<prefix>/<hex(leaseID)>`，value 是 instanceID。③ **取消来源**：`sess.Done()` 关闭（租约丢失/KeepAlive 失败/会话关闭，[88-96](../internal/election/election.go)）；Watch 自己的 Leader Key（[100-116](../internal/election/election.go)）收到 DELETE、value 被改写、通道关闭或 `Canceled`；根 ctx 取消通过 `WithCancel(ctx)` 传播。后一条是「僵尸 Leader（zombie leader）」防护：key 没了/变了就停。④ 任期结束（[122-138](../internal/election/election.go)）：`onLeader` 同步阻塞，返回后 `cancel()`、`Leader.Set(0)`、`TermChanges{reason="lost"}.Inc()`、2s 超时 `Resign`、`sess.Close()`；根 ctx 未取消则**不 sleep** 立即重新竞选；124-126 在 134 行的 ctx 检查之前，正常关停也计一次 `lost`。 **设计意图 / 面试可讲点**：etcd Election 保证互斥；Session 丢失 + Leader Key Watch 两条路径把失去领导权变成共享的 context 取消；`onLeader` 契约是「任期结束前不返回」。为什么 `sess.Done()` 不够——租约失效到本地感知有延迟，Leader Key 被外部删除/revoke 时 `sess.Done()` 未必先触发；为什么 Campaign 用根 ctx——竞选发生在任期开始前。分区时旧 Leader 在租约到期前仍可能自认 Leader，所以还要靠 DB 约束兜底（§10–§13）。

## 5. internal/registry/registry.go：Worker 注册表
**职责**：把 etcd 中 `<worker prefix>` 下的注册 key 维护为内存快照 `map[id]Worker`，供 dispatcher `Snapshot()` 选 Worker；Watch 被压缩或断开时全量重同步。**输入输出**：`Run(ctx)` 持续更新内存；`Snapshot()`（按 ID 排序的拷贝）、`Get(id)`、`Count()` 只读。
```go
// internal/registry/registry.go:118-122、139-143（中间省略）
		rev := resp.Header.Revision
		r.logger.Info("registry snapshot loaded", "revision", rev, "workers", len(snapshot))

		// Watch from R (WithRev is inclusive): R's event may replay once; PUT/DELETE are idempotent.
		wch := r.watchFn(ctx, rev)
// ...
				if wresp.Canceled || wresp.CompactRevision != 0 {
					r.logger.Warn("registry watch canceled; resyncing",
						"compact_revision", wresp.CompactRevision, "err", wresp.Err())
					resync = true
					break
				}
```
**逐点**：① 外层循环（[89-117](../internal/registry/registry.go)）：`Get(prefix, WithPrefix())` 全量快照 → `parseWorker` 过滤非法项 → `replace(snapshot)` 整体替换 → 非首次快照 `RegistryResync.Inc()` + `registry resynced`，首次只打 `registry snapshot loaded`（`first` 标志）；Get 失败等 500ms 重试。② **Watch 起点是 R 不是 R+1**：代码传 `rev`，默认 `watchFn` 为 `client.Watch(ctx, prefix, WithPrefix(), WithRev(rev))`（[54-56](../internal/registry/registry.go)）；旧注释曾写 `rev+1`，已于 2026-12-28 按实现修正为「WithRev 包含式、R 的事件可能重放一次、PUT/DELETE 幂等」的说明（[121](../internal/registry/registry.go)）。etcd 的 `start_revision` 是包含式的，R 的事件可能重放（与快照重叠），PUT 覆盖写、DELETE 删 map 项，二者幂等，**不丢事件、不出错状态**。③ 事件（[145-154](../internal/registry/registry.go)）：PUT → `parseWorker` 成功则 `put(w)`；DELETE → `del(key)`；`parseWorker`（[193-207](../internal/registry/registry.go)）去前缀得 id（空则 false）、JSON 失败 false、**用 key 后缀覆盖 JSON 里的 `id`**、`grpc_addr` 为空 false。④ 失败恢复：通道关闭（ctx 未取消）或 `Canceled || CompactRevision != 0` → `resync=true` → 睡 100ms（[160](../internal/registry/registry.go)）→ 外层重新 Get + replace（`first=false`，resync +1），不追赶增量。⑤ 锁（[38](../internal/registry/registry.go)）：`RWMutex`，读用 `RLock`；`replace/put/del` 用 `Lock` 并在**解锁后**才 `RegistryWorkers.Set(...)`（[171](../internal/registry/registry.go)、[179](../internal/registry/registry.go)、[189](../internal/registry/registry.go)）；写 map 只有 `Run` 单 goroutine；`watchFn` 字段供测试注入坏 Watch（[registry_integration_test.go:61-78](../internal/registry/registry_integration_test.go)）。 **设计意图 / 面试可讲点**：注册表是 etcd 状态的本地只读缓存：快照保完整、Watch 近实时、compact/断流时重新全量快照。`Snapshot()` 返回拷贝，调用方遍历时不被锁住，也不存在 map 并发写。

## 6. internal/scheduler/scheduler.go：组合根与 runTerm
**职责**：`New` 把配置拆给 elector/materializer/reclaimer/dispatcher/registry；`runTerm` 在一个任期内启动四个 Leader 循环并等它们全部退出才返回。**输入输出**：`Run(ctx)` 委托 `elector.Run(ctx, s.runTerm)`；`runTerm(termCtx, term)` 无返回值。
```go
// internal/scheduler/scheduler.go:74-82
	start("materializer", s.mat.Run)
	start("reclaimer", s.rec.Run)
	start("dispatcher", s.disp.Run)
	start("registry-watch", func(ctx context.Context) { _ = s.reg.Run(ctx) })

	<-termCtx.Done()
	log.Info("term context canceled: waiting for materializer/reclaimer/dispatcher/registry-watch to exit")
	wg.Wait()
	log.Info("all four loops exited")
```
**逐点**：① `start` 闭包（[66-73](../internal/scheduler/scheduler.go)）为每个循环 `wg.Add(1)`、goroutine 内 `defer wg.Done()`、结束打 `loop exited`。② `New`（[35-47](../internal/scheduler/scheduler.go)）：registry（worker prefix）、elector（election prefix/ttl/instanceID）、materializer（4/200/200ms）、reclaimer（instanceID、1s/100）、dispatcher（instanceID、ackTimeout、100/64/50ms、reg）全部构造但不做 IO。③ 四个循环共享同一 `termCtx`：materializer（内部 N 个 worker 全部退出）、reclaimer（ticker）、dispatcher（在途 goroutine 的 `defer wg.Wait()`）、registry-watch（错误被忽略）；循环内错误自己重试，只有 `termCtx` 取消才退出。④ `wg.Wait()` 是关键：`runTerm` 不返回，Elector 就不会 `Resign`/`sess.Close()`/重新 Campaign（§4），旧任期必须排空才允许重新参选。⑤ `Registry()`（[50](../internal/scheduler/scheduler.go)）供测试；`loop_running` 只有 materializer/reclaimer/dispatcher 三个写入点，registry-watch 不设置（[scheduler.go:77](../internal/scheduler/scheduler.go)）。 **设计意图 / 面试可讲点**：把「领导权」定义成一个函数：一个任期 = 四个循环的生命周期。为什么失去租约不直接 `os.Exit`——要排空在途请求、让出 Leader Key、关闭连接；关停最多等 15s 后只 Warn 并退出（[main.go:101-106](../cmd/scheduler/main.go)），不保证循环已退出，是代码现状。

## 7. 数据层公共件：store.go、audit.go、migrate.go
**职责**：`store.go` 封装连接池、三个哨兵错误与 `withTx`；`audit.go` 在事务内写审计；`migrate.go` 是带咨询锁（advisory lock，PostgreSQL 会话级命名锁）的自研迁移器。**输入输出**：`withTx(ctx, fn)`；`insertAudit(ctx, tx, ...)`；`Migrate(ctx, pool, logf)`。
```go
// internal/store/postgres/store.go:34-44
func (s *Store) withTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
```
**逐点**：① 哨兵错误（[store.go:15-17](../internal/store/postgres/store.go)）：`ErrNotFound` → 404、`ErrConflict` → 409（[api.go:235-266](../internal/api/api.go)）、`ErrNoWorker` → `dispatch_attempts_total{result="no_worker"}`（[dispatcher.go:120-121](../internal/dispatcher/dispatcher.go)）；仓库没有 `ErrInvalid`。② `withTx` 未指定隔离级别（默认 READ COMMITTED），fn 出错自动回滚，成功才提交；使用者只有 `MaterializeBatch`、`ClaimForDispatch`、`MarkAcked`、`ApplyResult`，其余是单条语句（本身原子）。③ `insertAudit`（[audit.go:10-21](../internal/store/postgres/audit.go)）：`INSERT INTO audit_events (actor_id, execution_id, fence_token, event_type, detail)`，detail 由 map 序列化；必须传入调用方 `tx`，**审计与业务改动同提交、同回滚**；`occurred_at` 用表默认 `now()`。④ `Migrate`（[migrate.go:23-84](../internal/store/migrate.go)）：`pool.Acquire` → `pg_advisory_lock(0x7469636b)`（ASCII "tick"，[19](../internal/store/migrate.go)）→ 建 `schema_migrations` → glob `*.up.sql` 字典序 → 对未记录 version 在单独事务里执行整份 SQL 并插入 version → `logf("applied migration %s")`；defer 用 `context.Background()` 解锁；只执行 up、不校验 checksum；SQL 用 `//go:embed *.sql` 编进二进制（[embed.go:8-9](../internal/store/migrations/embed.go)）。 **设计意图 / 面试可讲点**：正确性边界放在 DB 事务内：状态变更 + 审计同事务；advisory lock 让 Argo CD 多副本 PreSync 串行；`store` 包不依赖 `postgres` 包，方便 `cmd/migrate` 只带 `pgxpool`。为什么不用 golang-migrate——84 行自研 + embed + 咨询锁，行为可预期。

## 8. internal/store/postgres/schedules.go：创建、幂等重放与生命周期
**职责**：`CreateSchedule`（含幂等重放）、`GetSchedule`、`GetScheduleByIdempotencyKey`、`PauseSchedule`、`CancelSchedule`。**输入输出**：`CreateSchedule(ctx, CreateScheduleInput) (sched, replayed bool, err)`。
```go
// internal/store/postgres/schedules.go:94-100、107-117（节选）
	const q = `INSERT INTO schedules
		(name, kind, timezone, cron_expr, run_at, next_run_at, status,
		 callback_method, callback_url, callback_headers, callback_body,
		 timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING ` + scheduleCols
	// ...
	sched, err = scanSchedule(row)
	if err == nil {
		return sched, false, nil
	}
	if errors.Is(err, pgx.ErrNoRows) && in.IdempotencyKey != "" {
		existing, err2 := s.GetScheduleByIdempotencyKey(ctx, in.IdempotencyKey)
		if err2 != nil {
			return nil, false, err2
		}
		return existing, true, nil
	}
```
**逐点**：① 归一化（[72-92](../internal/store/postgres/schedules.go)）：headers nil → 空 map 再 JSON；空 body 传 nil；cron 只填 `cron_expr`、once 只填 `run_at`（正好满足两条复合 CHECK）；`IdempotencyKey == ""` 存 NULL，不进部分唯一索引、永不冲突。② 冲突目标 `(idempotency_key) WHERE idempotency_key IS NOT NULL` 必须与部分唯一索引 `schedules_idem_key_uq` 的谓词一致（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)），否则 PG 无法推断索引。③ `ON CONFLICT DO NOTHING` 不返回行 → `QueryRow` 得 `pgx.ErrNoRows`；代码不是看影响行数，而是 `ErrNoRows` + key 非空 → 回查已有行、返回 `replayed=true`；重放返回**库里已存在的那条**（忽略本次其他字段，[store_test.go:139-151](../test/integration/store_test.go)）。④ 并发同 key：一个 INSERT 成功，另一个 0 行后回查刚提交的行（单条 INSERT 原子，回查是 READ COMMITTED 新快照）。`status` 写死 `'active'`；`next_run_at` 由调用方传入。⑤ 生命周期（[141-167](../internal/store/postgres/schedules.go)）：`PauseSchedule` 单条 `UPDATE ... WHERE id=$1 AND status='active' RETURNING`，无行再 Get：不存在 → `ErrNotFound`，存在但状态不允许 → `ErrConflict`；`CancelSchedule` 允许 `active`/`paused`，写 `'canceled'`；两者保留 `next_run_at`，无 resume。 **设计意图 / 面试可讲点**：幂等去重交给数据库唯一索引，而非应用层先查后插。为什么用 `ErrNoRows` 判重放——`DO NOTHING` 的语义就是冲突时返回 0 行；状态迁移用带前置条件的条件 UPDATE，0 行再区分 404 与 409。

## 9. internal/materializer/materializer.go：Plan 与 worker 循环
**职责**：物化（materialization）循环：把到期 schedule 推进到下一触发时刻并产出 execution；`Plan` 决定 once/cron 的推进规则。**输入输出**：`Plan(sc, now) (MaterializeDecision, error)`；`MaterializeOnce` 调一次 `MaterializeBatch`；`Run(ctx)` 起 N 个 worker。
```go
// internal/materializer/materializer.go:54-66（once 分支 45-53 略）
	case domain.KindCron:
		if sc.CronExpr == nil || sc.NextRunAt == nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("cron schedule %d missing cron_expr/next_run_at", sc.ID)
		}
		next, err := schedule.NextCron(*sc.CronExpr, sc.Timezone, now)
		if err != nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("schedule %d: %w", sc.ID, err)
		}
		return postgres.MaterializeDecision{
			ScheduledAt: *sc.NextRunAt,
			NextRunAt:   &next,
			NewStatus:   domain.ScheduleActive,
		}, nil
```
**逐点**：① `Run`（[74-87](../internal/materializer/materializer.go)）：`LoopRunning{materializer}.Set(1)` + defer Set(0)；起 `concurrency`（默认 4）个 goroutine 各自跑 `worker(ctx, id)` 并 `wg.Wait()`；并发上限就是 goroutine 数。② `worker`（[89-121](../internal/materializer/materializer.go)）：每轮 `ctx.Err()` → `MaterializeOnce`；出错且 ctx 未取消 → Warn，等 `interval` 重试；成功且 `Claimed > 0` 且距上次刷新 > 500ms → `store.Stats` 刷 `DueSchedules`/`PendingExecutions`；`Claimed >= batch`（默认 200）立即下一轮不睡，否则睡 `interval`（默认 200ms，[114-119](../internal/materializer/materializer.go)）。③ `MaterializeOnce`（[124-144](../internal/materializer/materializer.go)）：`start := time.Now()` 同时作为 SQL 的 `now`；无论成败 observe `db_tx_seconds{op="materialize"}`；`Claimed > 0` 时 observe 批次耗时与每条 `ItemDurations`；Created/Duplicates > 0 累加计数（空批次不产生直方图样本）。④ once：`ScheduledAt=*sc.RunAt`、`NextRunAt=nil`、`NewStatus=completed`（[45-53](../internal/materializer/materializer.go)，满足 CHECK：completed 必须 `next_run_at IS NULL`），不判断 `run_at` 是否已过去。⑤ cron：`ScheduledAt`=被领取的旧 `next_run_at`、`NextRunAt=NextCron(expr, tz, now)`、保持 `active`——以 `now` 为基准重算而非从旧值后推，misfire 策略是跳过错过的周期、只补一次。⑥ Plan 出错 → 整批事务回滚，worker Warn 等 interval 重试（无单条跳过）；`interval <= 0` 未校验，此时 `time.NewTimer(0)` 立即触发，worker 忙轮询。 **设计意图 / 面试可讲点**：Plan 作为 `PlanFunc` 传入存储层（[materialize.go:24](../internal/store/postgres/materialize.go)），时间/时区逻辑留在领域层，SQL 只管事务与锁；满批立即续批、空批按 interval 轮询。为什么 misfire 选 skip——补跑全部错过周期会在恢复瞬间产生风暴且语义不清。

## 10. internal/store/postgres/materialize.go：MaterializeBatch
**职责**：单事务内用 `FOR UPDATE SKIP LOCKED` 领取到期 schedule、逐条 `plan` 推进 schedule、插入 execution，并用唯一约束兜底去重。**输入输出**：`MaterializeBatch(ctx, limit, now, plan)` → `MaterializeResult{Claimed, Created, Duplicates, ItemDurations}`。
```go
// internal/store/postgres/materialize.go:41-46、88-99（中间省略）
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+`
			FROM schedules
			WHERE status = 'active' AND next_run_at <= $1
			ORDER BY next_run_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, now, limit)
// ...
			tag, err := tx.Exec(ctx, `INSERT INTO executions
				(schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
				VALUES ($1, $2, 'pending', $3, $4)
				ON CONFLICT DO NOTHING`, sc.ID, dec.ScheduledAt, now, keyArg)
			if tag.RowsAffected() == 1 {
				res.Created++
			} else {
				res.Duplicates++
			}
```
**逐点**：① 整批一个 `withTx` 事务（[40-103](../internal/store/postgres/materialize.go)）：任何一步出错全部回滚（含已推进的 schedule 与已插入的 execution）。② 领取：到期判断用调用方传入的 Go 时间 `$1 = now`（不是 DB `now()`）；`FOR UPDATE` 锁住选中行到提交，`SKIP LOCKED` 让并发者跳过已锁行；命中部分索引 `schedules_due_idx (next_run_at) WHERE status='active'`（[0001_init.up.sql:37-38](../internal/store/migrations/0001_init.up.sql)）。③ 逐条（[67-101](../internal/store/postgres/materialize.go)）：`plan(sc, now)` → `UPDATE schedules SET next_run_at=$2, status=$3, updated_at=now() WHERE id=$1`（不再带状态条件，行已被 `FOR UPDATE` 锁住且领取时筛过 active）→ 算 keyArg → INSERT → 看 `RowsAffected`。④ `ON CONFLICT DO NOTHING` **不指定冲突目标**，覆盖 `UNIQUE (schedule_id, scheduled_at)` 与 `executions_idem_key_uq (idempotency_key) WHERE idempotency_key IS NOT NULL`。⑤ 幂等键只给 once 继承（[78-87](../internal/store/postgres/materialize.go) 注释）：cron 多次触发若都带同一 key，第二次起会被 `executions_idem_key_uq` 吞掉；这是演练发现并修复的真实缺陷，回归测试 [store_test.go:162-190](../test/integration/store_test.go)。⑥ 重复来源：人为把 `next_run_at` 改回过去等；第二次 INSERT 被唯一约束吞掉计 `Duplicates`，但 schedule 的 `next_run_at` 仍被推进。 **设计意图（三道防线） / 面试可讲点**：(1) 事务内 `FOR UPDATE SKIP LOCKED` 不抢同一行；(2) 同事务推进 `next_run_at` 后不再到期；(3) 唯一约束 + `ON CONFLICT DO NOTHING` 兜底。物化不写审计。4 并发 × 1000 到期 schedule 的集成测试断言 `Claimed=Created=1000`、`Duplicates=0`（[store_test.go:47-101](../test/integration/store_test.go)）；压测 50,000 条时 `duplicate_groups=0`、`materialize_duplicates_total=0`（[local.json](../hack/bench/results/local.json)）。

## 11. internal/store/postgres/dispatch.go：ClaimForDispatch 与 MarkAcked
**职责**：`ClaimForDispatch` 在一个事务里认领到期 pending execution、`attempt_count+1`、选 Worker、插 `pending_ack` attempt 并写 `attempt.dispatched` 审计；`MarkAcked` 用 fence 条件把 attempt 从 `pending_ack` 推进到 `running`。**输入输出**：`ClaimForDispatch(ctx, limit, ackTimeout, actorID, pick WorkerPicker)` → `[]ClaimedAttempt`；`MarkAcked(ctx, fenceToken, ackAt, timeout, actorID)` → `(applied bool, err)`。
```go
// internal/store/postgres/dispatch.go:45-59
		rows, err := tx.Query(ctx, `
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
			          s.timeout_ms, s.callback_method, s.callback_url, s.callback_headers, s.callback_body`, limit)
```
**逐点（ClaimForDispatch，[39-146](../internal/store/postgres/dispatch.go)）**：① `limit <= 0` 直接返回 `nil, nil`（[40-42](../internal/store/postgres/dispatch.go)）。② CTE `claimed` 用 DB `now()` 选 `pending` 且到期的 execution，`ORDER BY next_attempt_at, id LIMIT $1`，`FOR UPDATE SKIP LOCKED` 写在子查询末尾；命中 `executions_dispatch_idx (next_attempt_at) WHERE status='pending'`；`RETURNING e.attempt_count` 是**自增后的新值**，直接作为 `attempt_no`。③ 选 Worker 在 UPDATE 之后、同一事务内（[90-99](../internal/store/postgres/dispatch.go)）：任一 `pick` 返回 `ok=false` 即 `ErrNoWorker` → 整批回滚，不会出现「execution 已 running 但无 attempt」。④ 时间戳（[101-102](../internal/store/postgres/dispatch.go)）：`dispatchedAt := time.Now()`（Go 时钟）、`ackDeadline := dispatchedAt.Add(ackTimeout)`（默认 5s），同批共用。⑤ 逐条 `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, dispatched_at, ack_deadline) VALUES (..., 'pending_ack', ...) RETURNING fence_token`（[106-112](../internal/store/postgres/dispatch.go)）；`fence_token` 是 `GENERATED ALWAYS AS IDENTITY PRIMARY KEY`（[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)），单库内唯一且通常递增（允许跳号，不保证连续；跨主从切换的单调性边界见下文设计意图）；随后写 `attempt.dispatched` 审计并组装 `ClaimedAttempt`。⑥ 最后防线：部分唯一索引 `attempts_one_active_uq (execution_id) WHERE status IN ('pending_ack','running')`，第二个活跃 attempt 插入报 23505 整批回滚。
```go
// internal/store/postgres/dispatch.go:156-160
			err := tx.QueryRow(ctx, `UPDATE attempts
				SET status = 'running', ack_at = $2, exec_deadline = $3
				WHERE fence_token = $1 AND status = 'pending_ack'
				RETURNING execution_id, attempt_no`,
				fenceToken, ackAt, ackAt.Add(timeout)).Scan(&executionID, &attemptNo)
```
**逐点（MarkAcked，[151-177](../internal/store/postgres/dispatch.go)）**：① **fence 条件写在 WHERE 里**；fence 不匹配、已被回收成 `ack_timeout`、或重复 Ack 都是 0 行 → `(false, nil)`（空事务提交、无审计）。② 命中则写 `ack_at = ackAt`、`exec_deadline = ackAt + timeout`（`timeout` 是 schedule 的 `timeout_ms`），并写 `attempt.acked` 审计；`applied=false` 时 dispatcher 记 `stale_results_total`（[dispatcher.go:223-226](../internal/dispatcher/dispatcher.go)）。③ 表 CHECK 配合：`ack_deadline > dispatched_at`、`(status IN ('running','succeeded','failed','exec_timeout')) = (exec_deadline IS NOT NULL)`、`exec_deadline > ack_at`（[0001_init.up.sql:81-85](../internal/store/migrations/0001_init.up.sql)）。 **设计意图 / 面试可讲点**：认领是「execution 置 running + attempt_count+1 + 插 attempt + 审计」一个原子事务；`fence_token` 由 attempts 表的 IDENTITY 主键生成，单库内唯一、通常递增（回滚/并发会跳号，不保证连续）；两个 deadline 把「送没送到」与「跑没跑完」分开。为什么用 BIGINT 自增主键做 attempt 标识——唯一、索引即主键、不依赖应用时钟；写路径只做 `fence_token=$1` 等值匹配 + 状态守卫，SQL 里没有 `fence_token > $1` 比较，所以跳号不影响正确性，它也不是经典意义上由资源端比较 token 大小的 fencing token。单库内递增不等于跨主从切换后仍单调：同步复制下已提交的 token 不回退，异步复制下序列是否回退属推断边界，面试不要宣称「任何情况下绝对单调」。为什么先 UPDATE 再选 Worker 仍安全——失败回滚。

## 12. internal/store/postgres/result.go：ApplyResult 结果栅栏
**职责**：带 `fence_token` 等值匹配 + 状态守卫地写 attempt 结果，并在同一事务里决定 execution 成功/退避重试/终结失败，同时写两条审计。**输入输出**：`ApplyResult(ctx, actorID, ResultInput{FenceToken, Success, HTTPStatus, ErrorCode, ErrorMessage, DurationMS, Now})` → `ResultOutcome{Applied, AttemptStatus, ExecutionStatus, RetryBaseMS, NextAttemptAt}`。
```go
// internal/store/postgres/result.go:57-62
		err := tx.QueryRow(ctx, `UPDATE attempts
			SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
			WHERE fence_token = $1 AND status = 'running'
			RETURNING execution_id, attempt_no, worker_id`,
			in.FenceToken, attemptStatus, in.Now, httpArg, codeArg, in.DurationMS,
		).Scan(&executionID, &attemptNo, &workerID)
```
**逐点**：① 归一化（[41-52](../internal/store/postgres/result.go)）：目标状态 `Success ? succeeded : failed`；`HTTPStatus <= 0` 写 NULL、`ErrorCode == ""` 写 NULL；但审计 detail 写原始值（含 0/空串，[81-84](../internal/store/postgres/result.go)）。② **守卫（等值 + 状态条件）**：`WHERE fence_token = $1 AND status = 'running'`；0 行 → `return nil`、`out` 零值 → `Applied=false`，无审计、无 execution 变更；触发场景：已被回收成 `exec_timeout`、重复结果、旧 attempt 迟到结果；dispatcher 见 `!Applied` 记 `StaleResults.Inc()` 并丢弃（[dispatcher.go:254-258](../internal/dispatcher/dispatcher.go)）。注意这里**不是**经典 fencing token 的 `token > last_token` 大小比较：旧结果被拒，是因为该 attempt 已离开 `running`（被回收）或 token 不匹配；这套守卫只在数据库写路径生效，不栅栏外部 HTTP 副作用。③ 锁定 execution（[73-78](../internal/store/postgres/result.go)）：`SELECT ... FROM executions e JOIN schedules s ... WHERE e.id=$1 FOR UPDATE OF e`（只锁 execution 行），读 `attempt_count`、`max_attempts`、退避参数；`attempt_count` 已等于本次 `attempt_no`。④ 成功（[89-105](../internal/store/postgres/result.go)）：`status='succeeded', finished_at=in.Now, last_error=NULL`，写 `attempt.succeeded` + `execution.succeeded`。⑤ 失败且 `attemptCount < maxAttempts`（[108-131](../internal/store/postgres/result.go)）：`baseMS = backoff.BaseDelay(backoffBase, backoffMax, attemptCount).Milliseconds()`；SQL 里 `next_attempt_at = now() + baseMS * (0.5 + random()*0.5) 毫秒`，`last_error = in.ErrorCode`，`finished_at` 保持 NULL；写 `attempt.failed` + `execution.retry_scheduled`（detail 含 `base_delay_ms`、`next_attempt_at`）；第 1 次失败 `attemptCount=1`，延迟在 `[base/2, base)`。⑥ 失败且 `attemptCount >= maxAttempts`（[133-147](../internal/store/postgres/result.go)）：`status='failed', finished_at=in.Now, last_error=in.ErrorCode`，写 `attempt.failed` + `execution.failed`；**不改 `next_attempt_at`**（成功分支也不改），只有 `ReclaimExpired` 终结时置 NULL（[reclaim.go:50](../internal/store/postgres/reclaim.go)）。⑦ 三条 `UPDATE executions` 都没有 `AND status='running'`：安全性来自 ② 的 attempt 条件更新（`status='running'`）+ ③ 的 `FOR UPDATE OF e`。 **设计意图 / 面试可讲点**：结果守卫的写法——把「token 相等 + attempt 仍 `running`」写进同一条 UPDATE，迟到旧写入条件不命中自然丢弃（面试别说成经典 fencing token 的 token 大小比较）；attempt 更新、execution 决策、审计同事务，避免「attempt 已 succeeded 但 execution 还 running」。为什么先 UPDATE attempt 再 SELECT——条件 UPDATE 原子完成检查+写入，无 TOCTOU（检查时与使用时不一致）窗口；缺 `AND status='running'` 是冗余防御，可作改进讨论。

## 13. internal/store/postgres/reclaim.go 与 internal/reclaimer/reclaimer.go：超时回收
**职责**：Reclaimer 每个 tick 调 `ReclaimExpired`；后者用**一条数据修改 CTE 语句**关闭超时 attempt、决定 execution 重试/终结、在 SQL 里算退避、写两条审计，原子执行。**输入输出**：`ReclaimExpired(ctx, actorID, batch)` → `ReclaimResult{AckTimeouts, ExecTimeouts, Retried, Failed}`。
```sql
-- internal/store/postgres/reclaim.go:26-34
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
```
```sql
-- internal/store/postgres/reclaim.go:47-60（RETURNING 的 base_delay_ms 列略）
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
```
**逐点**：① `expired`（[26-34](../internal/store/postgres/reclaim.go)）：`pending_ack` 过 `ack_deadline` 或 `running` 过 `exec_deadline`，CASE 得出 `ack_timeout`/`exec_timeout`；`ORDER BY fence_token LIMIT $1`（默认 100）；`FOR UPDATE SKIP LOCKED` 在子查询末尾；命中 `attempts_reclaim_ack_idx` / `attempts_reclaim_exec_idx`。② `closed_attempts`（[36-46](../internal/store/postgres/reclaim.go)）：置超时终态、`finished_at=now()`、`error_code=timeout_kind`；`exec_timeout` 的 `duration_ms = GREATEST(0, now - ack_at 毫秒)`，`ack_timeout` 为 NULL；状态离开活跃集合，释放 `attempts_one_active_uq`。③ `decided`（[47-63](../internal/store/postgres/reclaim.go)）：`UPDATE executions x` 连接 closed_attempts + schedules，守卫 `WHERE x.id = c.execution_id AND x.status = 'running'`；`attempt_count >= max_attempts` → `failed`、`finished_at=now()`、`next_attempt_at=NULL`；否则 → `pending`、`next_attempt_at = now() + LEAST(max, base * power(2, attempt_count-1))/1000.0 秒 * (0.5 + random()*0.5)`、`finished_at` 保持 NULL；都写 `last_error = timeout_kind`；RETURNING 附 `base_delay_ms`（未抖动的 LEAST）供审计。④ `audited`（[64-77](../internal/store/postgres/reclaim.go)）：`CROSS JOIN LATERAL (VALUES ...)` 为每个 decided 行生成 2 条审计 `attempt.<timeout_kind>` 与 `execution.failed | execution.retry_scheduled`，`actor_id=$2`；它没被最终 SELECT 引用，但 PostgreSQL 保证数据修改 CTE 执行一次。⑤ 主查询 `SELECT execution_id, status, timeout_kind FROM decided`（[78](../internal/store/postgres/reclaim.go)）；Go 侧（[85-102](../internal/store/postgres/reclaim.go)）每条计一次 `AckTimeouts` 或 `ExecTimeouts`，并计一次 `Retried` 或 `Failed`，正常 `AckTimeouts+ExecTimeouts == Retried+Failed`。⑥ 执行方式 `s.pool.Query(ctx, q, batch, actorID)`（[80](../internal/store/postgres/reclaim.go)），无 `withTx`——一条数据修改 CTE 语句自身原子；若 attempt 被关闭但 execution 已非 running，该 attempt 不进 decided（无审计、不计统计）。⑦ 与 `ApplyResult` 的竞态：ApplyResult 先提交则 attempt 离开活跃态，Reclaim 的 WHERE 不命中；Reclaim 先提交为 `exec_timeout` 则 ApplyResult 的 `WHERE fence_token=$1 AND status='running'` 落空 → `Applied=false`；行锁保证二者串行、只有一个生效。⑧ `reclaimer.go`：`Run`（[36-52](../internal/reclaimer/reclaimer.go)）用 `time.NewTicker(interval)`（默认 1s），**启动后先等第一个 tick**，出错仅 Warn；`ReclaimOnce`（[55-80](../internal/reclaimer/reclaimer.go)）：无论成败 observe `db_tx_seconds{op="reclaim"}`；`AckTimeouts/ExecTimeouts/Retried/Failed` > 0 才更新 `Reclaims{reason}`、`RetriesScheduled`、`ExecutionsTerminal{status="failed"}`；有超时才打 Info。 **设计意图 / 面试可讲点**：回收压成一条 SQL——一次往返、一个快照，行锁覆盖「关 attempt → 定 execution → 算退避 → 写两条审计」，消除多步竞态窗口；配大量注释与集成测试（[store_test.go:273-422](../test/integration/store_test.go)）。为什么不用 Go 逐条查再更新——多次往返、步间可被插入、需显式锁；SQL 里 `now()` 与 dispatcher 写入的 Go 时间混用要求时钟同步（NTP），这是可继续追问的设计取舍。单条 CTE 的逐句 SQL 语义权威版见 [03 数据模型与正确性不变量](03-data-model-correctness.md) §5.6，本节只保留 Go 调用点与竞态关系。

## 14. internal/store/postgres/queries.go：读路径与统计（查阅型，可首轮跳过）
**职责**：只读查询与诊断：执行详情、列表、审计、积压统计、活跃 attempt 诊断。**输入输出**：`GetExecution`、`ListExecutions`、`ListAudit`、`Stats`、`CountActiveAttemptsPerExecution`。
```go
// internal/store/postgres/queries.go:129-133
func (s *Store) Stats(ctx context.Context) (dueSchedules, pendingExecutions int64, err error) {
	err = s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM schedules WHERE status = 'active' AND next_run_at <= now()),
		(SELECT count(*) FROM executions WHERE status = 'pending')`).Scan(&dueSchedules, &pendingExecutions)
	return
}
```
**逐点**：① `GetExecution`（[40-62](../internal/store/postgres/queries.go)）：两条查询不在同一事务：先 executions（无行 → `ErrNotFound`），再 `SELECT ... FROM attempts WHERE execution_id=$1 ORDER BY fence_token` 拼到 `e.Attempts`；并发写入时可能读到混合快照。② `ListExecutions`（[66-100](../internal/store/postgres/queries.go)）：`limit` 不在 `(0,500]` 时**重置为 100**；`schedule_id`/`status` 参数化拼接；`ORDER BY id DESC LIMIT $n`（按自增 id 最新在前，不是 `created_at`）；无 offset/游标；status 不校验。③ `ListAudit`（[103-126](../internal/store/postgres/queries.go)）：limit 越界重置 500；`ORDER BY id ASC`；不校验 execution 存在；API 固定传 500（[api.go:328](../internal/api/api.go)），所以不存在的 execution 的 `/audit` 返回 200 `[]`。④ `Stats`：同一语句快照内两个标量子查询，due 用 DB `now()`，pending 不看到期时间；materializer（最多每 500ms）与 dispatcher（无 item 时）用它刷 gauge。⑤ `CountActiveAttemptsPerExecution`（[138-154](../internal/store/postgres/queries.go)）：活跃 attempt 数 >1 的 execution id，必须恒为空，与 [verify-invariants.sql:3-10](../hack/drills/verify-invariants.sql) 第一项同构。 **设计意图 / 面试可讲点**：读路径保持简单、不加锁；诊断 SQL 直接对应不变量。列表分页要游标；`GetExecution` 可用 REPEATABLE READ 事务获得一致快照，属改进点。

## 15. internal/dispatcher/dispatcher.go：PickWorker、connFor、handleAttempt
**职责**：Leader 的派发循环：从注册表快照用 rendezvous hashing 选 Worker，`ClaimForDispatch` 认领后用最多 `concurrency` 个并发 goroutine 走 gRPC 服务端流派发；收到 Ack 写 `MarkAcked`，收到 Result 写 `ApplyResult`。**输入输出**：`Run(ctx)`；`PickWorker(workers) WorkerPicker`；`handleAttempt(ctx, ClaimedAttempt, addr)`。
```go
// internal/dispatcher/dispatcher.go:64-74
		for i, w := range workers {
			h := fnv.New64a()
			_, _ = fmt.Fprintf(h, "%d:%s", executionID, w.ID)
			// mix64 finalizer: FNV alone is poorly distributed on short keys.
			x := h.Sum64()
			x ^= x >> 30
			x *= 0xbf58476d1ce4e5b9
			x ^= x >> 27
			x *= 0x94d049bb133111eb
			x ^= x >> 31
			if i == 0 || x > best {
```
**逐点（PickWorker）**：① HRW：对每个 Worker 算 `FNV-1a 64("executionID:workerID")`，再用 splitmix64 风格乘法混合器打散（注释：FNV 对短 key 分布差），取分数最大者；`x > best` 严格大于、平局取靠前。输入来自 `reg.Snapshot()`（按 ID 升序）。② **key 是 `executionID`**，不是 `attempt_no`/`fence_token`：同一 execution 的重试在注册表快照中的 Worker 集合不变时仍选中同一 Worker；**移除**一台时只重映射原本映射到它的那部分 key；**新增**一台时则会把原先属于其他 Worker、但新节点分数更高的那部分 key 迁给它（被迁走的 key 原本并不映射到新节点）。③ 空列表返回 `("", false)` → `ClaimForDispatch` 整批回滚 `ErrNoWorker`。

**逐点（Run，[84-162](../internal/dispatcher/dispatcher.go)）**：① `sem := make(chan struct{}, d.concurrency)`（默认 64）、`defer wg.Wait()`（等所有在途 `handleAttempt`）；`ticker` 默认 50ms；无 Worker 时等 ticker 不查库（[99-107](../internal/dispatcher/dispatcher.go)）。② 非空时建 `addrByID` → `ClaimForDispatch(..., PickWorker(workers))` 并 observe `db_tx_seconds{op="dispatch"}`；出错：ctx 取消 return，`ErrNoWorker` → `dispatch_attempts_total{result="no_worker"}`，其他 → `result="error"` + Warn 等 ticker；无 item → `Stats` 刷 `PendingExecutions` 等 ticker；有 item → `result="ok"` 加条数，逐条先取 `sem` 槽位再起 goroutine。③ 有 item 派发完**不 sleep 立即回到顶部**；注释写 "a full batch means there is likely more work"，但代码不判断是否满批，只要 `len(items) > 0` 就继续；真正背压是信号量（槽位满时主循环阻塞在 `sem <- struct{}{}`，不提前认领下一批）；总在途 ≤ concurrency，每轮最多 batch（默认 100）条。

**逐点（connFor，[164-176](../internal/dispatcher/dispatcher.go)）**：`mu` 保护 `conns map[string]*grpc.ClientConn`；未命中时 `grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))`（明文 HTTP/2、惰性建连）；按地址缓存、全生命周期复用；没有失效清理/空闲超时/Close。
```go
// internal/dispatcher/dispatcher.go:211-218
	ev, err := stream.Recv()
	if err != nil || ev.GetAck() == nil {
		log.Warn("ack not received; relying on ack-timeout recovery", "err", err)
		return
	}
	ackAt := time.Now()
	applied, err := d.store.MarkAcked(ctx, it.FenceToken, ackAt, timeout, d.actorID)
```
**逐点（handleAttempt，[178-262](../internal/dispatcher/dispatcher.go)）**：① logger 带 `execution_id/fence_token/worker_id/attempt_no`；`addr == ""` 或 `connFor` 失败 → Warn 后 return，不改库，留给 `ack_deadline` 回收。② `callCtx` 超时 `ackTimeout + timeout + 5s`（[189-193](../internal/dispatcher/dispatcher.go)），代码注释写它只是防 goroutine 泄漏的客户端上界：它不写数据库、不是回收依据，权威超时在 DB 的 `ack_deadline`/`exec_deadline`（该上界通常晚于二者）；但 `callCtx` 派生自任期的 `ctx`，任期取消或 `handleAttempt` 提前返回触发 `defer cancel()` 时会取消 gRPC 流，把取消传播到 Worker 的 `stream.Context()`，从而中止在途 HTTP 回调——回调中止是尽力而为，不能保证下游副作用没有发生。随后 `Execute(callCtx, &ExecuteRequest{FenceToken, ExecutionId, Callback{...}, TimeoutMs})`（[195-205](../internal/dispatcher/dispatcher.go)）。③ 第一帧只判断 `ev.GetAck() != nil`，**不校验 Ack 帧里的 fence_token**；`MarkAcked` 用父 ctx `ctx`（不是 `callCtx`）；`!applied` → `StaleResults.Inc()` + Info `ack fenced out` 返回。④ 结果循环（[229-261](../internal/dispatcher/dispatcher.go)）：`stream.Recv()` 出错 → Warn `stream closed before result` 返回；`ev.GetResult() == nil`（如重复 Ack 帧）则 continue；拿到 Result → `ApplyResult(ctx, actorID, ResultInput{..., DurationMS: r.DurationMs, Now: time.Now()})` + observe `db_tx_seconds{op="result"}`；出错 Warn 返回；`!Applied` → `StaleResults.Inc()` 返回；否则 `recordOutcome` 后 return。⑤ 所有放弃路径不改库，交给超时回收；`defer cancel()` 提前返回会取消流上下文，Worker 侧 `stream.Context()` 随之取消，在途回调通常以 `network_error` 结束（取消是尽力而为，不能保证下游未执行）。⑥ `recordOutcome`（[264-281](../internal/dispatcher/dispatcher.go)）：label 按 `AttemptStatus=="succeeded"` 取 succeeded/failed，observe `attempt_duration_seconds`（值即 `r.DurationMs`）；`ExecutionStatus` 为 `succeeded` → `executions_terminal_total{status="succeeded"}`；`pending` → `retries_scheduled_total`；其他 → `executions_terminal_total{status="failed"}`。 **设计意图 / 面试可讲点**：派发是无状态尽力而为推送，失败不重试不补偿；fence 写进数据库绑定身份。为什么用流——一帧 Ack 一帧 Result 表达两个阶段；为什么重试不换 Worker——key 是 executionID；重启不丢在途任务——attempt 已在库里，超时兜底。

## 16. internal/worker/worker.go 与 internal/worker/registrar.go
**职责**：Worker 侧 gRPC 服务：收到 `ExecuteRequest` 先回 Ack 帧，再执行 HTTP 回调，最后回 Result 帧；Registrar 用 etcd 租约（带 TTL 自动过期的 key 绑定）自注册。**输入输出**：`Server.Execute(req, stream)`；`Registrar.Run(ctx)`；`Executor.Do(ctx, Callback, timeout)` → `ExecResult`。
```go
// internal/worker/worker.go:141-146
	if err := stream.Send(&tickv1.ExecuteEvent{Event: &tickv1.ExecuteEvent_Ack{Ack: &tickv1.Ack{FenceToken: req.GetFenceToken()}}}); err != nil {
		return status.Errorf(codes.Unavailable, "send ack: %v", err)
	}
	cb := req.GetCallback()
	s.metrics.WorkerInflight.Inc()
	defer s.metrics.WorkerInflight.Dec()
```
```go
// internal/worker/worker.go:115-124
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
```
**逐点（worker.go）**：① **Ack 在最前面**：Ack 发送失败直接返回 `codes.Unavailable`，不执行回调、不加 inflight、不计回调指标；Ack 在 `WorkerInflight.Inc()` 之前发出，表示「收到了任务」，不是「开始」或「接受」。② `Executor.Do`（[58-113](../internal/worker/worker.go)）：`start := time.Now()`；`timeout > 0` 时在 `stream.Context()` 上 `context.WithTimeout`；method 空默认 POST；空 body 传 nil；`http.NewRequestWithContext` 失败立即返回 `network_error`（不发请求、`HTTPStatus=0`）。③ `client.Do(req)` 后立即 `dur := time.Since(start)`（含连接/TLS/发送/等响应头，**不含读取响应体与落库**）；出错走 `classifyError`：ctx deadline 或 `DeadlineExceeded` 或 `net.Error.Timeout()` → `("timeout","timeout")`，其余（含 `context.Canceled`、DNS、拒绝连接、TLS 失败）→ `("network_error","network_error")`。④ 响应：`io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))` 最多读 64 KiB 后丢弃；`200..299` → `Success=true`、`Outcome="http_2xx"`；否则 `ErrorCode="http_non_2xx"`、`ErrorMessage="HTTP <code>"`、`Outcome="http_non_2xx"`（[96-112](../internal/worker/worker.go)）。⑤ `Outcome` 是指标 label（`http_2xx/http_non_2xx/timeout/network_error`），`ErrorCode` 是写库错误码（成功为空串）；无响应时 `HTTPStatus=0`，`ApplyResult` 写 NULL（[result.go:45-48](../internal/store/postgres/result.go)）。⑥ `Server.Execute` 其余（[147-167](../internal/worker/worker.go)）：回调在 `Inflight` 内执行，之后更新 `WorkerCallbackTotal/Seconds`、打 `callback finished` 日志（含 `execution_id`、`fence_token`），再 `stream.Send(Result{...})`，**Send 的错误直接作为 RPC 返回值**；不校验请求字段；`NewGRPCServer` 只有 `grpc.NewServer()` + `RegisterWorkerServiceServer`（[170-174](../internal/worker/worker.go)）。
```go
// internal/worker/registrar.go:91-95
	key := r.prefix + r.id
	if _, err := r.client.Put(putCtx, key, string(r.value), clientv3.WithLease(sess.Lease())); err != nil {
		return err
	}
	r.metrics.WorkerRegistered.Set(1)
```
**逐点（registrar.go）**：① `Run`（[54-76](../internal/worker/registrar.go)）：`defer WorkerRegistered.Set(0)`；循环 `registerOnce`；ctx 已取消 return；err 非空 → `WorkerLeaseFailures.Inc()` + Warn；等 500ms 重试。② `registerOnce`（[78-106](../internal/worker/registrar.go)）：TTL 秒数下限 1；`NewSession(WithTTL, WithContext(ctx))` 自动 KeepAlive；`putCtx` 3s；`Put(prefix+id, value, WithLease(sess.Lease()))`——key 绑租约，进程崩溃/断网后租约到期 etcd 自动删 key；成功后 `WorkerRegistered.Set(1)`；随后 select：`ctx.Done()` → Set(0) 返回 nil（`defer sess.Close()` revoke 租约）；`sess.Done()` → Set(0) 返回 `etcd lease lost`，外层 500ms 后重注册。③ 指标 `tick_worker_lease_keepalive_failures_total` 只在 `registerOnce` 返回错误且 ctx 未取消时 +1（含 NewSession 失败、Put 失败、租约丢失），不是每次 KeepAlive RPC 失败（[metrics.go:125](../internal/observability/metrics.go)）。 **设计意图 / 面试可讲点**：Ack-first 把「调度器知道 Worker 收到任务」与「回调完成」拆成两个可判定时间点，但**不能把无 Ack 当成回调没执行**：Ack 是 Worker 发出后经网络/流返回的首帧，可能 Worker 已经发出 Ack 并开始（甚至跑完）回调，Ack 却丢失或没到 Dispatcher；这时 `ack_timeout` 到期重试同样可能让同一 execution 的回调重复执行。有 Ack 无 Result 的 `exec_timeout` 重试也一样。所以无论哪种超时，系统都是 at-least-once（至少一次）：重复次数受 `max_attempts`（API 允许 1..100，耗尽后 execution 终态 `failed`）和失败次数约束，没有「最多只重复一次」的上界，副作用去重必须靠下游幂等。Ack 后回调没跑调度器不知道，会被 `exec_deadline` 回收重派；Worker 可能整体卡死，所以 DB 的 `exec_deadline` 是最后兜底；租约 TTL 5s 与 `timeout_ms` 关系见 [05 高可用机制与故障演练](05-high-availability-drills.md)。

## 17. api/proto/tick/v1/worker.proto 与 gen/ 生成代码
**职责**：用 Protobuf（Protocol Buffers，Google 的结构化消息定义语言）定义 Scheduler→Worker 的 gRPC 服务端流协议；`gen/tick/v1/` 是 `make proto` 生成、不可手改的 Go 代码。**输入输出**：一个 `ExecuteRequest` → 流式返回 `ExecuteEvent`（`oneof` 二选一：`Ack` 或 `Result`）。
```proto
// api/proto/tick/v1/worker.proto:7-18
// WorkerService 是 Scheduler -> Worker 的派发协议。
// Execute 为服务端流：首帧 Ack 表示 Worker 已接收任务，终帧 Result 表示回调结束。
service WorkerService {
  rpc Execute(ExecuteRequest) returns (stream ExecuteEvent);
}

message ExecuteRequest {
  int64 fence_token = 1;   // 本次 attempt 的 fencing token
  int64 execution_id = 2;  // 仅用于日志/审计
  HttpCallback callback = 3;
  int64 timeout_ms = 4;    // 执行超时，Worker 用它设置回调 deadline
}
```
**逐点**：① `returns (stream ExecuteEvent)` 是服务端流（server streaming）；`ExecuteEvent` 的 `oneof event { Ack ack = 1; Result result = 2; }`；`Result` 字段 `fence_token/success/http_status/error_code/error_message/duration_ms`（[worker.proto:27-45](../api/proto/tick/v1/worker.proto)）；字段编号 1..6 是线格式契约，只能加新编号，不能复用或改类型。② 全方法名 `/tick.v1.WorkerService/Execute`、`ServiceName: "tick.v1.WorkerService"`（[worker_grpc.pb.go:22](../gen/tick/v1/worker_grpc.pb.go)、[119](../gen/tick/v1/worker_grpc.pb.go)）。③ `WorkerServiceClient` 接口 + `NewWorkerServiceClient(cc)`，`Execute` 返回 `grpc.ServerStreamingClient[ExecuteEvent]`（[worker_grpc.pb.go:31-37](../gen/tick/v1/worker_grpc.pb.go)）→ [dispatcher.go:195](../internal/dispatcher/dispatcher.go) 使用、`Recv()` 逐帧读。④ `WorkerServiceServer` 接口要求 `Execute(*ExecuteRequest, grpc.ServerStreamingServer[ExecuteEvent]) error` 并嵌入 `UnimplementedWorkerServiceServer`（[worker_grpc.pb.go:68-89](../gen/tick/v1/worker_grpc.pb.go)）→ `worker.Server` 嵌入并在 [worker.go:140](../internal/worker/worker.go) 实现；`RegisterWorkerServiceServer`（[93](../gen/tick/v1/worker_grpc.pb.go)）被 [worker.go:172](../internal/worker/worker.go) 调用。⑤ 消息与 getter：`ExecuteRequest.GetFenceToken/GetExecutionId/GetCallback/GetTimeoutMs`、`HttpCallback.GetMethod/GetUrl/GetHeaders/GetBody`、`ExecuteEvent.GetAck() *Ack` / `GetResult() *Result`（[worker.pb.go:208](../gen/tick/v1/worker.pb.go)、[217](../gen/tick/v1/worker.pb.go)）、`Result.GetSuccess/GetHttpStatus/GetErrorCode/GetErrorMessage/GetDurationMs`；`oneof` 在 Go 里是接口 `isExecuteEvent_Event` 加 `ExecuteEvent_Ack`、`ExecuteEvent_Result` 两个包装类型（[worker.pb.go:226-240](../gen/tick/v1/worker.pb.go)），dispatcher 的 `GetAck()==nil` / `GetResult()==nil` 就是靠它们。⑥ 生成命令 `make proto`（[Makefile:36-40](../Makefile)）；生成文件头记录 protoc-gen-go v1.36.12、protoc-gen-go-grpc v1.6.2、protoc v7.37.1。⑦ 语义边界：`Result.error_code` 只覆盖 Worker 侧分类（`"" | http_non_2xx | timeout | network_error`）；`ack_timeout`、`exec_timeout` 是 DB/领域层状态与错误码（[domain.go:37-38](../internal/domain/domain.go)、[46-47](../internal/domain/domain.go)），不会由 Worker 上报；`execution_id` 仅用于 Worker 日志（[worker.go:155-158](../internal/worker/worker.go)）。 **设计意图 / 面试可讲点**：协议显式区分 Ack 与 Result 并用单向流承载；`fence_token` 在 Ack 与 Result 中回显便于排查（当前 dispatcher 不校验 Ack 的 token）。proto3 没有 required，缺失字段为默认值，所以校验必须在 API 创建层做；改协议要加新编号/新 oneof 分支保持兼容。

## 18. internal/api/api.go：路由、校验与幂等处理
**职责**：Scheduler 的 HTTP API 薄层：注册路由、解析校验请求、调用 postgres store、按哨兵错误映射状态码、提供 `/healthz` `/readyz` `/metrics`。**输入输出**：`New(store, logger, metricsHandler)` → `*Server`，`Handler()` → `http.Handler`。
```go
// internal/api/api.go:102-116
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
```
**逐点**：① 路由（[33-46](../internal/api/api.go)）：`POST /v1/schedules`、`GET /v1/schedules/{id}`、`POST /v1/schedules/{id}/pause`、`POST /v1/schedules/{id}/cancel`、`GET /v1/executions`、`GET /v1/executions/{id}`、`GET /v1/executions/{id}/audit`、`GET /healthz`、`GET /readyz`、`GET /metrics`；Go 1.22+ `ServeMux` 方法+路径模式，`r.PathValue("id")` 取参数；没有中间件（无鉴权、限流、请求日志、recovery、CORS），`Server.logger` 未使用。② `/healthz` 固定 200；`/readyz` 2s 超时 `store.Ping`，失败 503，只探测 PG（[343-351](../internal/api/api.go)）。③ `handleCreateSchedule`（[90-117](../internal/api/api.go)）：`io.LimitReader(r.Body, 1<<20)` 限 1 MiB；JSON 解析失败 400；未启用 `DisallowUnknownFields`；**非空 `Idempotency-Key` 请求头覆盖 body 里的 `idempotency_key`**；`replayed=true` → 200 + `Idempotent-Replayed: true`，新建 → 201 + `Location`；存储错误一律 500。④ `buildCreateInput`（[119-218](../internal/api/api.go)）校验顺序与固定文案：`name`（trim 非空且 ≤200 字节）→ `kind`（`once`/`cron`）→ `timezone`（空默认 `UTC` + `LoadLocation`）→ `callback.method`（大写、空默认 `POST`，只许 5 种）→ `callback.url`（绝对 http/https 且有 host）→ `callback.body`（空或 `null` 忽略，否则 `json.Valid`）→ `timeout_ms`（默认 30000，`(0, 86400000]`）→ `max_attempts`（默认 3，`[1,100]`）→ 退避（默认 base 1000 / max 60000，要求 `base>=0` 且 `max>=base`）。⑤ 按 kind：once 要求 `run_at` 非空、`cron_expr` 为空，`in.RunAt` 与 `in.NextRunAt` 都是 `run_at`（不校验是否过去）；cron 要求 `cron_expr` 非空、`run_at` 为空，`in.NextRunAt = schedule.NextCron(cron_expr, timezone, now)`；最后 `in.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)`（可能被请求头覆盖）。⑥ 其余：pause/cancel 共用 `lifecycle`（[254-271](../internal/api/api.go)）：404 / 409 `schedule is not in a state that allows this transition` / 200；`handleListExecutions`（[291-320](../internal/api/api.go)）：`schedule_id` 非法 400，`limit` 必须 `[1,500]`（默认 100），`status` 透传不校验，nil 切片转 `[]`；`handleGetAudit`（[322-337](../internal/api/api.go)）固定 limit 500、不校验 execution 存在。状态码：400 校验/解析；404 不存在；409 状态不允许；500 其余（body 直接 `err.Error()`）；503 仅 readyz；创建 201/重放 200。 **设计意图 / 面试可讲点**：API 无状态薄层，幂等由 store 唯一索引兜底，所有副本都能服务读写（创建不依赖 Leader）。头优先于 body；只有 pause/cancel 可能 409；500 返回 `err.Error()` 会暴露 DB 细节，生产应脱敏。

## 19. internal/observability/metrics.go（查阅型，可首轮跳过）
**职责**：集中声明 23 个自定义 Prometheus（开源监控，`/metrics` 文本暴露）指标（Scheduler 18 + Worker 5）与两套直方图桶，提供 registry 与 `/metrics` handler。**输入输出**：`NewRegistry()`（含 Go/Process collectors）；`NewMetrics(reg)` → `*Metrics`；`Handler(reg)`。
```go
// internal/observability/metrics.go:27-30
var (
	fineBuckets     = []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	callbackBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}
)
```
**逐点**：① 所有指标 `promauto.With(reg)` 创建（[63-64](../internal/observability/metrics.go)），全名直接写在 `Name`（`tick_scheduler_*` / `tick_worker_*`）；另有 `go_*`、`process_*`。桶分两套：`fineBuckets`（14 个，0.5ms–10s）用于 DB 事务与物化，`callbackBuckets`（13 个，10ms–120s）用于回调与 attempt 时长。② Scheduler 18 个：`leader`、`term_changes_total{reason}`、`loop_running{loop}`、`materialize_batch_seconds`、`materialize_item_seconds`、`executions_created_total`、`materialize_duplicates_total`、`due_schedules`、`pending_executions`、`dispatch_attempts_total{result}`、`reclaims_total{reason}`、`retries_scheduled_total`、`executions_terminal_total{status}`、`stale_results_total`、`attempt_duration_seconds{outcome}`、`registry_workers`、`registry_resync_total`、`db_tx_seconds{op}`。③ Worker 5 个：`registered`、`lease_keepalive_failures_total`、`inflight`、`callback_seconds{outcome}`、`callback_total{outcome}`。④ label 实际取值（来自生产代码）：`result = ok/no_worker/error`；`reason`（reclaims）`= ack_timeout/exec_timeout`；`status = succeeded/failed`；`op = materialize/dispatch/result/reclaim`；`loop = materializer/reclaimer/dispatcher`（**无 registry-watch**）；`reason`（term_changes）`= acquired/lost`；`outcome = http_2xx/http_non_2xx/timeout/network_error`。⑤ 易说错：`attempt_duration_seconds` 的旧 Help 曾写 "Execution duration from ACK to finish."，已于 2026-12-28 修正为 "HTTP callback duration reported by the worker (Result.DurationMs)."（[109](../internal/observability/metrics.go)）；实际 observe 的始终是 Worker 上报的 `Result.DurationMs`（回调耗时，不含 Ack 前等待，[dispatcher.go:259](../internal/dispatcher/dispatcher.go)、[269](../internal/dispatcher/dispatcher.go)）；`stale_results_total` 同时统计 Ack 与 Result 两处 fence 条件拒绝（`MarkAcked` / `ApplyResult` 返回 `applied=false`）；**无 label 的 Gauge**（如 `tick_scheduler_leader`、`tick_scheduler_registry_workers`、`tick_worker_registered`）在注册后即导出 0，即使从未被 Set（演练 01 证据 [metrics_follower_before.prom:127-129](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_follower_before.prom) 里尚未当过 Leader 的 follower 已有 `tick_scheduler_leader 0`）；**带 label 的 GaugeVec/CounterVec 子序列**（如 `loop_running{loop}`、`term_changes_total{reason}`）在对应 label 第一次被使用时才出现；只有整个 target 不可达或未注册时序列才缺失。CI 用 `scripts/ci/validate-dashboards.sh` 调用 `scripts/ci/validate_dashboards.py` 解析本文件校验 Dashboard 引用；完整目录见 [06 性能基线、可观测性与审计](06-performance-observability.md)。 **设计意图 / 面试可讲点**：一个文件、一个结构体对应全部自定义指标，写入点分散但名字与 label 集中定义，便于 CI 校验；桶按操作时间尺度分两套。

## 20. 容易读漏的细节
| # | 细节（以代码为准） | 位置 |
|---|---|---|
| 1 | `FOR UPDATE SKIP LOCKED` 都写在子查询/`SELECT` 最后：物化 `... LIMIT $2 FOR UPDATE SKIP LOCKED`；派发写在 CTE `claimed` 子查询；回收写在 CTE `expired` 子查询 | [materialize.go:46](../internal/store/postgres/materialize.go)、[dispatch.go:52](../internal/store/postgres/dispatch.go)、[reclaim.go:34](../internal/store/postgres/reclaim.go) |
| 2 | `fence_token` 用等值 + 状态条件写在 `WHERE` 里而不是查出来再比较（SQL 里没有 `fence_token >` 大小比较，不是经典 fencing token）：结果 `WHERE fence_token=$1 AND status='running'`；Ack `WHERE fence_token=$1 AND status='pending_ack'`；dispatcher 不比较 Ack 帧里的 token | [result.go:59](../internal/store/postgres/result.go)、[dispatch.go:158](../internal/store/postgres/dispatch.go)、[dispatcher.go:211-215](../internal/dispatcher/dispatcher.go) |
| 3 | `ack_deadline` 认领时算好（`dispatchedAt + ackTimeout`），`exec_deadline` 在 Ack 时才算（`ackAt + timeout`）；CHECK：`exec_deadline > ack_at`、running/succeeded/failed/exec_timeout 必有 `ack_at` 与 `exec_deadline`、pending_ack/ack_timeout 的 `ack_at` 必须 NULL | [dispatch.go:101-102](../internal/store/postgres/dispatch.go)、[dispatch.go:157-160](../internal/store/postgres/dispatch.go)、[0001_init.up.sql:81-85](../internal/store/migrations/0001_init.up.sql) |
| 4 | `ON CONFLICT DO NOTHING` 后判重复：`CreateSchedule` 靠 `pgx.ErrNoRows` + key 非空再回查；`MaterializeBatch` 靠 `tag.RowsAffected()==1`；schedule 冲突带部分索引谓词，execution 不指定目标（覆盖两个唯一约束） | [schedules.go:107-117](../internal/store/postgres/schedules.go)、[materialize.go:88-99](../internal/store/postgres/materialize.go) |
| 5 | Watch 起点传 `rev`（R）不是 `rev+1`；旧注释曾写 `rev+1`，已于 2026-12-28 修正为包含式说明；从 R 起 Watch 可能重放一次 R 的事件，靠 PUT/DELETE 幂等处理，不丢事件 | [registry.go:118-122](../internal/registry/registry.go)、[registry.go:54-56](../internal/registry/registry.go) |
| 6 | rendezvous 的 key 是 `executionID` 不是 `attempt_no`/`fence_token`；比较用严格 `x > best` | [dispatcher.go:66](../internal/dispatcher/dispatcher.go)、[dispatcher.go:74](../internal/dispatcher/dispatcher.go) |
| 7 | Ack 在 `WorkerInflight.Inc()` 与回调之前发出；Ack 发送失败返回 `codes.Unavailable`，不执行回调、不记回调指标 | [worker.go:141-146](../internal/worker/worker.go) |
| 8 | `callCtx` 超时 `ackTimeout + timeout + 5s` 只是客户端上界，不写库、不是回收依据；但它的取消会沿 gRPC 流传播到 Worker，中止在途 HTTP 回调（尽力而为）；`MarkAcked`/`ApplyResult` 用父 ctx `ctx` 而非 `callCtx` | [dispatcher.go:190-193](../internal/dispatcher/dispatcher.go)、[dispatcher.go:218](../internal/dispatcher/dispatcher.go)、[dispatcher.go:240](../internal/dispatcher/dispatcher.go) |
| 9 | `attempt_count` 在认领时已自增，RETURNING 直接当 `attempt_no`；第 1 次失败 `attemptCount=1`，`BaseDelay` 指数 0，延迟在 `[base/2, base)` | [dispatch.go:55-58](../internal/store/postgres/dispatch.go)、[result.go:109](../internal/store/postgres/result.go) |
| 10 | 抖动只在 SQL 算：Go 只调 `BaseDelay`；`EqualJitter`/`Delay` 生产未用；回收路径连 base 都在 SQL | [result.go:109-115](../internal/store/postgres/result.go)、[reclaim.go:52-53](../internal/store/postgres/reclaim.go)、[backoff.go:37-44](../internal/backoff/backoff.go) |
| 11 | 终结时 `next_attempt_at`：`ReclaimExpired` 置 NULL；`ApplyResult` 失败终结不清空、成功也不清空；表上无「终态必须为空」约束 | [reclaim.go:50](../internal/store/postgres/reclaim.go)、[result.go:90-92](../internal/store/postgres/result.go)、[result.go:133-135](../internal/store/postgres/result.go) |
| 12 | 回收每条 execution 写 2 条审计（`attempt.<timeout_kind>` 与 `execution.failed/retry_scheduled`）；`audited` CTE 未在最终 SELECT 引用仍执行；`decided` 带 `AND x.status='running'`；attempt 审计的 `attempt_no` 取 `executions.attempt_count` | [reclaim.go:59-75](../internal/store/postgres/reclaim.go) |
| 13 | `exec_timeout` 的 `duration_ms = GREATEST(0, now - ack_at)`，`ack_timeout` 为 NULL；若 attempt 被关闭但 execution 已非 running，不进 decided、不写审计、不计统计 | [reclaim.go:41-42](../internal/store/postgres/reclaim.go)、[reclaim.go:36-60](../internal/store/postgres/reclaim.go) |
| 14 | `parseWorker` 用 key 后缀覆盖 JSON 的 `id`，缺 `grpc_addr` 或 JSON 非法则忽略；`del` 按 `TrimPrefix` 去前缀；`replace/put/del` 解锁后才更新 gauge | [registry.go:183-205](../internal/registry/registry.go)、[registry.go:166-191](../internal/registry/registry.go) |
| 15 | 幂等键：请求头非空覆盖 body；空串存 NULL（不幂等）；execution 只让 once 继承 key，cron 不继承 | [api.go:102-104](../internal/api/api.go)、[schedules.go:90-92](../internal/store/postgres/schedules.go)、[materialize.go:84-87](../internal/store/postgres/materialize.go) |
| 16 | 正常优雅退出也计一次 `term_changes_total{reason="lost"}`：`Leader.Set(0)` 与 `lost` 在 `ctx.Err()` 检查之前 | [election.go:124-136](../internal/election/election.go) |
| 17 | `attempt_duration_seconds` 旧 Help 曾写 "from ACK to finish"，已于 2026-12-28 修正为回调耗时（`Result.DurationMs`），实际 observe 的也是 Worker 回调耗时、不含 Ack 前等待；`loop_running` 只有 materializer/reclaimer/dispatcher 三个循环；回调响应体最多读 64 KiB 后丢弃 | [metrics.go:109](../internal/observability/metrics.go)、[scheduler.go:77](../internal/scheduler/scheduler.go)、[worker.go:97](../internal/worker/worker.go) |
| 18 | 时间来源不统一：物化到期判断与 execution 初始 `next_attempt_at` 用 Go `now`；派发认领、重试退避、回收用 DB `now()`；`ack_at`/`ack_deadline`/`exec_deadline` 用 Go `time.Now()` 写入而回收用 DB `now()` 比较 | [materialize.go:43-46](../internal/store/postgres/materialize.go)、[dispatch.go:49](../internal/store/postgres/dispatch.go)、[dispatcher.go:217](../internal/dispatcher/dispatcher.go)、[reclaim.go:30-31](../internal/store/postgres/reclaim.go) |
| 19 | cron 只支持 5 段 + 描述符，不支持 6 段（秒级用 `@every`）；旧版 README quickstart 的 6 段示例 `*/5 * * * * *` 会失败，已于 2026-12-28 修正为 `@every 5s` | [schedule.go:19](../internal/schedule/schedule.go)、[schedule_test.go:84-100](../internal/schedule/schedule_test.go) |

## 21. 现场看代码题
### 题 1：MaterializeBatch 会不会重复物化？
```go
// internal/store/postgres/materialize.go:41-46、95-99（中间省略）
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+`
			FROM schedules
			WHERE status = 'active' AND next_run_at <= $1
			ORDER BY next_run_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, now, limit)
// ...（88-94 行的 INSERT ... ON CONFLICT DO NOTHING）
			if tag.RowsAffected() == 1 {
				res.Created++
			} else {
				res.Duplicates++
			}
```
**问**：4 个 Scheduler 副本同时物化会出两条 execution 吗？若有人把某 schedule 的 `next_run_at` 改回过去，同一 `scheduled_at` 再次被领取，`Created`/`Duplicates` 各是多少？ **参考答案**：正常并发不会——`FOR UPDATE SKIP LOCKED` 保证同一 schedule 行只被一个事务领取并锁到提交，同事务推进 `next_run_at` 后不再到期；极端并发插入也被 `UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 挡住。人工回拨：`Claimed=1`、`Created=0`、`Duplicates=1`（`RowsAffected()==0`），但 schedule 的 `next_run_at` 已被推进。集成测试 4 并发 × 1000 schedule：`Claimed=Created=1000, Duplicates=0`（[store_test.go:47-101](../test/integration/store_test.go)）。
### 题 2：Plan 的 misfire 输出
```go
// internal/materializer/materializer.go:58-66
		next, err := schedule.NextCron(*sc.CronExpr, sc.Timezone, now)
		if err != nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("schedule %d: %w", sc.ID, err)
		}
		return postgres.MaterializeDecision{
			ScheduledAt: *sc.NextRunAt,
			NextRunAt:   &next,
			NewStatus:   domain.ScheduleActive,
		}, nil
```
**问**：cron `"0 9 * * *"`、时区 `Asia/Shanghai`、旧 `next_run_at = 2026-12-27 09:00 Asia/Shanghai`，物化时刻 `now = 2026-12-28 10:00 Asia/Shanghai`，返回什么？12-28 09:00 那次触发去哪了？ **参考答案**：`ScheduledAt = 2026-12-27 09:00 Asia/Shanghai`（旧 `next_run_at`，UTC 12-27 01:00Z）；`NextRunAt = 2026-12-29 09:00 Asia/Shanghai`（UTC 12-29 01:00Z，`NextCron` 返回严格晚于 `now` 的下一次 9 点）；`NewStatus = active`。12-28 09:00 被跳过（skip missed occurrences），只补「最早错过的那次」。
### 题 3：退避延迟与 attempt 口径
```go
// internal/store/postgres/result.go:108-115
		if attemptCount < maxAttempts {
			baseMS := backoff.BaseDelay(backoffBase, backoffMax, attemptCount).Milliseconds()
			var next time.Time
			if err := tx.QueryRow(ctx, `UPDATE executions
				SET status = 'pending', last_error = $2,
				    next_attempt_at = now() + ($3::double precision * (0.5 + random() * 0.5)) * interval '1 millisecond'
				WHERE id = $1
				RETURNING next_attempt_at`, executionID, in.ErrorCode, float64(baseMS)).Scan(&next); err != nil {
```
**问**：`max_attempts=3`、`backoff_base_ms=1000`、`backoff_max_ms=60000`。第 1 次尝试失败后的 `base_delay_ms` 与 `next_attempt_at` 范围？第 3 次失败后？若 `base_ms=0` 呢？ **参考答案**：第 1 次失败 `attempt_count=1`（认领时已自增），`BaseDelay(1000,60000,1)=1000ms`，`next_attempt_at ∈ [now+500ms, now+1000ms)`；第 2 次失败 2000ms → `[now+1s, now+2s)`；第 3 次失败 `attemptCount=3 >= maxAttempts` 走终结分支 `status='failed'`，不算退避。`base=0` 时 `next_attempt_at = now()`，仍为 `pending`，下一轮立即可再认领（无延迟）。
### 题 4：PickWorker 的迁移范围
```go
// internal/dispatcher/dispatcher.go:65-74
		for i, w := range workers {
			h := fnv.New64a()
			_, _ = fmt.Fprintf(h, "%d:%s", executionID, w.ID)
			// mix64 finalizer: FNV alone is poorly distributed on short keys.
			x := h.Sum64()
			x ^= x >> 30
			x *= 0xbf58476d1ce4e5b9
			x ^= x >> 27
			x *= 0x94d049bb133111eb
			x ^= x >> 31
```
**问**：Worker 集合从 `[w1,w2,w3]` 变成 `[w1,w3]`（下线），或变成 `[w1,w2,w3,w4]`（新增），原映射到各 Worker 的 execution 分别怎样？同一 execution 重试会换 Worker 吗？ **参考答案**：分数只由 `executionID` 与 `worker.ID` 决定，不依赖其他 Worker。**移除**（下线 w2）：原最高分是 w1/w3 的保持不变；原最高分是 w2 的会在 w1、w3 中选分数更高者，所以只迁移原本映射到 w2 的部分。**新增**（加入 w4）：只把原最高分低于 w4 分数的那部分 execution 迁给 w4，其余不变（被迁走的 key 原本不映射到 w4）。注册表快照中的 Worker 集合不变时，重试不换 Worker：key 是 `executionID`，不是 `attempt_no`/`fence_token`。
### 题 5：Watch 被 compact 后发生什么？
```go
// internal/registry/registry.go:129-137
				if !ok {
					if ctx.Err() != nil {
						return nil
					}
					// Watch got compacted (the client cancels the channel with
					// ErrCompacted) or the stream broke: full resync.
					r.logger.Warn("registry watch closed or compacted; resyncing")
					resync = true
					break
```
**问**：etcd 返回 `WatchResponse{Canceled: true, CompactRevision: rev-1}` 随后关通道，Registry 接下来做什么？`registry_resync_total` 加几？若是 ctx 取消导致通道关闭呢？ **参考答案**：收到 `Canceled` 且 `CompactRevision!=0` → Warn、`resync=true` 跳出内层 → ctx 未取消 → 睡 100ms（[160](../internal/registry/registry.go)）→ 外层重新 `Get` 全量快照、`replace` 整体替换 → `first=false` → `RegistryResync.Inc()`（+1）→ 用新 revision 重新 Watch。`!ok` 且 ctx 未取消同样 resync；ctx 取消导致的 `!ok` 直接 `return nil`、不计 resync。初次快照不计（`first=true`）。
### 题 6：迟到的 Result 会覆盖状态吗？
```go
// internal/store/postgres/result.go:57-66
		err := tx.QueryRow(ctx, `UPDATE attempts
			SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
			WHERE fence_token = $1 AND status = 'running'
			RETURNING execution_id, attempt_no, worker_id`,
			in.FenceToken, attemptStatus, in.Now, httpArg, codeArg, in.DurationMS,
		).Scan(&executionID, &attemptNo, &workerID)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil // stale result: rejected by fencing guard
```
**问**：attempt（fence=7）Ack 后进入 `running`、`exec_deadline=T`；回调耗时 30s；Reclaim 在 T 后把它置为 `exec_timeout`，execution 已回 `pending`/`failed`（甚至已有 fence=8 的新 attempt）。此时 fence=7 的 Result 到达，会发生什么？ **参考答案**：条件 UPDATE `WHERE fence_token=7 AND status='running'` 匹配 0 行 → `pgx.ErrNoRows` → `return nil`，`out` 零值（`Applied=false`），`withTx` 提交空事务；**不写审计、不改 execution**。dispatcher 见 `!Applied` → `StaleResults.Inc()` + Info `stale result rejected by fencing guard` 并 return，不调用 `recordOutcome`；返回时 `defer cancel()` 取消流上下文。
### 题 7：Ack 被栅栏拒绝后，回调还会继续吗？
```go
// internal/dispatcher/dispatcher.go:217-227
	ackAt := time.Now()
	applied, err := d.store.MarkAcked(ctx, it.FenceToken, ackAt, timeout, d.actorID)
	if err != nil {
		log.Warn("mark acked failed; relying on ack-timeout recovery", "err", err)
		return
	}
	if !applied {
		d.metrics.StaleResults.Inc()
		log.Info("ack fenced out: attempt already reclaimed")
		return
	}
```
**问**：Worker 很晚才回 Ack，Reclaim 已因 `ack_deadline` 把 attempt 置为 `ack_timeout`。dispatcher 走哪条分支？Worker 的 HTTP 回调会怎样？ **参考答案**：第一帧只检查 `ev.GetAck() != nil`（不比对 token），进入 `MarkAcked`；`WHERE fence_token=$1 AND status='pending_ack'` 不命中（已是 `ack_timeout`）→ `(false, nil)` → `!applied` 分支：`StaleResults.Inc()`、Info `ack fenced out`、return。Worker 的 Ack 在回调之前发出，此时多半正在 `Executor.Do`；dispatcher return 触发 `defer cancel()`（[193](../internal/dispatcher/dispatcher.go)）→ 流取消 → Worker 的 `stream.Context()` 取消 → `client.Do` 返回错误，`classifyError` 判为 `network_error`（`context.Canceled` 不是 `DeadlineExceeded`），随后 `stream.Send(Result)` 失败；DB 里 attempt 已是 `ack_timeout` 终态——回调可能执行过但结果被丢弃，这正是 at-least-once 的来源。

## 22. 自测清单

**Q1. 不看代码，按顺序说出一次执行从「物化」到「终态/重试」写库的每一步（表、状态、关键字段）。**

<details><summary>参考答案</summary>

① `MaterializeBatch`：`SELECT schedules ... FOR UPDATE SKIP LOCKED` → `UPDATE schedules SET next_run_at, status` → `INSERT executions(status='pending', next_attempt_at=now)`，不写审计。② `ClaimForDispatch`：`UPDATE executions SET status='running', attempt_count+1` → 选 Worker → `INSERT attempts(status='pending_ack', dispatched_at, ack_deadline)` 返回 `fence_token` → `attempt.dispatched`。③ Worker 回 Ack；`MarkAcked`：`UPDATE attempts SET status='running', ack_at, exec_deadline WHERE fence_token=$1 AND status='pending_ack'` → `attempt.acked`。④ Worker 回 Result；`ApplyResult`：`UPDATE attempts ... WHERE fence_token=$1 AND status='running'` → 锁 execution → 成功：`executions.status='succeeded'` + `attempt.succeeded` + `execution.succeeded`；失败未耗尽：`status='pending'` + `next_attempt_at` + `attempt.failed` + `execution.retry_scheduled`；失败耗尽：`status='failed'` + `attempt.failed` + `execution.failed`。⑤ 超时没回来：`ReclaimExpired` 单条 CTE 把 attempt 置 `ack_timeout`/`exec_timeout`，execution 转 `pending`（退避）或 `failed`，写 2 条审计。

</details>

**Q2. ClaimForDispatch 为什么在事务里「先 UPDATE execution 再选 Worker、最后 INSERT attempt」？把选 Worker 放到事务外会怎样？**

<details><summary>参考答案</summary>

UPDATE 之后、事务内选 Worker，任一 `pick` 失败就 `ErrNoWorker` 回滚，保证不会出现 execution 已 `running` 却没有活跃 attempt（不变量见 [verify-invariants.sql:20-26](../hack/drills/verify-invariants.sql)）。放到事务外则可能提交了认领却选不到 Worker，execution 永远卡在 `running` 且无人回收（回收只认 attempt 的 deadline）。`pick` 是纯内存计算，持锁时间很短。

</details>

**Q3. termCtx 有哪几种取消来源？runTerm 和 Dispatcher.Run 各自的 wg.Wait() 在等什么？**

<details><summary>参考答案</summary>

来源：① `sess.Done()` 关闭（租约丢失/KeepAlive 失败/会话关闭）；② Leader Key 的 Watch 收到 DELETE、值被改写、通道关闭或 `Canceled`；③ 根 ctx 取消通过 `WithCancel(ctx)` 传播；④ `onLeader` 返回后 Elector 主动 `cancel()`。`runTerm` 的 `wg.Wait()` 等四个循环的 `Run` 返回；`Dispatcher.Run` 的 `defer wg.Wait()` 等所有在途 `handleAttempt` 结束。两层排空后 `runTerm` 才返回，Elector 才会失主/Resign/重新竞选，旧任期不会与新任期重叠。

</details>

**Q4. Registry 的 Watch 被 compact/关闭后如何恢复？代码传的 revision 是 R 还是 R+1？会丢事件吗？**

<details><summary>参考答案</summary>

快照后取 `rev := resp.Header.Revision`，调用 `watchFn(ctx, rev)`，默认 `WithRev(rev)`，即**从 R 开始**（旧注释曾写 rev+1，已于 2026-12-28 修正为 WithRev(R) 包含式说明）。`Canceled || CompactRevision != 0` 或通道 `!ok`（ctx 未取消）时设 `resync=true`，睡 100ms 后重新 `Get` 全量快照、`replace`、`RegistryResync.Inc()`，再用新 revision Watch。`start_revision` 是包含式的，R 的事件可能重放（重叠），但 PUT/DELETE 幂等，**不丢事件、不出错误条目**。

</details>

**Q5. 把 cron schedule 的 next_run_at 改回过去，物化时会发生什么？为什么 cron 的 execution 不继承 idempotency_key？**

<details><summary>参考答案</summary>

被领取后 Plan 产出 `ScheduledAt`=旧 `next_run_at`、`NextRunAt`=`NextCron(now)`（跳过中间错过周期）、`NewStatus=active`，schedule 推进到新值。若该 `(schedule_id, scheduled_at)` 之前已物化，INSERT 被 `UNIQUE (schedule_id, scheduled_at)` 挡住计 `Duplicates`，不产生第二条 execution。cron 不继承 `schedules.idempotency_key`：同一 key 写到每次 execution 会被 `executions_idem_key_uq` 挡住第二次及以后所有触发；只有「一个 key 对应唯一一次执行」的 once 才继承（[materialize.go:78-87](../internal/store/postgres/materialize.go)）。

</details>

**Q6. fence_token 出现在哪些 SQL 条件里？分别防什么？什么情况会让 stale_results_total 增加？**

<details><summary>参考答案</summary>

`MarkAcked`：`WHERE fence_token=$1 AND status='pending_ack'`（防已回收/重复 Ack 被当成有效 Ack）；`ApplyResult`：`WHERE fence_token=$1 AND status='running'`（防已回收 attempt 的迟到结果覆盖状态、旧 attempt 覆盖新 attempt、重复结果重复推进 execution）；两处都是「token 相等 + 状态条件」等值匹配，不是 `fence_token >` 大小比较，旧结果被拒是因为该 attempt 已离开对应状态。查询按 `fence_token` 排序。`stale_results_total` 在两处 +1：`MarkAcked` 返回 `applied=false`（[dispatcher.go:223-224](../internal/dispatcher/dispatcher.go)）与 `ApplyResult` 返回 `Applied=false`（[dispatcher.go:254-255](../internal/dispatcher/dispatcher.go)）。dispatcher 不比对 Ack 帧里的 token。

</details>

**Q7. 退避公式在 Go 与 SQL 两侧各算了什么？为什么延迟计算放在数据库？**

<details><summary>参考答案</summary>

Go 侧：`backoff.BaseDelay` 算未抖动的 `min(maxMS, baseMS * 2^(attempt-1))`，`ApplyResult` 只用它得 `baseMS`；`EqualJitter`/`Delay` 仅测试使用。SQL 侧：`ApplyResult` 在 UPDATE 里乘 `(0.5 + random()*0.5)` 毫秒加到 DB `now()`；`ReclaimExpired` 的 `decided` CTE 连 base 一起算并 ÷1000 转秒，用 `make_interval(secs => ...)` 加到 `now()`。两侧公式一致，`attempt` 是刚失败那次尝试的序号（1-based）。放 DB 是为了 `now()` 与 `random()` 同一语句内取值、避免应用与 DB 时钟偏差、按行随机且少一次往返；代价是两份公式需要测试对齐。

</details>

**Q8. 说出曾经文档/注释与代码不一致（已于 2026-12-28 修正）的点，以及仍属「代码现状」的点，并给出面试里的讲法。**

<details><summary>参考答案</summary>

以下 1–5 是已修正的文档/注释出入（原问题 → 现行口径），6 是代码现状：1. cron：旧版 README quickstart 用 6 段 → 已改为 `@every 5s`，README 写明只支持 5 段 + 描述符、不支持含秒 6 段；答「不支持 6 段，秒级用 @every」。2. Registry：旧注释写 `rev+1` → 已按 `WithRev(rev)` 修正为包含式说明；答「从 R 开始，可能重放 R 的事件，靠幂等处理，不丢事件」。3. `loop_running`：旧版 SKELETON 说四循环 → 已同步为只有 materializer/reclaimer/dispatcher 三个写入点。4. `attempt_duration_seconds`：旧 Help 写 "from ACK to finish" → 已改为回调耗时（`Result.DurationMs`），实际是 Worker 回调耗时。5. schedule 状态：旧版 README 写 `cancelled` → 已改为 `canceled`，代码与 CHECK 一直是 `canceled`。6. 配置校验缺口：`MaterializerInterval`、`DispatchInterval`、`DispatchConcurrency` 未校验（`DispatchInterval<=0` 会 panic，`DispatchConcurrency=0` 永久阻塞）。

</details>

相关文档：[01 项目速览、简历口径与介绍稿](01-project-overview.md) · [02 架构设计与核心流程](02-architecture.md) · [03 数据模型与正确性不变量](03-data-model-correctness.md) · [05 高可用机制与故障演练](05-high-availability-drills.md) · [06 性能基线、可观测性与审计](06-performance-observability.md) · [07 测试、CI/CD 与部署交付](07-engineering-delivery.md) · [08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) · [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) · [10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md) · [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)
