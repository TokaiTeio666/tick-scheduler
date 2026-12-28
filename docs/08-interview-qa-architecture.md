# 08 面试问答（上）：架构、分布式与系统设计

> 本篇是面试问答的上半部：项目介绍、架构与流程、选主与高可用、调度语义与正确性、故障演练、系统设计延伸，共 55 题（Q1–Q49，以及文末补题 Q50–Q55）。数据库 SQL、Go 实现与工程细节见 [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md)。
>
> 优先级：每题标题前的 `[P0]` 优先必背（时间紧只看这些）、`[P1]` 常见追问、`[P2]` 延伸/选学。**P0 必背清单（26 题）**：Q1、Q2、Q4、Q7、Q8、Q9、Q11、Q12、Q14、Q16、Q17、Q18、Q23、Q24、Q25、Q27、Q28、Q29、Q30、Q31、Q32、Q35、Q36、Q40、Q50、Q55。
>
> 数字口径：正文一律使用仓库 2026-12-28 本机实测与已验证记录（[README.md](../README.md) §6/§7/§9、[local.json](../hack/bench/results/local.json)、`hack/drills/evidence/`）。源码、测试、演练证据优先于 README；与 README 冲突处以证据为准并在题中点明。
>
> 用法：先背每题「一句话回答」，再用「展开」里的文件、行号和数字撑住；「追问与加分点」用来接住连环追问；标注「延伸设计（未实现）」的系统设计题，不要讲成已实现。

## A. 项目与简历

**这个模块面试官在考什么**：能否用一分钟让面试官听懂项目，判断项目是不是你真正理解并做过的，以及你能否诚实区分「设计 / 实测 / 未做」。

### [P0] Q1. 请用一分钟介绍一下 tick-scheduler

**一句话回答**：tick-scheduler 是一个 Go 实现的分布式定时任务调度系统：Scheduler 多副本靠 etcd 选主，只有 Leader 负责把到期任务物化成执行记录、派给 Worker、回收超时；Worker 以 gRPC（Google 开源的高性能 RPC 框架）服务端流接任务、执行 HTTP 回调并回报结果；PostgreSQL 是唯一事实来源，正确性靠数据库约束兜底。

**展开**：三层讲。控制面 Scheduler（N 副本）：任意副本提供 HTTP API；etcd（基于 Raft 一致性协议的高可用键值存储，常做分布式协调）选主后，Leader 跑四个循环——materializer 物化、dispatcher 派发、reclaimer 回收、registry-watch 维护 Worker 注册表（[scheduler.go:74-77](../internal/scheduler/scheduler.go)）。数据面 Worker（N 副本）：用 5s 租约自注册到 etcd（[registrar.go:83-95](../internal/worker/registrar.go)），gRPC 服务端流 `Execute` 收到任务先发 Ack（确认帧），再发 HTTP 回调并回传 Result（[worker.go:140-167](../internal/worker/worker.go)）。状态面 PostgreSQL：schedules / executions / attempts / audit_events 四张表；部分唯一索引（只对满足 WHERE 条件的行生效的索引）保证「同一 execution 至多一个活跃 attempt」，`fence_token`（attempt 的唯一标识，不参与大小比较）与状态条件写入守卫：`UPDATE attempts ... WHERE fence_token=$1 AND status=<活跃状态>`，attempt 离开活跃态后旧结果写不进去（[0001_init.up.sql:89-90](../internal/store/migrations/0001_init.up.sql)、[result.go:57-60](../internal/store/postgres/result.go)）。再补两个数字：物化基线 50,000 条到期 schedule、4 materializer × batch 200，24.08s、2,076.69 exec/s、P99（99 分位）5.23ms、重复 0（[local.json](../hack/bench/results/local.json)）；四类故障演练 4/4 PASS，Leader 接管 1.060s，Worker 强杀后 etcd key 6.546s 过期。细节见 [02 架构设计](02-architecture.md) 与 [05 高可用机制与故障演练](05-high-availability-drills.md)。

**追问与加分点**：① 一口气说出四条不变量（单活跃 attempt、fence_token、唯一物化、Idempotency-Key）；② 报出 23 个自定义指标、12 条告警、4 个 Grafana Dashboard、CI 4 个 job 全绿（[06 性能基线、可观测性与审计](06-performance-observability.md)）；③ 主动交代边界：未在真实 K8s 集群部署、API 无鉴权、系统是 at-least-once。

**陷阱**：不要说成公司线上核心系统（它是个人项目，仓库 2026-12-28 一次性落地并附证据）；不要说 exactly-once；不要提「支持 6 段含秒 cron」——代码只支持 5 段 + `@every` 等描述符（[schedule.go:19](../internal/schedule/schedule.go)）；旧版 README 曾误写 6 段示例，已于 2026-12-28 修正（[README.md:100/120/155](../README.md) 现在示例为 `@every 5s`、明确不支持含秒 6 段）。

### [P0] Q2. 为什么做这个项目？它到底解决什么问题？

**一句话回答**：它解决的不是「到点触发一次」，而是「多副本、进程会被杀、网络会抖、数据库会切主时，已经提交到 PostgreSQL 的 schedule / execution / attempt 记录不因调度器重启而丢、同一计划时刻不重复物化、同一 execution 至多一个活跃 attempt，并且有证据证明」；它不承诺每个 cron 周期都执行成功：misfire 默认跳过（Q32），重试耗尽会进入终态 `failed`（Q24）。

**展开**：单机 cron 的问题是单点；放到多副本后立刻出现四个硬问题：谁有资格触发（选主）、触发记录怎么不重复（物化幂等）、派发出去收不到结果怎么办（ACK/执行超时 + `fence_token` 与状态条件守卫）、进程挂了谁来收尾（超时回收）。项目把每个问题压到数据库能兜底的地方：etcd 只做协调，PostgreSQL 负责事实与约束，回调副作用交给业务幂等。设计稿在 [SKELETON.md](../SKELETON.md)，最终实现、实测与演练证据在 2026-12-28 落地（见 [01 项目速览、简历口径与介绍稿](01-project-overview.md)）；验证不是口头声称，而是 4 条不变量 SQL（[verify-invariants.sql](../hack/drills/verify-invariants.sql)）、4 个故障演练、19 个单测 + 10 个集成测试（[07 测试、CI/CD 与部署交付](07-engineering-delivery.md)）。

**追问与加分点**：① 为什么个人项目要写这么多测试和演练？——分布式故障场景最容易被嘴说对、被证据打脸；② 设计稿与最终实现的差异：任期取消条件最初只写「租约丢失」，实现补了 Leader Key Watch；设计稿里的测试库/迁移工具与实际不同（实际是自研迁移器 + 真实 PG/etcd）；③ 怎么知道它是对的？——不变量 + 演练断言 + 集成测试持续轮询。

**陷阱**：不要编造真实业务流量、公司场景或用户规模；不要把设计稿里的旧基线和仓库实测混着说（见 Q6）。

### [P1] Q3. 和 XXL-JOB、Quartz、K8s CronJob、消息队列延迟消息比，为什么自己写？

**一句话回答**：没有绝对优劣，关键看是否同时需要「日历语义（cron + 时区）」「执行台账（每次尝试的状态、超时、审计）」「远程回调 Worker 且崩溃后可回收」三件事；三项都要才值得自建或选重型调度器，只要其中一项就选更轻的方案。

**展开**：对比表（各方案的行为是通用认知，不来自本仓库；最后一列是与本项目的差异）：

| 方案 | 核心模型 | 强项 | 与本项目的差异 |
|---|---|---|---|
| XXL-JOB | 调度中心 + 执行器，任务存 DB，调度中心通过 RPC 触发执行器，带管理台 | Java 生态、开箱即用、可视化 | 本项目是 Go、无控制台；etcd 选主 + PG 唯一事实来源 + gRPC 流式 ACK/Result |
| Quartz | 进程内库，JDBC JobStore，集群靠数据库行锁抢任务 | 嵌入应用、API 简单 | 本项目控制面/数据面分离，Worker 是独立进程、只做 HTTP 回调；台账与审计外置 |
| K8s CronJob | 到点创建 Job/Pod | 云原生、无需自己写调度器 | 粒度到分钟、有 Pod 启动开销；没有 ACK、回调、每次尝试的 deadline 与审计 |
| MQ 延迟消息 | 延迟投递（通常是 at-least-once，消费端可能重复） | 解耦、削峰、「N 秒后做一次」 | 周期性 cron、下次触发推进、重试耗尽、宕机回收、审计仍要另做；MQ 自身不保证恰好一次 |
| Redis ZSET / RocketMQ 延迟消息 / 时间轮 | Redis ZSET 按到期时间排序后定时搬运；RocketMQ 提供延迟消息；时间轮按槽位预装未来到期项 | 实现轻、适合短延迟唤醒 | Redis 持久化与故障切换语义弱于 PostgreSQL，任务状态仍要落库；RocketMQ 延迟语义受实现版本限制；时间轮在进程内存、Leader 切换后要从 DB 重建，只能做加速索引，不能替代台账、deadline 回收与审计 |

**追问与加分点**：① 什么时候我会改用 XXL-JOB/Quartz？——团队以 Java 为主、要可视化运维、需求是标准 cron 调度，不值得自研；② 为什么不用 Redis ZSET 做延迟队列？——持久性与故障切换语义弱于 PostgreSQL，任务状态/审计仍要落库，会变成两个事实来源（见 Q14）；③ K8s CronJob 能当执行器吗？——它调度的是 Pod，不是常驻回调执行器，秒级任务和毫秒级超时不合适。

**陷阱**：不要贬低其他系统；不要声称本项目功能比它们全——本项目没有 UI、没有鉴权、没有分片、没有 DAG（见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）。

### [P0] Q4. 这个项目最难的点是什么？

**一句话回答**：最难是在 Leader 切换、Worker 被杀、ACK 乱序、数据库切主同时可能发生时，证明同一个 execution 永远至多一个活跃 attempt、旧 attempt 离开活跃态后的结果写不进去、结果丢失的工作在 Leader 存活时一定会被 deadline 回收；难在机制组合与验证，不在写某个函数。

**展开**：三块。其一是任期语义：`termCtx` 从选主贯穿四个循环，`runTerm` 等四个循环全部退出才返回，之后才辞任并重新竞选（[scheduler.go:61-83](../internal/scheduler/scheduler.go)）；Leader Key 被删时靠 Watch 立即退位（[election.go:100-119](../internal/election/election.go)）。其二是把不变量压进数据库：`attempts_one_active_uq` 部分唯一索引、`fence_token` 的 `IDENTITY` 与 `WHERE fence_token=$1 AND status=...` 守卫、`FOR UPDATE SKIP LOCKED` 认领、单条 CTE 回收（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)）。其三是证据化：演练 01 中旧 Leader 在 key lost 后 0.2ms 内四个循环全部退出，新 Leader 约 8ms 后记录 acquired，attempt 1 在 `exec_deadline` 后 70ms 被回收（[scheduler_logs.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/scheduler_logs.txt)）。踩过的坑也在这里：cron 带 Idempotency-Key 会被 execution 唯一索引吞掉（Q26）、pgx 多主机 DSN 缺 `connect_timeout` 会卡在已停主库（Q39）。

**追问与加分点**：① 只能保留一条机制留哪条？——数据库约束与条件更新，因为选主本身可能因网络/时钟失效；② 为什么不用分布式锁？——锁保不住持有者崩溃后的状态，状态机 + deadline 才能恢复；③ 为什么 `runTerm` 一定要等四个循环退出？——防止同一实例旧任期还在派发时就进入新任期（[scheduler.go:57-60](../internal/scheduler/scheduler.go) 注释）。

**陷阱**：不要说「有 etcd 选主就不会双主」；真正的底线是数据库约束 + 条件更新，选主只是减少并发和空转。

### [P1] Q5. 如果明天上线生产，你还要补什么？

**一句话回答**：先补安全与配置底座（鉴权、TLS、SSRF 防护、连接串与时钟），再补容量与保留策略，最后才是多租户与性能扩展；并且要先把「未在真实集群演练过」这件事变成验证计划。

**展开**：60 秒口述版（完整 P0/P1/P2 与验收方式以 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §3.2 的权威表为准，这里只保留口述要点与关键代码落点）：
- P0 安全：管理 API 无鉴权、无 TLS、无限流（[api.go:33-45](../internal/api/api.go) 没有任何中间件）；`callback.url` 只校验 http/https 与 host（[api.go:145-148](../internal/api/api.go)），Worker 直接请求（[worker.go:85](../internal/worker/worker.go)），可被当作 SSRF（Server-Side Request Forgery，服务端请求伪造）代理访问内网/元数据；gRPC 明文 `insecure`（[dispatcher.go:170](../internal/dispatcher/dispatcher.go)）且 `grpc.NewServer()` 无拦截器（[worker.go:171](../internal/worker/worker.go)）；etcd 无认证/TLS；K8s Secret 是 `CHANGE_ME` 占位（[secret.yaml:12](../deploy/kustomize/base/secret.yaml)）。
- P0 配置与正确性：K8s base 的 DSN 已于 2026-12-28 修正为多主机 + `target_session_attrs=read-write` + `connect_timeout=3` 的占位（[secret.yaml:12](../deploy/kustomize/base/secret.yaml)），但仍是 `CHANGE_ME` 占位、未在真实集群验证，生产必须替换为真实主机/凭据；「生产同步复制」是运维承诺不是代码保证；时钟源混用需 NTP（Network Time Protocol，网络时间协议，Q34）；`pause/cancel` 只改 schedule 状态、不停止已生成的 pending/running execution（[schedules.go:142-167](../internal/store/postgres/schedules.go)）；`TICK_DISPATCH_INTERVAL<=0` 会让 `time.NewTicker` panic、`TICK_DISPATCH_CONCURRENCY<0` 会让 `make(chan)` panic（[config.go:75-83](../internal/config/config.go) 未校验）。
- P1 容量与功能：4 张表无清理/分区（每次尝试产生 3–4 条审计）；pgxpool 未显式配置；dispatcher 的 gRPC 连接缓存只增不减（[dispatcher.go:164-176](../internal/dispatcher/dispatcher.go)）；无 resume、无分页游标、无按错误类型重试、无多租户、无 DLQ；Worker 无并发上限/背压；Argo CD 只做了清单与渲染校验，未在真实集群部署。

**追问与加分点**：① 只能先做一件先做哪个？——API 鉴权 + 回调目标出网白名单（SSRF），因为当前任何能访问 Service 的人都能创建任意回调；② 怎么灰度上线？——先只读 API + 小流量 once 任务，影子模式对账，再放量；③ 怎么验证我没漏？——补一次真实 K8s/Argo 演练和网络隔离策略，把不变量 SQL 变成线上巡检。

**陷阱**：不要只说「加监控、加机器」；要能指到具体文件与行号。

### [P1] Q6. 简历上的基线数字和仓库实测不一致，面试时以哪个为准？

**一句话回答**：一律以 2026-12-28 仓库实测与演练证据为准，并主动说明测量口径；设计稿里的旧基线不报给面试官，对比只放在 [01 项目速览、简历口径与介绍稿](01-project-overview.md) 的「口径说明」里。

**展开**：可引用的实测数字：物化 50,000 条 / 4×200 / 24.08s / 2,076.69 exec/s / P99 5.23ms / 重复 0（[local.json](../hack/bench/results/local.json)）；演练 01 接管 1.060s、`exec_deadline` 后 70ms 回收（ACK 后 24.070s，因为 `timeout_ms=24s`）；演练 02 key 过期 6.546s、注册表 7.076s 降为 1；演练 03 新 Raft Leader 2.096s（term 2→3）、控制面检查 2.719s；演练 04 切换 8.313s、停机后 10.131s 恢复产出、失败 0。口径要一起说：1.060s 含 `docker exec` 与 50ms 轮询，日志级 key lost→acquired 约 8ms；6.546s 含 kill 命令与 0.1s 轮询开销；8.313s 含 `docker stop -t 5` 的优雅停库等待；P99 是 Prometheus 直方图插值且只测物化。

**追问与加分点**：① 为什么不说「系统吞吐 2,076/s」？——只测了物化，不含派发、网络与回调（见 [06 性能基线、可观测性与审计](06-performance-observability.md)）；② 演练 04 的 12/12 是最终总数吗？——是 07:46:55 的时刻快照，cron 之后还在继续产出；③ 演练 03 的「Scheduler 选主任期切换 1 次（0→1 acquisitions）」能引用吗？——不能，那是旧脚本统计口径 bug，旧证据 `summary.md` 仍保留该行旧输出（历史记录不改写），README.md:255 与 SKELETON.md:763 已更正、脚本已修复；证据显示 `scheduler-b` 故障前后一直是 Leader（Q19）。

**陷阱**：不要背一个与仓库对不上的数字；旧基线数字只在 [01 项目速览、简历口径与介绍稿](01-project-overview.md) 的「口径说明」里作对比出现，面试时不要主动说旧数字；被追问细节时用日志时间与证据文件回应，而不是改口。

## B. 架构与流程

**这个模块面试官在考什么**：你是背了架构图，还是真的知道一次执行从 API 到落库每一步改了哪张表、每个组件挂了对谁有影响、为什么这样切分。

### [P0] Q7. 整体架构是什么？各组件职责怎么划分？

**一句话回答**：Scheduler 是控制面（多副本、etcd 选主、四个 Leader 循环 + 任意副本可用的 HTTP API），Worker 是数据面（租约注册、gRPC 接单、HTTP 回调），PostgreSQL 是唯一事实来源；etcd 只做协调（选主 + Worker 目录），不存业务数据。

**展开**：

```mermaid
flowchart LR
  C[调用方] -->|HTTP API| S[Scheduler 副本 N]
  S <-->|Session 选主 / Worker 注册表| E[(etcd 3 节点)]
  S <-->|事务: 物化·认领·结果·回收| P[(PostgreSQL 主从)]
  S -->|gRPC 服务端流 Ack/Result| W[Worker 副本 N]
  W -->|HTTP 回调| B[业务服务]
```

- Scheduler：HTTP API（`POST /v1/schedules`、`GET /v1/executions`、`/audit`、`/metrics`、`/healthz`、`/readyz`，[api.go:35-44](../internal/api/api.go)），任意副本都能服务、不要求是 Leader（[api.go:1-3](../internal/api/api.go)）；只有 Leader 跑 materializer / dispatcher / reclaimer / registry-watch（[scheduler.go:61-83](../internal/scheduler/scheduler.go)）。
- Worker：Registrar 用 5s 租约注册到 `/tick-scheduler/workers/<id>`（[registrar.go:83-95](../internal/worker/registrar.go)）；gRPC 服务端流 `Execute` 先发 Ack、回调后再发 Result；Executor 执行 HTTP 回调；暴露 5 个 `tick_worker_*` 指标。
- PostgreSQL：schedules / executions / attempts / audit_events 四张表，全部约束与索引在 [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)。
- etcd：选举前缀 `/tick-scheduler/election`（默认）、Worker 前缀 `/tick-scheduler/workers/`（[config.go:52-54](../internal/config/config.go)）。

**追问与加分点**：① 为什么业务状态不放 etcd？——etcd 不是为海量执行记录、历史查询和复杂事务设计的，租约 key 还会过期消失；② 为什么 PG 是唯一事实来源？——状态迁移与审计同事务、约束兜底，etcd 数据全丢了也能从 PG 重建；③ 部署拓扑：compose 里 etcd×3、PG 主从、scheduler×2、worker×2；K8s prod overlay 各 3 副本。

**陷阱**：不要说「etcd 存任务」；不要说 Scheduler 完全无状态（它持有可重建的注册表缓存）。

### [P0] Q8. 一次 cron 任务从创建到成功，完整链路是怎样的？（能分步讲出数据库变化）

**一句话回答**：创建写 `schedules`（算好 `next_run_at`）→ Leader 物化：领到期 schedule、推进 `next_run_at`、插 `executions` → 派发：领 pending execution、置 running、插 `attempts(pending_ack)` 与审计 → gRPC 派发 → Worker 先回 Ack → Leader 把 attempt 转 `running` 并写 `exec_deadline` → Worker 回调后回 Result → Leader 带写入守卫（`fence_token` + 状态条件）写终态并写审计。

**展开**：以 cron（5 段表达式或 `@every`）为例（约束与不变量细节见 [03 数据模型与正确性不变量](03-data-model-correctness.md)，函数逐行走读见 [04 核心代码走读](04-code-walkthrough.md)）：
1. `POST /v1/schedules`：校验 cron/时区，`next_run_at = NextCron(expr, tz, now)`（[api.go:209-214](../internal/api/api.go)），`INSERT schedules ... status='active'`，可选 `Idempotency-Key` 去重（[schedules.go:94-106](../internal/store/postgres/schedules.go)）。
2. 物化（materializer ×4，默认 200ms 轮询、batch 200）：`SELECT ... WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at,id LIMIT 200 FOR UPDATE SKIP LOCKED`；`Plan` 给出 `scheduled_at=旧 next_run_at`、新 `next_run_at=NextCron(expr,tz,now)`；`UPDATE schedules` 推进；`INSERT executions(schedule_id, scheduled_at, status='pending', next_attempt_at=now) ON CONFLICT DO NOTHING`；提交（[materialize.go:41-102](../internal/store/postgres/materialize.go)、[materializer.go:54-66](../internal/materializer/materializer.go)）。
3. 派发（dispatcher，默认 50ms 轮询、batch 100）：`WITH claimed AS (SELECT ... FROM executions WHERE status='pending' AND next_attempt_at <= now() ORDER BY next_attempt_at,id LIMIT $1 FOR UPDATE SKIP LOCKED) UPDATE executions SET status='running', attempt_count=attempt_count+1 ...`；再按 rendezvous hashing（最高随机权重哈希：对每个候选算哈希取最大者）选 Worker；逐条 `INSERT attempts(status='pending_ack', ack_deadline=dispatched_at+ack_timeout) RETURNING fence_token`；写审计 `attempt.dispatched`；提交（[dispatch.go:45-139](../internal/store/postgres/dispatch.go)）。
4. 派发与 ACK：`Execute` 服务端流发出，Worker 收到请求先发 Ack 帧再执行回调（[worker.go:141](../internal/worker/worker.go)）；Leader 收到首帧后 `MarkAcked`：`UPDATE attempts SET status='running', ack_at, exec_deadline=ack_at+timeout_ms WHERE fence_token=$1 AND status='pending_ack'`，写审计 `attempt.acked`（[dispatch.go:156-172](../internal/store/postgres/dispatch.go)）。
5. 执行与回传：Worker 发 HTTP 回调（超时 = `timeout_ms`），回传 `Result{success, http_status, error_code, duration_ms}`（[worker.go:58-113](../internal/worker/worker.go)）。
6. 结果落库：`ApplyResult` 先 `UPDATE attempts ... WHERE fence_token=$1 AND status='running'`；再 `SELECT ... FOR UPDATE OF e` 锁 execution，成功则 `UPDATE executions SET status='succeeded', finished_at, last_error=NULL`，写 `attempt.succeeded` + `execution.succeeded`；失败则按 `attempt_count < max_attempts` 回到 `pending`（带退避）或 `failed`（[result.go:57-147](../internal/store/postgres/result.go)）。
7. 查询：`GET /v1/executions/{id}` 按 `fence_token` 升序返回 attempts；`/audit` 按 id 升序返回审计。

**追问与加分点**：① 事务边界在哪？——物化、认领、MarkAcked、ApplyResult 各自一个事务，状态迁移与对应审计同事务提交；② 失败在哪分叉？——非 2xx/超时/网络错误由 Worker 回 Result（`http_non_2xx`/`timeout`/`network_error`），没回 Result 由回收器按 `exec_timeout` 收口，没收到首帧 Ack 按 `ack_timeout` 收口；但「没收到 Ack / 没回 Result」都不代表 Worker 没执行回调（Q24、Q29）；③ 哪一步用哪个时钟？——混合时钟源，见 Q34。

**陷阱**：不要把 `scheduled_at` 和 `created_at` 混了（演练 04 中 `scheduled_at=07:46:43` 的执行 `created_at=07:46:51`）；不要跳过「先插 attempt(pending_ack) 再发 RPC」——它正是崩溃后能被回收的原因。

### [P0] Q9. Scheduler 业务上「无状态」，为什么还需要 Leader？

**一句话回答**：「无状态」指业务状态不在进程内存/本地盘、全在 PostgreSQL，重启或换副本不丢；Leader 是给后台写循环选一个单写者，为了减少并发、降低 DB 压力、简化推理，不是因为进程持有业务状态。

**展开**：API 不依赖 Leader（任一副本都能服务）；registry 是内存缓存，可从 etcd 快照 + Watch 重建；Leader 只是获得四个后台循环的执行权（任期绑定，见 Q16）。即使短暂出现两个 Leader，数据库的 `SKIP LOCKED`、唯一索引、条件更新仍兜底：集成测试 `TestSchedulerFailover` 在删 Leader key 期间每 20ms 轮询「每 execution 至多一个活跃 attempt」并断言 0 违规（[e2e_test.go:427-443](../test/integration/e2e_test.go)）。所以单写者是设计上的简单性，不是正确性的唯一来源。

**追问与加分点**：① 让所有副本都跑四个循环会怎样？——约束理论上仍挡得住重复，但 N 倍轮询压 DB、冲突与重试放大，且没有必要；② Leader 挂了 API 还能用吗？——能，API 由所有副本提供；③ Worker 为什么也无状态？——它只在 etcd 注册，执行记录与结果都在 PG，重启不丢状态（Q13）。

**陷阱**：不要把「无状态」说成「不能有缓存」；也不要说「只有 Leader 能写 PG」（API 也在写）。

### [P1] Q10. 为什么四个循环要分开？为什么都挂在 Leader 上？

**一句话回答**：四个循环职责、节奏、阻塞特征各不相同，分开才能各自按自己的周期与并发运行、互不拖累；挂在同一个 Leader 上是因为它们共享「当前只有一个写入者」的假设，并共享同一个 `termCtx` 一起启停。

**展开**：

| 循环 | 默认节奏 | 做什么 |
|---|---|---|
| materializer | 4 goroutine，batch 200，200ms 轮询（满批立即继续） | 领到期 schedule、推进 `next_run_at`、插 executions（[materializer.go:74-121](../internal/materializer/materializer.go)） |
| dispatcher | 单主循环，batch 100，并发 64，50ms 轮询 | 认领 pending execution、gRPC 派发、写结果（[dispatcher.go:84-162](../internal/dispatcher/dispatcher.go)） |
| reclaimer | 单 goroutine，batch 100，1s ticker | 单条 CTE 回收过期 attempt（[reclaimer.go:36-52](../internal/reclaimer/reclaimer.go)） |
| registry-watch | 事件驱动 | 快照 + Watch 维护 Worker 注册表（[registry.go:89-164](../internal/registry/registry.go)） |

`runTerm` 用同一个 `termCtx` 启动四者，等 `wg.Wait()` 全部退出才返回（[scheduler.go:65-82](../internal/scheduler/scheduler.go)）。每个循环内部自行重试错误（如物化失败 warn 后等 interval），只有 `termCtx` 取消才退出。

**追问与加分点**：① dispatcher 卡在 gRPC 上会拖慢物化吗？——不会，独立 goroutine、独立信号量；② 为什么不合成一个大循环？——一个慢调用会拖垮所有节奏；③ 为什么 registry-watch 只在 Leader 跑？——只有 Leader 需要选 Worker，follower 不跑派发，省掉 etcd Watch 连接；④ 诚实点：`tick_scheduler_loop_running` 只对前三个循环打点，registry-watch 没有该 gauge。

**陷阱**：不要说「四个循环都有 loop_running 指标」；不要说 registry-watch 不参与任期退出——它随 `termCtx` 退出且被 `wg.Wait` 等待。

### [P0] Q11. 为什么用 gRPC 服务端流，而不是 Worker 完成后 HTTP 回调 Scheduler？

**一句话回答**：服务端流在一次 RPC 里拿到生命周期两端——首帧 Ack（调度器据此把 attempt 从 `pending_ack` 转 `running` 并写 `exec_deadline`）和终帧 Result；反向设计需要另开回调 API 并解决「调度器怎么知道 Worker 收到了」的问题，还多出一套鉴权与关联。

**展开**：协议只有一条 RPC：`rpc Execute(ExecuteRequest) returns (stream ExecuteEvent)`，`ExecuteEvent` 是 `Ack` 或 `Result` 的 oneof（二选一字段，[worker.proto:8-45](../api/proto/tick/v1/worker.proto)）。Dispatcher 的 `handleAttempt`：客户端上下文上界 `ackTimeout + timeout + 5s` 是客户端侧保护且晚于数据库 deadline，它不写数据库、不是回收依据；但它派生自任期 `ctx`，任期取消或流提前返回会取消 gRPC 流并把取消传播到 Worker 的 `stream.Context()`，从而中止 HTTP 回调（尽力而为，不能保证下游副作用不发生）（[dispatcher.go:189-193](../internal/dispatcher/dispatcher.go)、[worker.go:147-152](../internal/worker/worker.go)）。权威超时在数据库的 `ack_deadline`/`exec_deadline`；首帧不是 Ack 或流提前关闭，都只是「放弃」，留给超时回收（[dispatcher.go:211-215](../internal/dispatcher/dispatcher.go)、[dispatcher.go:230-234](../internal/dispatcher/dispatcher.go)）。如果改成 Worker 完成后 HTTP 回调 Scheduler：① Ack 缺失或另做接口；② Scheduler 要暴露回调 API 并鉴权，且要建「谁在等这个 attempt」的关联表；③ 超时后无法区分「没收到任务」还是「收到在执行」；④ 流断开本身就是信号，HTTP 回调还要额外心跳。

**追问与加分点**：① 为什么不用 unary（一元 RPC，一问一答）？——unary 要等回调结束才返回，拿不到 Ack，无法把收到与执行分开计时；② 为什么双向流也不必要？——一次请求两个事件，服务端流足够；③ 诚实点：Worker 回传的 `Result.fence_token` 调度器不校验，只用自己手里的 token；Ack 帧的 token 也不比对，真正的写入守卫在 SQL 的 `WHERE fence_token=$1 AND status=...` 里；④ gRPC 当前明文、无拦截器、无 keepalive；⑤ 流断开可以取消 Worker 的回调（Worker 用 `stream.Context()` 建 HTTP 请求，[worker.go:147-152](../internal/worker/worker.go)），但这是尽力而为：下游可能已经收到并处理了请求，重试仍可能造成重复（Q24）。

**陷阱**：不要说「流断了任务就失败」——失败与否由数据库 deadline 与回收决定。

### [P0] Q12. Scheduler 全部挂掉或重启后，系统怎么恢复？

**一句话回答**：全挂时是「暂停」而不是「丢状态」：状态都在 PostgreSQL，etcd 里只有租约；恢复后重新选主、四个循环重启，到期 schedule 被物化（cron 跳过错过的）、pending 被执行、过期 attempt 被回收重试。

**展开**：启动路径：`waitPing` 等 PostgreSQL 最多 30s（单次 2s、间隔 500ms，[main.go:53-55](../cmd/scheduler/main.go)、[main.go:110-131](../cmd/scheduler/main.go)）；etcd 不阻塞启动（连不上就每 1s 重试选主）。恢复后：① cron 久停后只物化 1 条 execution（`scheduled_at` 为旧的 `next_run_at`），`next_run_at` 直接跳到 `now` 之后（misfire skip，[materializer.go:41-42](../internal/materializer/materializer.go)）；② once 过期也立即物化；③ `executions.status='pending' AND next_attempt_at<=now()` 的被执行；④ `running` 中 `exec_deadline` 已过的被回收重试，未过的等 deadline。优雅退出路径：SIGTERM 取消根 ctx → 四循环退出（最多等 15s）→ HTTP 关闭（5s）；在途 attempt 留在库里，由下一个 Leader 按 deadline 收口（[main.go:96-107](../cmd/scheduler/main.go)）。需要说明：仓库没有「全部 Scheduler 停机再恢复」的专门演练，演练 01 验证的是单 Leader 失主。

**追问与加分点**：① 全挂期间任务算丢吗？——已经落库的 schedule / execution / attempt 记录不会因 Scheduler 停机而丢（前提是 PostgreSQL 持久化；主库故障时已提交数据是否存活取决于复制配置）；但 cron 错过的那几个周期按 misfire=skip 不会各自补跑，恢复后只补一条，once 只是延迟，达到 `max_attempts` 的 execution 会进入终态 `failed`；② 恢复后会不会补跑一大批？——cron 按 skip 不补跑（Q32），once 只跑一次；③ 真要做到全挂不中断靠什么？——多副本跨可用区 + PG/etcd 自身高可用，且要接受「单 Leader 干活、接管有窗口」的设计（Q22）。

**陷阱**：不要说「全挂也能按时执行」；不要承诺 cron 会补跑错过的周期。

### [P1] Q13. Worker 如何被发现与摘除？

**一句话回答**：Worker 启动时用 etcd 租约往 `/tick-scheduler/workers/<id>` 写一行 JSON（含 gRPC 地址），Leader 的 registry-watch 先 `Get` 全量快照再 `Watch` 前缀维护内存注册表；租约到期或被主动撤销，key 被删，Watch 的 DELETE 事件把 Worker 摘掉。

**展开**：注册侧：`concurrency.NewSession`（TTL 默认 5s，下限 1s）、`Put(key, value, WithLease)`（[registrar.go:83-95](../internal/worker/registrar.go)）；租约丢失后 500ms 重注册并计 `tick_worker_lease_keepalive_failures_total`（[registrar.go:54-75](../internal/worker/registrar.go)）。发现侧：`Get(prefix)` 得到快照与 revision `R`，`replace` 后 `watchFn(ctx, rev)` 以 `WithRev(rev)` 开始 Watch（[registry.go:95-122](../internal/registry/registry.go)）；PUT 更新 / DELETE 删除（[registry.go:145-154](../internal/registry/registry.go)）；Watch 被 compact（历史版本被压缩）或流断 → 睡 100ms 后全量重新 `Get` 并 `replace`，计 `tick_scheduler_registry_resync_total`（[registry.go:129-143](../internal/registry/registry.go)、[registry.go:160-162](../internal/registry/registry.go)）；`Snapshot()` 按 ID 排序以保持 rendezvous 哈希结果稳定（[registry.go:61-70](../internal/registry/registry.go)）。摘除方式：SIGKILL → 无法续约 → 租约到期 etcd 自动删 key → DELETE 事件；优雅关闭 → `sess.Close()` 撤销租约（[registrar.go:87](../internal/worker/registrar.go)、[registrar.go:98-101](../internal/worker/registrar.go)）。证据：演练 02 key 6.546s 过期、注册表 7.076s 降为 1（Q38）。

**追问与加分点**：① 为什么用 etcd 租约而不是心跳表？——租约到期由 etcd 自动删 key、天然有 Watch，不用自己写清理任务；② 为什么不存 PG？——需要 TTL 与事件流语义；③ 细节加分：代码里 Watch 传的是 `WithRev(rev)`（R），旧注释曾写 `rev+1`，已于 2026-12-28 修正为包含式说明（[registry.go:1-4](../internal/registry/registry.go)、[registry.go:121](../internal/registry/registry.go)、[registry_integration_test.go:26](../internal/registry/registry_integration_test.go)）；etcd 的 `start_revision` 是包含式（inclusive），会重放 R 的事件，但 PUT/DELETE 幂等所以不丢不重复——面试能讲清这一语义很加分；④ 注册表里存在 ≠ 进程活着，只是租约没过期（Q38）。

**陷阱**：不要把 6.546s 说成设计 SLA（含 docker 命令与轮询开销）；不要说注册表实时同步，它是最终一致。

### [P0] Q14. 为什么不用消息队列或 Redis 做主链路？

**一句话回答**：PostgreSQL 已经是唯一事实来源，用行锁 + 条件更新 + deadline 在同一个库里完成认领和状态迁移，避免了「写库 + 发消息」的双写不一致；代价是轮询延迟和空闲事务，换来的是简单、可验证、少一套中间件。

**展开**：若「写 DB 再发 MQ」：发 MQ 失败或中间崩溃 → 任务丢或重复；MQ 消费本身的 ack、超时、重试、死信还得自己做，状态仍在 DB；而且 MQ 也是 at-least-once，换不来 exactly-once。Redis ZSET 做延迟队列：内存 + AOF（追加日志持久化），故障切换和持久性语义弱于 PG，任务状态/审计仍要落 PG，变成两个事实来源。当前方案的代价（诚实）：轮询带来的端到端延迟（默认物化 200ms、派发 50ms、回收 1s，演练栈调成 50/20/200ms）；空载时也跑事务（按默认配置粗算：4 个 materializer 每 200ms 一轮约 20 tx/s，dispatcher 每 50ms 一轮约 20 tx/s，reclaimer 1 tx/s，合计约 41 tx/s 量级，这是按代码周期推算，不是压测值）；单 Leader 吞吐上限；DB 写放大。

**追问与加分点**：① 什么时候该引入 MQ？——跨系统 fan-out、解耦回调、吞吐超过 DB 轮询能力时；要用 transactional outbox（事务发件箱）而不是双写（Q48）；② 为什么不用 PostgreSQL 的 LISTEN/NOTIFY？——当前未用；连接与重连、丢通知、通知不持久都需要处理，而轮询 + deadline 更简单可恢复；③ PG 当队列的优缺点？——`SKIP LOCKED`、事务、持久；写放大、VACUUM、锁竞争。

**陷阱**：不要说「用了 MQ 就 exactly-once」；不要把约 41 tx/s 当成压测结论。

### [P1] Q15. 三处 `FOR UPDATE SKIP LOCKED` 各自在防什么？

**一句话回答**：三处热路径都用它认领「到期且可做」的行——物化领 due schedule、派发领 pending execution、回收领过期 attempt；它让并发的认领者（多个 materializer goroutine、短暂重叠的新旧 Leader）各拿各的行、不阻塞也不重复，而唯一索引与状态条件是最后防线。

**展开**：

| 位置 | SQL 骨架 | 并发保护 |
|---|---|---|
| [materialize.go:41-46](../internal/store/postgres/materialize.go) | `SELECT ... FROM schedules WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at,id LIMIT $2 FOR UPDATE SKIP LOCKED` | 批内逐条 `UPDATE schedules` + `INSERT executions ... ON CONFLICT DO NOTHING`，`UNIQUE (schedule_id, scheduled_at)` 兜底 |
| [dispatch.go:45-59](../internal/store/postgres/dispatch.go) | `WITH claimed AS (SELECT e.id FROM executions e WHERE status='pending' AND next_attempt_at <= now() ... FOR UPDATE SKIP LOCKED) UPDATE executions ...` | `attempts_one_active_uq`（每 execution 至多一个 `pending_ack/running`）兜底；选不到 Worker 时整批回滚返回 `ErrNoWorker` |
| [reclaim.go:26-35](../internal/store/postgres/reclaim.go) | `SELECT ... FROM attempts WHERE (pending_ack AND ack_deadline<=now()) OR (running AND exec_deadline<=now()) ORDER BY fence_token LIMIT $1 FOR UPDATE SKIP LOCKED` | `decided` 带 `AND x.status='running'`，避免重复推进 execution |

`SKIP LOCKED` 在 READ COMMITTED 下：被其他事务锁住的行直接跳过；提交后下一轮重新满足条件才会再被选中。唯一索引和状态条件保证即使因为重叠或重试而重复执行 SQL，也不会产生第二条 execution 或第二个活跃 attempt。

**追问与加分点**：① 为什么不用普通 `FOR UPDATE` 等锁？——会互相阻塞、吞吐差，重叠 Leader 时可能长时间等待；② 回滚了会怎样？——行锁释放，下一轮重新认领，安全；③ batch 太大会怎样？——单个事务持有 200 行 schedule 锁直到提交（长事务）；④ 物化为什么不是 `UPDATE ... RETURNING` 一条？——需要逐条调用 Go 的 `Plan`（算 `NextCron`），所以先选后更新。

**陷阱**：不要说 SKIP LOCKED 单独保证不重复——它只保证并发认领时不重叠，跨事务的幂等靠唯一索引与状态条件。

## C. 选主与高可用

**这个模块面试官在考什么**：etcd 选主是背 API 还是懂租约/租期/会话语义？Leader 失联时系统靠什么不双写？各个依赖（etcd 节点、etcd 整体、PostgreSQL 主库、Scheduler 进程、Worker 进程）分别挂掉时，系统表现和恢复路径是什么。

### [P0] Q16. etcd 选主具体怎么实现？（Session / Campaign / Lease）

**一句话回答**：每个 Scheduler 副本先用 `concurrency.NewSession` 建一个带 TTL 的 etcd 租约会话（自动 KeepAlive 续约），再用 `concurrency.NewElection` 在固定前缀下写一个带租约的候选 key 并 `Campaign` 等待；只有 create revision 最小的候选成为 Leader，拿到 key 后派生 `termCtx` 运行四个循环；租约丢失或 key 被删/改就取消 `termCtx`、退出循环、辞任、重新竞选。

**展开**：核心代码（[election.go:59-88](../internal/election/election.go)）：

```go
// internal/election/election.go:59-88（节选）
sess, err := concurrency.NewSession(e.client, concurrency.WithTTL(ttlSec), concurrency.WithContext(ctx))
// ...
el := concurrency.NewElection(sess, e.prefix)
if err := el.Campaign(ctx, e.instanceID); err != nil { /* 关 session、1s 后重试 */ }
term := TermInfo{InstanceID: e.instanceID, Key: el.Key(), Rev: el.Rev()}
e.metrics.Leader.Set(1)
e.metrics.TermChanges.WithLabelValues("acquired").Inc()
termCtx, cancel := context.WithCancel(ctx)
```

细节：① TTL 默认 `TICK_ELECTION_TTL=10s`（演练 compose 设为 3s），秒级取整且至少 1s（[election.go:51-54](../internal/election/election.go)）；② `NewSession`/`Campaign` 失败固定等 1s 重试（[election.go:60-80](../internal/election/election.go)）；③ 候选 key 形如 `/tick-scheduler/election/<hex(leaseID)>`、value 是 `instanceID`（[etcd_election_before.json](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/etcd_election_before.json) 可证）；④ `onLeader` 必须阻塞到 `termCtx` 结束（[election.go:47-49](../internal/election/election.go) 注释），返回后依次 `cancel`、`Leader.Set(0)`、`term_changes{reason="lost"}++`、2s 超时的 `Resign`、`sess.Close()`，若根 ctx 未取消则**立即**重新竞选（[election.go:124-137](../internal/election/election.go)）；⑤ 会话绑定根 ctx，收到 SIGTERM 时 `Campaign` 会返回、进程可退出。

**追问与加分点**：① 为什么不用数据库选主（advisory lock 或一行 lease 表）？——也能做，但 etcd 的租约自动过期、会话、Watch 与运维生态更成熟，而且本项目本来就要用 etcd 做 Worker 注册；② TTL 设大设小？——越大越抗抖动但接管越慢（异常场景要等 TTL），演练用 3s 换取更短切换；③ Resign 的作用？——优雅关闭时立刻让出，不用等 TTL；④ etcd 客户端版本 `v3.7.5` 对应服务端镜像 `v3.5.17`，不是同版本。

**陷阱**：不要说选主「永久有效、不会双主」；不要说 etcd 挂了锁还在（租约到期即失效）。

### [P0] Q17. Leader 租约过期但旧 Leader 以为自己还活着，会怎样？

**一句话回答**：可能出现短暂的「双主窗口」，但由两层兜底：任期 context（旧 Leader 一旦发现租约丢失或 key 丢失就停四个循环、等它们退出）和数据库不变量（部分唯一索引、状态条件更新、fence_token、SKIP LOCKED），所以不会出现同一 execution 两个活跃 attempt，也不会在 attempt 离开活跃态后用旧结果覆盖新状态。

**展开**：旧 Leader 可能「误以为还活着」：它与 etcd 之间网络分区、进程 STW/被挂起、时钟异常等，etcd 侧租约已过期并选出新 Leader，而旧进程还没意识到。兜底：① 任期退出——`termCtx` 取消来源是 `sess.Done()`（租约丢失）或 Leader key Watch 收到 Delete/改写/流取消（[election.go:88-120](../internal/election/election.go)）；`termCtx` 传给四个循环以及所有数据库调用与 gRPC `callCtx`，取消后在途操作失败返回；`runTerm` 在 `wg.Wait()`（[scheduler.go:79-81](../internal/scheduler/scheduler.go)）后才返回，所以同一实例不会在旧循环未退时开始新任期。② 数据库层——`attempts_one_active_uq` 禁止第二个 `pending_ack/running` attempt（[0001_init.up.sql:89-90](../internal/store/migrations/0001_init.up.sql)）；认领用 `FOR UPDATE SKIP LOCKED`；`MarkAcked`/`ApplyResult` 都带 `fence_token` + 状态条件；回收只处理过期 attempt 且 `decided` 带 `AND x.status='running'`（[reclaim.go:59-60](../internal/store/postgres/reclaim.go)）。③ 证据：`TestSchedulerFailover` 在删 Leader key 期间每 20ms 检查活跃 attempt（[e2e_test.go:427-443](../test/integration/e2e_test.go)），演练 01 四项不变量全 0。

**追问与加分点**：① 旧 Leader 在窗口内还能 `ClaimForDispatch` 吗？——能，但两个认领者不会拿到同一 execution（行锁）；它拿到后若被取消，attempt 留在 `pending_ack`，由 deadline 回收，不会出现双活跃；② fence 是比较大小吗？——不是，是「token 相等 + 状态仍是活跃态」（Q27）；③ 极端情况：旧进程连取消信号都没收到（如长时间暂停后恢复）？——Watch 连接恢复后通常会补到删除事件或流被取消；即使都漏掉，数据库守卫也只保证数据不变量——同一 execution 不会出现第二条活跃 attempt、不会重复物化、attempt 一旦离开活跃态其 token 的写入命中 0 行；它不会阻止旧 Leader 在窗口内对一个仍为 `running` 的 attempt 写入结果，也不会自动拒绝所有旧 token 的写入（见下一条陷阱）。

**陷阱**：不要说「etcd 选主保证绝对没有双主」或「任意时刻只有一个 Scheduler 在写 DB」；也不要忽视边界：窗口内旧 Leader 仍可能合法认领一个新 attempt、或对仍活跃的 attempt 写入结果，只是不破坏数据不变量。

### [P0] Q18. 为什么要额外 Watch 自己的 Leader key？

**一句话回答**：因为 `sess.Done()` 只能反映「租约丢失」，不能反映「key 被外部删除或改写」；演练 01 注入的正是 `etcdctl del <leader key>`，此时旧 Leader 的租约还活着，没有这个 Watch 它不会退出。

**展开**：代码（[election.go:100-119](../internal/election/election.go)）：

```go
// internal/election/election.go:100-116（节选）
keyWatch := e.client.Watch(termCtx, el.Key())
// ...
for _, ev := range resp.Events {
    if ev.Type == clientv3.EventTypeDelete || string(ev.Kv.Value) != e.instanceID {
        e.logger.Warn("leader key lost; canceling term", "term_key", el.Key())
        cancel()
        return
    }
}
```

取消任期的事件：key 被删除（Delete）、value 不是自己的 `instanceID`（被改写）、Watch 响应 `Canceled`、Watch 通道关闭。`concurrency.Election` 的 Leader 身份就是那把 key；key 没了，别人就可能马上当选，旧 Leader 必须停止派发，不能当「僵尸」。删除 key 不会 revoke 租约（KeepAlive 还在续），所以 `sess.Done()` 不会触发——这是演练 01 的真实路径：`scheduler-a` 在 07:44:16.775324 记录 `leader key lost; canceling term`，`scheduler-b` 在 07:44:16.783375 记录 `acquired leadership`，约 8ms（[scheduler_logs.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/scheduler_logs.txt)）。

**追问与加分点**：① Watch 流异常（Canceled/关闭）为什么也取消任期？——无法确认 key 仍属于自己，保守退位比当僵尸安全，退位后还能重新竞选；② 为什么精确 Watch 自己的 key 而不是前缀？——只关心自己这把 key，前缀还有别的候选者；③ `Resign`/`Close` 在哪执行？——`onLeader` 返回之后（[election.go:129-132](../internal/election/election.go)），用来释放会话租约。

**陷阱**：不要以为「租约没到期旧 Leader 就一定安全」；反过来也不要把 Watch 说成选举的一部分（选举靠 Campaign，Watch 是任期保险）。

### [P1] Q19. etcd 集群挂了一个节点、甚至挂了 Raft Leader，会怎样？

**一句话回答**：3 节点 etcd 允许挂 1 个：剩下 2 个仍构成多数派，Raft 在约 2.096s 内选出新 Raft Leader（term 2→3）；Scheduler 的 etcd 客户端配置了全部 3 个 endpoint 会自动重连，3s 选举租约未到期所以 Leader 没有切换，故障前（恰在选举窗口内触发）与故障后创建的任务都成功执行。

**展开**：演练 03 实测：杀掉 Raft Leader `etcd1`（exit 137），新 Raft Leader `etcd0` 在 **2.096s** 选出（脚本口径含 docker 命令；时间线日志显示 1.097s 后记录），term 2→3；**2.719s** 后检查控制面健康（1 个 Scheduler Leader + 2 个注册 Worker），此前无不可用证据；`scheduler-b` 全程 Leader，故障前任务 2ms 成功、故障后任务成功；注册表 resync 为 0；四项不变量全 0（[summary.md](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md)）。**必须纠正的口径**：历史证据 `summary.md` 仍保留旧脚本输出的「Scheduler 选主任期切换 1 次（0 -> 1 acquisitions）」，但那是脚本统计 bug——当时 `ACQ_BEFORE` 只读了跟随者 `metrics_a_before.prom`（本来就没有该 counter），`ACQ_AFTER` 却加了两实例；README.md:255 与 SKELETON.md:763 已更正为「Scheduler 未发生选主切换」，脚本 [03-etcd-raft-leader-failure.sh:150-153](../hack/drills/03-etcd-raft-leader-failure.sh) 也已修复（`ACQ_BEFORE` 现在同时汇总两实例）；`metrics_b_before.prom` 与 `metrics_b_after.prom` 都是 `leader=1`、`acquired=1`，日志里只有故障前 07:45:53 的一次 `acquired leadership`。

**追问与加分点**：① 为什么 kill etcd 节点没触发 Scheduler 切主？——租约续期走的是存活节点（多数派可写），3s TTL 未丢；② 如果客户端只配一个 endpoint？——连到被杀节点时请求失败，需要配置全部 endpoint 才能切换；③ 如果挂 2 个节点？——（推演，未演练）失去多数派，无法续约/写入，租约到期后 Leader 退位、Worker 失租，控制面暂停直到恢复；API 只依赖 PG，仍可能可读写；④ 为什么「2.719s 控制面恢复」不代表宕机 2.7s？——脚本先等新 Raft Leader 再首次检查，一查就通过。

**陷阱**：不要引用「演练 03 发生了 Scheduler 选主切换」——证据不支持；不要以为 3 节点 etcd 能挂 2 个。

### [P1] Q20. etcd 整体不可用，系统会怎样？

**一句话回答**：控制面进入「无法续约/无法选主」状态，所有依赖 Leader 的工作暂停，但 PostgreSQL 里的状态不丢；etcd 恢复后自动重新 Campaign；Scheduler 进程与 API 仍在，因为 API 只依赖 PG（这也暴露了 `/readyz` 只检查 PG 的缺口）。

**展开**：（推演 + 代码依据；仓库没有 etcd 整体不可用的演练，演练 03 只杀 1/3 节点）启动时：`clientv3.New` 是懒连接，没有 etcd 阻塞检查，`NewSession` 失败日志 `etcd session failed; retrying` 每 1s 重试（[election.go:59-68](../internal/election/election.go)）。运行中：KeepAlive 失败或 key Watch 异常 → 取消 `termCtx` → 四循环退出 → `runTerm` 返回 → `Resign`（2s 超时，失败忽略）→ `sess.Close` → 立即重新竞选，失败则每 1s 重试；期间不再物化/派发/回收。Worker：`sess.Done()` 让 `registerOnce` 返回 `etcd lease lost`，`tick_worker_lease_keepalive_failures_total` +1，每 500ms 重试注册（[registrar.go:60-74](../internal/worker/registrar.go)、[registrar.go:98-105](../internal/worker/registrar.go)）；gRPC 服务仍在，但没人派新任务。API：`/readyz` 只 `Ping` PostgreSQL（[api.go:343-351](../internal/api/api.go)），etcd 挂了仍返回 200——K8s 上必须另设 etcd 告警（已有 `NoLeader`/`LeaderFlapping`/`WorkerNotRegistered` 等规则）。恢复后：新 session + Campaign + 轮询间隔内恢复调度；cron 错过的触发按 misfire skip 处理；在途 attempt 由 deadline 回收。

**追问与加分点**：① etcd 恢复后多久恢复调度？——新 session 当选 + 至多一个物化/派发轮询间隔；Worker 需重新注册（≤500ms 重试周期）；② etcd 不可用时还能创建任务吗？——API 写 PG 可以成功，只是不会执行；恢复后 once 立即物化，cron 从 `now` 重算；③ 如何降低风险？——etcd 3/5 节点跨可用区、合理 TTL、监控 `tick_scheduler_leader` 缺失、`NoLeader` 告警；④ 想做到 etcd 故障时租约不误丢，需要更精细的时钟/TTL 权衡。

**陷阱**：不要把「etcd 整体不可用」和「挂一个节点」混为一谈；不要假设 etcd 挂了 API 也挂。

### [P1] Q21. PostgreSQL 主从切换期间系统表现如何？

**一句话回答**：演练 04 开启同步流复制后停主库、手工 `pg_promote` 提升备库；应用侧靠多主机 DSN 的 `target_session_attrs=read-write` 自动连到新主，切换耗时 8.313s，停机后 10.131s 恢复产出成功执行，失败 0，且不变量全 0。

**展开**：准备：`ALTER SYSTEM SET synchronous_commit='on'`、`synchronous_standby_names='*'`，确认 `pg_stat_replication.sync_state=sync`（[replication_before.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/replication_before.txt)）；创建一个 `@every 1s`、`Idempotency-Key: drill-04` 的 cron。故障：`docker stop -t 5 postgres-primary`（优雅停库最多等 5s）→ `pg_promote(wait => true)`。停机窗口内 Scheduler 记了 45 条 WARN（`57P01`/`57P03`、connection refused、`ValidateConnect failed: read only connection`、`dial error: timeout`），组件靠每轮重试不崩溃；备库提升后自动连上新主。数据：故障时刻 total=6 succeeded=6 failed=0；停机后 8 条、再 12/12 成功（07:46:55 快照），failed=0；Scheduler 全程未切主（etcd 未受影响）。错过的 `@every 1s` 触发按 misfire skip 只补出 `scheduled_at` 07:46:43 与 07:46:50 两条（[sql_executions.txt:7-8](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_executions.txt)）。边界：切换是**脚本手工提升**（没有 Patroni 等自动 failover）；K8s base 的 Secret 已于 2026-12-28 修正为多主机 + `target_session_attrs=read-write` + `connect_timeout=3` 的占位（[secret.yaml:12](../deploy/kustomize/base/secret.yaml)），但仍是 `CHANGE_ME` 占位、未在真实集群验证，生产必须替换；「生产是同步复制」是运维承诺不是代码保证；若异步复制，已提交结果可能在切主后丢失（推断）。

**追问与加分点**：① 8.313s 包含什么？——从 `T_STOP`（执行 `docker stop` 前）到轮询到 `pg_is_in_recovery()='f'`，含 `stop -t 5` 的 5s 优雅停库、docker exec 与 0.1s 轮询；备库日志 `received promote request` 到 `ready to accept connections` 约 0.986s；② 为什么 failed=0？——这次是在 `synchronous_commit=on`、`synchronous_standby_names='*'` 且确认 `sync_state=sync` 之后才停主库并手工提升同步备库，已提交的 6 条都在备库；同时故障瞬间 `pending/running=0`（停机前最后一条已成功），没有在途 attempt 被中断。若同步备库不可用、配置被改或提升的是异步备库，已提交数据可能丢失（推断）；③ 应用侧怎么「自动」切？——pgx 多主机 DSN + `target_session_attrs=read-write` 拒绝只读备库 + `connect_timeout=3` 避免卡在死主机；④ 为什么加 `connect_timeout=3`（Q39）。

**陷阱**：不要说「系统自动完成主从切换」（DB 提升是手工的）；不要说 12/12 是最终总数；不要说 K8s 清单已具备该能力。

### [P1] Q22. 1.060s 的接管时间由什么构成？

**一句话回答**：1.060s 是演练脚本从「执行 `etcdctl del` 之前」到「轮询到 `scheduler-b` 的 `tick_scheduler_leader==1`」的墙钟时间，包含 docker exec 延迟、etcd 删除、Watch 事件、旧 Leader 退出、新 Leader 竞选和 50ms 轮询；同一次运行的调度器日志显示从 key lost 到新 Leader acquired 约 8ms。

**展开**：证据时间线：`scheduler-a` 07:44:16.775324 `leader key lost; canceling term` → 07:44:16.775551 `all four loops exited`（约 0.2ms 内；`stream closed before result ... context canceled` 在 07:44:16.775500）→ `scheduler-b` 07:44:16.783375 `acquired leadership`（term_rev=5），间隔约 8ms；脚本记录 07:44:16.890 `deleted leader key`、07:44:17.475 `new leader scheduler-b acquired ... in 1.060s`（[timeline.log](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/timeline.log)、[scheduler_logs.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/scheduler_logs.txt)）。为什么这么快：`scheduler-b` 早已以候选身份在 `Campaign` 等待，删掉 Leader key 后它立刻当选；旧 Leader 靠 key Watch 立即感知，不需要等 3s 租约到期。构成大致是：`docker exec` 启动与返回 + etcd 删除/事件 + 旧 Leader `onLeader` 返回 + `Resign`/`Close` + 新 Leader 记录指标 + 50ms 轮询粒度。

**追问与加分点**：① 什么情况接管会变慢？——没有 Watch 就要等 TTL 到期；旧循环有慢操作要等 `wg.Wait`；etcd 内部 Raft 选举（Q19）；② 测试里怎么断言？——`TestElectionFailoverCancelsTerm` 断言 takeover < 3s（[election_test.go:105-107](../test/integration/election_test.go)），`TestSchedulerFailover` 断言 < 4s（[e2e_test.go:468-471](../test/integration/e2e_test.go)），仓库没有硬编码 8ms 的断言；③ 为什么演练把 TTL 设为 3s 而不是默认 10s？——缩短「必须等 TTL」的异常场景（比如旧 Leader 进程直接挂掉）。

**陷阱**：不要把 1.060s 与 8ms 当同一个指标引用；不要用 1.060s 说成「系统切换延迟 1 秒」而不交代测量口径。

### [P0] Q23. Scheduler 挂了，正在执行的任务怎么办？

**一句话回答**：Worker 是独立进程，回调继续跑或随流断开被取消；数据库里的 attempt 停在 `running`，到 `exec_deadline` 由新 Leader 的回收器判 `exec_timeout`、按退避重试，新 attempt 使用新的 `fence_token`（演练 01 为 1→2）派给注册表里仍存活的 Worker；旧 attempt 的结果即使回来也写不进去。

**展开**：三种情况：① 已 Ack、在执行：流随 Scheduler 消失而断开 → Worker 的 `stream.Context()` 被取消 → HTTP 请求取消（可能记 `network_error`，但发不回 Result）；attempt 留在 `running`，到 `exec_deadline` 回收（[reclaim.go:30-31](../internal/store/postgres/reclaim.go)、[reclaim.go:47-63](../internal/store/postgres/reclaim.go)）→ `attempt.exec_timeout` + `execution.retry_scheduled`；② 未 Ack：attempt 停在 `pending_ack`，到 `ack_deadline`（默认 5s，演练 2s）回收为 `ack_timeout` 再重试；③ 所有 Scheduler 都挂：直到有 Leader 恢复才会回收，期间只是延迟。演练 01 就是情况 ①：`timeout_ms=24s`，ACK 后约 4.66s 旧 Leader 失主；新 Leader 在 `exec_deadline`（07:44:36.1157）后 70ms 回收（07:44:36.186，ACK 后 24.070s），重试的 attempt 2 `fence_token=2` 成功。代价：如果下游已经收到并处理了第一次请求（取消是尽力而为），重试会造成副作用重复——at-least-once，需业务幂等（Q24）。

**追问与加分点**：① 回调已成功但结果没写进库呢？——同 ①：超时后重试，业务需幂等；② 为什么不让 Worker 直接写 DB？——集中状态机便于约束与审计，Worker 不需要 DB 凭据；③ 最大等待多久？——没有固定的 1s 上界：过期后要等回收器下一次 tick（默认 `TICK_RECOVERY_INTERVAL=1s`，演练 200ms）扫到；`Reclaimer.Run` 每个 tick 只调用一次 `ReclaimOnce`，每次一条 `LIMIT RecoveryBatch`（默认 100）的回收 SQL（[reclaimer.go:40-61](../internal/reclaimer/reclaimer.go)、[config.go:58-59](../internal/config/config.go)），若同时有 N 条过期，后面的批要等约 `ceil(N / RecoveryBatch)` 个 tick；ticker 在 SQL 慢时还可能丢 tick，DB 慢会进一步延长。空队列或过期条数不超过 batch 且 DB 正常时，单个 attempt 通常在过期后的第一个 tick 内被回收（延迟约 `[0, recovery_interval)`）；④ 如果重试时注册表里还没有其他 Worker？——`ClaimForDispatch` 返回 `ErrNoWorker`，不认领，等下一轮。

**陷阱**：不要说「Worker 会被可靠通知取消，所以不会重复」；也不要把单次 attempt 超时直接说成「任务失败」——若 `attempt_count < max_attempts` execution 会按退避重试，达到 `max_attempts` 才会进入终态 `failed`。

## D. 调度语义与正确性

**这个模块面试官在考什么**：你对「至少一次 / 恰好一次」、幂等、并发竞态、边界时间的理解深度；会不会把约束和状态机讲成口号；代码是不是真读过。

### [P0] Q24. at-least-once 是什么？为什么做不到 exactly-once？业务上怎么配合？

**一句话回答**：at-least-once（至少一次）是投递/尝试语义，不保证最终成功：在系统可用且未耗尽 `max_attempts` 的前提下，已经物化落库的 execution 至少会被尝试执行一次，失败、超时或结果不确定时可能再次执行；用尽 `max_attempts` 后会进入终态 `failed`，cron 错过的触发按 misfire=skip 不补跑。exactly-once（恰好一次）在「数据库 + 外部 HTTP 回调」之间做不到，因为数据库事务覆盖不了外部服务的副作用——本系统只保证「同一 execution 至多一个活跃 attempt、同一次计划时刻只物化一次、attempt 离开活跃态后的迟到结果写不进去」，业务要靠回调幂等来兜底。

**展开**：典型重复窗口（代码依据见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) 与事实审计）：① Worker 已执行回调但进程被杀、没回 Result（演练 02）；② Leader 在 Ack 后、结果落库前失主/崩溃（演练 01）；③ ACK 超时被误判，但 Worker 其实还在执行；④ 结果落库时 DB 故障，attempt 留 `running` 被超时回收重试；⑤ 回调在 Worker 侧超时，下游其实已处理（Worker 返回 `timeout`，execution 重试）；⑥ 异步复制下切主丢失已提交结果（推断）。为什么做不到 exactly-once：外部 HTTP 请求没有参与本地事务，任何「先做再记账」或「先记账再做」在崩溃点都有不确定窗口；两阶段提交跨 HTTP 也不现实。业务配合：下游用唯一键/UPSERT/状态机做幂等（例如把 `schedule_id + scheduled_at` 或业务单号写进回调 body/header）；注意当前协议不会自动把 `execution_id` 放进回调（[worker.proto:15](../api/proto/tick/v1/worker.proto) 注释说仅用于日志/审计，Worker 只发用户配置的 headers/body，[worker.go:82-84](../internal/worker/worker.go)）。

**追问与加分点**：① 怎么降低重复概率？——`ack_timeout`/`timeout_ms` 别设过小、`timeout_ms` 要大于「租约 TTL + Watch 传播」（Q38）、数据库同步复制（配置正确时降低切主丢已提交结果的风险）、及时回收；但都是降低概率不是消除；② 如果一定要 exactly-once？——不可能端到端；只能把副作用做成幂等，或让副作用本身在支持事务的系统内完成；③ 监控上怎么发现重复？——`tick_scheduler_stale_results_total`（被写库守卫拒绝的迟到 ACK/结果）、`tick_scheduler_materialize_duplicates_total`、审计事件按 fence 看尝试链。

**陷阱**：绝对不要说「我们做到了 exactly-once」；也不要说「有 `fence_token` 就不会重复执行」——attempt 标识 + 状态条件只拦「attempt 已离开活跃态」之后的迟到结果，不阻止第二次回调。

### [P0] Q25. 物化幂等怎么做？

**一句话回答**：三层——单写者（选主）+ 行锁（`FOR UPDATE SKIP LOCKED` 领到期 schedule）+ 唯一约束（`UNIQUE (schedule_id, scheduled_at)` 与 `executions_idem_key_uq`，插入用 `ON CONFLICT DO NOTHING`）；重复插入被静默吞掉并计入 `Duplicates`，作为告警信号。

**展开**：物化事务内：先 `SELECT ... WHERE status='active' AND next_run_at <= $1 ... FOR UPDATE SKIP LOCKED`（[materialize.go:41-46](../internal/store/postgres/materialize.go)）；逐条 `plan` 后先 `UPDATE schedules SET next_run_at=$2, status=$3`，再 `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key) VALUES ($1,$2,'pending',$3,$4) ON CONFLICT DO NOTHING`（[materialize.go:73-99](../internal/store/postgres/materialize.go)）；影响 1 行计 `Created`，否则计 `Duplicates`。并发下：多个 materializer goroutine 靠 `SKIP LOCKED` 拿不同行；若新旧 Leader 短暂重叠或重试，唯一索引与 `ON CONFLICT` 兜底，不会出现两条 execution；`UPDATE` 在 `INSERT` 前也没问题——同一个事务要么都提交要么都回滚，冲突的 `INSERT` 不报错（只是不插入），事务仍提交，`schedule` 照常前进不会卡死。证据：`TestMaterializeConsistencyAndIdempotency` 4 并发 × 1000 条得 `Claimed=Created=1000, Duplicates=0`（[store_test.go:47-101](../test/integration/store_test.go)）；压测 50,000 条 `duplicate_groups=0`、`duplicates_metric=0`（[local.json](../hack/bench/results/local.json)）；告警规则有 `DuplicateMaterialization`。

**追问与加分点**：① `Duplicates` 什么时候会 >0？——异常路径：手工回拨时间、人工重放、once 的 key 已存在、或「语法合法但永不触发」的 cron（推断，见 Q32）；② `ON CONFLICT DO NOTHING` 不指定冲突目标会怎样？——覆盖该表所有唯一约束（`(schedule_id, scheduled_at)` 和 `executions_idem_key_uq`）；③ 为什么说唯一索引是「最后防线」？——单写者与 SKIP LOCKED 是常态化防护，唯一索引防的是重叠/重试/人工操作。

**陷阱**：不要说「没有重复是因为只有一个 Leader」；不要漏掉唯一索引与 `ON CONFLICT` 这层。

### [P1] Q26. cron 带 Idempotency-Key 的 bug 是怎么回事？怎么修的？

**一句话回答**：`executions` 上的 `executions_idem_key_uq` 是全局唯一部分索引；最初 cron 每次触发都把 schedule 的 `Idempotency-Key` 继承到 execution，第二次起全都撞唯一键被 `ON CONFLICT DO NOTHING` 静默吞掉，cron 实际只会触发一次；修复是只有 `once` 任务把 key 透传到 execution，cron 每次触发各自独立。

**展开**：缺陷由演练 04 暴露：演练创建 cron 时带了 `Idempotency-Key: drill-04`，cron 需要每秒产生新 execution。修复前：第一次触发写入 `executions.idempotency_key='drill-04'`，此后每次触发都因 `executions_idem_key_uq` 冲突而 0 行，`Duplicates` 增长。修复代码（[materialize.go:78-87](../internal/store/postgres/materialize.go)）：

```go
// internal/store/postgres/materialize.go:84-87
var keyArg any
if sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil {
    keyArg = *sc.IdempotencyKey
}
```

回归测试：给 cron schedule 手动写入 `idempotency_key='cron-idem-key'`，连续两轮物化断言每轮 `claimed=1 created=1 duplicates=0`，最终该 schedule 有 2 条 executions（[store_test.go:162-190](../test/integration/store_test.go)）；演练 04 中该 cron（`idempotency_key=drill-04`）在修复后持续产出：到证据采集时 `sql_audit_events.txt` 末条 execution_id 为 44（68 行审计 = 17 个 execution_id × 4 种事件），`sql_executions.txt` 快照 13 条、07:46:55 摘要 total 6→12 / succeeded 6→12 / failed 0，`metrics_leader_after.prom` 显示 created 18 / succeeded 18，可见 execution 全部 succeeded。语义上：schedule 创建层的幂等（`schedules_idem_key_uq` + `ON CONFLICT`，[schedules.go:94-117](../internal/store/postgres/schedules.go)）对 once 和 cron 都生效；但「每次触发的 execution」只对 once 继承 key——once 只有一个 execution，key 相当于 execution 级幂等；cron 每次触发是不同 execution，由 `(schedule_id, scheduled_at)` 天然唯一。

**追问与加分点**：① 为什么保留 `executions_idem_key_uq`？——once 重放/重复物化时不产生第二条 execution；② cron 的业务幂等怎么办？——用 `scheduled_at`（计划触发时刻）作为业务幂等键，或下游自建唯一键；③ 还能找出类似边界吗？——同 key 不同 body 会静默返回旧 schedule（不比对请求指纹，[e2e_test.go:168-179](../test/integration/e2e_test.go) 还专门验证了这一点），是当前已知简化；④ 修复前的失败日志没有保留在仓库里，证据是当前代码 + 回归测试 + 演练 04 中该 cron 持续产出（execution_id 到 44、可见执行全部成功）。

**陷阱**：不要说「把 execution 的唯一索引删了」；也不要说「cron 的 Idempotency-Key 失效了」——它在创建 schedule 这一层仍有效。

### [P0] Q27. fence_token 的原理是什么？为什么用 IDENTITY 生成？迟到结果如何被拒？

**一句话回答**：`fence_token` 是 attempts 表 `BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY`，本质是 **attempt 的唯一标识**；认领插入 `pending_ack` attempt 时由数据库生成并 `RETURNING`，Dispatcher 自己持有并在 ACK / 结果写库时使用（Worker 只在 Ack/Result 里回显，调度器不校验回传值）；ACK 和结果写入都带 `WHERE fence_token=$1 AND status=<活跃状态>`，attempt 被回收或被新 attempt 取代后，迟到结果命中 0 行，返回 `Applied=false` 并计入 `stale_results_total`。它不是经典 fencing token（由资源端比较 `token > last_token`），也不栅栏外部 HTTP 副作用。

**展开**：生成：[dispatch.go:106-110](../internal/store/postgres/dispatch.go) 的 `INSERT ... VALUES (...,'pending_ack',...) RETURNING fence_token`。守卫：

```sql
-- internal/store/postgres/result.go:57-60（节选）
UPDATE attempts
   SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
 WHERE fence_token = $1 AND status = 'running'
RETURNING execution_id, attempt_no, worker_id
```

`MarkAcked` 同理是 `WHERE fence_token = $1 AND status = 'pending_ack'`（[dispatch.go:156-160](../internal/store/postgres/dispatch.go)）。命中 0 行 → `pgx.ErrNoRows` → 返回 `false`/`Applied=false`，不写任何审计（[result.go:63-66](../internal/store/postgres/result.go)、[dispatch.go:161-165](../internal/store/postgres/dispatch.go)）；Dispatcher 分别记 `StaleResults.Inc()` 并打日志 `ack fenced out` / `stale result rejected by fencing guard`（[dispatcher.go:223-227](../internal/dispatcher/dispatcher.go)、[dispatcher.go:254-257](../internal/dispatcher/dispatcher.go)）。为什么用 IDENTITY：由数据库序列生成，不依赖应用时钟/内存计数器，重启和多实例下仍由同一序列分配、单库内通常递增（允许跳号；跨库不可比，异步复制切主是否回退未演练，见④）；与主键合一（attempt 的唯一标识），`GENERATED ALWAYS` 不允许应用手写。它是全局序列、不是每个 execution 各自计数；测试验证相邻插入递增（[store_test.go:258-266](../test/integration/store_test.go)），演练 01 attempt 1→2 为 `fence_token` 1→2。

**追问与加分点**：① 是「比较大小，小的拒绝」吗？——不是。旧 attempt 的结果只带旧 token；旧 attempt 被回收后状态已是 `exec_timeout`，即使 token 相等 `UPDATE` 也不命中；新 attempt 是另一个 token，旧 token 同样不命中。SQL 里没有 `fence_token > $1` 的判断；② 为什么不用时间戳/UUID？——时钟可能回拨、不保证单调、UUID 不可排序；③ Worker 回传的 `Result.fence_token` 校验了吗？——没有，Dispatcher 只用自己的本地 token（Ack 帧的 token 也不比对），真正的写入守卫是 SQL 里的 `WHERE fence_token=$1 AND status=...`；④ 跨主从切换还单调吗？——演练 04 开了同步复制，已提交的 token 不随切主回退；若是异步复制，序列可能回退（推断），不要声称任何情况下绝对单调；⑤ Worker 会按 fence 取消旧回调吗？——不会，attempt 标识 + 状态条件只在数据库写路径生效，旧回调靠流断开/ctx 取消终止（尽力而为）。

**陷阱**：不要把 `fence_token` 说成「保证回调只执行一次」或经典 fencing token（会去比较大小）；不要漏掉 `AND status='running'` 这个条件；不要说所有重试都严格「更大 token 的栅栏比较」。

### [P0] Q28. 为什么回收要做成一条 CTE？为什么比「先查后改」好？

**一句话回答**：回收要在一个原子操作里完成「分类超时 → 关 attempt → 决定重试/终结 → 算退避 → 写两条审计」；一条数据修改 CTE（Common Table Expression，公用表表达式）语句在单个事务里一次往返做完，中间状态对外不可见，任何失败整体回滚，避免先查后改之间的并发窗口和多次往返。

**展开**：四段 CTE（[reclaim.go:26-78](../internal/store/postgres/reclaim.go)）：`expired` 选出 `pending_ack` 过 `ack_deadline` 或 `running` 过 `exec_deadline` 的 attempt（`ORDER BY fence_token LIMIT $1 FOR UPDATE SKIP LOCKED`）；`closed_attempts` 把 attempt 改为 `ack_timeout`/`exec_timeout`、写 `finished_at`/`error_code`（`exec_timeout` 还算 `duration_ms = now - ack_at`）；`decided` 更新 execution：`attempt_count >= max_attempts` 则 `failed`（`next_attempt_at=NULL`、`finished_at=now()`），否则 `pending` 并按 `min(max, base·2^(attempt_count-1)) × (0.5+random()×0.5)` 算 `next_attempt_at`，守卫 `AND x.status='running'`；`audited` 用 `CROSS JOIN LATERAL (VALUES ...)` 为每条回收写 **2 条**审计：`attempt.<timeout_kind>` 与 `execution.retry_scheduled`/`execution.failed`。对比「先 SELECT 再在应用里循环 UPDATE」：① 多次往返、多段代码；② 若中间失败/崩溃，可能出现 attempt 已关、execution 仍 `running` 的撕裂状态（违反不变量 3），要靠下一轮修复；③ 需要显式长事务和行锁；④ 并发回收者可能重复处理。单条语句由 PostgreSQL 保证原子性（修改型 CTE 即使未被主查询引用也会执行，`audited` 即如此）。代价：SQL 复杂、难读；退避公式在 Go 与 SQL 两处维护（靠单测与集成测试对齐）；`attempt_no` 在审计里取 `execution.attempt_count` 而非 `attempt_no` 列（正常相等）。

**追问与加分点**：① 怎么保证并发回收不重复？——`SKIP LOCKED` + `closed_attempts` 按已锁定的 `fence_token` 更新 + `decided` 的 `x.status='running'`；集成测试连续两次调用第二次全 0（[store_test.go:418-421](../test/integration/store_test.go)）；② 为什么写两条审计？——一条记 attempt 终态、一条记 execution 的去向（重试还是失败），不变量 SQL 第 4 条要求每个终态 attempt 都有对应审计；③ `ack_timeout` 的 `duration_ms` 是什么？——NULL（CASE 无 ELSE），因为它没有 `ack_at`；④ 测试覆盖：`TestReclaimCTE`（ack 超时重试、exec 超时终结或重试、退避、审计）、`TestReclaimExhaustedImmediately`（`max_attempts=1` 首次超时即终结）。

**陷阱**：不要说这里「用 Go 事务包了多条 SQL」（就是一条 SQL）；不要把退避计算说成两边都在 Go 里（回收路径 base 与 jitter 全在 SQL）。

### [P0] Q29. ACK 超时与结果到达竞争时会怎样？

**一句话回答**：派发时写入 `ack_deadline = dispatched_at + ack_timeout`（默认 5s，演练 2s）；若回收先到，attempt 被标 `ack_timeout`、execution 回 `pending` 并退避重派；之后才到的 ACK 让 `MarkAcked` 的 `WHERE ... status='pending_ack'` 命中 0 行，返回 `applied=false`，Dispatcher 记 `stale_results_total` 并取消流；如果 ACK 先提交把 attempt 改成 `running`，回收就不会再选中它，之后由 `exec_deadline` 决定是否 `exec_timeout`。

**展开**：Worker 收到请求先发 Ack 再执行回调（[worker.go:141](../internal/worker/worker.go)），所以 `ack_timeout` 反映的是派发/网络/调度延迟，不是回调耗时。Dispatcher 收到首帧后 `MarkAcked`（[dispatch.go:156-172](../internal/store/postgres/dispatch.go)）：命中 → `pending_ack → running`，`ack_at = time.Now()`（Leader 收到 Ack 的时刻），`exec_deadline = ack_at + timeout_ms`；0 行（[dispatcher.go:223-227](../internal/dispatcher/dispatcher.go)）→ `StaleResults.Inc()`、日志 `ack fenced out: attempt already reclaimed`、`return`，由 `defer cancel()` 关闭 `callCtx` → gRPC 流取消 → Worker 的 HTTP 请求 ctx 取消；但下游可能已经开始处理，取消是尽力而为，因此仍有重复窗口（Q24）。竞态里两边都先碰 attempts 行：回收的 `expired` 用 `FOR UPDATE SKIP LOCKED` 锁行并改成 `ack_timeout`，`MarkAcked` 的 `UPDATE` 要么先拿锁成功、要么被回收提交后重判 `status='pending_ack'` 不成立。结果到达同理：结果在 `exec_deadline` 之后、回收扫描之前先锁到行，仍可能被接受（Q30）。

**追问与加分点**：① `ack_timeout` 设多少合适？——要覆盖调度、建立连接、Worker 收到请求与回 Ack 的 RTT（往返时延）；太小会把正常派发误判成 `ack_timeout` 造成重复，默认 5s、演练 2s；② 为什么用两个 deadline？——「没收到」与「收到没做完」分开定位和重试（Q35）；③ Ack 发出但 `MarkAcked` 写库失败？——attempt 留 `pending_ack`，到 `ack_deadline` 回收为 `ack_timeout` 重试；④ 为什么 `MarkAcked` 用 `ctx` 而不是 `callCtx`？——`MarkAcked` 用任期上下文 `ctx`（[dispatcher.go:218](../internal/dispatcher/dispatcher.go)），不受单次 RPC 客户端超时影响。

**陷阱**：不要把 `ack_timeout` 和 `timeout_ms` 混为一谈；不要说 `ack_timeout` 的 attempt「一定没执行」。

### [P0] Q30. 回收（reclaim）与结果写入（ApplyResult）并发，谁赢？

**一句话回答**：两者都先锁 attempts 行，谁先拿到行锁谁赢：结果先提交则回收的 `expired` 因 `SKIP LOCKED` 跳过或不再满足 `status='running'`；回收先提交把 attempt 改成 `exec_timeout` 后，结果的 `UPDATE ... WHERE fence_token=$1 AND status='running'` 重判命中 0 行，返回 `Applied=false`；两边加锁顺序一致（都是 attempts → executions），不会因彼此的锁顺序形成环形等待（PostgreSQL 仍可能因其他并发报 `40P01`，由应用循环重试）；而且 `exec_deadline` 不是硬截止——结果只要在回收之前先拿到行锁，即使晚于 deadline 仍会被接受。

**展开**：`ApplyResult`：先 `UPDATE attempts ... WHERE fence_token=$1 AND status='running'`（拿到 attempt 行锁）→ `SELECT ... FROM executions ... WHERE e.id=$1 FOR UPDATE OF e`（锁 execution）→ 更新 execution 与写审计（[result.go:57-78](../internal/store/postgres/result.go)、[result.go:89-147](../internal/store/postgres/result.go)）。回收：`expired` 的 `SELECT ... FOR UPDATE SKIP LOCKED` 锁 attempt → `closed_attempts` 更新 attempt → `decided` 更新 execution（`AND x.status='running'`）（[reclaim.go:26-63](../internal/store/postgres/reclaim.go)）。PostgreSQL 默认的 READ COMMITTED（读已提交）隔离级别下：被阻塞的 `UPDATE` 在拿到锁后会重新评估 `WHERE`。若结果先提交：attempt 已是 `succeeded`/`failed`，回收这一轮看不到它（条件不满足），并发时 `expired` 的 `SKIP LOCKED` 也会跳过被锁的行，`decided` 的 `x.status='running'` 再挡一层；若回收先提交：结果的 `UPDATE` 0 行 → `Applied=false` → Dispatcher 记 `stale_results_total`（[dispatcher.go:254-257](../internal/dispatcher/dispatcher.go)），不会再去改 execution。诚实说明：仓库的 `store_test.go` 是串行构造状态，没有「真正并发交错」的专项测试；这个结论由 SQL、加锁顺序与 PostgreSQL 语义推出，并由不变量 SQL 在演练后整体校验。

**追问与加分点**：① 会不会「attempt 已 `exec_timeout`，execution 却被结果改成 `succeeded`」？——不会，结果第一步 0 行就直接 return；② 为什么 `FOR UPDATE OF e` 只锁 execution 不锁 schedule？——减少锁范围，schedule 只读重试参数；③ deadline 后仍接受结果算 bug 吗？——语义边界：deadline 是回收扫描线，要做硬截止可在 `ApplyResult` 加 `now() <= exec_deadline` 条件，当前没有；④ 两个回收者并发？——`SKIP LOCKED` + `x.status='running'` 保证同一 execution 只被决定一次。

**陷阱**：不要说「过了 `exec_deadline` 结果就一定被拒」；不要声称这个竞态有专门的并发测试；也不要说「绝对不会死锁」——只能说这两条路径锁顺序一致，不会因彼此形成环形等待。

### [P0] Q31. 重试次数与退避公式怎么算？Equal Jitter 的作用是什么？

**一句话回答**：`max_attempts` 含首次（API 允许 1–100，默认 3）；失败且 `attempt_count < max_attempts` 时 execution 回到 `pending`，`next_attempt_at = now() + min(max_ms, base_ms × 2^(attempt_count-1)) × (0.5 + random()×0.5)` 毫秒（默认 base 1000、max 60000）；Equal Jitter（等抖动）把等待均匀落在 `[base/2, base)`，保留指数增长、同时打散重试，避免大量任务在下游恢复瞬间同时重试造成惊群。

**展开**：`attempt_count` 是刚失败那次尝试的序号（1-based，等于 `attempt_no`）：第 1 次失败后指数为 0、等 `[base/2, base)`；第 2 次失败等 `[base, 2·base)`；直到封顶 `max_ms`；达到 `max_attempts` 后置 `failed`（终态）。两条失败路径公式一致：结果路径先用 Go `backoff.BaseDelay` 算未抖动的 base（[result.go:109](../internal/store/postgres/result.go)），再由 SQL `random()` 加抖动（[result.go:111-115](../internal/store/postgres/result.go)）；回收路径 base 与 jitter 全在 SQL（[reclaim.go:50-53](../internal/store/postgres/reclaim.go)、[reclaim.go:62](../internal/store/postgres/reclaim.go)）。Go 的 `EqualJitter`/`Delay` 只有单测在用（[backoff.go:37-44](../internal/backoff/backoff.go)）。证据：`backoff_test` 验证 `BaseDelay` attempt 1..5 → 100/200/400/800/1000ms，抖动测试断言 `Delay` ∈ `[base/2, base]`（并显式测了 `r=1` 的边界），生产里 `rand.Float64()` 与 SQL `random()` 取值 `[0,1)`，所以实际延迟落在半开区间 `[base/2, base)`；演练 01 base=500，回收审计 07:44:36.186 到 `next_attempt_at` 07:44:36.5827 约 397ms ∈ `[250,500)`；演练 02 base=300，约 164ms ∈ `[150,300)`。为什么 Equal Jitter：无抖动 → 同一时刻批量失败的任务在同一时刻一起重试（惊群）；Full Jitter 取 `[0, base]` 打散更好但可能几乎立刻重试；Equal 保留 `base/2` 下界与指数退避，又让重试散开。已知边界：只按次数退避、不区分错误类型（4xx 与 5xx 一视同仁，README §11 承认）；`backoff.base_ms/max_ms` 无上限校验（溢出风险）。

**追问与加分点**：① 第 n 次重试前的等待怎么和公式对上？——第 1 次失败（`attempt_count=1`）就对应「第 1 次重试前」，用 `base×2^0`；② 为什么 jitter 在 SQL 里算？——`next_attempt_at` 与审计里的值由一条语句生成，避免传回 Go 再算导致不一致；③ 退避和 `reclaim` 两条路径的一致性的保证？——同一公式 + 审计里带 `base_delay_ms` + 集成测试；④ 重试耗尽后呢？——`execution.status='failed'`，无死信表、无重放 API。

**陷阱**：别把 `attempt_count` 说成「已重试次数」（它含首次）；别说 `EqualJitter` 函数在生产被调用。

### [P0] Q32. misfire 策略是什么？停机一小时后恢复会补跑 60 次吗？

**一句话回答**：默认的 misfire（错过触发）策略是 skip：cron 到期的 schedule 被物化时用当时的 `now` 重新计算下一次触发时间，本次只生成 1 条 execution 且 `scheduled_at` 保留旧的到期时刻，中间错过的触发全部跳过、不补跑；once 任务迟到也会被物化一次并立即执行。

**展开**：`Plan`（[materializer.go:43-70](../internal/materializer/materializer.go)）：once → `scheduled_at = run_at`、`next_run_at = NULL`、`status = completed`；cron → `next = NextCron(expr, tz, now)`（`now` 是物化开始时刻），`scheduled_at = 旧 next_run_at`，`next_run_at = next`，`status = active`。单测 `TestPlanCronSkipsMissedOccurrences`（[plan_test.go:55-69](../internal/materializer/plan_test.go)）。演练 04 证据：停机窗口 07:46:42.9–07:46:50.4，`@every 1s` 只物化出 `scheduled_at` 07:46:43（`created_at` 07:46:51.000）与 07:46:50（`created_at` 07:46:51.058），07:46:44–49 被跳过，下一个 tick 07:46:51 也被跳过（07:46:52 起连续，[sql_executions.txt:7-10](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_executions.txt)）。为什么 skip：停机 1 小时的 1 秒任务如果全补就是 3600 次突发，必然打垮下游与数据库（惊群）；且按 `now` 重算让推进是 O(1)、不会陷入追赶循环；`UPDATE schedules` 与 `INSERT executions` 同事务，即使插入因唯一键被吞，`schedule` 仍然前进，不会卡在同一时刻。

**追问与加分点**：① 业务需要每个周期都跑怎么办？——只能改策略（如 fire-all + 上限/合并，当前未实现）；当前可考虑用多个任务或外部补偿；② 为什么 `scheduled_at` 是旧值而 `created_at` 是新值？——前者是「计划应该触发的时间」，后者是实际物化时间，便于下游识别延误；③ 边界：语法合法但永不触发的 cron（如 `0 0 30 2 *`）会怎样？——按 robfig/cron v3 行为 `Next` 搜约 5 年无果返回零值（推断，需复核库源码），API 不拒绝，`next_run_at` 可能变成公元 1 年而反复到期冲突、`Duplicates` 增长；应在创建时校验 `Next` 非零。

**陷阱**：不要说「漏掉的会补发」；不要把 `scheduled_at` 与 `created_at` 混着讲。

### [P1] Q33. 时区和夏令时（DST）怎么处理？

**一句话回答**：`timezone` 是 IANA 时区名（IANA 维护的时区数据库中的名字，默认 UTC），创建时用 `time.LoadLocation` 校验，二进制内嵌 `time/tzdata`；`NextCron` 把基准时间转到目标时区再用 robfig/cron 计算，cron 字段按当地墙上时间解释——所以 DST（Daylight Saving Time，夏令时）切换那天纽约 09:00 的日任务分别间隔 23h（春季）和 25h（秋季），而不是固定 24h。

**展开**：代码：`import _ "time/tzdata"` 内嵌 IANA 时区数据库以适配精简镜像（[schedule.go:11-12](../internal/schedule/schedule.go)）；`NextCron(expr, tz, after)` 先解析 cron、加载时区、再 `spec.Next(after.In(loc))`（[schedule.go:48-58](../internal/schedule/schedule.go)）；存储层 `next_run_at` 是 `TIMESTAMPTZ`（绝对时刻）。测试（[schedule_test.go](../internal/schedule/schedule_test.go)）：① `Asia/Shanghai` 的 `0 9 * * *` 从 `2026-12-28 00:00 UTC` 起下一次是上海 09:00（=01:00Z），比 UTC 时区同表达式早 8h；② 春季 `America/New_York` 2026-03-08 02:00→03:00，从 3-07 09:00 起下次为 3-08 09:00（=13:00Z，EDT UTC-4），间隔 23h；③ 秋季 2026-11-01 回拨，从 10-31 09:00 起下次为 11-01 09:00（=14:00Z，EST UTC-5），间隔 25h。未测边界（诚实）：春季不存在的本地时刻（如 02:30）与秋季重复的 01:30 的行为依赖 robfig/cron 实现，仓库没有专项测试；`timezone="Local"` 会被 `LoadLocation` 接受（用服务器本地时区）。

**追问与加分点**：① 为什么不用固定 UTC+8？——有夏令时的地区会错，且 IANA 带历史规则；② 时区库过期怎么办？——内嵌 tzdata 随 Go 版本编译进镜像，升级要重构建镜像；③ 业务要「每 24 小时」而不是「每天 9 点」？——用 `@every 24h` 或 UTC 时区，避免 DST 语义；④ 5 段 cron 只到分钟，需要每秒用 `@every 1s`（代码不支持 6 段；旧版 README 曾误写 6 段，已于 2026-12-28 修正，[README.md:120](../README.md)）。

**陷阱**：不要说 DST 那天 09:00 的任务会漏跑或跑两次（已测 23h/25h）；对未测的 02:30 不要下结论。

### [P1] Q34. 时钟漂移会带来什么问题？

**一句话回答**：当前是混合时钟源——物化到期判断、`NextCron(now)`、`dispatched_at`/`ack_deadline`/`ack_at`/`exec_deadline` 以及物化写入的 `next_attempt_at` 用 Scheduler 进程时钟；回收判断、认领到期判断与重试时间用数据库 `now()`。所以 Scheduler 与数据库（以及不同 Scheduler 之间）必须 NTP 同步，并且要分清方向：Leader 时钟比 DB 慢 Δ 时 deadline 被写早、会被提前回收（额外重试/重复），比 DB 快 Δ 时 deadline 被写晚、超时判定延后；物化是否提前/延后取决于 `next_run_at` 由哪个时钟写入。

**展开**：
- 写 deadline / 物化用应用时间：`dispatched_at`、`ack_deadline = dispatched_at + ack_timeout`（[dispatch.go:101-102](../internal/store/postgres/dispatch.go)）；`ack_at = time.Now()`（[dispatcher.go:217](../internal/dispatcher/dispatcher.go)）、`exec_deadline = ack_at + timeout`（[dispatch.go:160](../internal/store/postgres/dispatch.go)）；物化的 `next_run_at <= $1`、`NextCron(..., now)` 与新 execution 的 `next_attempt_at` 都来自 `start := time.Now()`（[materializer.go:125-126](../internal/materializer/materializer.go)、[materialize.go:43](../internal/store/postgres/materialize.go)、[materialize.go:69](../internal/store/postgres/materialize.go)、[materialize.go:91](../internal/store/postgres/materialize.go)）。
- 比较 / 生成重试用 DB 时间：回收比较 `ack_deadline/exec_deadline <= now()`（[reclaim.go:30-31](../internal/store/postgres/reclaim.go)）；认领判断 `next_attempt_at <= now()`（[dispatch.go:49](../internal/store/postgres/dispatch.go)）；结果路径与回收路径的退避 `next_attempt_at` 都在 SQL 内用 DB `now()` 计算（[result.go:113](../internal/store/postgres/result.go)、[reclaim.go:51-53](../internal/store/postgres/reclaim.go)）；`Stats` 的 due 统计也用 DB `now()`（[queries.go:129-134](../internal/store/postgres/queries.go)）。
- 方向：`ack_deadline`/`exec_deadline` 是 Leader 用自己的时钟写进 DB 的绝对时刻，回收器拿 DB 的 `now()` 与它们比较。Leader 时钟慢 Δ → deadline 相对 DB 被写早 Δ → 回收器提前判超时 → 额外重试/重复；Leader 时钟快 Δ → deadline 被写晚 Δ → 超时判定延后（容忍时间变长）。物化：如果 `next_run_at` 也由同一快偏时钟计算并比较，写入和比较会一起平移；如果 `next_run_at` 来自 DB 或其他节点时钟，快 Δ 才会让它提前到期。另外，首次派发的 `next_attempt_at` 用应用时间写、派发又用 DB 时间比较：快 Δ 会让首次派发延后 Δ，慢 Δ 会提前。
- 演练环境都在同一台主机（docker compose），没有时钟偏移演练。改进方向（未实现）：所有时间判断改用数据库时间（在 SQL 内用 `now()` 生成 deadline），或注入可测试的 `Clock` 接口；同时监控节点时钟偏移告警。

**追问与加分点**：① 为什么 `exec_deadline` 用应用时间写？——Ack 时刻在 Leader 本地直接可得，少一次往返；但更严谨的做法是在 `MarkAcked` 的 SQL 内用 `now() + timeout`；② `Stats` 的 due 与物化会不会不一致？——会有一点：`Stats` 用 DB 时间、物化用应用时间，监控口径与领取可能错开；③ 你会怎么验证时钟问题？——构造两个时钟偏移的 Scheduler/DB（单元测试用假时钟，或环境注入偏移）断言 deadline 行为。

**陷阱**：不要说「系统不依赖时钟同步」；不要以为所有时间判断都在同一时钟源；也不要把方向说反——偏慢才会提前回收，偏快是延后判定。

### [P0] Q35. `ack_timeout` 与 `exec_timeout` 有什么区别？数据库约束起了什么作用？

**一句话回答**：attempt 有 6 个状态、两条 deadline：派发后必须在 `ack_deadline`（`dispatched_at + ack_timeout`，默认 5s）前收到 Ack 转 `running`；`running` 后必须在 `exec_deadline`（`ack_at + timeout_ms`，默认 30s、API 上限 24h）前收到结果转 `succeeded`/`failed`；超时分别记为 `ack_timeout` 与 `exec_timeout`，由回收器关闭。数据库 CHECK 约束把 6 个状态与时间字段绑定，非法状态写入直接失败。

**展开**：状态与时间字段对应（[0001_init.up.sql:69-86](../internal/store/migrations/0001_init.up.sql)）：`pending_ack` → `ack_at IS NULL`、`exec_deadline IS NULL`、`finished_at IS NULL`；`running` → `ack_at` 与 `exec_deadline` 非空、`finished_at IS NULL`；`ack_timeout` → `ack_at`、`exec_deadline` 为空、`finished_at` 非空；`exec_timeout` 与 `succeeded`/`failed` → 三者均非空；另有 `ack_deadline > dispatched_at`、`exec_deadline > ack_at`。回收按状态分类：`pending_ack` 过 `ack_deadline` → `ack_timeout`（`duration_ms` 为 NULL）；`running` 过 `exec_deadline` → `exec_timeout`（`duration_ms = now - ack_at`）（[reclaim.go:28-45](../internal/store/postgres/reclaim.go)）。注意：Worker 回调自身超时（`timeout_ms` 的 HTTP ctx 到期）会正常回传 `Result{error_code:"timeout"}` → attempt `failed` → 走结果路径重试；`exec_timeout` 只在「结果没回来」时发生（Worker 被杀、失联、Leader 失主）。`ack_at` 以 Leader 收到 Ack 的 `time.Now()` 为准，不是 Worker 发送时刻，差一个 RTT。

**追问与加分点**：① 为什么需要两个 deadline？——「没收到」和「收到没做完」定位不同、重试时机不同；Ack 很快，所以 `ack_timeout` 短；② `ack_timeout=0` 会怎样？——违反 `ack_deadline > dispatched_at` CHECK，插入失败（配置校验要求 `>0`）；③ `timeout_ms` 上限为什么是 24h？——API 层限制 `(0, 86400000]`（[api.go:163-169](../internal/api/api.go)），DB 只有 `>0`；④ 一个 execution 的 attempt 状态怎么流转？——`pending_ack → running → succeeded/failed`，或 `pending_ack → ack_timeout`、`running → exec_timeout`，终态不可再改（所有更新语句都带前置状态条件）。

**陷阱**：不要把 Worker 回调超时（有 Result、`error_code=timeout`）说成 `exec_timeout`；不要说数据库约束保证「回调只执行一次」——它只保证状态机与时间字段自洽。

## E. 故障演练

**这个模块面试官在考什么**：演练是摆拍还是真跑？你能不能讲清注入方式、时间线、断言与口径，是否知道「证明了什么、没证明什么」，以及演练有没有真的发现问题。

### [P0] Q36. 挑一个演练完整讲一遍（演练 01：Scheduler Leader 故障切换）

**一句话回答**：在 attempt 1 已 Ack、正在执行 24s 慢回调时删掉 Leader 的 etcd 选举 key，旧 Leader 的 key Watch 立即取消任期、四个循环全退，`scheduler-b` 接管；旧 attempt 不被新 Leader 直接接手，而是等 `exec_deadline` 后由新 Leader 回收为 `exec_timeout`，用新的 `fence_token`（1→2）重试成功，审计 `actor_id` 能区分切换前后。

**展开**（证据目录 [20261228T074332Z](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md)）：
1. 任务：once，`run_at=now+1s`，回调 `/slow-once`（第一次调用睡 30s，之后立即 200），`timeout_ms=24000`、`max_attempts=2`、`backoff 500/2000`、`Idempotency-Key: drill-01`（[create_schedule.json](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/create_schedule.json)）。
2. 07:44:12.042 `attempt.dispatched`（`scheduler-a`，fence 1，worker-a）；12.115 `attempt.acked`（`exec_deadline=07:44:36.1157`）。
3. 注入删除 Leader key 后：`scheduler-a` 在 07:44:16.775324 记 `leader key lost; canceling term`，0.2ms 内四循环 `loop exited`，在途流 `stream closed before result ... context canceled`；`worker-a` 的回调因流取消以 `network_error` 结束（duration 4661ms）（[scheduler_logs.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/scheduler_logs.txt)、[worker_logs.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/worker_logs.txt)）。
4. 16.783 `scheduler-b` `acquired leadership`（term_rev=5）；脚本口径接管 **1.060s**（含 docker exec 与 50ms 轮询）。旧 Leader `leader=0`、三个 `loop_running=0`。
5. 36.1157 到 `exec_deadline`；36.186（**+70ms**）新 Leader 回收：审计 `attempt.exec_timeout` + `execution.retry_scheduled`（`base_delay_ms=500`，`next_attempt_at=36.5827`，即约 397ms 后）；36.586 attempt 2（**fence 2**）派给 worker-a，36.634 Ack，36.637 `succeeded`（200，2ms）（[sql_audit_events.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_audit_events.txt)、[sql_attempts.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_attempts.txt)）。
6. 审计 actor：事件 1–2 `scheduler-a`，3–8 `scheduler-b`；四项不变量全 0（[sql_invariants.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_invariants.txt)）。

**追问与加分点**：① 为什么 attempt 1 是 `exec_timeout` 而不是 `failed`？——没有结果回来，只能按「超时未完成」收口；② 为什么重试仍派给 worker-a？——worker-a 租约仍在注册表里，rendezvous 哈希是确定性的，且它健康；③ 新 Leader 为什么 70ms 就回收了？——回收间隔 200ms，`exec_deadline` 到点后的第一轮就扫到；④ 为什么不用旧 Leader 的报告？——旧 Leader 已失主且流断，结果写不进去，一切以 DB deadline 为准。

**陷阱**：注意 24.070s 是「ACK 后」而不是「回收延迟」（`timeout_ms=24s`）；不要把 1.060s 和 8ms 混着当同一个指标；不要忽略 `/slow-once` 第 2 次调用立即 200 这个前提。

### [P1] Q37. 不变量 SQL 怎么设计？为什么能证明正确性？

**一句话回答**：演练结束后对整库跑 4 条聚合 SQL，每条对应一条系统声称的安全不变量，违规数必须为 0：同一 execution 的活跃 attempt 不超过 1、同一 `(schedule_id, scheduled_at)` 的执行不超过 1、`running` 的 execution 必须有活跃 attempt、终态 attempt 必须有一条同 `fence_token` 的终态审计。

**展开**：四条检查（[verify-invariants.sql](../hack/drills/verify-invariants.sql)）：① `active_attempts_per_execution`：`attempts` 中 `status IN ('pending_ack','running')` 按 `execution_id` 分组 `HAVING count(*) > 1` 的组数（:3-10）；② `duplicate_materialization`：`executions` 按 `(schedule_id, scheduled_at)` 分组 `HAVING count(*) > 1` 的组数（:12-18）；③ `execution_running_without_active_attempt`：`executions.status='running'` 且不存在活跃 attempt 的行数（:20-26）；④ `terminal_attempt_missing_audit`：终态 attempt 找不到同 `fence_token` 且事件类型为 `attempt.succeeded/failed/ack_timeout/exec_timeout` 的审计行数（:28-35）。为什么能证明：它们是全表的必要条件检查，不依赖内部代码路径——不管走了哪条分支，最终状态必须满足；集成测试里还有同构的 `CountActiveAttemptsPerExecution`（[queries.go:138-154](../internal/store/postgres/queries.go)）在 `TestSchedulerFailover` 中每 20ms 轮询（[e2e_test.go:427-443](../test/integration/e2e_test.go)）。边界（诚实）：只证明 4 条安全不变量在该时刻成立，不证明活性（任务确实跑过）、不证明回调副作用不重复、不验证审计 `actor_id` 正确；演练还要配合自己的断言（终态、attempt 数、fence 递增、回收时间窗口、actor 归属、重试审计数）。四次演练的输出都是四项全 0。

**追问与加分点**：① 为什么第一项不直接数 attempts 行？——要限制的是「每个 execution」而不是全局；② violation > 0 说明什么？——说明某条约束或条件更新没兜住，是 bug 证据而不是测试噪音；③ 为什么用 SQL 而不是应用层断言？——黑盒、可直接对真实数据库取证、可复用到生产巡检；④ 它和数据库约束重复吗？——约束是「事前阻止」，不变量 SQL 是「事后取证」，两者互为验证。

**陷阱**：不要说「不变量为 0 就证明系统没有 bug」；不要说它证明了 exactly-once。

### [P1] Q38. Worker 强杀为什么 6.5s 才被摘除？怎么调优？

**一句话回答**：Worker 的注册 key 绑在 5s 租约上，SIGKILL 后进程无法续约也无法撤销租约，etcd 要等租约到期才自动删 key，Leader 的 Watch 收到 DELETE 才把它从注册表移除；演练实测 key 6.546s 过期、注册表 7.076s 降为 1——所以任务 `timeout_ms` 必须明显大于「租约 TTL + Watch 传播时间」，否则重试可能在死 Worker 被摘除前又选中它。

**展开**：演练 02 时间线（[timeline.log](../hack/drills/evidence/02-worker-kill/20261228T074452Z/timeline.log)、[leader_logs.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/leader_logs.txt)）：07:45:11.127 attempt 1 Ack（worker-a，`timeout_ms=10000`，`exec_deadline=21.127`）；约 15.950 脚本记注入 `docker compose kill worker-a`（exit 137）；Leader 日志 15.169 已见 `stream closed before result`（EOF，与脚本日志时间戳顺序差不一致，以日志/SQL 为准）；20.127 日志 `worker removed`；21.127 `exec_deadline` 到点；21.164（+37ms）回收 `exec_timeout`；21.297 脚本报 etcd key 6.546s 过期；21.343 attempt 2 派给 worker-b；21.398 Ack；21.402 `succeeded`；21.801 脚本报注册表 7.076s 降为 1。要点：① 6.546s = 5s TTL + 最后一次 KeepAlive 之后的余量 + `docker kill` 命令与 0.1s 轮询开销（脚本时间戳晚于容器日志，精确顺序以日志/SQL 为准）；② `PickWorker` 只用 `executionID:workerID` 做 rendezvous 哈希、不含 attempt 号，所以在注册表快照的 Worker 集合不变的前提下，死 Worker 只要还在注册表里，重试会稳定地再选它（若期间有新 Worker 加入，新节点的分数可能更高，选中对象会变）；③ 当前脚本 `timeout_ms=10000`（[02-worker-kill.sh:20](../hack/drills/02-worker-kill.sh)）刚好让回收晚于摘除；README 记录早期用 6000 时踩过坑（该次失败记录未入库，只有 README 叙述）。调优：`timeout_ms ≥ 租约 TTL + Watch 传播 + 余量`（明显大于，不是约等于）；可降低 `TICK_WORKER_LEASE_TTL`（下限 1s，但太短会因抖动误摘除，Worker 会重注册但期间可能重复派发）；缩短 `TICK_RECOVERY_INTERVAL` 只影响回收速度不改变摘除时机；优雅关闭走 `sess.Close()` 撤销租约可立即摘除（[registrar.go:87](../internal/worker/registrar.go)），但 SIGKILL 做不到；更彻底的设计是派发时排除最近失败的 Worker 或让缓存失效/加健康探测。

**追问与加分点**：① 为什么 key 是 6.546s 而不是恰好 5s？——TTL 从最后一次续约起算、命令和轮询开销、容器时钟差；② 注册表「存活」等于 Worker 活着吗？——不等于，只是租约没过期；③ 如果 `timeout_ms` 小于摘除时间会怎样？——回收后的重试可能又派给死 Worker，连续失败直到租约过期（白白消耗 attempt）。

**陷阱**：不要把 6.546s 说成「etcd 检测延迟」的普适结论；不要说重试一定能避开死 Worker（只是这次时序刚好来得及）。

### [P1] Q39. 演练中发现了哪两个真实 bug、又得到哪些教训？

**一句话回答**：统一口径是「两个真实代码/配置缺陷 + 一个演练参数教训 + 一个测量口径 bug」：① cron 任务带 `Idempotency-Key` 时 key 被透传到每次 execution，后续触发全被 `executions_idem_key_uq` 吞掉——改成仅 once 透传并加了集成回归测试；② pgx 多主机 DSN 未设 `connect_timeout` 时，连接已停的主库会等待约 2 分钟的 TCP 超时——在 DSN 统一加 `connect_timeout=3`。另外演练 02 的 `timeout_ms` 从 6000 调到 10000 是配置教训（见 Q38），演练 03 的脚本统计 bug 是测量口径问题（见 Q19）。

**展开**：① 见 Q26：修复在 [materialize.go:84-87](../internal/store/postgres/materialize.go)，回归测试 [store_test.go:162-190](../test/integration/store_test.go)，演练 04 用带 key 的 cron 验证（到采集时 execution_id 已到 44、审计可见 17 个 execution_id 全部 succeeded，见 Q26）。② 现象来自演练 04 开发过程：停掉主库后，pgx 多主机 DSN（带 `target_session_attrs=read-write`）连到已停主库时，若没有 `connect_timeout`，会等操作系统级 TCP 超时（README 记录约 2 分钟）；修复是 Docker compose 三个 DSN 与 [secret.yaml:12](../deploy/kustomize/base/secret.yaml) 统一加 `connect_timeout=3`（[docker-compose.yml:145](../deploy/compose/docker-compose.yml) 等）。本次证据的侧面印证：停库后约 2.8s 日志出现 `dial error: timeout: context deadline exceeded`（[scheduler_logs.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/scheduler_logs.txt)），而非 120s 级卡顿，恢复 10.131s。要诚实：仓库没有保留修复前的失败日志，「约 2 分钟」只见于 README/SKELETON 的历史叙述。另外两点不是代码缺陷：一个演练参数教训——演练 02 的 `timeout_ms` 从 6000 调到 10000（与 5s 租约过近，见 Q38）；一个测量口径 bug——演练 03 的旧脚本把「Scheduler 任期切换」统计错（只看跟随者的 counter），导致旧证据 summary/README 曾写成 0→1（历史 summary.md 保留旧脚本输出，README.md:255 与 SKELETON.md:763 已更正、脚本已修复；证据显示未切换，见 Q19）。

**追问与加分点**：① 怎么发现的？——演练 04 的 cron 创建 helper 默认带 `Idempotency-Key`，又需要同一 schedule 多次触发，两类问题都在「真实依赖 + 真实故障」下暴露；② 这类 bug 单测为什么没抓到？——单测/集成测试最初没有「cron + key 多次物化」用例，事后补了回归；DSN 超时只有在真实切换场景才暴露；③ 修复原则？——先复现再修，并用测试/证据锁住。

**陷阱**：不要把「约 2 分钟」说成仓库里可复核的日志事实；不要把演练 03 的统计 bug 说成系统 bug。

### [P0] Q40. 如何证明切主期间「没丢、没重」？

**一句话回答**：「没丢」靠终态 + 审计链 + 演练断言；「没重」靠不变量 SQL + 唯一约束 + `fence_token` 递增（attempt 1→2）+ 集成测试持续轮询「每 execution 至多一个活跃 attempt」。两者都只证明 attempt / execution 记录层面的不变量与终态：不保证回调副作用不重复，也不保证每个 cron 周期都产生 execution（misfire=skip，at-least-once 是尝试语义）。

**展开**：「没丢」（指已物化的 execution 最终到达终态，不是「每个 tick 都有 execution」）：演练 01 断言 execution 最终 `succeeded`、attempts=2、attempt 1 `exec_timeout`、attempt 2 `succeeded`、`retry_scheduled` 审计恰好 1 条、回收时限在 deadline 后 0–2000ms（实际 70ms）、`actor_id` 归属正确；每个终态 attempt 都有对应审计（不变量 4）；`running` 的 execution 必有活跃 attempt（不变量 3）。演练 04：failed=0，恢复后继续产出成功执行（6→12，之后继续增长）。「没重」：不变量 1（每 execution ≤1 个活跃 attempt，演练 + 测试均 0 违规）、不变量 2（无重复物化，所有演练 0）、`fence_token` 由 1 递增到 2（attempt 1→2）、`materialize_duplicates_total=0`、`stale_results_total=0`；`TestSchedulerFailover` 在删 key 的同时每 20ms 检查活跃 attempt 零违规（[e2e_test.go:427-443](../test/integration/e2e_test.go)）。没证明的（要主动说）：① 回调副作用不重复（演练 01 的第一次回调被取消前可能已对下游产生作用；`/slow-once` 只是测试桩）；② 没有全量 etcd 不可用、全部 Scheduler 停机、长时间混沌（soak）演练；③ 仓库没有回收与结果写入真正并发交错的测试（Q30）；④ 演练是一次性的定长脚本，不是线上持续验证。

**追问与加分点**：① 「没重」到底指哪一层？——没有重复的 execution 行、没有并发双活跃 attempt、没有重复物化；不是「回调只执行一次」；② 怎么加强证明？——把 4 条不变量 SQL 接入定时巡检/发布门禁；故障注入测试；对高频 cron 做长时间压测并持续采样；③ 演练 03 的「任期切换 1 次」为什么不能当证据？——它是脚本口径 bug（Q19）。

**陷阱**：不要把「不变量全 0」说成 exactly-once；不要把「没丢」理解成每个 cron 周期都会执行；不要拿「4 个演练通过」证明所有故障场景都覆盖了。

## F. 系统设计延伸（全部为延伸设计，未实现）

**这个模块面试官在考什么**：你能不能从当前实现出发做有约束的推演——知道瓶颈在哪、哪些机制可复用、哪些假设会被打破，而不是空谈「加 Kafka、加分片、上云」。

> 以下 Q41–Q49 的现状判断有代码证据；改动方案均标注「延伸设计（未实现）」，不要说成已实现。

### [P1] Q41. 流量和任务量 ×100，怎么扩展？（延伸设计，未实现）

**一句话回答**：先分清是哪个环节先到顶——当前只有物化有实测基线（2,076.69 exec/s，50k 条 24.08s），派发/回调/回收都没有基准；短期做批量化与参数调优，中期按 `schedule_id` 分片（shard）出多个 Leader、把角色拆开，长期才考虑事件驱动和存储分区。

**展开**：现状瓶颈（有代码证据）：① 单 Leader 承担物化/派发/回收（[scheduler.go:61-83](../internal/scheduler/scheduler.go)）；② 物化每批一个事务内逐条 `UPDATE` + `INSERT`（200 条/批，[materialize.go:67-101](../internal/store/postgres/materialize.go)）；③ 空载也有轮询事务（约 41 tx/s 量级，Q14）；④ 派发逐条 `INSERT attempts` + 审计，并发 64；⑤ Worker 无并发上限、无背压（[worker.go:140-167](../internal/worker/worker.go)）；⑥ 四张表无分区/清理；⑦ `pgxpool` 未显式配置连接池。扩展路径分三步（方案细节、取舍与代码衔接见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.2、§4.3）：短期——批量 SQL（`unnest`/多值 INSERT、减少每行往返）、按压测结果调 batch/并发/interval、给 Worker 加并发信号量与队列、配连接池上限与 `statement_timeout`；中期——按 `schedule_id` 分 N 个 shard、每个 shard 一个 Leader 并行物化/派发/回收，再按角色拆分；长期——outbox + 消息队列解耦（Q48）、表按时间分区、冷数据归档。要诚实：派发与回调路径的吞吐需要先补压测，不能从物化 2,076.69 exec/s 外推。

**追问与加分点**：① 十倍时会先撞到哪？——若任务分布均匀，先撞单 Leader 与 DB 写放大（每条 execution 一行 + 每 attempt 一行 + 3–4 条审计）；② Worker 怎么扩？——无状态，直接加副本；注册表 Watch 事件与 `PickWorker` 的 O(W) 哈希会随 W 增长，需要压测；③ 表怎么扩？——按时间范围分区（executions、attempts、audit_events），归档终态数据。

**陷阱**：不要用「物化 2,076/s」乘系数推演全链路吞吐；不要把分片说成已实现。

### [P1] Q42. 百万级 schedule 在同一时刻到期，如何调度？（延伸设计，未实现）

**一句话回答**：当前靠 `next_run_at` 部分索引 + 多 goroutine 分批 `SKIP LOCKED` 认领，实测 50,000 条 24.08s（2,076.69 exec/s），百万条同时按这个速率要几分钟；要按时消化需要「分片并行 + 批量 SQL + 时间轮/提前物化 + 均匀分布」。

**展开**：当前机制：`schedules_due_idx`（`next_run_at WHERE status='active'`）→ 4 个 materializer 各取 `ORDER BY next_run_at,id LIMIT 200 FOR UPDATE SKIP LOCKED` → 每轮一个事务逐条处理；满批立即继续（[materializer.go:114-116](../internal/materializer/materializer.go)）；整点 100 万条按 2,076.69/s 线性外推约 8 分钟（推算，非实测），且会积压在 DB 与 P99。延伸设计（细节见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.2、§4.3）：① **分片并行**：schedule 按 `schedule_id % N` 分散到 N 个 shard、每个 shard 一个 Leader 并行物化（Q43）；② **批量写入**：一个事务里 `UPDATE ... FROM (VALUES ...)` + `INSERT ... SELECT unnest(...) ON CONFLICT DO NOTHING`，把 200 次往返压成 2 条；③ **提前触发索引**：进程内时间轮（按槽位预装未来到期项），或外部延迟队列（如 Redis ZSET 定时搬运、Kafka 分层延迟 topic + 消费者）；它只是加速索引、不是事实来源，到点后仍走 `FOR UPDATE` 认领与唯一约束；④ **提前物化（pre-materialize）**：到期前把 execution 以「已计划」状态生成、`next_attempt_at=触发时刻`，把负载从物化挪到派发并削峰（需改状态机，当前没有这个状态）；⑤ **背压与降级**：`pending_executions`、`due_schedules` 指标与 `PendingBacklog` 告警已有，可做限流与延迟告警。

**追问与加分点**：① 为什么不能简单把 `batch` 调大？——单事务持有更多行锁、回滚成本高、锁竞争更大；② 时间轮怎么和 DB 一致？——时间轮可丢可重建：以 DB 为真相，启动时按 `next_run_at` 重装；到点后仍走 `FOR UPDATE` 认领与唯一约束；③ 100 万条的执行记录写库怎么办？——executions/attempts/audit 的写入量本身是硬成本，需要分区、简化审计、异步化审计（同步性换吞吐），并接受更大延迟。

**陷阱**：不要报「100 万条几秒完成」这种没有依据的数字；不要把时间轮说成已经用了。

### [P1] Q43. 单 Leader 瓶颈怎么破？（延伸设计，未实现）

**一句话回答**：当前设计里只有 Leader 跑四个循环，所有调度流量压在一个 Pod；但三条核心 SQL 的并发安全本来就来自数据库行锁与约束（不是「只有一个 Leader」），所以可以分片出多个 Leader，或者直接让多副本并行跑循环，再由压测与约束验证兜底。

**展开**：可拆的方向（方案与取舍详见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.2）：① **按 shard 多 Leader**：选主前缀加 shard 维度（如 `/tick-scheduler/election/shard-0`），schedule 归属由 `id % N` 或显式字段决定；每个 shard 的 Leader 独立跑物化/派发/回收；缺点是 rebalance 与跨 shard 查询；② **按角色拆 Leader**：materializer、dispatcher、reclaimer 分别选举，互不拖累，但每个角色的单点仍在；③ **多活 dispatcher/reclaimer**：`ClaimForDispatch`、`ReclaimExpired` 的 `FOR UPDATE SKIP LOCKED` + 状态条件本来就允许多个并发认领者（新旧 Leader 重叠就是这种场景），风险是 DB 压力与空转增加；④ **事件驱动替代轮询**（Q48）。现状约束：`attempts_one_active_uq`、`UNIQUE (schedule_id, scheduled_at)`、`decided` 的 `x.status='running'` 是并发安全依据，但仓库只在「单 Leader + 短暂重叠」下验证过，没有多活压测。

**追问与加分点**：① 为什么现在只让一个 Leader 跑？——简单、可观测、避免无谓竞争；② 多活后 `fence_token` 还安全吗？——IDENTITY 由同一个 DB 序列生成、单库内递增（允许跳号），同 execution 的活跃 attempt 仍受唯一索引限制；③ API 需不需要 Leader？——不需要，所有副本本来就在服务 API。

**陷阱**：不要说「去掉选主就行」——需要论证并发行为与压测；不要忽视注册表 Watch 在 N 个副本上的 etcd 压力。

### [P2] Q44. 整点等热点时间如何削峰？（延伸设计，未实现）

**一句话回答**：当前整点突增会变成「`due_schedules` 堆积 → 物化按 2,076.69 exec/s 的速度分批消化 → 派发并发 64 → Worker 无上限并发」：已落库的 execution 不会因突增而消失，错过的 cron 周期也按 misfire=skip 跳过，但延迟会拉长、重试耗尽的会变成终态 `failed`；削峰的正道是提前物化、分片并行、批量写入与全链路背压，而不是临时加机器。

**展开**：现状可讲的事实：物化有 `due_schedules`/`pending_executions` gauge 与 `PendingBacklog` 告警；`materializer` 满批（`Claimed >= batch`）立即开下一轮，不 sleep（[materializer.go:114-116](../internal/materializer/materializer.go)）；dispatcher 有 64 并发信号量，选到不可达 Worker 时单个调用的客户端上界是 `ackTimeout+timeout+5s`（[dispatcher.go:192](../internal/dispatcher/dispatcher.go)），可能占满槽位；Worker 每个流起一个回调 goroutine、无并发上限（[worker.go:140-167](../internal/worker/worker.go)），突发时下游可能被瞬间打满。延伸设计（见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.2–§4.4）：① **提前物化**：把下一次触发在到期前生成 execution、`next_attempt_at=触发时刻`，把整点负载前移；② **分片并行 + 批量 SQL**（Q42/Q43）；③ **调度端背压**：按业务/租户/目标主机限速与并发上限，pending 超阈值时告警或降速；④ **Worker 限流**：按目标 host 的信号量/令牌桶、队列化；⑤ **业务侧错峰**：把 `0 * * * *` 分散成 `0,5,10...` 或带抖动的「小时任务」，治本但改变语义需业务同意；⑥ 注意当前排序是 `ORDER BY next_run_at,id`，同一时刻到期的按 id 先到先得，没有优先级。

**追问与加分点**：① 为什么现在没有雪崩？——整点任务物化本身按批限速，misfire 又 skip，不会「补跑雪崩」；但延迟会累积；② 能不能靠调大 concurrency？——并发越高 DB 与 Worker 压力越大，需要压测与限流；③ 与「热点 key」类比？——同秒到期就像热点 key，提前打散/分桶是通用手法。

**陷阱**：不要承诺「整点百万任务秒级完成」；不要把「pending 队列」说成已有优先级队列。

### [P2] Q45. 多机房、跨地域部署怎么考虑？（延伸设计，未实现）

**一句话回答**：当前是单 PostgreSQL 主库 + 单 etcd 集群的单一控制面（同城/单集群假设）；跨地域要把「任务定义」和「执行」按地域归属切分，保持每个任务只在一个 region 有唯一事实来源，跨 region 的复制只用于容灾而不是双活写入。

**展开**：现状与会被打破的假设：`fence_token` 是单个 PG 实例的 IDENTITY 序列（跨库不可比）；`UNIQUE (schedule_id, scheduled_at)` 依赖单库；etcd 选主在同一集群内；Worker 回调应尽量靠近目标服务（网络时延、合规）。延伸设计：① **按 region 分片（cell 架构）**：每个 region/cell 有自己的一套 Scheduler + Worker + PG 主从 + etcd，schedule 显式归属一个 cell（或按业务/地域路由），执行只在归属 cell 内完成；跨 region 只复制「任务定义」与「结果汇总」（异步、最终一致）；② **容灾**：cell 级故障时由全局控制面把任务重新归属到备 cell（要接受调度中断、幂等重放），PG 跨地域同步复制延迟高，通常用异步复制 + 允许丢失/重算；③ **attempt 标识语义**：多库下 `fence_token` 不再全局唯一或可比；若要把同一 execution 迁到另一个 cell，需要额外的 epoch/归属字段或全局号段，且写库仍靠「token 相等 + 状态条件」判断，不能依赖数值大小；④ **时钟**：跨 region 时钟偏移更大，更应统一用 DB 时间（Q34）；⑤ **回调就近**：Worker 按目标服务地域部署，调度器通过注册表的元数据（如 region/zone 标签）做亲和选择，当前 `PickWorker` 只有 rendezvous 哈希、不认识地域。全部未实现。

**追问与加分点**：① 跨地域能不能用一个 etcd？——延迟和 quorum 跨域不现实，而且业务数据也不该放 etcd；② 多活写同一 PG？——跨域主库单点，写入延迟高，不建议；③ 一致性取舍？——跨 region 是 AP 方向（每个 cell 自治），对「同一任务只能在一个 cell 触发」靠归属+租约 epoch 保证。

**陷阱**：不要说「把 PG 改成多主就能跨地域双活」——唯一约束、序列、事务语义都会变；不要忽略回调的地域合规。

### [P2] Q46. 多租户与配额怎么设计？（延伸设计，未实现）

**一句话回答**：当前没有租户概念、没有鉴权与限流，而且 `schedules_idem_key_uq`、`executions_idem_key_uq` 是全局唯一——不同租户用同一个 Idempotency-Key 会互相影响；多租户要在 schema 加 `tenant_id` 并把唯一键改成复合，再在准入、调度、执行三层做配额与隔离。

**展开**：现状证据：四张表无 tenant 字段（[0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)）；API 无鉴权、无限流（[api.go:33-45](../internal/api/api.go)）；`schedules_idem_key_uq` 与 `executions_idem_key_uq` 都是全局部分唯一索引（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)、[0001_init.up.sql:60-61](../internal/store/migrations/0001_init.up.sql)）。延伸设计（方案与落点见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.1）：① **数据模型**：`schedules`/`executions` 加 `tenant_id`，幂等唯一索引改成 `(tenant_id, idempotency_key)`，查询强制带租户条件；② **身份与准入**：鉴权中间件解析 `tenant_id`，按租户设配额（最大 schedule 数、触发速率、最大 `timeout_ms`、在途并发）并返回 429；③ **调度公平**：物化与认领按租户分区取数，防单个热点租户占满整批（Q49）；④ **执行隔离**：Worker 按租户限并发或分池，回调出站白名单按租户配置、审计按租户可查。要讲清「加 tenant 字段只是第一步」：唯一键、查询过滤、审计、配额都要跟着改。全部未实现。

**追问与加分点**：① 为什么不直接每个租户一个库/一个 cell？——成本与运维复杂度，小租户共享、大租户独立（siloe 化）是常见折中；② 幂等键全局唯一的问题是什么？——现在两个租户用同一个 key 时后者「重放」拿到前者的 schedule 记录（返回 200 + `Idempotent-Replayed`），既串数据又可能泄露回调配置；③ 配额放 API 还是 Leader？——API 做硬上限，Leader 做调度公平与运行时限速。

**陷阱**：不要把多租户说成「加个 tenant 字段就行」（唯一索引、审计、查询、配额都要跟着改）；不要忽略当前幂等键是全局的。

### [P2] Q47. 任务依赖 DAG（有向无环图） / 工作流怎么扩展？（延伸设计，未实现）

**一句话回答**：当前只有「单 schedule → 单 execution → 单回调」的一步模型，没有依赖表；扩展的最小做法是在同一个数据库里加 workflow/step 定义，让一步成功后在同一事务里生成后继 execution（或后继 schedule），用唯一约束做边级幂等；更重的需求交给外部工作流引擎而不是把调度器做成 DAG 引擎。

**展开**：现状证据：`schedules` 无 parent/depends 字段，只有 `kind in (once, cron)`（[0001_init.up.sql:9-35](../internal/store/migrations/0001_init.up.sql)）；无多步 API；回调结果只有成功/失败，不支持条件分支。延伸设计（按复杂度递进）：① **链式触发（最小改动）**：`ApplyResult` 成功分支（已是同一事务）里查询 `workflow_edges`，为后继 step 插入一条 `once` execution（`scheduled_at` 用触发时刻 + 唯一键防重），或者把后继 schedule（once）置为 active 并重算 `next_run_at`；失败时按 workflow 策略决定是否继续；② **显式 workflow 模型**：`workflows`、`workflow_runs`、`steps`、`edges` 四张表，execution 关联 `workflow_run_id/step_id`；状态机多出 `waiting/skipped/canceled`；边级幂等靠 `UNIQUE(workflow_run_id, step_id, scheduled_at)`；③ **fan-out / fan-in（扇出 / 扇入）**：join 步骤等所有前置成功，用计数或状态聚合判定；④ **条件与人工审批**：把条件放在回调响应或独立控制面，会引入长时等待状态；⑤ **取舍**：调度器的核心是时间触发 + 一次性执行 + 重试，DAG 带来状态爆炸、超时语义、可视化与调试；如果工作流复杂，更现实的是用 Argo Workflows / Temporal 等专职引擎，把 tick-scheduler 当作时间触发器（触发一次 workflow）或步骤执行器，当前仓库也没有做这件事。

**追问与加分点**：① 怎么保证「上一步成功，下一步恰好生成一次」？——同一事务里改 execution + 插下一步 execution；`UNIQUE(workflow_run_id, step_id, ...)` 兜底；重试导致的双触发仍是 at-least-once，步骤自身需幂等；② 重试语义冲突吗？——step 级重试沿用现有 attempt/backoff，不重跑已成功的 step；③ 不引入新表能不能做？——可以先用外部编排 + 回调，但就没有统一审计与约束了。

**陷阱**：不要声称支持 DAG；不要把「调度器」和「工作流引擎」混为一谈——要说出两者边界。

### [P2] Q48. 如果把 DB 轮询换成事件驱动（Kafka / 延迟队列），怎么设计？代价是什么？（延伸设计，未实现）

**一句话回答**：用 transactional outbox（在同一事务里写业务表 + 写待发事件表，再由中继或 CDC（Change Data Capture，变更数据捕获）发到 Kafka/延迟队列）替代轮询触发，DB 仍是唯一事实来源与最终裁决，唯一约束与 deadline 回收保留；代价是引入一套 MQ/CDC 基础设施、延迟精度与顺序语义要自己设计、边角路径（失败重试、租约切换、重复投递）仍然要幂等。

**展开**：设计要点（未实现，方案、取舍与代码衔接见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.3）：① **先轻后重**：第一步可用 PostgreSQL `LISTEN/NOTIFY` 唤醒 dispatcher（只降空闲延迟、不保证送达，ticker 仍做兜底）；第二步再上 transactional outbox——在物化/重试事务里同事务写 `outbox`，中继把未发布记录发到 Kafka 延迟 topic，消费者收到消息**只当唤醒信号**，仍调用 `ClaimForDispatch` 由数据库的 `next_attempt_at`、状态机与唯一索引做最终裁决；② **延迟语义**：Kafka 原生不支持任意延迟消息，需要分层延迟 topic 或外部调度，Redis ZSET 是定时搬运、进程内时间轮是另一种结构，各自有精度与运维代价；③ **回收**：保留 DB deadline 扫描（或由低频 ticker 兜底），DB 永远是真相；④ **代价与收益**：代价是引入 MQ/relay/outbox 清理、消息积压与重平衡、端到端仍至少一次、排查链路变长；收益是大幅减少空轮询事务（当前约 41 tx/s 量级）并解耦派发；⑤ **不变量**：`attempts_one_active_uq`、`fence_token` 的写入守卫、`UNIQUE(schedule_id, scheduled_at)` 仍必须保留——MQ 只改变「谁触发」，不改变「写库裁决」。

**追问与加分点**：① 为什么不直接「写 DB + 发 Kafka」？——双写：发失败丢任务、先发后写则消费方可能查不到；outbox + 事务保证一致，CDC/中继负责重发；② 消息重复怎么办？——消费者按 key 幂等，DB 约束兜底，这和现在的 at-least-once 结论一致；③ 延迟精度要求秒级/毫秒级？——提前物化 + 时间轮；纯 MQ 延迟 + 消费延迟通常到秒级；④ 什么时候值得换？——空轮询与延迟成为瓶颈、或要跨系统事件驱动集成时；在这之前轮询更简单可验证。

**陷阱**：不要说「换成 Kafka 就 exactly-once」；不要把 outbox 说成已实现；不要说 Kafka 天生支持任意延迟。

### [P2] Q49. 如何考虑调度公平性与隔离？（延伸设计，未实现）

**一句话回答**：当前全局按 `next_attempt_at, id` 排序（近似先到期先服务）+ rendezvous 哈希选 Worker，没有租户/优先级公平，也没有 Worker 并发上限——一个高频租户可以占满 batch 与 Worker；公平性要引入分层队列（按租户/优先级加权轮询）、配额与独立 Worker 池。

**展开**：现状事实：`ClaimForDispatch` 的认领是全局排序 `ORDER BY e.next_attempt_at, e.id LIMIT 100`（[dispatch.go:49-51](../internal/store/postgres/dispatch.go)）——按时间公平，不按租户；dispatcher 有全局 64 并发信号量（[dispatcher.go:88](../internal/dispatcher/dispatcher.go)），但每个 `handleAttempt` 可能因慢 Worker/慢 DB 占用槽位（客户端上界 `ackTimeout+timeout+5s`）；`PickWorker` 是 rendezvous 哈希（[dispatcher.go:57-80](../internal/dispatcher/dispatcher.go)），稳定但不感知负载；Worker 每个流直接执行回调，无并发上限（[worker.go:140-167](../internal/worker/worker.go)）。所以一个租户每秒创建大量任务，可以占满批次、占满 DB 与下游。延伸设计（详见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.1）：① **公平认领**：按租户/优先级分区取数（如窗口函数取每租户前 K 条）或加权轮询；② **配额与优先级**：每租户/每目标 host 的触发速率、在途并发上限、单次 `timeout_ms` 上限，超限排队或 429；高优优先并给低优保底配额防饥饿；③ **Worker 隔离**：Worker 按池/标签（租户、目标 host、优先级）路由，注册信息加标签字段，Worker 内按目标 host 做信号量/令牌桶；④ **负载感知调度**：在 rendezvous 基础上结合 Worker 在途数/延迟指标做二次挑选（Worker 已有 `tick_worker_inflight` 等指标，但调度器不读取）。

**追问与加分点**：① 现在的排序算公平吗？——对时间公平（先到期先做），对租户不公平；② 饥饿怎么防？——每租户保底配额 + 最大等待时间提升优先级；③ 改公平会影响延迟吗？——加权轮询会增加调度复杂度，但能避免热点租户拖垮所有 SLO；④ `PickWorker` 加 attempt 号好不好？——可让重试换 Worker（缓解死 Worker 连续命中，Q38），但会打破「同 execution 总去哪」的稳定局部性，两者要权衡。

**陷阱**：不要把「按时间排序」说成多租户公平；不要说已有优先级/配额/标签路由。

## G. 补充高频题（Q50–Q55）

> 为不打乱已有题号（其他文档引用了 Q1–Q49），补题集中放在这里；每题标题括号里标注它归属的模块。Q50、Q55 标为 P0，其余为 P1/P2。

### [P0] Q50. 从 0 设计一个分布式定时任务系统，你会怎么讲？（归属 §F 总纲）

**一句话回答**：按「需求与语义 → 容量估算 → API 与数据模型 → 调度触发 → 派发与执行 → 正确性 → 高可用 → 可观测 → 取舍与演进」九步讲，每一步先给结论与取舍，最后映射回本项目哪些已落地、哪些只是延伸。

**展开**：
1. **需求与语义**：任务类型（cron 日历、一次 `once`、延迟）、精度（分钟级还是秒级）、执行语义（本项目是 at-least-once 尝试语义：失败/结果不确定会重试，达到 `max_attempts` 后终态 `failed`）、misfire 策略（本项目默认 skip，不补跑）、是否多租户、任务量级、回调目标与超时上限。
2. **容量估算**：schedule 数、触发 QPS、单次执行写入量（本项目一次尝试约 3–4 条审计 + execution/attempt 更新，Q41）；先摆出 DB 写吞吐与热点时刻。
3. **API 与数据模型**：`POST /v1/schedules`、`GET /v1/executions`、`/audit`、`Idempotency-Key`；表拆成 schedule（定义）、execution（一次计划触发）、attempt（一次尝试）、audit_events（审计）；把不变量下沉为唯一约束、CHECK、部分唯一索引（Q25–Q28，见 [03 数据模型与正确性不变量](03-data-model-correctness.md)）。
4. **调度触发**：DB 轮询 + `FOR UPDATE SKIP LOCKED`（简单、可验证、靠约束兜底；代价是空轮询与轮询延迟）对比时间轮（内存快、要重建）与 MQ 延迟消息（解耦，但延迟、重复与对账复杂）。本项目选 DB 轮询，分片与事件驱动放在演进（Q41–Q48）。
5. **派发与执行**：控制面/数据面分离；push（Scheduler 推给常驻 Worker）与 pull 的取舍；本项目用 gRPC 服务端流：Worker 先 Ack、再执行 HTTP 回调、终帧 Result（Q11），用 `ack_deadline`/`exec_deadline` 两个 deadline（Q35）加回收器收口（Q28）。
6. **正确性**：attempt 唯一标识 + 状态条件写库、单活跃 attempt 唯一索引、物化唯一键、幂等键；对外承诺 at-least-once，要求业务按 execution 幂等（Q24），不宣称 exactly-once。
7. **高可用**：控制面选主（etcd Session + Campaign + Leader Key Watch，Q16–Q18），数据面多副本；数据库主从 + 多主机 DSN；四类故障演练（Q36–Q40）。
8. **可观测**：积压、派发结果、回收、租约、迟到结果等指标，告警，审计事件（[06 性能基线、可观测性与审计](06-performance-observability.md)）。
9. **取舍与演进**：先做正确性核心，再补安全、租户、分片、事件驱动（Q5、Q41–Q49）；主动说明验证范围是单机 compose + CI，不是生产流量。

**追问与加分点**：① 为什么先讲语义和容量？——它们决定调度模型、表结构与存储选型；② 3 分钟白板怎么压缩？——只画三件套（Scheduler、Worker、PostgreSQL）与一次执行的步骤（Q8），其余等追问；③ 你做的和这里讲的一样吗？——一样的部分能指到文件与证据，没做的是延伸（Q5、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）。

**陷阱**：不要一上来堆组件（Kafka、分片、多租户）；不要把延伸设计说成本项目已实现。

### [P1] Q51. 为什么用 etcd Session + Campaign，不用 K8s Lease / StatefulSet 单副本 / DB 行锁 / Redis 锁？（归属 §C）

**一句话回答**：一是环境：项目在 compose 和 K8s 两套环境都要跑，etcd 是两者都有的协调层，Worker 注册表也用它；二是语义：etcd 提供 Lease（带 TTL 的租约，到期自动删 key）、Watch（变更通知）、Revision（全局版本号）与 Raft 多数派，选主和 Worker 注册能共用一套协调组件；其他方案各有绑定或缺口。

**展开**：
- **K8s Lease API**：K8s 自带、适合纯 K8s 部署，但绑定 Kubernetes；本项目的 compose 演练栈和本地运行没有 K8s，Leader 切换演练（Q36）也跑在 compose 上。另外 K8s 清单本身不部署 etcd，ConfigMap 的 etcd 端点指向外部服务（[configmap.yaml:10](../deploy/kustomize/base/configmap.yaml)）。
- **StatefulSet 单副本**：进程内最简单，但滚动更新、节点故障时没有自动接管；「副本数 = 1」等于单点，多副本就回到选主问题。
- **数据库行锁 / lease 表**：可行（锁一行或维护 `holder, expires_at`），但多数派与无主检测要自己处理心跳、时钟与网络分区；PostgreSQL 没有 Watch，轮询增加 DB 压力；会话断开时锁会释放，但进程挂起、网络分区时未必。
- **Redis 锁（SET NX PX + 续约）**：需要额外续约与防脑裂；主从异步复制下主切换可能短暂双持锁；Redlock 在时钟/网络分区下的安全性有争议；Redis 也不在项目依赖里。
- **etcd 的得与失**：得——Session/Lease/Campaign/Resign/Watch/Revision 现成，与 Worker 注册共用，Raft 由 etcd 保证 quorum（多数派）；失——多一个中间件依赖，etcd 整体不可用时控制面暂停（Q20）；选主只是减少并发，数据库不变量仍是底线（Q17）。

**追问与加分点**：① K8s 上能不能换 Lease？——能作为部署在 K8s 且不想运维 etcd 时的替代，但要重写接口并同时支持 compose；② 为什么不把选主放进 PostgreSQL？——技术可行，但要自建心跳/租约/看门狗，且 Worker 注册仍要 etcd，不如统一。

**陷阱**：不要说「etcd 是唯一正确方案」；不要说「etcd 挂了也绝对安全」——etcd 不可用时控制面会暂停（Q20）。

### [P1] Q52. Scheduler 与 Worker 之间网络分区会怎样？（归属 §C）

**一句话回答**：Scheduler 侧看到的只是 gRPC 流断开或 RPC 失败，attempt 留在 `pending_ack` 或 `running`，到 `ack_deadline`/`exec_deadline` 被回收重试；如果 Worker 与 etcd 的链路是通的，它的租约不会过期、注册表里仍在，rendezvous 哈希在快照不变时会把重试又派给同一个 Worker，直到分区恢复或 `max_attempts` 耗尽；Worker 侧可能仍在执行回调，结果可能写不回、副作用可能重复——仍是 at-least-once，不是「任务丢了」。（推演 + 代码依据；仓库没有专门的分区演练。）

**展开**：
- **Scheduler 侧**：分区表现为 `Execute` RPC 失败或 `stream.Recv()` 报错（[dispatcher.go:206-215](../internal/dispatcher/dispatcher.go)、[dispatcher.go:229-234](../internal/dispatcher/dispatcher.go)），`handleAttempt` 记日志后返回、不写结果——日志也写明「依赖 ack-timeout / exec-timeout recovery」。attempt 的状态未被改动：没收 Ack 是 `pending_ack`，Ack 落库后是 `running`。
- **超时回收**：回收器按 DB 时间扫描 `ack_deadline`/`exec_deadline`（Q28、Q35）把 attempt 关成 `ack_timeout`/`exec_timeout`，execution 在 `attempt_count < max_attempts` 时回到 `pending` 并按退避重排（Q31）。
- **重试选谁**：`PickWorker` 用 `executionID:workerID` 做 rendezvous 哈希、不含 attempt 号（Q38）；若注册表快照不变、Worker 的 etcd 租约还活着，重试会稳定地再次选中同一个 Worker。分区只断 Scheduler–Worker、不断 Worker–etcd 时，这种「租约活着但不可达」会比进程被杀持续更久。
- **Worker 侧**：流断开会让 `stream.Context()` 被取消、HTTP 请求被取消（[worker.go:147-152](../internal/worker/worker.go)），但取消是尽力而为：下游可能已经收到并处理了请求；若分区发生在 Ack 之后、结果回传之前，结果可能送不到 Scheduler（即使送到，attempt 已被回收时也会被写库守卫拒绝，Q27）。
- **恢复**：在 `ack_deadline`/`exec_deadline` 之前恢复，迟到 Ack/Result 仍可能被接受；在回收之后恢复，写库命中 0 行 → `stale_results_total`。结论仍是 at-least-once，业务按 execution 幂等（Q24）。

**追问与加分点**：① 这和「Worker 被杀」有什么区别（Q38）？——被杀的 Worker 租约到期、被移出注册表，重试会选别的 Worker；纯网络分区时租约可能仍在，重试可能反复命中同一个不可达 Worker；② 怎么改进？——`timeout_ms` 要大于「租约 TTL + Watch 传播」，重试可尝试不同 Worker、Worker 侧失败计数与熔断；③ 为什么不能靠「流断了就立刻重试」？——Scheduler 无法区分「Worker 没收到」「Worker 收到在跑」「网络断但下游已执行」。

**陷阱**：不要说分区期间「任务丢了」或「一定不会重复」；不要把「流断开」当成「回调没执行」的证据。

### [P2] Q53. 滚动升级与协议、表结构兼容怎么做？（归属 §F）

**一句话回答**：分三层——proto 只做向后兼容的增量（只加新字段、不改/不复用已有字段号，旧 Worker 忽略未知字段、新 Scheduler 容忍旧 Worker 的缺省值）；数据库迁移只做 expand-contract（先加列/索引并兼容旧代码，再切读写，最后清理；当前迁移器只执行 `*.up.sql`，没有 down）；发布顺序上先跑迁移 Job（PreSync，`sync-wave: "-5"`）再滚动 Deployment，新旧 Leader 会短暂重叠，靠任期退出与数据库不变量兜底。

**展开**：
- **协议**：当前只有 `WorkerService.Execute` 一个 RPC（[worker.proto:7-10](../api/proto/tick/v1/worker.proto)），请求/响应是 proto3。新增字段（例如未来的 retryable 或租户标识）旧二进制会忽略，新二进制收到旧 Worker 的响应时未设置字段取默认值；不要改既有字段语义，不要删除或复用字段号。如果加新 RPC 或改变事件语义，需要两个版本并行，或先升级 Worker（Worker 是无状态副本，可独立滚动升级）。
- **表结构**：迁移器在 advisory lock 下按文件名字典序执行 `*.up.sql`，每个文件一个事务并登记 `schema_migrations`；只 glob `*.up.sql`，没有 down 迁移（[migrate.go:27-84](../internal/store/migrate.go)）。滚动升级必须 expand-contract：先加可空列/默认值或新表、代码双写/兼容读，确认旧版本退出后再切读，最后清理；大表索引用 `CREATE INDEX CONCURRENTLY`。当前读查询用显式列清单（如 [schedules.go:15](../internal/store/postgres/schedules.go) 的 `scheduleCols`），加列本身不破坏旧代码。
- **发布顺序与 Leader 重叠**：`tick-migrate` 是 Argo CD PreSync hook、`sync-wave: "-5"`、`backoffLimit: 3`、`ttlSecondsAfterFinished: 3600`（[migration-job.yaml:8-16](../deploy/kustomize/base/migration-job.yaml)）；后续资源按 wave -1（Namespace/ConfigMap/Secret）→ 0（Services）→ 1（Scheduler Deployment + PDB）→ 2（Worker Deployment + PDB）→ 3（可观测配置）同步（[application.yaml:24-30](../deploy/argocd/application.yaml)）。滚动中旧 Leader 收到 SIGTERM 会取消根 ctx、退出循环并 `Resign`（Q16）；即使新旧版本短暂重叠，`runTerm` 等循环退出（Q4）+ 数据库不变量（Q17）保证数据正确。Argo CD 尚未在真实集群运行（Q5）。
- **回滚**：镜像可回滚到上一 tag；但数据库迁移没有 down，回滚前要确认旧版本仍兼容新表结构（expand 阶段做得好才能安全回滚），破坏性清理放到下一版。

**追问与加分点**：① 为什么不能直接改 proto 字段语义？——旧 Worker 还在跑，混合版本会解释不一致；② 迁移失败怎么办？——PreSync hook 失败会阻止后续同步，`backoffLimit: 3` 重试；每个迁移文件单事务，失败只回滚该文件；③ 怎么验证兼容？——在 staging 同时跑旧/新 Worker 与 Scheduler，加契约测试与演练；④ 现在没有运行时 schema 版本校验——绕过迁移 Job 手工改表会失效。

**陷阱**：不要说「滚动升级零风险」；不要忽略没有 down 迁移与旧版本兼容约束；不要直接做破坏性 DDL。

### [P1] Q54. 这个项目的 HTTP API 怎么设计？有哪些不足？（归属 §B）

**一句话回答**：资源建模是「schedule 是定义、execution 是一次计划触发、audit 挂在 execution 下」，创建用 `Idempotency-Key` + 201/`Location`（重放 200 + `Idempotent-Replayed: true`），错误按 400/404/409/500 映射；不足是无鉴权、无限流、无分页游标、500 响应直接回显 `err.Error()`、`/readyz` 只 ping 数据库。

**展开**：
- **路由**（[api.go:35-44](../internal/api/api.go)）：`POST /v1/schedules` 创建；`GET /v1/schedules/{id}` 查询；`POST /v1/schedules/{id}/pause`、`.../cancel` 改状态；`GET /v1/executions?schedule_id=&status=&limit=` 列表；`GET /v1/executions/{id}` 单条（含 attempts）；`GET /v1/executions/{id}/audit` 审计；`GET /healthz`、`/readyz`、`/metrics`。业务接口都在 `/v1` 下，便于后续版本演进；探针与指标不在 `/v1` 下。
- **创建与幂等**：成功 201 + `Location`；相同 `Idempotency-Key` 重放返回 200 + `Idempotent-Replayed: true` 和原 schedule（[api.go:110-116](../internal/api/api.go)、[e2e_test.go:168-179](../test/integration/e2e_test.go)）。key 读 `Idempotency-Key` 头，也接受 body 的 `idempotency_key`（头优先，[api.go:102-104](../internal/api/api.go)）；服务端不比对请求指纹，同 key 不同 body 会静默返回原 schedule（Q26）。
- **校验与默认值**：IANA 时区（默认 UTC）、`timeout_ms ∈ (0, 86400000]`（默认 30000）、`max_attempts ∈ [1,100]`（默认 3）、`backoff.max_ms >= base_ms >= 0`（默认 1000/60000）、callback method 限 GET/POST/PUT/PATCH/DELETE、url 必须绝对 http(s)（[api.go:119-218](../internal/api/api.go)）。
- **错误码**：JSON 解析/字段校验失败 400；资源不存在 404；pause/cancel 的状态迁移不合法 409（[api.go:261-266](../internal/api/api.go)）；内部错误 500（目前多数分支直接回显 `err.Error()`）。
- **不足（诚实）**：无鉴权/限流/TLS（Q5）；列表只有 `limit`（默认 100、最大 500）与 `ORDER BY id DESC`，没有游标分页，数据量大时只能取前 N 条（[queries.go:66-100](../internal/store/postgres/queries.go)）；查询 schedule 原样返回 `callback_headers/body`，未脱敏；`/readyz` 只检查 DB（[api.go:343-351](../internal/api/api.go)，Q20）。
- **怎么改**：鉴权中间件与租户上下文、keyset 分页（`before_id` 游标）、统一错误码与 request_id、访问日志/限流、500 通用错误文案（[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §4.1、§4.5）。

**追问与加分点**：① 为什么幂等键走 Header？——约定俗成、不污染业务字段，同时兼容 body 字段；② 201 与 200 怎么选？——首次创建 201 + Location，重放不是新资源所以 200 + 重放标记；③ pause/cancel 为什么 409？——状态机只允许 `active→paused`、`active|paused→canceled`，冲突返回 409 让调用方重读状态（[schedules.go:142-167](../internal/store/postgres/schedules.go)）。

**陷阱**：不要说「API 已经生产可用」；不要忘了说明幂等键只覆盖 schedule 创建、且不比对请求指纹。

### [P0] Q55. 这个项目是不是 AI 写的？你贡献了什么？（归属 §A）

**一句话回答**：按 [01 项目速览、简历口径与介绍稿](01-project-overview.md) §9.3 与 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) §6 的统一口径回答：这是个人项目，需求拆解、架构取舍、表结构与验收口径由我主导，演练、证据与文档由我整理，代码实现阶段有 AI 辅助；我能对关键路径指到文件和行号并解释为什么这样设计——不要说「每一行都是我手写的」，也不要回避 AI 辅助。（按你的真实经历调整：哪部分主导、哪部分被辅助，如实说。）

**展开**：
- **承认事实**：代码实现有 AI 辅助，不假装每行手写；面试官更在意你能否解释与维护，而不是否认工具。
- **说明你主导的部分**（对应仓库里能复核的产出）：需求与边界（at-least-once、不做 exactly-once）、表结构与不变量（`UNIQUE (schedule_id, scheduled_at)`、`attempts_one_active_uq`、CHECK、`fence_token`）、选主与回收的取舍（Session + Leader Key Watch、单条 CTE）、验收口径（4 条不变量 SQL、4 类故障演练、物化基线）。
- **用细节证明掌握**（主动递话题）：为什么 Leader Key 被删但租约还在时还需要额外 Watch（Q18）；为什么回收用一条数据修改 CTE 而不是先查后改（Q28）；为什么 `fence_token` 是「attempt 标识 + 状态条件」、不是比较大小的经典 fencing token（Q27）；旧证据 summary.md 里的「0→1 acquisitions」为什么不能引用（Q19，旧脚本统计口径 bug，脚本与 README/SKELETON 已更正）；时钟偏快/偏慢分别影响什么（Q34）。
- **边界与复盘**：没上过生产、没在真实 K8s 部署；演练 04 暴露的 cron + `Idempotency-Key` bug 与 DSN `connect_timeout` 问题（Q39）说明「真实依赖 + 真实故障」的价值。

**追问与加分点**：① 「那你怎么保证代码是对的？」——29 个测试函数（19 单测 + 10 集成）、CI 4 个 job、4 类演练与不变量 SQL（[07 测试、CI/CD 与部署交付](07-engineering-delivery.md)）；② 「挑一个文件讲讲？」——按 Q16/Q28/Q29 的准备讲 `election.go`、`reclaim.go`、`dispatcher.go`/`result.go`；③ 「AI 写的能维护吗？」——关键路径有测试与证据锁定，接口清晰，自己维护时能定位。

**陷阱**：不要说「每一行都是手写的」；不要把所有东西都说成自己主导却答不出细节；被追问时打开具体文件讲代码，而不是背标签。

## 自测清单

> 每题先自己口述一遍再展开对照；考前用 [10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md) 过一遍白板流程。

1. 用 40 秒讲清架构：三个组件、etcd 和 PostgreSQL 分别负责什么？
<details><summary>参考答案</summary>

Scheduler（N 副本，任意副本提供 HTTP API；etcd 选主后 Leader 跑 materializer / dispatcher / reclaimer / registry-watch 四个循环）；Worker（N 副本，etcd 5s 租约注册，gRPC 服务端流 Execute 先回 Ack、再 HTTP 回调并回 Result）；PostgreSQL 是唯一事实来源（四张表 + 部分唯一索引 + CHECK + fence_token）；etcd 只做选主与 Worker 目录。可补 2,076.69 exec/s、1.060s 接管、4/4 演练。

</details>

2. etcd 选主里 `sess.Done()` 和 Watch 自己的 Leader key 各防什么？只留一个会怎样？
<details><summary>参考答案</summary>

`sess.Done()` 反映租约丢失（KeepAlive 失败/租约过期/被 revoke），防「etcd 认为我租约没了」；Watch 自己的 key 防「key 被外部删除或改写而租约还在」——演练 01 的 `etcdctl del` 正是这种。只留 Watch 不够：网络分区时租约丢了但 key 可能还没删；只留 `sess.Done()` 不够：删 key 不 revoke 租约，旧 Leader 会继续当僵尸。

</details>

3. 为什么系统不是 exactly-once？说出两个重复窗口和业务配合方式。
<details><summary>参考答案</summary>

DB 事务覆盖不了外部 HTTP 回调的副作用。例：Worker 已执行回调但进程被杀没回 Result（演练 02）；Leader Ack 后失主、结果没落库（演练 01）；ACK 超时误判；下游已处理但 Worker 超时。业务必须用唯一键/UPSERT 等做幂等，可把 `schedule_id + scheduled_at` 或业务单号放进回调；当前协议不会自动注入 `execution_id`。另外，at-least-once 是尝试语义，不保证最终成功：用尽 `max_attempts` 会进入终态 `failed`，misfire 默认跳过。

</details>

4. `fence_token` 的 SQL 守卫是什么？为什么不是比较大小？
<details><summary>参考答案</summary>

`attempts.fence_token BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY`，认领插入时 `RETURNING`。`MarkAcked` 是 `WHERE fence_token=$1 AND status='pending_ack'`，`ApplyResult` 是 `WHERE fence_token=$1 AND status='running'`。旧 attempt 被回收后状态已不是活跃态，旧 token 永远命中 0 行 → `Applied=false`、`stale_results_total`++。不是 `fence_token > $1` 比较：旧 attempt 的结果只带旧 token，新 attempt 是另一个 token，关键是等值 + 状态；它也不是经典 fencing token，不栅栏外部回调副作用。

</details>

5. 演练 01 的 1.060s 和 70ms 分别是什么口径？
<details><summary>参考答案</summary>

1.060s 是从执行 `etcdctl del` 前到轮询到新 Leader `tick_scheduler_leader==1` 的墙钟时间（含 docker exec、Watch、旧 Leader 退出、新 Leader 竞选、50ms 轮询）；日志级 key lost→acquired 约 8ms。70ms 是 attempt 1 的 `exec_deadline` 到被新 Leader 回收的间隔；因为 `timeout_ms=24s`，回收发生在 ACK 后 24.070s。新 Leader 回收间隔为 200ms 且当时只有 1 条过期，所以 deadline 后几十毫秒就扫到；回收延迟没有固定 1s 上界（Q23：`RecoveryBatch` 默认 100，过期多时要多轮，ticker 可能丢 tick）。

</details>

6. 为什么 cron 的 Idempotency-Key 不能透传到 execution？修复和回归测试是什么？
<details><summary>参考答案</summary>

`executions_idem_key_uq` 是全局部分唯一索引；cron 每次触发若都用同一 key，第 2 次起会被 `ON CONFLICT DO NOTHING` 静默吞掉，cron 只跑一次。修复：只有 `once` 且 `IdempotencyKey != nil` 才写入 execution（[materialize.go:84-87](../internal/store/postgres/materialize.go)）。回归测试：cron 写入 key 后连续两轮物化，每轮 claimed=1/created=1/duplicates=0，最终 2 条 executions（[store_test.go:162-190](../test/integration/store_test.go)）。schedule 创建层的幂等对 cron 仍有效。

</details>

7. 回收和结果写入并发谁赢？`exec_deadline` 是硬截止吗？
<details><summary>参考答案</summary>

两者都先锁 attempts 行，先拿锁者赢。结果先提交则回收 `SKIP LOCKED` 跳过或条件不满足；回收先提交则结果 `UPDATE ... WHERE fence_token=$1 AND status='running'` 重判为 0 行，返回 `Applied=false`，记 `stale_results_total`。两条路径加锁顺序一致（attempts→executions），不会因彼此形成环形等待（PostgreSQL 仍可能因其他并发报 `40P01`，由循环重试）。不是硬截止：结果若在 `exec_deadline` 之后、回收扫描之前先锁到行，仍会被接受；deadline 是回收扫描线。

</details>

8. Worker 强杀后 6.546s 怎么来的？`timeout_ms` 应该怎么配？
<details><summary>参考答案</summary>

Worker key 绑 5s etcd 租约，SIGKILL 无法续约也无法撤销，租约到期 etcd 删 key，Leader 的 Watch 收到 DELETE 才移除；6.546s 含 5s TTL、最后一次续约余量、docker kill 命令与 0.1s 轮询开销（脚本口径），注册表 7.076s 降为 1。`timeout_ms` 应明显大于「租约 TTL + Watch 传播」，否则回收可能早于摘除、重试又派给死 Worker（且 rendezvous 不含 attempt 号，在注册表快照不变时会稳定再选它）；演练用 10000ms。可缩短租约 TTL（下限 1s）或做优雅下线 revoke 租约。

</details>
