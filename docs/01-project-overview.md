# 01 项目速览、简历口径与介绍稿

> 适用读者：正在准备中国大厂后端 / 基础架构 / 云原生 / 数据库岗位面试、工程基础偏初级的求职者。目标：15 分钟看懂 tick-scheduler，能写简历、能开口讲、被追问时不露馅。
>
> 事实基准：2026-12-28 仓库当前工作区。优先级为 源码、测试、演练证据、CI 配置 > [README.md](../README.md) > [SKELETON.md](../SKELETON.md)。正文数字统一用 2026-12-28 实测与已验证记录；简历原始基线只在第 9 节「口径说明」里对比出现。

**术语约定**：**Scheduler（调度器）**是负责选主、物化、派发与回收的 Go 进程；**Worker（执行器）**是接收任务并执行 HTTP 回调的 Go 进程；**etcd（分布式键值存储）**保存选主租约与 Worker 注册表；**PostgreSQL（关系型数据库）**是唯一事实来源；**Leader（领导者）**是当前持有选主租约的 Scheduler 实例；**term（任期）**是一次当选到失去租约之间的时间段；**lease（租约）**是 etcd 中带过期时间的会话；**materialize（物化）**是把到期 schedule 变成 execution；**dispatch（派发）**是为 pending execution 创建 attempt 并推给 Worker；**reclaim（回收）**是判定超时 attempt 失败并决定重试或终结；**idempotent（幂等）**是同一请求重复提交不产生额外效果；**fence_token（尝试栅栏令牌）**是 `attempts` 表的 `GENERATED ALWAYS AS IDENTITY` 主键，用来唯一标识一次派发尝试；ACK / 结果写入用 `WHERE fence_token=$1 AND status=...` 做等值 + 状态条件更新，attempt 离开活跃态后迟到结果就命中 0 行被拒（它不是经典意义上由资源端比较 token 大小生效的 fencing token）；**gRPC** 是 Google 开源的远程过程调用框架；**CTE（Common Table Expression，公用表表达式）**是 SQL 中在单条语句内组织的临时结果集；**compact（压缩）**是 etcd 清理旧历史版本、使旧 revision 的 Watch 失效的操作；**Equal Jitter（等抖动）**是在指数退避上乘 `0.5 + rand×0.5`（rand ∈ [0,1)）随机因子的退避策略，结果落在 `[base/2, base)`；**P99（99 分位延迟）**是 99% 请求不超过的延迟值；**CI/CD** 是持续集成 / 持续交付；**Kubernetes（K8s）**是容器编排平台；**IDENTITY** 是 PostgreSQL 的自增列语法。

---

## 1. 读完这篇你能回答什么

- 用 1 句话、3 句话、30 秒、2 分钟分别讲清 tick-scheduler 是什么、解决什么问题、怎么实现。
- 画出架构图，并说清 Scheduler 的四个 Leader 循环、Worker 的 gRPC 回调链路、PostgreSQL 为什么是唯一事实来源。
- 报出 13 项核心设计与代码位置：选主与任期、物化幂等、`fence_token` 结果栅栏（等值 + 状态条件）、创建幂等、单 CTE 回收、Worker 租约注册与 compact 重同步、失败重试与 Equal Jitter、gRPC 流式派发、4 类故障演练、5 万物化基线、指标告警审计、测试与 CI、镜像与部署交付。
- 说出每个关键数字的出处和口径：50,000 条物化 2,076.69 exec/s、P99 5.23 ms、4/4 演练 PASS、1.060 s 接管、8.313 s 主切换等。
- 写出经得起追问的简历条目，避开「exactly-once」「6 段 cron」「已上生产 K8s」这类翻车表述。
- 面对「这是你独立做的吗 / 你负责哪部分 / 上线过吗 / 规模多大」给出诚实、专业的回答。
- 知道下一步读哪篇文档、哪些话不能说、哪些边界必须主动交代。

---

## 2. 一句话与三句话版本

### 一句话版本

tick-scheduler 是一个 Go 实现的分布式定时任务调度系统：Scheduler 多副本通过 etcd 选主，由 Leader 负责物化、派发与回收，Worker 通过 gRPC 流接收任务并执行 HTTP 回调，PostgreSQL 是唯一事实来源；它提供的是 **at-least-once（至少一次尝试）**语义：已物化的 execution 在耗尽 `max_attempts` 之前会被至少尝试一次，失败、超时或结果不确定时可能重复回调，达到上限后终结为 `failed`；它不是 **exactly-once（恰好一次）**，也不保证每个 cron 时刻都一定产生 execution（misfire 按设计跳过、不补跑）。

### 三句话版本

1. **做什么**：支持 once 与 cron 定时任务，通过 HTTP 回调执行业务逻辑，并处理失败重试、超时回收、Leader 故障切换和 Worker 宕机。
2. **怎么做**：Scheduler 多副本用 etcd 选主，Leader 在任期 context 下运行 materializer、dispatcher、reclaimer、registry-watch 四个循环；Worker 以 5s 租约自注册并按 gRPC 服务端流先 ACK 再回传 Result；正确性靠数据库约束兜底，包括部分唯一索引、`fence_token`（IDENTITY 主键，配合 `WHERE fence_token=$1 AND status=...` 条件更新）、CHECK 约束（数据库列级取值校验）和单条 CTE 回收。
3. **怎么证明**：5 万到期 schedule 物化基线 2,076.69 exec/s、P99（99 分位延迟）5.23 ms、重复 0；4 类故障演练 4/4 PASS，每类都校验 4 项不变量为 0；另有 23 个指标、12 条告警、4 个 Dashboard、4 个 CI job 与 GHCR 镜像发布。

---

## 3. 架构一图看懂

```mermaid
flowchart LR
  C["API 调用方"] -->|"HTTP + Idempotency-Key"| API["HTTP API :8080"]
  subgraph SC["Scheduler 副本 x N"]
    API
    EL["election 选主"]
    MAT["materializer x4"]
    REC["reclaimer"]
    DIS["dispatcher"]
    REG["registry Watch"]
  end
  subgraph WC["Worker 副本 x M"]
    WREG["5s 租约自注册"]
    EXE["gRPC :9091 + HTTP 回调"]
  end
  EL <-->|"Session + Campaign"| ETCD[("etcd x3")]
  REG <-->|"Get 快照(R) + Watch(rev)"| ETCD
  WREG <-->|"KeepAlive"| ETCD
  MAT -->|"SKIP LOCKED 物化"| PG[("PostgreSQL")]
  REC -->|"单 CTE 回收"| PG
  DIS -->|"认领 + 结果落库"| PG
  API -->|"读写"| PG
  DIS -->|"gRPC 流 Ack / Result"| EXE
  EXE -->|"HTTP 回调"| TARGET["业务回调目标"]
```

**照着这张图讲 7 句话**

1. 客户端调用任意 Scheduler 副本的 HTTP API 创建或查询任务；API 不要求打通 Leader，因为 PostgreSQL 是唯一事实来源。
2. Scheduler 多副本通过 etcd 的 Session + Campaign 选主；etcd 自身用 Raft（一致性复制协议）维护选主状态，默认选举租约 TTL 10s。
3. Leader 在 `termCtx` 下启动四个循环：materializer ×4 领取到期 schedule 并物化；dispatcher 认领 pending execution 并推给 Worker；reclaimer 回收超时 attempt；registry-watch 先 `Get` 快照得 revision R，再以 `WithRev(R)` 从 R 开始 etcd Watch（键变化监听机制）维护 Worker 注册表（R 的事件可能重放一次，PUT / DELETE 幂等无害）。
4. Worker 进程用 5s 租约自注册到 etcd；收到派发后先回 ACK，再执行 HTTP 回调（callback），最后回传 Result。
5. 所有状态变更都在 PostgreSQL 事务中完成：物化用 `FOR UPDATE SKIP LOCKED`（行级锁，遇到已锁行直接跳过），回收收敛为单条 CTE（Common Table Expression，公用表表达式），结果写入用 `WHERE fence_token=$1 AND status='running'` 做等值 + 状态条件更新，attempt 离开活跃态后的迟到结果命中 0 行被拒。
6. 一旦实例感知到租约丢失或 Leader Key 被删（`sess.Done()` 或 Leader Key Watch 触发），`termCtx` 被 cancel，四个循环全部退出；新 Leader 接管后，旧 Leader 留下的 pending_ack / running attempt 会在 ack_deadline / exec_deadline 到期后被回收并重试（达到 `max_attempts` 则终结为 failed）。
7. 可观测与交付：Scheduler 暴露 18 个、Worker 暴露 5 个指标，由 Prometheus（指标采集与告警系统）与 Grafana（可视化面板）消费；CI/CD（持续集成 / 持续交付）跑测试和清单校验，tag 触发 GHCR（GitHub Container Registry，镜像仓库）发布，部署侧用 Kustomize（Kubernetes 清单渲染工具）与 Argo CD（GitOps 持续交付工具）编排。

---

## 4. 项目拆解矩阵

> 用法：面试前逐行自问「问题是什么、我做了什么决策、代码在哪、拿什么证据、被追问怎么答」。路径均可点击，行号已按 2026-12-28 源码核对。共 13 行，覆盖项目全部卖点。

**面试策略（别把矩阵背成清单）**：自我介绍只主动讲 3 个硬核点——选主与任期（第 1 行）、正确性下沉数据库（第 2 / 3 / 5 行）、4 类故障演练 + 物化基线（第 9 / 10 行）；其余数字型卖点等面试官点到再展开。

| # | 简历卖点 / 能力 | 要解决的问题 | 设计决策 | 代码位置 | 验证证据或数字 | 面试可能怎么追问 |
|---:|---|---|---|---|---|---|
| 1 | 选主与任期（term）控制 | 多副本同时跑循环会重复派发；旧 Leader 失联后变成「僵尸」继续写库 | etcd Session（默认 TTL 10s）+ Campaign 选主；`sess.Done()` 与 Leader Key Watch 任一触发即 cancel `termCtx`；`runTerm` 等四个循环 `wg.Wait()` 都退出后才 resign 并重新参选。选主保证 quorum 正常时不会同时发出两个有效 Leader key，但不承诺「任意时刻只有一个实例访问 DB」：旧 Leader 在感知失权前可能有短暂窗口，安全靠数据库不变量兜底 | [election.go:88](../internal/election/election.go)、[scheduler.go:61](../internal/scheduler/scheduler.go)、[config.go:53](../internal/config/config.go) | 演练 01：删 Leader Key 后 `scheduler-b` **1.060s** 接管；旧 Leader `loop_running=0, leader=0`；日志 key lost→acquired 约 **8ms**；测试 [election_test.go](../test/integration/election_test.go) | 租约 10s 为什么能秒级接管？为什么要 Watch Leader Key？Session 未过期但 key 被删会怎样？能保证任意时刻只有一个实例写 DB 吗？ |
| 2 | 物化幂等与 SKIP LOCKED | 到期 schedule 在并发物化、重试、新旧 Leader 重叠时被重复生成 execution | 单事务 `SELECT ... WHERE status='active' AND next_run_at <= $1 ORDER BY next_run_at,id LIMIT $2 FOR UPDATE SKIP LOCKED`；Go 侧计算下一次触发；逐条 `UPDATE schedules` + `INSERT executions ... ON CONFLICT DO NOTHING`；最终底线是 `UNIQUE(schedule_id, scheduled_at)` | [materialize.go:38](../internal/store/postgres/materialize.go)、[0001_init.up.sql:54](../internal/store/migrations/0001_init.up.sql)、[materializer.go:39](../internal/materializer/materializer.go) | 压测 50,000 条到期 schedule：`duplicate_groups=0`、`duplicates_metric=0`；集成测试 `TestMaterializeConsistencyAndIdempotency`；4 项不变量中 `duplicate_materialization=0` | 有唯一索引了为什么还要 `SKIP LOCKED`？为什么冲突后仍要推进 `next_run_at`？cron 漏触发（misfire）怎么办？ |
| 3 | `fence_token` 结果栅栏（attempt 标识 + 状态条件） | 旧 Worker、旧 Leader 或并发回收产生的迟到结果覆盖新状态 | `attempts.fence_token BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY`，由数据库序列生成，单库内唯一递增（允许跳号）；ACK 更新 `WHERE fence_token=$1 AND status='pending_ack'`；Result 更新 `WHERE fence_token=$1 AND status='running'`；命中 0 行即视为陈旧结果并计 `stale_results_total`。SQL 里不比较 token 大小，旧结果被拒是因为 attempt 已离开活跃态或 token 不匹配；它不是经典 fencing token，也栅栏不了外部 HTTP 副作用 | [0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)、[result.go:57](../internal/store/postgres/result.go)、[dispatch.go:156](../internal/store/postgres/dispatch.go) | 演练 01 attempt 1→2 的 `fence_token` 1→2；集成测试 `TestApplyResultFencingAndBackoff`；回收与结果并发时「谁先拿到 attempts 行锁谁赢」 | SQL 里有没有比较 token 大小？Worker 回传的 `Result.fence_token` 会被校验吗？主从切换后 token 还单调吗？为什么说它不是经典 fencing token？ |
| 4 | 创建幂等 Idempotency-Key | 客户端超时重试创建请求，生成重复 schedule 或重复执行 | `schedules_idem_key_uq` 部分唯一索引 + `INSERT ... ON CONFLICT (idempotency_key) ... DO NOTHING`，冲突后回查并返回 `replayed=true`；首次 201 + `Location`，重放 200 + `Idempotent-Replayed: true`；只有 once 把 key 透传到 `executions.idempotency_key`，cron 每次触发独立 | [schedules.go:94](../internal/store/postgres/schedules.go)、[materialize.go:78](../internal/store/postgres/materialize.go)、[api.go:102](../internal/api/api.go)、[0001_init.up.sql:39](../internal/store/migrations/0001_init.up.sql) | 压测：`idempotency_replay_executions=1`、`idempotency_replay_returned_same_schedule=true`；回归测试 [store_test.go:162](../test/integration/store_test.go)；演练 04 中带 key 的 cron 持续产生多条 execution | 为什么 cron 不能继承 key？同 key 不同 body 会怎样？key 会过期吗？ |
| 5 | 单 CTE 回收（ack_timeout / exec_timeout） | 超时的 pending_ack 或 running attempt 要同时完成关 attempt、推进 execution、算退避、写审计，且并发回收互不阻塞 | `ReclaimExpired` 一条语句四个 CTE：`expired`（`FOR UPDATE SKIP LOCKED`）→ `closed_attempts` → `decided`（重试或终结，SQL 内算退避）→ `audited`（`CROSS JOIN LATERAL` 一次写 2 条审计）；全过程一个事务 | [reclaim.go:23](../internal/store/postgres/reclaim.go)、[reclaimer.go](../internal/reclaimer/reclaimer.go) | 演练 01：attempt 1 在 24s `exec_deadline` 后 **70ms**（ACK 后 24.070s）被回收为 `exec_timeout`，attempt 2 成功；集成测试 `TestReclaimCTE`、`TestReclaimExhaustedImmediately`；不变量 `terminal_attempt_missing_audit=0` | 为什么收敛成一条 CTE？`audited` 没被外层引用为什么仍执行？和结果写入并发时谁生效？ |
| 6 | Worker 租约注册与 compact 重同步 | Worker 扩缩容或宕机后，Leader 要维护一份尽量实时的 Worker 列表；etcd 历史被压缩时 Watch 会失效 | Worker 用 etcd Session + 5s lease `Put` 注册 key，value 为 `{id,grpc_addr,started_at,version}`；registry 先 `Get` 快照得 revision R，再 `Watch(prefix, WithRev(R))`：etcd 的 start_revision 是包含式的，从 R 开始，R 处的事件可能重放一次，PUT / DELETE 幂等所以不漏不错；旧版代码注释曾写 `rev+1`（与实现不一致），已于 2026-12-28 修正为 `WithRev(R)`；收到 Watch 关闭或 compact（etcd 压缩历史版本使旧 revision 不可读）时全量重同步并 `registry_resync_total++` | [registrar.go:78](../internal/worker/registrar.go)、[registry.go:118](../internal/registry/registry.go)、[config.go:91](../internal/config/config.go) | 演练 02：kill 后 etcd key **6.546s** 过期、注册表 **7.076s** 后降为 1，attempt 2 由 `worker-b` 成功；测试 [registry_integration_test.go:29](../internal/registry/registry_integration_test.go) `TestRegistrySnapshotWatchAndCompactionResync` | Watch 从 R 而不是 R+1 开始会漏或重吗？旧注释为什么曾写 rev+1？compact 怎么注入测试？timeout_ms 为什么要明显大于 lease TTL？ |
| 7 | 失败重试与 Equal Jitter | 失败任务需要退避重试，又不能所有任务按同一间隔同时重试形成风暴 | 公式 `base_delay = min(max_ms, base_ms * 2^(attempt_no-1))`，`delay = base_delay * (0.5 + rand*0.5)`，rand ∈ [0,1)，结果落在 `[base/2, base)`；Equal Jitter（等抖动）；结果路径只有 base 由 Go 的 `backoff.BaseDelay` 计算，抖动与 `next_attempt_at` 由 SQL `now() + base * (0.5 + random()*0.5)` 计算；回收路径整条公式都在 SQL 内；两处共用同一规格，靠单测与集成测试防漂移；达到 `max_attempts` 则终结为 failed | [backoff.go:1](../internal/backoff/backoff.go)、[result.go:108](../internal/store/postgres/result.go)、[reclaim.go:50](../internal/store/postgres/reclaim.go)、[api.go:177](../internal/api/api.go) | 单测 `TestBaseDelay`、`TestEqualJitterBounds`、`TestDelayWithinEqualJitterRange`；集成测试 `TestApplyResultFencingAndBackoff`、`TestReclaimCTE`；演练 02 重试等待实测 164ms，落在 base 300 的 150–300ms 区间内 | 为什么选 Equal Jitter？4xx 和 5xx 会区别对待吗？结果路径的随机抖动在哪算？退避公式在 Go 和 SQL 两处维护如何防漂移？ |
| 8 | gRPC 流式派发与 HTTP 回调 | 需要区分「Worker 已接收」和「回调已执行完」，并在 Ack 后按任务自身 timeout 计时 | 服务端流 `Execute`：首帧 `Ack` 表示已接收，终帧 `Result` 表示回调完成；收到 Ack 时 `MarkAcked` 写 `ack_at` 与 `exec_deadline = ack_at + timeout_ms`；Worker 为每次回调创建带 `timeout_ms` 的 context（`context.WithTimeout` + `http.NewRequestWithContext`），`http.Client` 未设 `Timeout`、`ResponseHeaderTimeout=0`，超时由该 context 控制；非 2xx、超时、网络错误统一算失败并按策略重试 | [worker.go:140](../internal/worker/worker.go)、[dispatcher.go:178](../internal/dispatcher/dispatcher.go)、[worker.proto:9](../api/proto/tick/v1/worker.proto) | 演练 01/02 中流中断后由 `exec_timeout` 兜底并重试成功，`ack_timeout` 路径由集成测试覆盖；演练 04 正常回调耗时 1–4ms；e2e 测试覆盖超时失败 | 为什么用服务端流而不是普通 RPC？Ack 超时和 exec 超时分别什么时候触发？Worker 怎么选出来的？ |
| 9 | 4 类故障演练与不变量校验 | 高可用不能只靠设计图，需要可重复注入故障并留下证据 | 4 个脚本共用 `lib.sh` 与 `run-all.sh`：每次先重置 compose 栈、注入故障、采集 SQL / 指标 / 日志 / 时间线，最后校验 `verify-invariants.sql` 的 4 项不变量必须为 0 | [01-scheduler-leader-failover.sh](../hack/drills/01-scheduler-leader-failover.sh)、[run-all.sh](../hack/drills/run-all.sh)、[verify-invariants.sql](../hack/drills/verify-invariants.sql) | run-all **4/4 PASS**（80s/41s/37s/57s）；演练 01 接管 1.060s、回收 70ms；演练 02 key 过期 6.546s；演练 03 新 Raft Leader 2.096s（term 2→3）、控制面检查 2.719s 通过、Scheduler 未切主；演练 04 切换 8.313s、10.131s 恢复产出、6→12 快照、failed=0；4 项不变量均为 0 | 怎么证明没有重复活跃 attempt？演练 03 的「2.719s 恢复」是不是宕机 2.7s？演练 04 的 12/12 是最终总数吗？ |
| 10 | 5 万 schedule 物化基线 | 物化路径有没有可量化、可复现的吞吐与延迟基线 | `test/bench/materialize` 直接造 50,000 条到期 schedule（once / cron 各半），4 materializer × batch 200，统计吞吐、单条物化延迟 P99、重复组、幂等重放 | [main.go](../test/bench/materialize/main.go)、[local.json](../hack/bench/results/local.json) | **24.08s、2,076.69 exec/s、P99 5.23ms、执行 50,000 条、重复 0**；幂等重放返回同一 schedule 且 execution 数不增 | 这个吞吐能代表整个系统吗？P99 怎么算的？只测物化说明了什么、没说明什么？ |
| 11 | 指标 / 告警 / 审计 | 线上要能看见积压、失败、回收、迟到结果，并能追责到具体实例与 attempt | 23 个自定义指标（18 Scheduler + 5 Worker）；3 条记录规则 + 12 条告警；4 个 Grafana Dashboard 以 JSON 即代码管理，CI 解析 `metrics.go` 校验指标名；`audit_events` 带 `actor_id`，共 9 种事件 | [metrics.go:66](../internal/observability/metrics.go)、[tick-scheduler.rules.yaml:4](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)、[validate_dashboards.py:19](../scripts/ci/validate_dashboards.py)、[domain.go:51](../internal/domain/domain.go) | 校验脚本输出 4 dashboards / 23 catalog metrics；演练 01 审计 `actor_id` 区分 `scheduler-a` 与 `scheduler-b`；演练 04 每条成功 execution 固定 4 条审计 | 告警阈值怎么定的？为什么 loop_running 只覆盖三个循环（registry-watch 未打点）？为什么没有 `execution.created` 审计？ |
| 12 | 集成测试与 CI 门禁 | 并发、数据库约束、选主、端到端链路不能只靠单测；每次提交要能自动验证 | 单测 19 个 + integration tag 测试 10 个（真实 PostgreSQL + etcd，通过环境变量注入）；CI 4 个 job：unit（gofmt / vet / build / test）、race、integration（PG15 service + etcd v3.5.17，`-race`）、manifests（kustomize 渲染 + promtool（Prometheus 规则与配置校验工具）+ Dashboard 校验） | [ci.yml:12](../.github/workflows/ci.yml)、[store_test.go](../test/integration/store_test.go)、[e2e_test.go](../test/integration/e2e_test.go) | 共 29 个测试函数；README 记录 main @ `3e83a6a` 的 CI 4 个 job 全绿（run #52253883862）；首轮 CI 暴露脚本缺少可执行位，在 `0e95abd` 修复 | 集成测试怎么起依赖？为什么用真实 etcd 而不是 mock？race 能发现什么、不能发现什么？ |
| 13 | Docker / GHCR / Kustomize / Argo CD | 从代码到镜像到 Kubernetes 清单需要可复现、有顺序、能审计的交付链路 | 多阶段 Dockerfile：golang:1.27-alpine 构建、alpine:3.21 运行、`CGO_ENABLED=0`、非 root uid 10001、单镜像含 scheduler/worker/migrate；tag `v*` 触发 Buildx 推送 GHCR；Kustomize base + dev（2 副本）/ prod（3 副本、tag v0.1.1）；迁移 Job 为 Argo CD PreSync Hook（主同步前执行的钩子）+ `sync-wave: "-5"`（资源同步顺序编号），迁移内用 advisory lock（PostgreSQL 咨询锁）串行化 | [Dockerfile:3](../Dockerfile)、[release.yml:29](../.github/workflows/release.yml)、[migration-job.yaml:5](../deploy/kustomize/base/migration-job.yaml)、[application.yaml:8](../deploy/argocd/application.yaml)、[prod kustomization](../deploy/kustomize/overlays/prod/kustomization.yaml) | README 记录 tag `v0.1.1` 的 release run 成功，镜像 `:v0.1.1`、`:sha-3e83a6a`（workflow 显式声明）与 `:latest`（workflow 未显式声明，见 9.2），digest `sha256:5a35619a...`；CI manifests job 渲染 dev/prod 并校验 `PreSync` 与 sync-wave 注解 | 为什么迁移放在 PreSync？Pod 滚动升级时新旧版本如何兼容？Argo CD 在真实集群跑过吗？Secret 怎么管？ |

---

## 5. 规模与关键数字一览

> 统计口径：除特别标注外，均为 2026-12-28 仓库当前工作区与已提交证据；测试数按 `grep -rn '^func Test' --include='*_test.go'` 计；代码行数为 `cmd/ + internal/ + test/` 下 `*.go` 的 `wc -l`（含测试，不含 `gen/` 生成的 protobuf 代码）。

| 类别 | 数字 / 结果 | 出处 |
|---|---|---|
| 二进制入口 | 3 个：`cmd/scheduler`、`cmd/worker`、`cmd/migrate`；单镜像三入口 | `cmd/`；[Dockerfile:9](../Dockerfile) |
| 核心包 | `internal/` 一级包 14 个；`internal/store/postgres` 下 8 个实现文件 | `ls internal/` |
| Go 代码量 | 约 5,789 行（含测试；`gen/tick/v1` 生成代码另计 602 行） | 2026-12-28 统计 |
| 数据表 / 审计事件 | 4 张表（schedules / executions / attempts / audit_events）；9 种审计事件；4 项演练不变量 | [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)；[domain.go:51](../internal/domain/domain.go)；[verify-invariants.sql](../hack/drills/verify-invariants.sql) |
| 指标 | 23 个 `tick_*`（18 个 Scheduler + 5 个 Worker） | [metrics.go:66](../internal/observability/metrics.go)；校验脚本输出 |
| 告警 / 记录规则 | 12 条告警；3 条记录规则（`record:` 3 处、`alert:` 12 处） | [tick-scheduler.rules.yaml](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml) |
| Grafana Dashboard | 4 个：调度总览、派发与回收、物化压测、Worker 运行时 | `deploy/observability/grafana/dashboards/` |
| 故障演练 | 4 个脚本 + `run-all.sh`，4/4 PASS，总耗时 80s / 41s / 37s / 57s | [run-all summary](../hack/drills/evidence/run-all-20261228T074331Z/summary.md) |
| 测试函数 | 29 个 = 19 个单测 + 10 个 `//go:build integration` 测试 | 2026-12-28 仓库统计 |
| CI / 发布 | CI 4 个 job（unit、race、integration、manifests）；release 1 个 job（buildx 推 GHCR） | [ci.yml](../.github/workflows/ci.yml)；[release.yml](../.github/workflows/release.yml) |
| 物化压测 | 50,000 条到期 schedule（once / cron 各半）；4 materializer × batch 200；24.08s；**2,076.69 exec/s**；单条物化 **P99 5.23ms**；重复 0；幂等重放不再新增 execution | [local.json](../hack/bench/results/local.json) |
| 演练 01（Leader 故障） | 删 Leader Key 后 `scheduler-b` **1.060s** 接管；attempt 1 在 `exec_deadline` 后 **70ms**（ACK 后 **24.070s**）回收为 `exec_timeout`；attempt 2 以 `fence_token=2` 成功；审计 `actor_id` 区分前后实例 | [drill 01 summary](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md) |
| 演练 02（Worker 强杀） | etcd key **6.546s** 过期（5s lease）；注册表 **7.076s** 后降为 1；attempt 1 `exec_timeout`，attempt 2 由存活 `worker-b` 成功 | [drill 02 summary](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md) |
| 演练 03（etcd Raft 故障） | 新 Raft Leader `etcd0` **2.096s** 选出（term 2→3）；**2.719s** 后控制面检查通过（1 Scheduler Leader + 2 Worker）；本次 Scheduler 未发生选主切换（`scheduler-b` 全程 leader）；故障前后两个任务均成功 | [drill 03 summary](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md) |
| 演练 04（PostgreSQL 主切换） | 切换（停主库→备库可写）**8.313s**；停机后 **10.131s** 恢复产出成功执行；故障时 6/6，恢复后 12/12（采集时点快照），failed=0，in-flight=0 | [drill 04 summary](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) |
| 默认关键参数 | 选举 TTL 10s；Worker lease 5s；ack_timeout 5s；materializer 4 并发 / batch 200 / 间隔 200ms；dispatcher batch 100 / 并发 64 / 间隔 50ms；recovery 间隔 1s / batch 100 | [config.go:52](../internal/config/config.go) |
| 发布记录 | `v0.1.1`；镜像 `ghcr.io/tokaiteio666/tick-scheduler:v0.1.1`、`:sha-3e83a6a`、`:latest`；digest `sha256:5a35619a588b6c157c708fd3eb273cf29b62fe946a0974620a48ac2f6d0ddb70` | [README.md:295-301](../README.md)（README 记录，仓库内无法离线复核） |

**两处证据口径提醒**：演练 03 的历史证据 `summary.md` 仍保留旧脚本输出「Scheduler leadership term changed: yes (0 -> 1 acquisitions ...)」（历史记录不改写），起因是旧脚本前后统计口径不一致（前值只累计单实例、后值汇总两实例）；`metrics_b_before.prom` 与 `metrics_b_after.prom` 都显示 `scheduler-b` 一直 `leader=1`、`acquired=1`，Scheduler 日志也只有一次启动时的 `acquired leadership`。脚本 `hack/drills/03-etcd-raft-leader-failure.sh` 已于 2026-12-28 修正，README.md:255 与 SKELETON.md:763 已更正为「Scheduler 未发生选主切换」；面试时不要讲成「etcd 故障导致 Scheduler 重新选主」。演练 04 的 6→12 是 07:46:55Z 的快照，cron 之后仍在持续产出，不同证据文件的行数不同是采集时间不同。

---

## 6. 简历怎么写

**原则**：每条按「做了什么 + 关键技术 + 量化结果」写；数字只用你能说清口径和出处的；不写没做的功能；不把底层组件的能力算成自己的代码。

### 一行版

> tick-scheduler：Go 实现的分布式定时任务调度系统，Scheduler 多副本基于 etcd 选主，Worker 经 gRPC 流式接收并执行 HTTP 回调，PostgreSQL 作为唯一事实来源；5 万到期 schedule 物化基线 2,076.69 exec/s、0 重复，4 类故障演练 4/4 PASS。

### 三条 bullet 版（推荐）

1. **分布式调度与选主**：实现 Scheduler 多副本基于 etcd Session + Campaign 选主，Leader 在任期 context 下独占 materializer / dispatcher / reclaimer / registry-watch 四个循环；租约丢失或 Leader Key 被删时循环全部退出并重新参选，故障演练中 1.060 s 完成接管、旧 Leader 循环全停，并用单条 CTE 完成超时 attempt 的回收、退避与审计。
2. **正确性下沉数据库**：用 PostgreSQL 部分唯一索引、`fence_token`（IDENTITY 主键）+ `WHERE fence_token=$1 AND status=...` 条件更新与 CHECK 约束保证「同一 execution 至多一个活跃 attempt」「旧 attempt 离开活跃态后，迟到结果命中 0 行、无法覆盖新状态」「同一 `(schedule_id, scheduled_at)` 至多物化一次」；创建接口支持 `Idempotency-Key`，once 透传 execution、cron 各次触发独立，并补充了回归测试。
3. **可验证的工程闭环**：编写 4 类故障演练脚本与 4 项不变量 SQL 校验，run-all 4/4 PASS；5 万到期 schedule、4 materializer × batch 200 的物化基线达到 2,076.69 exec/s、P99 5.23 ms、重复 0；接入 23 个指标、12 条告警、4 个 Dashboard 与 4 个 CI job，打 tag 发布镜像 `v0.1.1` 至 GHCR。

### 带量化版（适合简历摘要或 boss 直聘的一段话）

> tick-scheduler（Go）：多副本 Scheduler 基于 etcd 选主，Leader 以四个循环驱动物化、派发、回收与注册表 Watch；PostgreSQL 作为唯一事实来源，部分唯一索引 + IDENTITY `fence_token` 条件更新 + CHECK 约束兜底正确性。5 万到期 schedule 物化基线 2,076.69 exec/s、P99 5.23 ms、重复 0；4 类故障演练 4/4 PASS（Leader 接管 1.060 s、etcd Raft 新 Leader 2.096 s、PG 切主 8.313 s 后 10.131 s 恢复产出）；23 个指标、12 条告警、4 个 Dashboard；CI 4 个 job（unit / race / integration / manifests），tag `v0.1.1` 发布至 GHCR。

### 两个容易翻车的写法（反例）

- **反例 A：「实现 exactly-once 分布式调度，基于自研 Raft 保证强一致」**
  - 为什么会翻车：系统是 at-least-once（至少一次尝试），Worker 执行回调后被杀、Leader 在 ACK 后失主、ACK 超时误判等窗口都会导致回调重复执行，且达到 `max_attempts` 后会终结为 `failed`、不保证最终成功；Raft 是 etcd 自己实现的，项目只是调用 etcd 的 Session / Campaign / Watch。
  - 改法：「实现 at-least-once 调度语义与数据库级不变量：旧 attempt 被回收后，迟到结果因 `fence_token` 等值 + 状态条件命中 0 行被拒；部分唯一索引保证至多一个活跃 attempt；回调幂等由下游基于执行 ID 实现（当前协议未自动注入执行 ID，需另行传递）」。
- **反例 B：「支持 6 段 cron 与 10 万 QPS，已在生产 K8s 集群稳定运行」**
  - 为什么会翻车：代码的 cron parser 只支持 5 段和 `@every` 等描述符（6 段表达式会被解析器拒绝，报 `expected exactly 5 fields, found 6`；测试用例 `"too many fields"` 的输入是 `* * * * * *`，见 [schedule.go:17](../internal/schedule/schedule.go)、[schedule_test.go:91](../internal/schedule/schedule_test.go)）；实测只有 5 万条 schedule 的物化基线 2,076.69 exec/s，派发 / 回调 / 回收路径没有压测；Argo CD 只有清单与渲染校验，未在真实集群部署。
  - 改法：「支持 5 段 cron 与 `@every 1s` 等描述符；在 5 万到期 schedule、4 materializer × batch 200 的物化场景实测 2,076.69 exec/s、P99 5.23 ms；完成 Kustomize 渲染校验与 Argo CD 清单，尚未做真实集群部署」。

---

## 7. 自我介绍稿

> 三版都按口语写，可以直接背。讲的时候主动交代边界，比被面试官问出来强。

### 30 秒版

> 我做过一个分布式定时任务调度系统 tick-scheduler，用 Go 写的。Scheduler 多副本通过 etcd 选主，Leader 负责把到期任务物化、通过 gRPC 流派发给 Worker 执行 HTTP 回调，PostgreSQL 做唯一事实来源，靠部分唯一索引、`fence_token` 条件更新和状态机约束防重、拒绝迟到结果。系统是 at-least-once（至少一次尝试），不是 exactly-once。我还做了 4 类故障演练、5 万条任务的物化压测，以及指标告警和 CI 发布。

### 2 分钟版

> 我想介绍一个我个人主导设计的分布式定时任务调度项目 tick-scheduler。它解决的是单个节点的定时任务不可靠、多副本又容易重复执行的问题，支持 once 和 cron 两种任务，执行方式是 HTTP 回调。
>
> 架构上是三个角色：Scheduler 多副本、Worker 多副本、etcd，再加 PostgreSQL 做唯一事实来源。Scheduler 用 etcd 的 Session 和 Campaign 选主，只有 Leader 在任期内跑四个循环：materializer 把到期 schedule 物化成 execution，dispatcher 认领待派发任务并通过 gRPC 流推给 Worker，reclaimer 回收超时 attempt，registry-watch 维护 Worker 注册表。Worker 用 5 秒租约注册到 etcd，收到流后先回 ACK，再执行回调，最后回传 Result。
>
> 正确性上，我不追求 exactly-once，系统是 at-least-once（至少一次尝试）：已物化的 execution 在耗尽 `max_attempts` 前至少会被尝试一次，失败或结果不确定时可能重复回调，重试耗尽则终结为 failed。数据库约束兜底三个不变量：同一 execution 至多一个活跃 attempt，靠部分唯一索引；同一 `(schedule_id, scheduled_at)` 至多物化一次，靠唯一约束加 `ON CONFLICT DO NOTHING`；旧 attempt 被回收后，迟到结果写不进去，靠 `fence_token` 主键加 `WHERE fence_token=$1 AND status='running'` 条件更新——它不比较 token 大小，attempt 离开活跃态就命中 0 行。超时回收收敛成一条 CTE，一个事务里完成分类、关 attempt、决定重试或终结、算退避和写审计。
>
> 验证方面，我写了 4 个故障演练脚本，覆盖 Leader 故障、Worker 强杀、etcd Raft Leader 故障和 PostgreSQL 主切换，4 个全部通过，每一步都有 SQL、指标和日志证据，并校验 4 项不变量为 0。物化基线是 5 万条到期 schedule、4 个 materializer、batch 200，实测 2,076.69 exec/s、P99 5.23 毫秒、重复 0。另外有 23 个指标、12 条告警、4 个 Dashboard，CI 4 个 job，tag 触发 GHCR 镜像发布。
>
> 我也清楚它的边界：没有生产上线，Argo CD 只做了清单和渲染校验，没有鉴权，回调 URL 没有 SSRF（Server-Side Request Forgery，服务端请求伪造）防护，也没有做数据清理和按错误类型的退避策略。这些是我下一步会补的。

### 10 分钟版（按模块展开，标注对应文档）

1. **0:00–1:00 开场与问题定义**（展开：[01 项目速览、简历口径与介绍稿](01-project-overview.md)、[02 架构设计](02-architecture.md)）
   > 我做的项目叫 tick-scheduler，是一个 Go 实现的分布式定时任务调度系统。它要解决的问题是：单机定时任务在机器挂了之后没人跑；多副本调度又会出现重复派发、旧实例继续写库的问题。我的定位是做一个 at-least-once、状态可追踪、故障可演练的任务调度系统，而不是一个「保证只执行一次」的系统。
2. **1:00–2:30 架构与四个循环**（展开：[02 架构设计](02-architecture.md)）
   > 整体分三层：Scheduler、Worker 和 PostgreSQL，etcd 负责选主和 Worker 注册。Scheduler 多副本通过 etcd 选主，同一时刻只有一个有效 Leader key；旧 Leader 在感知失权前可能有短暂窗口，但数据库不变量保证不会出现双活跃 attempt 或重复物化。Leader 在任期 context 下跑四个循环：4 个 materializer 并发，用 `FOR UPDATE SKIP LOCKED` 领取到期 schedule，按唯一约束 `ON CONFLICT DO NOTHING` 生成 execution；dispatcher 认领 pending execution，用 rendezvous hashing（会合哈希，按 execution ID 与 Worker ID 确定性打分）选 Worker，插一条 `pending_ack` 的 attempt 并拿到 `fence_token`，然后走 gRPC 流派发；reclaimer 每秒扫一次超时；registry-watch 先 Get 快照得 revision R，再用 `WithRev(R)` 从 R 开始 Watch（`WithRev` 的起点包含 R，R 的事件可能重放一次，PUT / DELETE 幂等所以无害）维护 Worker 列表。Worker 注册用 5 秒租约，收到任务先回 ACK 再回调。
3. **2:30–4:00 数据模型与正确性不变量**（展开：[03 数据模型与正确性不变量](03-data-model-correctness.md)）
   > 表只有四张：schedules、executions、attempts、audit_events。我的核心思路是把不变量下沉到数据库：`attempts_one_active_uq` 是带 `WHERE status IN ('pending_ack','running')` 的部分唯一索引，保证一个 execution 同时至多一个活跃 attempt；`fence_token` 是 `GENERATED ALWAYS AS IDENTITY` 主键，由数据库序列生成、单库内唯一递增（允许跳号），结果更新带 `WHERE fence_token=$1 AND status='running'`，命中 0 行即拒绝，SQL 里不比较 token 大小；还有一系列 CHECK 把 attempt 的 status 和 ack_at、ack_deadline、exec_deadline、finished_at 绑在一起。回收是一条 CTE，防止多步更新之间的中间状态暴露。这样即使新旧 Leader 短暂重叠，数据库也能兜底。
4. **4:00–5:30 关键代码路径**（展开：[04 核心代码走读](04-code-walkthrough.md)）
   > 可以按三条路径讲。选主在 `internal/election/election.go`：Campaign 成功后监听 `sess.Done()` 和 Leader Key Watch，任一触发就 cancel 任期；`scheduler.go` 的 `runTerm` 等四个循环 `wg.Wait()` 都退出才退回重选。派发在 `dispatcher.go` 和 `store/postgres/dispatch.go`：先在一个事务里领 execution、选 Worker、插 attempt、写 dispatched 审计；收到 Ack 后 `MarkAcked` 写 `exec_deadline`；收到 Result 后 `ApplyResult` 做栅栏更新。回收在 `store/postgres/reclaim.go`，四个 CTE 一条语句完成。
5. **5:30–7:00 高可用与故障演练**（展开：[05 高可用机制与故障演练](05-high-availability-drills.md)）
   > 我用 Docker Compose 搭了 3 节点 etcd、PG 主从、双 Scheduler、双 Worker 的演练栈，写了 4 个演练：删 Leader Key，scheduler-b 1.060 秒接管，旧 Leader 循环全停，旧 attempt 在 exec_deadline 后 70 毫秒被回收并重试成功；强杀正在回调的 Worker，etcd key 6.546 秒过期、注册表 7.076 秒降为 1，重试落到存活 Worker；杀 etcd Raft Leader，2.096 秒选出新 Leader，这次 Scheduler 没有切主；停 PG 主库并 promote 备库，切换 8.313 秒、10.131 秒恢复产出成功执行。每个演练都校验 4 项不变量为 0。
6. **7:00–8:00 性能基线、可观测与审计**（展开：[06 性能基线、可观测性与审计](06-performance-observability.md)）
   > 性能只测了物化：5 万条到期 schedule，4 个 materializer、batch 200，24.08 秒跑完，2,076.69 exec/s，单条物化 P99 5.23 毫秒，重复 0，幂等重放不新增 execution。我会主动说这个数字只覆盖物化，P99 是直方图桶插值，不代表全链路线上吞吐。可观测有 23 个指标、12 条告警、4 个 Grafana Dashboard，Dashboard 引用的指标名由 CI 从 `metrics.go` 解析校验；审计表带 `actor_id`，演练里能看到 ACK 是 scheduler-a 写的、回收和成功是 scheduler-b 写的。
7. **8:00–9:00 测试、CI/CD 与部署交付**（展开：[07 测试、CI/CD 与部署交付](07-engineering-delivery.md)）
   > 测试分两类：19 个单测和 10 个带 integration tag 的测试，后者连真实 PostgreSQL 和 etcd，覆盖物化一致性、数据库约束、回收 CTE、fencing、选主切换、注册表 compact 重同步和端到端 API。CI 有 4 个 job：unit 做 gofmt、vet、build、test；race 做竞态检测；integration 起 PG15 和 etcd v3.5.17 跑 `-race`；manifests 渲染 dev/prod Kustomize、跑 promtool 和 Dashboard 校验。发布用 tag `v*` 触发 Buildx 推 GHCR，已验证 `v0.1.1`；K8s 侧迁移 Job 是 PreSync Hook、sync-wave -5，用 advisory lock 防并发迁移。
8. **9:00–10:00 边界、取舍与收尾**（展开：[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）
   > 这个项目有几个明确的边界：没有在生产上线，Argo CD 只有清单和渲染校验；管理 API、gRPC、etcd 都没有鉴权，回调 URL 没有 SSRF 防护；数据没有清理和分区，审计表会一直涨；重试不区分 4xx 和 5xx；暂停和取消只停止产生新 execution，不会取消在途任务。如果上生产，我会先补鉴权与出网白名单、数据归档，再考虑多 Leader 分片或事务性 outbox（事务内写待发送事件表，再由异步任务投递）推送。以上就是项目全貌，您可以从架构、数据库或者演练细节继续问。

---

## 8. 岗位与能力映射

| 方向 | 重点强调什么 | 可能被问什么 | 优先读 |
|---|---|---|---|
| 后端开发 | Go 并发与 context、状态机、幂等、事务边界、API 设计与测试 | goroutine 怎么退出？为什么用数据库轮询而不是消息队列？4xx 为什么不停止重试？API 参数怎么校验？ | [02 架构设计](02-architecture.md)、[03 数据模型与正确性不变量](03-data-model-correctness.md)、[04 核心代码走读](04-code-walkthrough.md)、[09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) |
| 基础架构 / 中间件 | 选主与租约、Watch / compact、fencing token、at-least-once 与 exactly-once、故障恢复、扩展性 | etcd 选主细节是什么？为什么不用 ZooKeeper / Kafka？新旧 Leader 重叠会不会双派发？单 Leader 吞吐上限怎么办？ | [02 架构设计](02-architecture.md)、[05 高可用机制与故障演练](05-high-availability-drills.md)、[08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md)、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) |
| 云原生 | 容器镜像、探针、优雅关闭、Kustomize / Argo CD sync-wave 与 PreSync 迁移、PDB（Pod 中断预算） / securityContext（容器安全上下文）、Prometheus / Grafana | PreSync 迁移为什么先于 Pod？滚动升级怎么兼容？Secret 怎么管？在 K8s 跑过吗？ | [06 性能基线、可观测性与审计](06-performance-observability.md)、[07 测试、CI/CD 与部署交付](07-engineering-delivery.md)、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) |
| 数据库方向 | 表结构与索引、部分唯一索引、CHECK 约束、CTE 与行锁、锁顺序与死锁、主从切换、容量增长 | 这条 SQL 命中哪个索引？回收和结果并发谁赢？为什么加 `connect_timeout`？审计表怎么治理？主从切换后序列还单调吗？ | [03 数据模型与正确性不变量](03-data-model-correctness.md)、[04 核心代码走读](04-code-walkthrough.md)、[05 高可用机制与故障演练](05-high-availability-drills.md)、[09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md)、[11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) |

无论投哪个方向，主线都相同：**先讲清「数据库不变量 + 任期控制」这两个硬核点，再给实测结果，最后主动交代边界**。不会的问题不要硬编，回到「这个点我在代码里是怎么写的 / 哪些是我没验证的」即可。

---

## 9. 口径与诚实边界

### 9.1 实测数据 vs 简历原始基线

简历条目对应的原始基线记录在 [SKELETON.md](../SKELETON.md)（§8 的 1.21 s / 24.3 s、§9 的 1266 exec/s / 4.96 ms）。仓库在 2026-12-28 按同一口径重新实现、重跑并提交了证据。**正文和简历建议一律使用实测数字**；如果面试官拿着旧简历问，按下表解释：

| 指标 | 简历原始基线 | 2026-12-28 实测 | 口径与怎么解释 |
|---|---:|---:|---|
| 物化吞吐 | 1266 exec/s | **2,076.69 exec/s** | 同为 5 万到期 schedule、4 materializer、batch 200；实测环境是本机 Docker Desktop / WSL2、16 逻辑核，且只测物化。旧数字可视为早期环境或早期实现的基线，不要把两个数字同时写进简历。 |
| 单条物化 P99 | 4.96 ms | **5.23 ms** | P99 由 Prometheus 直方图桶线性插值得到，不是精确分位；计时只包住 plan + UPDATE + INSERT，不含事务提交与锁等待。5.23 比 4.96 略高，不应包装成优化结果。 |
| Leader 故障接管 | 1.21 s | **1.060 s** | 实测是从执行 `docker exec etcdctl del` 前开始，到轮询到另一实例 `leader=1`，包含 docker exec 延迟与 50ms 轮询；调度器日志里 key lost 到新 leader acquired 约 8ms。不要声称「优化了 12%」。 |
| 旧 Leader attempt 回收 | 24.3 s | **ACK 后 24.070 s / exec_deadline 后 70 ms** | 演练任务 `timeout_ms=24000`，回收发生在 `exec_deadline` 之后 70ms。24 秒是任务自己的超时参数，不是系统恢复开销。 |

**怎么取舍**：可以讲「旧基线来自早期版本，2026-12-28 在本机按同口径复测得到新数字，环境与实现都变了，所以我只把新数字当作可复现口径」；也可以只写实测数字。被追问时按「在什么环境测的 → 测的是哪条路径 → 数字怎么算的」三问答，比背数字更重要。

### 9.2 已验证与未验证

| 类别 | 状态 | 说明 |
|---|---|---|
| 仓库内可离线核对 | 已验证 | 源码、29 个测试函数、迁移约束、4 个演练证据目录与 `local.json`、CI / release 配置、Dashboard 与告警规则；`scripts/ci/validate_dashboards.py` 的指标目录解析逻辑可本地复现 |
| README 记录的 CI / Release | 已验证（外部记录） | CI run #52253883862（main @ `3e83a6a`，4 job 全绿）、release run #52253893450、镜像 tag 与 digest；属于 [README.md:295-301](../README.md) 的声明，仓库内无法离线复核，引用时说明「README 已验证记录」 |
| 本地演练与压测 | 已验证（本机环境） | 4 类演练 4/4 PASS、4 项不变量为 0；5 万物化基线 2,076.69 exec/s；环境为 Docker Desktop / WSL2、16 逻辑核，可复现脚本但不等同生产 |
| Kustomize / Argo CD | 仅渲染校验 | `kustomize build` dev/prod 与 PreSync / sync-wave 注解在 CI manifests job 校验；**未在真实 Kubernetes 集群部署**，[application.yaml](../deploy/argocd/application.yaml) 只是清单 |
| 真实生产流量与规模 | 未验证 | 没有生产流量；只有物化路径有吞吐基线，派发 / 回调 / 回收无量级验证；未做多机压测 |
| 安全能力 | 未实现 | API / gRPC / etcd 均无鉴权或 TLS；回调用任意 http(s) URL，存在 SSRF（Server-Side Request Forgery，服务端请求伪造）风险；无速率限制、多租户 |
| 跨机房 / 自动 failover | 未验证 | 演练 04 是手工停主库 + `pg_promote`，且运行时才开启同步复制（synchronous replication，主库提交前等待备库确认）；K8s base 的 [secret.yaml](../deploy/kustomize/base/secret.yaml) 已于 2026-12-28 修正为多主机占位 DSN（`target_session_attrs=read-write&connect_timeout=3`），但仍是 `CHANGE_ME` 占位命名、**未在真实集群验证**，生产必须替换为真实主机 / 凭据（ExternalSecret / SealedSecret） |
| 文档 / 注释与代码的出入 | 已列出的出入已于 2026-12-28 修正 | 见下方「已修正的文档 / 注释出入（原问题 + 现行口径）」；SKELETON 里保留的早期设计假设（testcontainers、`execution.created` 等）属「设计稿 vs 实现」差异，SKELETON 自身的实现差异表已注明 |

**已修正的文档 / 注释出入（原问题 + 现行口径；除标注「非本次修正项」者外均为 2026-12-28 同步，面试仍以代码和证据为准）**

| 说法 | 实际（代码 / 证据） | 面试怎么说 |
|---|---|---|
| 旧版 README 曾写 cron 支持 6 段含秒（示例 `*/5 * * * * *`） | 已于 2026-12-28 修正：[README.md:100](../README.md) 示例改为 `@every 5s`，[README.md:120](../README.md) 与 :155 改为「标准 5 段或 `@every` / `@hourly` 等描述符（不支持 6 段含秒）」；代码事实不变：只支持 5 段 + 描述符，6 段被解析器拒绝（[schedule.go:17](../internal/schedule/schedule.go)、[schedule_test.go:91](../internal/schedule/schedule_test.go)） | 「只支持 5 段和 `@every` 等描述符，秒级用 `@every 5s`；6 段会被解析器拒绝。」 |
| 旧版 README 曾写选主故障切换「~17–18ms 取消任期」 | 已于 2026-12-28 改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」（[README.md:215](../README.md)）；测试 `TestElectionFailoverCancelsTerm` 删 Leader Key 后断言 `takeover < 3s`（实测只 `t.Logf`），仓库没有 17–18ms 记录；演练 01 实测 1.060s，日志 key lost → 新 Leader acquired 约 8ms 是另一个口径 | 「接管只引用演练 01 的 1.060s（测试断言 < 3s）；17–18ms 没有证据，不讲。」 |
| `release.yml` 与 `:latest` 标签（非本次修正项，保留口径提醒） | workflow 只显式声明 `type=ref,event=tag`（`v*`）与 `type=sha,format=short`（[release.yml:35](../.github/workflows/release.yml)）；README 记录实际产出 `:latest`，属外部记录、仓库内无法离线复核 | 「工作流显式产生 `:v0.1.1` 和 `:sha-3e83a6a`；`:latest` 以 README 已验证记录为准。」 |
| 旧版 `registry.go` 包注释（:1-4）/ 行内注释（:121）/ 测试注释（:26）曾写 `Watch(rev+1)` | 已于 2026-12-28 修正为 `WithRev(R)`：start_revision 包含式，从快照 revision R 开始，R 的事件可能重放一次，PUT / DELETE 幂等无害（[registry.go:118](../internal/registry/registry.go)、[registry.go:54](../internal/registry/registry.go)） | 「从 R 开始，R 的事件可能重放一次，但 PUT / DELETE 幂等，所以不漏不错。」 |
| 旧版 `SKELETON.md` 指标表曾把 `tick_scheduler_loop_running` 写成「四循环」 | 已于 2026-12-28 同步为三循环（SKELETON.md:483）：只有 materializer / reclaimer / dispatcher 三个循环打点，registry-watch 不写该指标（[scheduler.go:74](../internal/scheduler/scheduler.go)、[metrics.go:72](../internal/observability/metrics.go)） | 「四循环全停的代码依据是 `runTerm` 的 `wg.Wait()`；指标只有三个循环，registry-watch 没打点。」 |
| 演练 03 的历史证据 `summary.md` 仍保留旧脚本输出 `Scheduler leadership term changed: yes (0 -> 1 acquisitions ...)`（历史记录不改写） | 旧脚本前后口径不一致（前值只读 a，后值读 a+b）；`hack/drills/03-etcd-raft-leader-failure.sh:150` 已于 2026-12-28 修正为同时汇总 a+b（未来运行得 `no`），README.md:255 与 SKELETON.md:763 已更正；`metrics_b_before` / `metrics_b_after` 都是 `leader=1`、`acquired=1`，日志只有一次 `acquired leadership` | 「演练 03 只换了 etcd Raft Leader，Scheduler 没有切主；summary 的 0→1 是旧脚本误算。」 |
| 旧版 `SKELETON.md:342` 伪代码写 `Watch(prefix, WithRev(R + 1))`；旧版 README 目录树把压测写成 `hack/bench/`、集成测试示例 export 写 `55432` | 已于 2026-12-28 修正：`SKELETON.md:342` 改为 `WithRev(R)`（从 R 开始、可能重放一次、PUT/DELETE 幂等）；README.md:75 目录树改为 `bench/results/` 并注明源码在 `test/bench/materialize`；README.md:210-211 主库端口改为 `55433` 并注明 compose 未映射 etcd（需另起本地 etcd） | 「Watch 从 R 开始；压测源码在 test/bench/materialize；集成测试连 compose 主库 55433，etcd 需另起。」 |
| `go test -race`（非本次修正项，保留口径提醒） | 只在 Linux CI 的 race / integration job 运行（[ci.yml:36](../.github/workflows/ci.yml)） | 「竞态检测在 Linux CI 验证，不代表所有平台都跑过。」 |

### 9.3 被问到这几个问题怎么答

| 问题 | 建议回答（诚实、专业） |
|---|---|
| 这是你独立做的吗？你负责哪部分？ | 「这是一个个人项目，需求拆解、架构取舍、表结构和验收口径由我主导，演练、证据和文档也是我做的；代码实现阶段有 AI 辅助，所以我会主动把关键路径和取舍讲清楚，比如选主为什么同时看 Session 和 Leader Key、回收为什么收敛成单条 CTE、`fence_token` 在 SQL 里具体怎么写。您可以挑任意文件追问。」不要硬说「每一行都是我手写的」。 |
| 上线过吗？ | 「没有上过生产。目前验证范围是本机 Docker Compose 演练栈、CI、GHCR 镜像发布，以及 Kustomize 渲染校验；Argo CD 只准备了 Application 清单，没有在真实集群跑过。」 |
| 规模多大？ | 「实测规模是 5 万条到期 schedule 的物化基线：4 个 materializer、batch 200，24.08 秒、2,076.69 exec/s、P99 5.23 ms、重复 0。这个数字只覆盖物化路径，派发、回调和回收没有做吞吐基准，不能外推成生产容量；上线前需要补全链路压测、连接池容量规划和数据归档。」 |
| 5.23 ms 的 P99 可靠吗？ | 「它只代表本机 Docker Desktop / WSL2、16 逻辑核、5 万条直接 SQL 插入的到期 schedule、只跑物化的场景；P99 是直方图桶插值，不是精确分位数，也不能代表端到端线上延迟。我讲它是为了说明物化路径有一把可复现的尺子，而不是宣称系统整体性能。」 |

**30 秒可背诵版（AI 辅助贡献口径）**：「这个项目需求、取舍和验收口径是我定的；实现阶段我用了 AI 辅助写代码，所以我要求自己做到三件事：关键路径能指到文件和行号、每个机制能讲清为什么这么设计、每个结论有测试或演练证据。比如选主为什么同时 Watch Session 和 Leader Key、回收为什么收敛成一条 CTE、`fence_token` 在 SQL 里具体怎么写，您都可以挑着追问。」

### 9.4 三条底线

1. **只讲能指到代码和证据的内容**：每个数字都能说出文件名或命令；没把握就说「这个我没有测过 / 需要查证」。
2. **不把基础设施能力说成代码能力**：Raft 由 etcd 提供，主从复制与切换由 PostgreSQL 和演练脚本完成，K8s 编排由集群和 Argo CD 提供；代码负责的是选主调用、数据库不变量、重试回收、指标和演练。
3. **主动交代边界并给出改进方向**：先承认 at-least-once、无鉴权、未上生产，再补一句「如果上生产，我会先补什么」。

---

## 10. 学习路线入口与自测

### 10.1 文档地图与推荐阅读顺序

全套共 11 篇，编号就是建议阅读顺序：

| 编号 | 文档 | 一句话作用 | 什么时候读 |
|---|---|---|---|
| 01 | [项目速览、简历口径与介绍稿](01-project-overview.md) | 建立全貌、定简历口径、背介绍稿 | 最先读 |
| 02 | [架构设计与核心流程](02-architecture.md) | 架构图、选主与任期、四个循环、端到端时序、状态机、gRPC 与超时 | 第一遍必读 |
| 03 | [数据模型与正确性不变量](03-data-model-correctness.md) | 四张表、约束、SQL 逐句、幂等与退避（数据库方向精读） | 第一遍必读 |
| 04 | [核心代码走读](04-code-walkthrough.md) | 按文件走读 + 现场代码题 | 第一遍只读开头的重点，第二遍精读 |
| 05 | [高可用机制与故障演练](05-high-availability-drills.md) | 4 个演练的时间线、证据与口径 | 第一遍必读 |
| 06 | [性能基线、可观测性与审计](06-performance-observability.md) | 物化压测口径、23 个指标、12 条告警、审计链 | 后端 / 云原生方向必读 |
| 07 | [测试、CI/CD 与部署交付](07-engineering-delivery.md) | 测试策略、CI 4 个 job、发布、Kustomize / Argo CD | 云原生方向必读 |
| 08 | [面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) | 架构与分布式追问的答案库 | 第一遍之后按题口述 |
| 09 | [面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) | 数据库、Go、gRPC、etcd、可观测、测试与现场题 | 第一遍之后按题口述 |
| 10 | [面试速查卡与白板演练](10-cheatsheet-whiteboard.md) | 数字、状态机、白板、快答 | 面试前冲刺 |
| 11 | [已知不足、诚实边界与演进设计](11-limitations-evolution.md) | 边界大表、被质疑时的话术、演进设计 | 第一遍后与考前必读 |

建议分三遍，每遍以「能脱稿讲出来」为验收标准，不要以「翻完」为目标：

- **第一遍（能讲能画）**：[01 项目速览、简历口径与介绍稿](01-project-overview.md) → [02 架构设计](02-architecture.md) → [03 数据模型与正确性不变量](03-data-model-correctness.md) → [05 高可用机制与故障演练](05-high-availability-drills.md) → [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) → [10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md)。验收：能画出架构图，说清四个循环、四条不变量和 4 个演练的关键数字。
- **第二遍（能进代码）**：[04 核心代码走读](04-code-walkthrough.md) → [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) → [06 性能基线、可观测性与审计](06-performance-observability.md) → [07 测试、CI/CD 与部署交付](07-engineering-delivery.md)。验收：对任意一个卖点都能指到文件和行号。
- **面试前一天**：[10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md) 自测 + [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md) 过边界；挑 [08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) 与 [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) 里答不顺的题口述，每篇文末的自测清单先自己答再点开参考答案。

**动手验证（强烈建议做一次）**：按 [README 快速开始](../README.md) 起 compose 栈，创建一个 cron 任务，查询 `/v1/executions` 与 `/v1/executions/{id}/audit`，抓取 Scheduler / Worker 的 `/metrics`，再对数据库执行 [verify-invariants.sql](../hack/drills/verify-invariants.sql) 确认 4 项不变量为 0。README 快速开始示例已于 2026-12-28 改为 `@every 5s`（旧版曾误写 6 段 `*/5 * * * * *`，会被解析器拒绝）；自己写 cron 时用 5 段（如 `*/5 * * * *`）或 `@every 5s` 等描述符。

### 10.2 自测清单

**Q1. 用一句话说清 tick-scheduler，并说明它保证 exactly-once 还是 at-least-once，为什么。**

<details><summary>参考答案</summary>

tick-scheduler 是 Go 实现的分布式定时任务调度系统：Scheduler 多副本通过 etcd 选主，Leader 在任期内物化、派发、回收任务，Worker 通过 gRPC 流先 ACK 再执行 HTTP 回调，PostgreSQL 是唯一事实来源。系统是 **at-least-once（至少一次尝试）**：已物化的 execution 在耗尽 `max_attempts` 之前会被至少尝试一次，达到上限会终结为 `failed`（不保证最终成功）；cron 的 misfire 按设计跳过、不补跑。数据库约束与 `fence_token` 条件更新只保证「同一 execution 至多一个活跃 attempt」「同一计划时刻至多物化一次」「旧 attempt 离开活跃态后迟到结果写不进去」，并不能阻止回调副作用重复，例如 Worker 执行后被杀（演练 02）、Leader 在 ACK 后失主（演练 01）、结果落库时 DB 不可用或 ACK 超时误判。

</details>

**Q2. Scheduler Leader 在任务执行期间挂掉，这个任务怎么恢复？给出关键时间点与代码路径。**

<details><summary>参考答案</summary>

任务已 ACK 时 attempt 是 `running` 且写有 `exec_deadline = ack_at + timeout_ms`。Leader 失去租约或 Leader Key 被删会 cancel `termCtx`（[election.go:88](../internal/election/election.go)），旧循环全部退出（[scheduler.go:61](../internal/scheduler/scheduler.go)）；新 Leader 的 reclaimer 在 `exec_deadline` 到期后通过单条 CTE（[reclaim.go:23](../internal/store/postgres/reclaim.go)）把 attempt 关闭为 `exec_timeout`，execution 回到 `pending` 并按退避重排，下次派发得到更大的 `fence_token`。演练 01 中 `scheduler-b` 1.060s 接管，attempt 1 在 `exec_deadline` 后 70ms（ACK 后 24.070s）被回收，attempt 2 以 `fence_token=2` 成功；如果还没 ACK，则由 `ack_timeout` 兜底。

</details>

**Q3. 为什么 cron 不把 Idempotency-Key 透传到 execution？**

<details><summary>参考答案</summary>

因为 `executions_idem_key_uq` 是 `WHERE idempotency_key IS NOT NULL` 的唯一索引；如果 cron 每次触发都继承同一个 key，第一次之后的 `INSERT ... ON CONFLICT DO NOTHING` 都会被吞掉，变成 `duplicates` 计数增加，cron 实际上只触发一次。所以 [materialize.go:78](../internal/store/postgres/materialize.go) 只在 `once` 时透传 key，cron 每次触发的 execution 的 key 为 NULL；这是演练 04 中发现的真实缺陷，回归测试在 [store_test.go:162](../test/integration/store_test.go)。schedule 创建层的幂等仍然由 `schedules_idem_key_uq` 保证。

</details>

**Q4. 演练 03 杀掉了 etcd Raft Leader，Scheduler 有没有发生选主切换？证据是什么？**

<details><summary>参考答案</summary>

没有。3 节点 etcd 杀掉 Raft Leader `etcd1` 后，2.096s 选出新 Raft Leader `etcd0`（term 2→3），2.719s 时脚本第一次检查控制面就通过（1 个 Scheduler Leader + 2 个注册 Worker）；这期间 Scheduler 的租约没有丢。证据是 `metrics_b_before.prom` 与 `metrics_b_after.prom` 都是 `leader=1`、`acquired=1`，`registry_workers=2`，`scheduler_logs.txt` 只有启动时的一次 `acquired leadership`，审计 `actor_id` 也全是 `scheduler-b`。历史证据 `summary.md` 里仍保留的「0 -> 1 acquisitions」是旧脚本拿 follower 的前值与两个实例之和的后值比较造成的口径错误（历史证据不改写；脚本已于 2026-12-28 修正，未来运行会得到 `no`；README.md:255 与 SKELETON.md:763 也已更正），不要讲成发生了 Scheduler 切主。

</details>

**Q5. 2,076.69 exec/s 和 P99 5.23ms 能代表整个系统的吞吐吗？口径限制是什么？**

<details><summary>参考答案</summary>

不能。它只覆盖**物化路径**：本机 Docker Desktop / WSL2、16 逻辑核，数据由压测工具直接 SQL 插入 50,000 条到期 schedule（once 和 cron 各半），4 个 materializer、batch 200，callback URL 指向无效地址、`max_attempts=1`，不包含派发、网络、Worker 回调和结果落库。P99 是 Prometheus 直方图桶线性插值，`materialize_item_seconds` 只包住 plan + UPDATE + INSERT，不含事务提交和锁等待。派发 / 回调 / 回收没有基准，所以只能说「物化基线」，不能说「系统吞吐」。

</details>

**Q6. 面试官问「上线过吗？规模多大？」，你怎么答？**

<details><summary>参考答案</summary>

「没有上过生产。这是个人项目，验证范围是本机 Docker Compose 演练栈（4 类故障演练 4/4 PASS）、CI 4 个 job、GHCR 镜像 v0.1.1 发布和 Kustomize 渲染校验，Argo CD 只有清单、没有在真实集群部署。实测规模是 5 万条到期 schedule 的物化基线：2,076.69 exec/s、P99 5.23ms、重复 0；这个数字只覆盖物化，不代表全链路线上容量。上线前我会补鉴权与出网白名单、全链路压测、数据归档和真实集群演练。」

</details>

**Q7. `fence_token` 在 SQL 里怎么用？为什么说它不是「比较大小」的栅栏？**

<details><summary>参考答案</summary>

`attempts.fence_token` 是 `BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY`（[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)），单库内由数据库序列生成、唯一递增（允许跳号）；每次 `ClaimForDispatch` 插入 attempt 时 `RETURNING` 得到。ACK 时更新条件是 `WHERE fence_token=$1 AND status='pending_ack'`（[dispatch.go:156](../internal/store/postgres/dispatch.go)），结果写入条件是 `WHERE fence_token=$1 AND status='running'`（[result.go:57](../internal/store/postgres/result.go)）。旧 attempt 被回收后状态已经变成 `exec_timeout` / `ack_timeout`，不是 `running`，所以旧结果命中 0 行被拒绝；SQL 里没有任何 `fence_token > ...` 的比较。另外 Leader 只使用自己认领时拿到的 token，不信任 Worker 回传的 `Result.fence_token`；序列在同步复制下已提交值不会回退，但异步复制是边界，不能宣称任何主从切换下都绝对单调。它不是经典 fencing token，也栅栏不了外部 HTTP 副作用。

</details>

**Q8. registry 先 `Get` 快照得到 revision R，为什么 Watch 从 R 而不是 R+1 开始？这会不会漏或重？**

<details><summary>参考答案</summary>

代码里 `rev := resp.Header.Revision` 之后调用的是 `r.watchFn(ctx, rev)`，默认实现为 `client.Watch(ctx, prefix, WithPrefix(), WithRev(rev))`（[registry.go:118](../internal/registry/registry.go)、[registry.go:54](../internal/registry/registry.go)），也就是 `WithRev(R)`。etcd 的 start_revision 是包含式的，所以范围从 R 开始，不会漏掉 R 之后的事件；revision R 处对应的那一条事件可能被重放一次。registry 对 Watch 事件的处理是 `PUT` 覆盖 map 中该 Worker、`DELETE` 从 map 删除（[registry.go:145](../internal/registry/registry.go)），两者都幂等，所以重放 R 的事件不会造成错误状态。旧版包注释、行内注释和测试注释曾写 `Watch(rev+1)` / `rev+1`，与实现不一致，已于 2026-12-28 修正为 `WithRev(R)`；面试时仍要能说清 start_revision 包含式与幂等处理。当 Watch 被 cancel 或收到 compact revision 时，registry 会全量重同步并 `registry_resync_total++`。

</details>
