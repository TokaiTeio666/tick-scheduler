# 05 高可用机制与故障演练

> 本篇所有数字都来自 2026-12-28 本机实测证据：一次 `hack/drills/run-all.sh` 跑出的四个证据目录（位于 [hack/drills/evidence](../hack/drills/evidence) 下），以及 [hack/bench/results/local.json](../hack/bench/results/local.json)。旧简历基线数字不在此重复，口径对比见 [01 项目速览](01-project-overview.md)。
>
> 首次出现的技术名词：选主（leader election，多个候选 Scheduler 实例通过 etcd 竞选 Leader 身份；etcd 有法定人数且网络正常时，同一时刻最多只有一个有效 Leader Key）；租约（lease，带 TTL 的 etcd key，持有者必须持续续约，否则 key 自动过期）；法定人数（quorum，Raft 集群的多数派，3 节点需要 2 个能彼此通信并与 leader 达成一致的节点——2 个节点若分处网络分区两侧，各自都不构成 quorum）；Raft（etcd 内部用来在节点间复制日志并选出内部 leader 的一致性协议）；fencing token（本项目里指 `fence_token`：attempts 表由 IDENTITY 生成的主键，用来唯一标识一次 attempt，写库时做 `WHERE fence_token=$1 AND status=...` 的条件更新；它不是经典意义上由资源端比较 `token > last_token` 的 fencing 协议，也不能栅栏外部 HTTP 副作用）；幂等键（Idempotency-Key，同一个 key 的重复请求只生效一次）；至少一次（at-least-once，在系统可用且未达到 `max_attempts` 上限时，每个 execution 至少会被尝试执行一次；超时、失败或结果丢失会重试，耗尽后进入终态 `failed`，外部回调可能被执行多次）。

## 读完这篇你能回答什么

- 这个系统里到底有几种"主"，选主是怎么靠 etcd 做的？旧 Leader 怎么知道自己该停？
- Worker 宕机后，Scheduler 通过什么机制、在多长时间内不再把任务派给它？
- 为什么回收要做成"一条 CTE 语句"，`exec_deadline` 是怎么算出来的？
- 四个故障演练分别注入了什么故障、观测口径是什么、每个数字怎么拆解？
- 这四个演练覆盖了什么、哪些故障没有演练？如果只能再补一个演练，怎么设计？
- 演练中发现了哪两个真实 bug 和一个配置教训？每个问题的现象、根因、修复、防回归分别是什么？
- 面试官问"切换时会不会丢状态、会不会双活、会不会重复执行"，你的准确回答是什么？
- 证据里哪一条结论被误写了？你如何主动指出而不是被面试官抓到？

## 1. 高可用机制总述

机制细节的架构侧讲解见 [02 架构设计](02-architecture.md) §3–§5，状态与约束的完整推导见 [03 数据模型与正确性不变量](03-data-model-correctness.md)；本节只保留与解读四个演练直接相关的判定口径。

### 1.1 谁在什么时候接手

系统里只有**一种**"主调度角色"：Scheduler 的 Leader；etcd 正常时同一时刻最多一个实例持有有效的 Leader Key。Worker 无主从（每个 Worker 独立注册），PostgreSQL 主从由数据库自身负责，etcd 的 Raft 选主由 etcd 自己负责。Scheduler 的内存里不保存任务状态，**所有事实都在 PostgreSQL**，这是所有"接手"都能成立的前提。

| 故障 | 检测方式 | 谁接手 | 正确性靠什么兜底 | 对应演练 | 实测 |
|---|---|---|---|---|---|
| Scheduler Leader 宕机 / 失租 | 租约过期或 Leader Key 被删/改写 → 取消任期 context；另一实例的 `Campaign` 拿到 key（进程与 etcd 失联时只能等租约到期） | 另一 Scheduler 副本 | 旧 Leader 感知失权后四循环全退 + DB 唯一约束 + attempt 条件更新（`fence_token` 等值 + 状态） | 演练 01（主动删除 Leader Key） | 脚本口径 **1.060s** 接管，日志口径约 8ms |
| Worker 宕机 | etcd 租约 5s 到期，key 被删；Leader 的 Watch 收到 DELETE | 存活 Worker（注册表里剩下的） | `exec_deadline` 到期后回收 + 新 attempt 更大的 `fence_token` + `attempts_one_active_uq` | 演练 02（SIGKILL `worker-a`） | key **6.546s** 过期，注册表 **7.076s** 降为 1 |
| etcd 某个成员宕机（含 Raft Leader） | etcd 内部心跳超时；上层是 etcd client 重连 | etcd 集群自身选出新 Raft Leader | 3 节点剩 2 个且彼此可达时仍有法定人数；Scheduler 会话未丢失时无感 | 演练 03（kill `etcd1`） | 新 Raft Leader **2.096s** 选出，term 2→3 |
| PostgreSQL 主库停机 | 连接报错 / 驱动按多主机 DSN 自动尝试下一个主机 | 脚本手工提升的备库；Scheduler 不切主，pgx 自动重连 | 演练开启的同步复制 + `target_session_attrs=read-write` + DB 约束 | 演练 04（停主库并 `pg_promote`） | 备库可写 **8.313s**，恢复产出 **10.131s** |

一句话总结：**etcd 管"谁是 Leader"和"谁是活 Worker"，PostgreSQL 管"状态是什么"，两者都不信任 Leader 的内存**。故障发生时，旧 Leader 在感知失权后停止派发，新 Leader 从 DB 读同一份事实；感知之前的窗口与重复执行，用数据库唯一约束和条件更新兜住。

### 1.2 选主：Session + Campaign + Watch 自己的 key + termCtx

`internal/election/election.go` 用 etcd 官方 `concurrency` 包做了三层保险。删去指标与日志语句后，核心代码如下（节选自 [election.go:88-122](../internal/election/election.go)）：

```go
termCtx, cancel := context.WithCancel(ctx)
go func() { // 保险一：会话租约丢失（sess.Done）→ 取消任期
    select { case <-sess.Done(): cancel(); case <-termCtx.Done(): }
}()
keyWatch := e.client.Watch(termCtx, el.Key()) // 保险二：精确 Watch 自己的 Leader Key
go func() {
    for {
        select {
        case <-termCtx.Done():
            return
        case resp, ok := <-keyWatch:
            if !ok || resp.Canceled { cancel(); return }
            for _, ev := range resp.Events { // key 被删或被改写为别的实例 → 取消任期
                if ev.Type == clientv3.EventTypeDelete || string(ev.Kv.Value) != e.instanceID {
                    e.logger.Warn("leader key lost; canceling term", "term_key", el.Key())
                    cancel(); return
                }
            }
        }
    }
}()
onLeader(termCtx, term) // 同步阻塞：四个循环都退出后才返回；返回后 Leader=0、lost+1、Resign、Close
```

- **是什么**：`concurrency.NewSession` 创建一个绑定 etcd 租约的会话（`election.go:59`），`concurrency.NewElection(sess, prefix)` 的 `Campaign` 往 `/tick-scheduler/election/<leaseID 的十六进制>` 写候选 key 并阻塞到当选（`election.go:70-71`）。`Run` 在 `onLeader` 返回后尽力 `Resign`（2s 超时）并关闭会话，随后**不做额外等待**立即进入下一轮重新竞选（`election.go:124-138`）；只有 `NewSession` / `Campaign` 失败时才 `sleepCtx(1s)` 重试（`election.go:60-80`）。
- **为什么这么设计 / 不这样会怎样**：当选不难，难的是"失权后立刻停手"。只用租约不够——Leader 可能还活着、租约却没续上；只用 key 不够——key 被删时可能已错过 Watch 事件。所以 `sess.Done()` 和"Watch 自己的 key"任一触发就 `cancel()` 任期 context，让**已感知失权**的旧 Leader 立即停止派发（演练 01 中 key 被删后约 8ms 新任期上台，旧 Leader 四循环 0.2ms 内退出）。要说准确：这是"尽快停手"，不是"绝对同时只有一个进程在写"——旧 Leader 与 etcd 完全失联或进程被挂起时，在观察到信号之前仍可能继续跑循环、访问数据库，存在一个双写窗口；系统没有数据库级的 leader epoch，最终靠 PostgreSQL 的唯一约束和条件更新保证数据不变量（见 1.5 与 [02 架构设计](02-architecture.md) §3.4）。
- **任期如何传导**：`scheduler.go:61-83` 的 `runTerm` 把同一个 `termCtx` 传给 materializer、reclaimer、dispatcher、registry-watch 四个循环，`<-termCtx.Done()` 后 `wg.Wait()` 等四个循环**全部退出**才返回（`scheduler.go:79-82`）。Elector 的契约是 `onLeader` 阻塞到任期结束（`election.go:47-49`），所以旧任期四循环没退干净之前，Elector 不会开始下一轮竞选。
- **一个容易讲错的细节**：`ttlSec := int(e.ttl.Seconds())`，TTL 传入小于 1s 会被钳成 1s（`election.go:51-54`）。演练栈用 `TICK_ELECTION_TTL=3s`（[docker-compose.yml:159](../deploy/compose/docker-compose.yml)），代码默认值是 10s（`internal/config/config.go:53`）。
- **面试怎么答**："etcd Session + Campaign 在 etcd 有法定人数、网络正常时保证同一时刻只有一个有效 Leader Key；旧 Leader 在感知失权之前可能短暂继续工作——系统没有数据库级 leader epoch，所以不能承诺任意时刻只有一个实例访问数据库。但 termCtx 把任期和四个循环绑定，Leader Key Watch 让被删 key 的旧 Leader 毫秒级自停，Elector 等四循环退干净再重新竞选；正确性的最后一条防线是 PostgreSQL 的唯一约束和条件更新，而不是假设 Leader 永远自觉。"

### 1.3 Worker 注册表：5s 租约 + KeepAlive + 快照 + Watch + compact 重同步

- **Worker 侧**（[registrar.go:78-106](../internal/worker/registrar.go)）：`concurrency.NewSession(WithTTL(ttlSec))` 建会话（内部自动 KeepAlive），然后 `client.Put(key, value, WithLease(sess.Lease()))` 把 `/tick-scheduler/workers/<id>` 写到 etcd。**进程被强杀后连接断开，KeepAlive 停止，key 随租约到期被 etcd 自动删除**——这是"5s 租约"的全部含义。租约丢失（`sess.Done()`）时 `registerOnce` 返回 `"etcd lease lost"`，`Run` 等 500ms 后重新注册（`registrar.go:54-76`）。默认 TTL 是 5s（`config.go:91`），小于 1s 启动即报错（`config.go:105-107`）。
- **Scheduler 侧**（[registry.go:89-164](../internal/registry/registry.go)）：先 `Get(prefix, WithPrefix())` 拉全量快照并 `replace` 内存 map，再 `Watch(prefix, WithPrefix(), WithRev(rev))` 消费增量；`PUT` 进 `put`、`DELETE` 进 `del`，每次变更都同步 `tick_scheduler_registry_workers` gauge。
- **为什么要"快照 + Watch"**：只靠 Watch 会漏掉启动前已存在的 Worker；只靠轮询又有延迟。快照负责"基线正确"，Watch 负责"低延迟增量"。
- **compact 重同步**：etcd 的历史 revision 被压缩（compact）后，Watch 会以 `ErrCompacted` 被取消，或通道直接关闭。代码在两种情况下置 `resync=true`（`registry.go:129-144`），睡 100ms 后回到外层重新 `Get` 全量快照（`registry.go:160-162`），`registry_resync_total` 只在**非首次**快照时递增（`registry.go:113-116`）。
- **注释口径（旧注释曾写错，2026-12-28 已修正，面试加分点）**：旧版包注释/行内注释写的是 `Watch(rev=R+1)`，与实际实现不一致；现已统一改为 `WithRev(R)`（包注释、`registry.go:121` 与集成测试注释同步修正；实际 `watchFn` 一直传的是 `WithRev(rev)`，见 `registry.go:54-56`、`registry.go:118-122`）。`WithRev` 的 `start_revision` 是包含式：rev=R 的变更已经包含在快照里，仍可能重放一次，但重放的事件是幂等的 PUT/DELETE，所以**无 gap、可能重叠、幂等无害**，"不会漏"这个结论仍然成立。
- **面试追问"compact 重同步会不会读到旧数据"**：`replace` 用一份完整的新 map 整体替换旧 map（`registry.go:166-172`），并发读走 `RWMutex`（`Snapshot`/`Get`/`Count`），不会出现半新半旧的视图。

### 1.4 超时、回收与单条 CTE

时间字段由 PostgreSQL 的 `now()` 与 Scheduler 用 Go `time.Now()` 传入的时间戳共同决定（`ack_deadline`、`ack_at`、`exec_deadline` 由 Scheduler 算好写入，回收用 DB 的 `now()` 比较，`reclaim.go:30-31`），**数据库里的 deadline 才是回收与重试的权威**。Dispatcher 的 `callCtx` 超时 `ack_timeout + timeout_ms + 5s` 是客户端侧上界，晚于 DB deadline、不写数据库、不决定回收（`internal/dispatcher/dispatcher.go:189-193`）；但它派生自任期 context，任期取消或流提前返回触发 `defer cancel()` 时，会取消 gRPC 流并把取消传播到 Worker 的 `stream.Context()`，从而尽力中止在途 HTTP 回调（`internal/worker/worker.go:59-63,145-152`）——这不能保证下游副作用没有发生。

| 字段 | 计算方式 | 代码位置 | 演练中的值 |
|---|---|---|---|
| `ack_deadline` | `dispatched_at + ack_timeout`，插入 attempt 时写入 | [dispatch.go:101-110](../internal/store/postgres/dispatch.go) | 演练栈 `TICK_ACK_TIMEOUT=2s`（默认 5s，`config.go:60`） |
| `ack_at` | Scheduler 收到 Worker 的 Ack 帧后本地取 `time.Now()` 写入 | [dispatch.go:151-160](../internal/store/postgres/dispatch.go)、`dispatcher.go:217` | 01：07:44:12.115701 |
| `exec_deadline` | `ack_at + timeout_ms`（任务的 `timeout_ms`） | [dispatch.go:156-160](../internal/store/postgres/dispatch.go) | 01：ACK + 24s；02：ACK + 10s |

回收由 `reclaimer.Reclaimer` 每 `recovery_interval` 驱动一次（演练栈 200ms，默认 1s，`config.go:58`）；**启动后先等第一个 tick，不立即执行**（[reclaimer.go:40-51](../internal/reclaimer/reclaimer.go)）。每次 tick 只发一条 SQL——[reclaim.go:23-78](../internal/store/postgres/reclaim.go) 的四段 CTE：

```sql
WITH expired AS (            -- 1) 找出过期 attempt，锁行但不阻塞别人
    SELECT a.fence_token, a.execution_id,
           CASE WHEN a.status = 'pending_ack' THEN 'ack_timeout' ELSE 'exec_timeout' END AS timeout_kind
    FROM attempts a
    WHERE (a.status = 'pending_ack' AND a.ack_deadline <= now())
       OR (a.status = 'running'     AND a.exec_deadline <= now())
    ORDER BY a.fence_token LIMIT $1 FOR UPDATE SKIP LOCKED
),
closed_attempts AS ( ... UPDATE attempts SET status = timeout_kind, finished_at = now(), ... ),
decided AS ( ... UPDATE executions SET status = CASE WHEN attempt_count >= max_attempts THEN 'failed' ELSE 'pending' END,
                     next_attempt_at = ... Equal Jitter ... WHERE x.status = 'running' ... ),
audited AS ( ... INSERT INTO audit_events ... 两条：attempt.<kind> 与 execution.retry_scheduled / execution.failed ... )
```

- **为什么是一条语句**：一条 `WITH` 里把"分类超时、关闭 attempt、决定重试或失败、在 SQL 内算退避、写两条审计"放在**同一个事务、同一个快照**里完成。要么全生效要么全不生效，不会出现"attempt 关了但 execution 还是 running"或"改了状态没审计"的中间态——这正是第 2 节不变量第 4 条要测的东西。
- **不这样会怎样**：拆成多条语句，中途崩溃或并发写就会留下不一致；而"先查再改"在并发下还会漏行。
- **退避公式**：`LEAST(backoff_max_ms, backoff_base_ms * 2^(attempt_count-1)) × (0.5 + random()*0.5)`（`reclaim.go:51-53`），与结果写入路径的 `backoff.BaseDelay` + Equal Jitter 一致（[result.go:108-115](../internal/store/postgres/result.go)）。
- **演练中的延迟**：回收发生在 `exec_deadline` 之后的第一个 reclaimer tick 上。演练栈的 interval 是 200ms，且当时只有 1 条过期 attempt（远小于 `RecoveryBatch`），01 实测 **70ms**、02 实测 **37ms**，都在 (0, 200ms] 区间。**这不是固定上界**：每次 tick 只跑一条 `LIMIT recovery_batch` 的回收 SQL，同时过期 N 条时要多轮 tick，SQL 慢或 ticker 丢 tick 还会更久（见 8.3）。

### 1.5 attempt 标识（fence_token）与数据库约束兜底

- **fence_token 是什么**：`attempts.fence_token BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY`（[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)）。它是单个 PostgreSQL 库里的 IDENTITY 主键，**唯一标识一次 attempt**，通常递增、允许跳号（不跨库比较，异步复制切换主库时是否回退未演练）；每次重试都插入一条新 attempt 行，所以新 attempt 的 token 更大（演练中 1 → 2）。
- **它不是经典的 fencing token 协议**：经典 fencing token 由资源端记录"已见过的最大 token"并拒绝 `token <= 最大` 的写入；本项目没有这种比较，SQL 里没有 `fence_token > $1`。写路径只用**等值 + 状态条件更新**；旧 attempt 的迟到结果被拒，是因为它已经被回收成终态（`status` 不再是 `running`），而不是数据库比较了两个 token 的大小。它也无法栅栏外部 HTTP 副作用。
- **两处条件更新（等值 + 状态）**：
  - `MarkAcked`：`UPDATE attempts SET status='running', ack_at=$2, exec_deadline=$3 WHERE fence_token=$1 AND status='pending_ack'`（`dispatch.go:156-160`）。Ack 迟到、attempt 已被回收时 0 行命中 → 返回 `applied=false`，Dispatcher 记 `tick_scheduler_stale_results_total`（`dispatcher.go:223-227`）。
  - `ApplyResult`：`UPDATE attempts SET status=$2 ... WHERE fence_token=$1 AND status='running'`（[result.go:57-68](../internal/store/postgres/result.go)）。旧 attempt 已被回收成 `ack_timeout`/`exec_timeout` 后，它的结果迟到时同样 0 行命中 → 拒绝并记 stale（`dispatcher.go:254-258`）；如果 attempt 仍是 `running`，这个条件更新会命中。
- **数据库约束**（[0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)；每条不变量与状态的完整推导见 [03 数据模型与正确性不变量](03-data-model-correctness.md)）：

| 约束 | 位置 | 防的是什么 |
|---|---|---|
| `UNIQUE (schedule_id, scheduled_at)` + 插入时 `ON CONFLICT DO NOTHING` | 54 行、`materialize.go:88-91` | 重复物化（同一计划时刻产生两条 execution） |
| `executions_idem_key_uq` 部分唯一索引 | 60-61 行 | 同一个 Idempotency-Key 产生第二条 execution |
| `attempts_one_active_uq`（`WHERE status IN ('pending_ack','running')`） | 89-90 行 | 同一 execution 同时存在两个活跃 attempt（双活） |
| `UNIQUE (execution_id, attempt_no)` | 80 行 | 同一 execution 的 attempt 序号重复 |
| `CHECK` 状态与时间字段互相约束 | 81-85 行 | `running` 必须有 `exec_deadline`、终态必须有 `finished_at` 等 |

- **面试怎么答**："选主决定谁有权发起，数据库的状态条件与 attempt 标识决定哪个结果能写入，唯一索引决定坏状态写不进去。三者是纵深防御：即使出现脑裂窗口，数据库也不会让同一 execution 的第二个活跃 attempt 插进去，已离开活跃态的旧 attempt 的迟到结果会因 `WHERE fence_token=$1 AND status='running'` 0 行命中被拒绝。注意这个守卫是等值 + 状态判断，不比较 token 大小，也不阻止对仍处于 `running` 的 attempt 写入结果。"

## 2. 演练方法论

### 2.1 为什么不变量断言 + 真实故障注入

- **真实故障注入**：`docker kill`（SIGKILL）、`etcdctl del` Leader Key、停主库、`pg_promote`，测的是真实进程死亡、真实 etcd 选主、真实 pgx 重连，而不是 mock。进程被 SIGKILL 时没有任何清理代码会运行——这正是租约机制要对付的场景。
- **证据留存**：每次运行都落盘 SQL 快照、Prometheus 文本、容器日志、脚本时间线，并生成 `summary.md`。口头说"高可用"没有说服力，**能被第三方复查的目录**才有。
- **不变量断言**：断言"最终成功了"不够，还要断言"过程中没有破坏正确性"。[verify-invariants.sql](../hack/drills/verify-invariants.sql) 的 4 项检查，用业务语言翻译：

| 检查名 | 业务语言 | SQL 摘要（行号） |
|---|---|---|
| `active_attempts_per_execution` | 同一个 execution 同时"在途"的 attempt 不能超过 1 个——防双活 | 按 `execution_id` 统计 `status IN ('pending_ack','running')` 且 `count(*) > 1` 的分组数（3-10） |
| `duplicate_materialization` | 同一个任务的同一个计划触发时刻，不能出现两条 execution——防重复触发 | `executions` 按 `(schedule_id, scheduled_at)` 分组 `count(*) > 1` 的组数（12-18） |
| `execution_running_without_active_attempt` | execution 处于 `running` 时必须有活跃 attempt，不能"执行中却没人负责" | `status='running'` 且不存在活跃 attempt 的 execution 数（20-26） |
| `terminal_attempt_missing_audit` | 每个终态 attempt（succeeded/failed/ack_timeout/exec_timeout）都必须有对应审计事件 | 终态 attempt 按 `fence_token` 找不到对应 `attempt.*` 审计的条数（28-35） |

四个演练的 `sql_invariants.txt` 四行全部为 0（例如 [演练 01 的 sql_invariants.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_invariants.txt)）。`lib.sh:96-107` 的 `check_invariants` 对任意一行第 2 列 > 0 判失败。

### 2.2 证据目录结构与公共流程

```
hack/drills/evidence/<drill_id>/<UTC时间戳>/
  timeline.log / summary.md        # 脚本逐步时间线；运行结束汇总（脚本生成）
  compose_up.log                   # 栈启动日志
  create_schedule.json             # 创建的任务（演练 03 为 create_before/after.json）
  <fault>.txt                      # 故障注入输出：etcd_delete_leader.txt / docker_kill.txt / stop_primary.txt / pg_promote.txt
  sql_*.txt / metrics_*.prom       # attempts/audit_events/executions/invariants 等 SQL 快照；故障前后 /metrics 抓取
  *_logs.txt                       # 调度器、Worker、callback、etcd、PostgreSQL 副本日志
```

`lib.sh` 的 `bootstrap_stack`（`lib.sh:109-120`）每次先 `docker compose down -v` 再 `up -d --build`，因此四个演练**不能并行**；`wait_stack_ready` 要求两个 Scheduler `/healthz`、两个 Worker `/metrics`、callback `/stats` 都可达，且 `tick_scheduler_leader` 之和 = 1、Leader 的 `tick_scheduler_registry_workers` = 2，每 1s 轮询、上限 180s（`lib.sh:122-146`）。

### 2.3 如何重跑

前置：Docker Desktop + Python 3（`lib.sh:2-4, 30-34`），Linux / macOS / Windows Git Bash 均可。

```bash
bash hack/drills/01-scheduler-leader-failover.sh   # 或 make drill-1
bash hack/drills/02-worker-kill.sh                 # 或 make drill-2
bash hack/drills/03-etcd-raft-leader-failure.sh    # 或 make drill-3
bash hack/drills/04-postgres-primary-switch.sh     # 或 make drill-4
bash hack/drills/run-all.sh                        # 或 make drill-all，串行跑 4 个
```

本次 `run-all.sh` 的结果（[run-all 的 summary.md](../hack/drills/evidence/run-all-20261228T074331Z/summary.md)，Date 2026-12-28T07:47:06Z）：

| Drill | Result | Duration |
|---|---|---|
| 01-scheduler-leader-failover | PASS | 80s |
| 02-worker-kill | PASS | 41s |
| 03-etcd-raft-leader-failure | PASS | 37s |
| 04-postgres-primary-switch | PASS | 57s |

四个演练耗时大头都是 `docker compose up --build -d` 与等栈就绪（例如演练 01 从 `resetting drill stack` 到 `stack ready` 用了 37.666s，见 [演练 01 timeline.log:1-3](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/timeline.log)），故障注入到断言结束只有十几到几十秒。注意命名差异：脚本叫 `04-postgres-primary-switch.sh`，但脚本第 13 行传入的 drill_id 是 `04-postgres-primary-switchover`，证据目录因此带 `-switchover`。

### 2.4 演练覆盖矩阵与空白

面试官常问"你这四个演练证明了什么、没证明什么"。下表把已演练和未演练的场景放在一起（未演练的行只给代码依据或预期，**不报实测数字**；更完整的边界清单见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）：

| 场景 | 是否有专项演练 | 证据 / 依据 | 证明了什么 / 预期行为 |
|---|---|---|---|
| Scheduler Leader Key 被删（旧 Leader 失权、另一副本接管） | 有（演练 01） | [summary.md](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md) | 旧任期取消、四循环退出、新 Leader 接管并在 `exec_deadline` 回收重试；1.060s 脚本口径 / 约 8ms 日志口径 |
| Worker 被 SIGKILL（进程直接消失） | 有（演练 02） | [summary.md](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md) | 5s 租约到期 → 注册表移除 → `exec_timeout` 回收 → 重试派给存活 Worker；key 6.546s、注册表 7.076s |
| etcd 3 节点中杀掉 1 个 Raft Leader | 有（演练 03） | [summary.md](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md) | 2.096s 选出新 Raft Leader（term 2→3）；本次 Scheduler 会话未丢、未切主（该 summary.md 仍留有旧脚本的 `0 -> 1` 输出行，属历史证据，见 §5）；故障前后任务均成功 |
| PostgreSQL 主库停机 + 手工提升同步备库 | 有（演练 04） | [summary.md](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) | 应用靠多主机 DSN 自动连新主；8.313s 备库可写、10.131s 恢复产出；failed=0；cron 错过的 tick 按 misfire 跳过 |
| etcd 失去法定人数（挂 2/3）或整体不可用 | 未演练 | 代码：[election.go:59-81](../internal/election/election.go)、[election.go:89-96](../internal/election/election.go)、[registry.go:95-105](../internal/registry/registry.go)、[registrar.go:54-76](../internal/worker/registrar.go) | 预期（推演）：Leader 收不到 Watch 事件，本地注册表保持旧快照（不会"变空"）；Scheduler 的 Session 续约失败触发 `sess.Done()` → 取消 `termCtx` → 四循环退出、没有新 Leader；Worker 注册每 500ms 重试失败；恢复 quorum 后重新选主/注册，并按 DB deadline 回收。仓库没有这个演练，不能说"etcd 挂了系统照常工作" |
| Leader 进程被 SIGKILL（不是删 key） | 未单独演练 | 代码：[election.go:59-69](../internal/election/election.go)、[election.go:89-96](../internal/election/election.go)；集成测试 `TestElectionFailoverCancelsTerm` | 预期：进程死后租约不再续期，key 在 TTL 到期后被删（演练栈 3s、默认 10s），另一实例 `Campaign` 接管；接管时间受 TTL 支配，比演练 01 的 8ms 慢 |
| Scheduler–Worker 网络分区 / ACK 丢失 | 未演练 | 代码：[dispatcher.go:211-215](../internal/dispatcher/dispatcher.go)、[reclaim.go:30-34](../internal/store/postgres/reclaim.go)；集成测试 `TestReclaimCTE` | 预期：无 Ack 时 attempt 停在 `pending_ack`，到 `ack_deadline` 回收为 `ack_timeout` 并重试；ACK 可能在 Worker 发出并已经开始回调之后才丢失，所以重试同样可能重复副作用 |
| 回调超时（HTTP 请求超过 `timeout_ms`） | 无故障演练 | 代码：[worker.go:58-64](../internal/worker/worker.go)、[worker.go:115-124](../internal/worker/worker.go)、[result.go:107-147](../internal/store/postgres/result.go)；集成测试 `TestEndToEndAPI`（`/slow`、`timeout_ms=200`） | Worker 侧 ctx 到期、Result 以 `timeout` 失败回传，由 `ApplyResult` 走退避重试或终态失败；若 Result 丢失则改由 `exec_deadline` 回收 |
| 旧 attempt 被回收后的迟到 ACK / Result | 未演练（只有集成测试） | 代码：[dispatch.go:156-160](../internal/store/postgres/dispatch.go)、[result.go:57-68](../internal/store/postgres/result.go)；集成测试 `TestApplyResultFencingAndBackoff` | 预期：`MarkAcked`/`ApplyResult` 的 `WHERE fence_token=$1 AND status=...` 0 行命中，返回 `Applied=false`，Dispatcher 记 `tick_scheduler_stale_results_total`；演练 01 中旧 Leader 的流被取消、旧结果没有真正发回，所以这条路径只有测试覆盖，没有演练证据 |
| 有 `running` attempt 时 DB 中断 / 结果落库失败 | 未覆盖 | 演练 04 停机瞬间 `pending/running=0`（[timeline.log:9](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/timeline.log)）；代码：[reclaim.go:30-34](../internal/store/postgres/reclaim.go) | 演练 04 只证明了物化/派发/回收报错后重试（45 条 WARN）；有在途 attempt 时 DB 中断的预期：Result 写不进去，恢复后按 `exec_deadline` 回收并重试（deadline 是 DB 时间，早已过期也会在下一个 tick 被选中） |
| Worker 优雅退出（SIGTERM） | 未演练 | 代码：[cmd/worker/main.go:111-127](../cmd/worker/main.go)、[registrar.go:87](../internal/worker/registrar.go)、[registrar.go:98-105](../internal/worker/registrar.go) | 预期：ctx 取消后 `registerOnce` 返回、`sess.Close()` 撤销租约（不必等 5s TTL），Leader 通过 Watch 收到 DELETE；gRPC `GracefulStop` 最多等 5s 让在途回调结束；未演练，不报耗时 |
| PostgreSQL 自动 failover（Patroni 等） | 未实现 / 未演练 | 演练 04 手工 `pg_promote`（[04 脚本:65](../hack/drills/04-postgres-primary-switch.sh)） | 只证明了"应用侧能自动重连到已被提升的新主"；由谁决定提升、选哪个备库、怎样防脑裂不在本项目范围内 |

**如果只能再补一个演练**：建议补"etcd 失去法定人数（杀掉 3 个成员里的 2 个）"，因为现有四个演练都假设 etcd 仍能工作，覆盖不到"租约到期 + 无新 Leader + Worker 无法注册"的路径。设计思路（未实现）：注入——在 compose 栈上 `docker kill` 两个成员，用剩下成员的 `endpoint status` 确认失去法定人数；观测——两个 Scheduler 的 `tick_scheduler_leader`、`tick_scheduler_term_changes_total{reason="lost"}`、日志 `etcd session failed; retrying`、Worker 的 `tick_worker_lease_keepalive_failures_total`、`/readyz` 仍只 Ping PostgreSQL；断言——故障期间不再产生新的 `attempt.dispatched`（失权前的窗口除外），恢复 quorum 后 1 个 Leader 当选、2 个 Worker 重新注册，4 项不变量为 0；证据——沿用现有 `timeline.log` + SQL 快照 + metrics + 容器日志。另一个可选项是"只切断 Scheduler 到 Worker 的 gRPC 网络"来验证 `ack_timeout` 路径。以上都只是建议，面试时要说清是"下一步计划"。

## 3. 演练 01：Scheduler Leader 故障切换

**演练目的**：在 attempt 已 ACK、正在执行一个 24s 才会超时的慢回调时，删掉 Leader 的 etcd 选举 key（[01-scheduler-leader-failover.sh:1-11](../hack/drills/01-scheduler-leader-failover.sh)）。预期：旧任期 context 被取消、四个循环退出、另一实例接管；新 Leader 在 `exec_deadline` 回收旧 attempt（`exec_timeout`）并用更大的 `fence_token` 重试成功；审计 `actor_id` 能区分切换前后的实例。

**脚本步骤**（脚本行号）：`bootstrap_stack`（13）→ 记录初始 Leader/跟随者（15-20）→ 抓切换前 metrics（22-23）→ 创建 `once` 任务：`run_at=now+1s`、`POST /slow-once`、`timeout_ms=24000`、`max_attempts=2`、退避 500/2000ms、`Idempotency-Key: drill-01`（27-31）→ 轮询到 attempt `running`（33-46）→ 用 `etcdctl get --prefix /tick-scheduler/election` 找到 Leader Key：`/tick-scheduler/election/7b3fa2bb9b464f09`（值 `scheduler-a`，revision 4）（53-57；[etcd_election_before.json](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/etcd_election_before.json)）→ `T_DELETE` 后执行 `etcdctl del`（58-60）→ 轮询另一实例 `tick_scheduler_leader==1`，算 `TAKEOVER`（62-73）→ 轮询旧 Leader `loop_running` 之和 = 0 且 `leader=0`（75-87）→ 等 execution 终态（89-100）→ 采集证据（102-117）→ 断言（119-145）→ 不变量（147）→ 写 `summary.md`（149-162）。

**时间线**（时间为容器/数据库时钟，取自 `scheduler_logs.txt`、`sql_audit_events.txt`、`sql_attempts.txt`；脚本日志来自 Windows 宿主时钟，两者有约 0.5s 偏差，表中标注"脚本日志"）：

| 时间 (UTC) | 事件 | 证据来源 |
|---|---|---|
| 07:44:08.358 | `scheduler-a` `acquired leadership`，`term_rev=4` | [scheduler_logs.txt:3](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/scheduler_logs.txt) |
| 07:44:12.042 | audit `attempt.dispatched`，actor `scheduler-a`，fence 1，`worker-a`，`ack_deadline=07:44:14.0438` | [sql_audit_events.txt:1](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_audit_events.txt) |
| 07:44:12.115701 | audit `attempt.acked`：`ack_at` 与 `exec_deadline=07:44:36.115701`（ACK+24s） | sql_audit_events.txt:2 |
| 07:44:16.775324 | `scheduler-a` WARN `leader key lost; canceling term`（脚本在此之前调用了 `etcdctl del`） | scheduler_logs.txt:6 |
| 07:44:16.775430–.775551 | 四循环依次 `loop exited` 并 `all four loops exited`（key lost 后 0.2ms 内）；其中 .775500 WARN `stream closed before result; relying on exec-timeout recovery ... context canceled` | scheduler_logs.txt:7-9,15-17 |
| 07:44:16.776311 | `worker-a` 日志 `callback finished fence_token=1 outcome=network_error http_status=0 duration_ms=4661` | [worker_logs.txt:7](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/worker_logs.txt) |
| 07:44:16.783375 | `scheduler-b` `acquired leadership`，`term_rev=5`（距 key lost 约 **8ms**）；16.785524 `term started`；16.787586 `registry snapshot loaded revision=6 workers=2` | scheduler_logs.txt:12,14,18 |
| 07:44:16.890（脚本日志） | `deleted leader key ...`；随后 `new leader scheduler-b acquired the term in 1.060s after key deletion` | timeline.log:7-8 |
| 07:44:36.115701 | attempt 1 `exec_deadline`（ACK+24.000s） | [sql_attempts.txt:1](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_attempts.txt) |
| 07:44:36.186086 | attempt 1 `finished_at`，`status=exec_timeout`，`duration_ms=24070`；同毫秒 audit `attempt.exec_timeout`（actor `scheduler-b`）与 `execution.retry_scheduled`（`backoff_base_ms=500`，`next_attempt_at=07:44:36.582716`） | sql_attempts.txt:1、sql_audit_events.txt:3-4 |
| 07:44:36.188303 | `scheduler-b` 日志 `reclaimed expired attempts ack_timeouts=0 exec_timeouts=1 retried=1 failed=0 actor_id=scheduler-b` | scheduler_logs.txt:20 |
| 07:44:36.586 → 36.637 | audit `attempt.dispatched` fence 2 `worker-a` → `attempt.acked`（`exec_deadline=07:45:00.634`）→ `attempt.succeeded`（http 200，duration_ms 2）+ `execution.succeeded`；execution `finished_at=07:44:36.637778` | sql_audit_events.txt:5-8、[sql_execution.txt](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/sql_execution.txt) |
| 07:44:51.291（脚本日志） | 全部断言通过、不变量全 0、`drill 01 finished` | [timeline.log:11-23](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/timeline.log) |

**终态与指标观察**：execution 1 最终 `succeeded`，共 2 个 attempt；attempt 1 `fence_token=1 worker-a exec_timeout`，attempt 2 `fence_token=2 worker-a succeeded`（fence 1→2）。审计 8 条：事件 1-2 的 actor 是 `scheduler-a`，3-8 是 `scheduler-b`。切换后 `metrics_a_after.prom`：`leader 0`、三条 `loop_running{loop=...}` 为 0、`term_changes{reason="lost"} 1`；`metrics_b_after.prom`：`leader 1`、三条 `loop_running` 为 1、`reclaims_total{reason="exec_timeout"} 1`、`retries_scheduled_total 1`、`executions_terminal_total{status="succeeded"} 1`、`dispatch_attempts_total{result="ok"} 1`；两边 `stale_results_total 0`、`materialize_duplicates_total 0`、`registry_resync_total 0`。callback 日志为 `call=1/1`（睡 30s）与 `call=2/1`（立即 200）。

**为什么是这个结果（时间组成）**：

1. **1.060s 接管**：脚本在 `etcdctl del` **执行前**取 `T_DELETE`，在轮询到 `scheduler-b` 的 `leader==1` 时取 `T_NEW`，所以这 1.060s 包含 `docker exec etcdctl del` 的往返、etcd 应用删除并推 Watch 事件、`scheduler-b` 重新 Campaign、以及脚本 50ms 一次的 `/metrics` 轮询。调度器日志里的真实交接是 16.775324（key lost）→ 16.783375（新任期 acquired），约 **8ms**；旧 Leader 四个循环在 key lost 后 0.2ms 内全部退出。答面试时两个口径都报，并说明 1.060s 是"端到端脚本观测值"。
2. **为什么旧 Leader 不继续写**：termCtx 取消 → `dispatcher` 的在途 `handleAttempt` 用的 RPC 流被取消（日志 `stream closed before result ... context canceled`），Worker 侧 HTTP 请求的 context 来自 gRPC 流上下文，HTTP 调用随之中止（尽力而为），于是 `worker-a` 在 4661ms 时记录 `network_error`。所以这次旧 attempt 的结果没有写回；即使之后有迟到结果，也会因 attempt 已被回收成 `exec_timeout` 被条件更新拒绝。
3. **70ms 回收**：回收条件只看 `exec_deadline <= now()`，不看"谁在跑"。新 Leader 的 reclaimer 每 200ms tick 一次，`exec_deadline` 是 36.115701，命中的 tick 在 36.186，晚了 70ms（在 0~200ms 区间内）。
4. **为什么第二次只花约 0.45s**：`execution.retry_scheduled` 的 `next_attempt_at=36.582716`，比回收时刻 36.186 晚约 397ms（`backoff_base_ms=500` × Equal Jitter 的 50%~100%，即 250~500ms 区间内）；Dispatcher 在 36.586 认领并派发，48ms 后 ACK，3ms 后成功（callback 的第二次 `/slow-once` 立即返回 200，`worker-a` 日志 `duration_ms=2`）。标注：SQL 里 `next_attempt_at` 的基准是 `decided` 执行的 `now()`，与回收时刻同源。

**暴露的问题与教训**：

- **慢回调在外部已经发生了一次**：callback 日志 `call=1/1` 说明第一次请求确实打到了目标服务，只是在 4.66s 时被流取消中止；靠 `/slow-once` 的"第二次立即成功"设计才让重试成功。这提醒：系统保证的是已物化的 execution 按 at-least-once 被尝试、直到成功或达到 `max_attempts`，**不是**"外部副作用只发生一次"；目标回调应当幂等。
- **撤权速度依赖两个信号**：`sess.Done()` 与 Leader Key Watch。如果只有租约过期没有 Watch，Leader Key 被外部删除后旧 Leader 可能继续运行到租约自然过期（演练 TTL 3s，而实际 8ms 就发现并停手）；同理，不要用脚本的 `T_DELETE` 当"删除生效时刻"，它把 docker exec 延迟算进了接管时间。

**证据路径**：[summary.md](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md)、[timeline.log](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/timeline.log)、scheduler_logs.txt / worker_logs.txt / sql_audit_events.txt / sql_attempts.txt / metrics_*.prom（同目录）。

**面试怎么讲（30 秒版）**："演练 01 测的是最危险的情况：Leader 在 attempt 已被 ACK、慢回调执行到第 4.6 秒时失去选举 key。旧 Leader 在 8ms 内通过 Watch 感知到 key 被删，取消任期 context，四个循环 0.2ms 内全停，在途的 gRPC 流被取消（Worker 侧 HTTP 回调被尽力中止）；新 Leader 随后上台，什么都不抢——等旧 attempt 的 24s `exec_deadline` 到期，由回收 CTE 在 deadline 后 70ms 标成 `exec_timeout`，按退避重试，新 attempt 拿到 fence_token=2 并成功。审计里 ACK 是 scheduler-a、回收和成功是 scheduler-b。脚本口径接管 1.060s，含 docker exec 和轮询。"（对应代码走读见 [04 核心代码走读](04-code-walkthrough.md)）

**可能追问**：
- "为什么新 Leader 不立刻重试？"——旧 attempt 仍是 `running`，`attempts_one_active_uq` 不允许给同一 execution 插入第二条活跃 attempt，所以必须等 `exec_deadline` 被回收。这个等待只保证**数据库记录层面**先结束旧 attempt，不能让旧 Worker 的物理回调立刻停下（取消是尽力而为）；防物理双活要靠回调幂等或下游按业务键去重。
- "如果旧 Worker 在回收后又把结果发回来呢？"——旧 attempt 已不是 `running`，`ApplyResult` 的 `WHERE fence_token=$1 AND status='running'` 0 行命中，被拒绝并计入 `stale_results_total`。
- "为什么不用基于时间的简单心跳判死？"——租约已经是带 TTL 的心跳，且失权后的停止靠 termCtx；单纯心跳无法阻止旧 Leader 在失权后继续写。

## 4. 演练 02：Worker 强杀（SIGKILL）

**演练目的**：在回调执行中对 Worker 执行 `docker kill`（SIGKILL），预期 5s etcd 租约到期后 Worker 从注册表消失（`registry_workers` 2→1），attempt 在 `exec_deadline` 被回收为 `exec_timeout`，重试派给存活 Worker 且新 attempt 的 `fence_token` 更大并成功（[02-worker-kill.sh:1-11](../hack/drills/02-worker-kill.sh)）。

**脚本步骤**（脚本行号）：`bootstrap_stack`（13）→ 创建 `once` 任务：`POST /slow-once`、`timeout_ms=10000`、`max_attempts=2`、退避 300/1000ms、`Idempotency-Key: drill-02`（19-23）→ 等 attempt `running`（25-35）→ 轮询 callback `/stats` 直到 `"slow_once"` 计数 ≥1，确认慢回调已真正开始（37-44）→ 记录 fence/worker/ack_at 与 `registry_workers=2`（46-51）→ `T_KILL` 后 `docker compose ... kill worker-a`（54-57）→ 轮询 etcd 中 `/tick-scheduler/workers/worker-a` 为空，算 `LEASE_EXPIRY`（59-69）→ 轮询 Leader 的 `tick_scheduler_registry_workers==1`，算 `REG_DROP`（71-80）→ 等 execution 终态（83-89）→ 采集与断言（92-116，断言见 `02-worker-kill.sh:106-116`）→ 不变量（118）→ `summary.md`（120-131）。

**时间线**：

| 时间 (UTC) | 事件 | 证据来源 |
|---|---|---|
| 07:45:11.063 | audit `attempt.dispatched`，`scheduler-a`，fence 1，`worker-a` | [sql_audit_events.txt:1](../hack/drills/evidence/02-worker-kill/20261228T074452Z/sql_audit_events.txt) |
| 07:45:11.127445 | audit `attempt.acked`，`exec_deadline=07:45:21.127445`（ACK+10s） | sql_audit_events.txt:2、[sql_attempts.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/sql_attempts.txt) |
| 07:45:14.200（脚本）/ 14.424 | 脚本确认 `attempt 1 running ... callback is sleeping`；`worker registry before kill: workers=2` | timeline.log:6-7 |
| 07:45:15.169290 | `scheduler-a` WARN `stream closed before result; relying on exec-timeout recovery ... Unavailable ... EOF`（Worker 进程已死，gRPC 流断） | [leader_logs.txt:6](../hack/drills/evidence/02-worker-kill/20261228T074452Z/leader_logs.txt) |
| 07:45:15.950（脚本） | `docker kill worker-a sent (SIGKILL); container exit code=137` | timeline.log:8、[docker_kill.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/docker_kill.txt) |
| 07:45:20.127240 | `scheduler-a` 日志 `worker removed worker_id=worker-a` —— 距流断开约 4.96s，与 5s 租约吻合 | leader_logs.txt:7 |
| 07:45:21.127445 | attempt 1 `exec_deadline` | sql_attempts.txt |
| 07:45:21.164133 | attempt 1 `finished_at`，`exec_timeout`，`duration_ms=10037`（deadline 后 **37ms**）；同毫秒 audit `attempt.exec_timeout` 与 `execution.retry_scheduled`（`backoff_base_ms=300`，`next_attempt_at=07:45:21.328313`） | sql_attempts.txt、sql_audit_events.txt:3-4 |
| 07:45:21.165961 | `scheduler-a` 日志 `reclaimed expired attempts ack_timeouts=0 exec_timeouts=1 retried=1 failed=0 actor_id=scheduler-a` | leader_logs.txt:8 |
| 07:45:21.297（脚本） | `etcd worker key /tick-scheduler/workers/worker-a expired 6.546s after kill (lease TTL 5s)` | timeline.log:9 |
| 07:45:21.343 → 21.402057 | audit `attempt.dispatched` fence 2 `worker-b` → `attempt.acked`（`exec_deadline=07:45:31.398856`）→ `attempt.succeeded`（http 200，duration_ms 1）+ `execution.succeeded`；`worker-b` 日志 `callback finished fence_token=2 outcome=http_2xx duration_ms=1` | sql_audit_events.txt:5-8、[worker_survivor_logs.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/worker_survivor_logs.txt) |
| 07:45:21.801（脚本） | `leader registry dropped to workers=1 7.076s after kill` | timeline.log:10 |
| 07:45:32.110（脚本） | 断言全部通过、不变量全 0、`drill 02 finished` | timeline.log:12-19 |

**终态与指标观察**：`docker ps -a` 显示 `worker-a` `Exited (137)`（[compose_ps_after.txt](../hack/drills/evidence/02-worker-kill/20261228T074452Z/compose_ps_after.txt)）；`worker_killed_logs.txt` 只有启动与 `worker registered` 三行，没有任何退出日志——SIGKILL 不留遗言。execution 1 最终 `succeeded`，2 个 attempt；attempt 2 在存活 Worker `worker-b` 上成功，fence 1→2。审计 8 条 actor 全是 `scheduler-a`（Leader 未切换）。`metrics_leader_after.prom`：`leader 1`、`registry_workers 1`、`reclaims_total{reason="exec_timeout"} 1`、`retries_scheduled_total 1`、`dispatch_attempts_total{result="ok"} 2`、`executions_terminal_total{status="succeeded"} 1`、`term_changes_total{reason="acquired"} 1`（无 lost）、`stale_results_total 0`、`materialize_duplicates_total 0`、`registry_resync_total 0`。

**为什么是这个结果（时间组成）**：

1. **6.546s 与 7.076s 是脚本口径**：`T_KILL` 在 `docker compose kill` 执行前取值，之后脚本每 100ms 通过 `docker exec etcdctl get` 看 key 是否消失，所以包含 `docker kill` 命令耗时、etcd 租约到期时间、docker exec 与轮询开销。同一时钟下的日志给出更干净的拆解：stream closed 07:45:15.169 → `worker removed` 07:45:20.127，约 **4.96s**，正是 5s 租约到期 + Watch 事件推送。7.076s 比 6.546s 多出的约 0.53s 是"key 消失 → Leader 处理 DELETE 事件更新 gauge → 脚本 50ms 轮询看到 gauge=1"。
2. **为什么重试能避开死 Worker**：07:45:20.127 Leader 已把 `worker-a` 从注册表删除；07:45:21.164 回收把 execution 置回 `pending`；07:45:21.343 派发时 `PickWorker` 只在注册表快照里选，只剩 `worker-b`。`PickWorker` 是对 execution id 做 rendezvous hashing（最高随机权重，`internal/dispatcher/dispatcher.go:55-81`），注册表里只有一个 Worker 时必然选中它。
3. **37ms 回收**：与演练 01 同理，`exec_deadline` 21.127445 之后第一个 reclaimer tick 在 21.164，晚 37ms。注意：回收在 21.164 发生时，`worker-a` 已经在 20.127 从注册表删除——**回收与注册表移除是两条独立路径**，先到哪个不确定；如果回收先于注册表移除，重试就可能仍选中死 Worker（见第 7.3 节的配置教训）。
4. **为什么重试只耗 0.24s**：`next_attempt_at=21.328313` 距回收约 164ms（300ms 基准 × 50%~100% = 150~300ms）；21.343 派发、55ms 后 ACK、3ms 后成功（`/slow-once` 的第二次调用立即 200）。

**暴露的问题与教训**：

- **Worker 的"死亡"有三个时刻**：进程死（15.169 流断）→ 租约到期从 etcd 消失（约 20.13）→ Leader 注册表更新（20.127 日志 / 脚本 21.297、21.801）。只有第三个时刻之后调度才不会再选中它，在此之前靠 `exec_deadline` 兜底。脚本在 21.801 才记录 `registry dropped`，而 attempt 2 在 21.343 已派发——脚本日志含 docker exec 与轮询延迟，复盘以 SQL/审计与容器日志为准。也正因移除有时延，`timeout_ms` 必须明显大于租约 TTL（见第 7.3 节）。

**证据路径**：[summary.md](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md)、[timeline.log](../hack/drills/evidence/02-worker-kill/20261228T074452Z/timeline.log)、leader_logs.txt / worker_killed_logs.txt / worker_survivor_logs.txt / sql_audit_events.txt / sql_attempts.txt / metrics_leader_after.prom（同目录）。

**面试怎么讲（30 秒版）**："演练 02 用 SIGKILL 杀掉正在执行 10s 超时回调的 worker-a。进程死了不会发任何退出信号给 etcd，所以靠 5s 租约：同一时钟下流断开 4.96s 后 Leader 日志出现 `worker removed`，脚本口径 key 6.546s 过期、注册表 7.076s 降为 1。attempt 1 在 `exec_deadline` 后 37ms 被回收为 `exec_timeout`，按 300ms 退避重试，因为注册表里只剩 worker-b，attempt 2 派给 worker-b 并以 fence_token=2 成功。全程没有切主，不变量全 0。"

**可能追问**：
- "Worker 被网络分区但没有死（能续约）呢？"——那注册表里它还在，重试仍可能选中它；此时只能靠 `timeout_ms` 有限的执行超时与 `max_attempts` 收敛到失败，不会无限重试。
- "为什么租约是 5s 这么短？"——租约越短，死 Worker 被发现越快，但 KeepAlive 的网络抖动越容易误判失租。默认值 5s 且启动校验 ≥1s（`config.go:105-107`），而任务 `timeout_ms` 需要与之匹配。
- "如果 Leader 同时死了会怎样？"——两个机制叠加：新 Leader 上台后先加载注册表快照（演练 01 里的 `registry snapshot loaded`），再按上面的流程回收重试。

## 5. 演练 03：etcd Raft Leader 故障

**演练目的**：杀掉 3 节点 etcd 集群当前的 Raft Leader，预期剩余两节点选出新 Raft Leader，Scheduler/Worker 重连存活节点继续服务（或在租约丢失时重新竞选），故障前与故障后创建的任务都成功，注册表完整，不变量成立（[03-etcd-raft-leader-failure.sh:1-10](../hack/drills/03-etcd-raft-leader-failure.sh)）。

**脚本步骤**（脚本行号）：`bootstrap_stack`（12）→ 用 `etcdctl endpoint status --cluster -w json` 解析出 Raft Leader 主机名与 term（`raft_info`，17-46；[etcd_status_before.json](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/etcd_status_before.json)）→ 取非 Raft Leader 的两个成员做存活集合 `SURVIVORS`（48-52）→ 抓切换前 metrics（54-55）→ 创建故障前任务：`once`、`run_at=now+3s`、`POST /ok`、`timeout_ms=3000`、`max_attempts=3`、`Idempotency-Key: drill-03-before`（57-62）→ `T_KILL` 后 `docker compose ... kill "$RAFT_LEADER"`（65-68）→ 每 0.1s 用存活成员查询 `endpoint status`，直到新 Raft Leader 已知且不同于旧的，算 `RAFT_FAILOVER`（70-86）→ 等控制面健康：某实例 `leader=1` 且其 `registry_workers=2`（88-105）→ 创建故障后任务（107-112）→ 等两个任务都 `succeeded`（114-126）→ 采集与断言（128-147）→ 观测项（149-156）→ 不变量（158）→ `summary.md`（160-171）。

**时间线**：

| 时间 (UTC) | 事件 | 证据来源 |
|---|---|---|
| 07:45:53.547 | `scheduler-b` `acquired leadership`，`term_rev=4`（启动时即当选） | [scheduler_logs.txt:4](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/scheduler_logs.txt) |
| 07:45:56.737 | 脚本记录：Scheduler Leader `scheduler-b`；Raft Leader `etcd1`（member 2149523049534946111，term 2，raftIndex 28）；存活成员 `etcd0 etcd2`（[存活快照](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/etcd_status_before.json)） | [timeline.log:4-5](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/timeline.log) |
| 07:45:57.180 / 57.429 | 故障前任务 id=1 创建，`fires at 2026-12-28T07:46:00Z` | [create_before.json](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/create_before.json)、timeline.log:6 |
| 07:45:58.630（脚本） | `killed etcd Raft leader container etcd1 (exit code 137)`（T_KILL 早于此日志约 1s，脚本算 `2.096s`） | timeline.log:7、[docker_kill.txt](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/docker_kill.txt) |
| 07:45:59.727（脚本） | 新 Raft Leader `etcd0`，term 2→3，**2.096s** 选出 | timeline.log:8、[etcd_status_after.json](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/etcd_status_after.json) |
| 07:46:00.048 | 故障前任务 exec 1：`attempt.dispatched` actor `scheduler-b` fence 1 `worker-a` | [sql_audit_events.txt:1](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/sql_audit_events.txt) |
| 07:46:00.078 | exec 1 `attempt.succeeded`（http 200，2ms）+ `execution.succeeded`；`finished_at=07:46:00.078524` | sql_audit_events.txt:3-4、[sql_executions.txt](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/sql_executions.txt) |
| 07:46:00.369（脚本） | 控制面检查通过：`leader=scheduler-b, workers=2`，**2.719s** | timeline.log:9 |
| 07:46:00.532 / 00.819 | 故障后任务 id=2 创建，`fires at 2026-12-28T07:46:01Z` | [create_after.json](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/create_after.json)、timeline.log:10 |
| 07:46:01.029 → 01.086 | exec 2：dispatched fence 2 `worker-b` → acked → `attempt.succeeded`（2ms）+ `execution.succeeded`；`finished_at=07:46:01.086476` | sql_audit_events.txt:5-8、sql_executions.txt |
| 07:46:08.448 / 08.697（脚本） | `scheduler leadership terms changed ... yes (0 -> 1 acquisitions across both schedulers)`（**口径有误，见下**）；`registry resyncs observed on schedulers after failover: 0` | timeline.log:15-16 |
| 07:46:09.817（脚本） | 断言通过、不变量全 0、`drill 03 finished` | timeline.log:17-18 |

**终态与指标观察**：`etcd_status_after.json` 中 `etcd0` 与 `etcd2` 均报告 leader 为 `etcd0`（member 12145329122828154746）、`raftTerm=3`、`raftIndex` 28→31。两个 task 都是 1 次 attempt 成功、`attempt_count=1`、无重试无回收（`sql_attempts.txt`：`1|1|1|succeeded|worker-a||2`、`2|2|1|succeeded|worker-b||2`）；8 条审计全是 `scheduler-b`。指标：`metrics_b_before.prom` 已有 `leader 1`、`registry_workers 2`、`term_changes{reason="acquired"} 1`，`metrics_b_after.prom` 仍是 `acquired 1`、`leader 1`、`registry_workers 2`、`resync_total 0`、`created 2`、`terminal succeeded 2`、`retries_scheduled_total 0`、`stale_results_total 0`、`materialize_duplicates_total 0`；`metrics_a_*.prom` 全程 `leader 0`。

**为什么是这个结果（时间组成）**：

1. **2.096s 选出新 Raft Leader**：3 节点杀掉 1 个仍有 2/3 法定人数，`etcd1`（term 2）死亡后，`etcd0` 在 term 3 当选。脚本等在存活成员上轮询到 `leader != etcd1` 为止，含 `docker kill` 返回与 0.1s 轮询开销。
2. **2.719s 控制面检查通过，不是"控制面不可用 2.719s"**：脚本先等到新 Raft Leader（2.096s）才开始查控制面，第一次检查就通过；kill 前与 kill 后 `scheduler-b` 都是 `leader=1, workers=2`，resync 为 0，故障前后没有 `acquired/lost` 变化。说明 etcd 客户端的会话租约在 2.096s 的选举窗口内没有丢，`scheduler-b` 的四个循环从未停止。
3. **任务为何不受影响**：schedules/executions/attempts 都在 PostgreSQL，etcd 只是选主与注册表；故障前任务在 07:46:00.048 被派发，而脚本时钟显示新 Raft Leader 刚在 59.727 当选（两个时钟有偏差），说明 etcd 客户端写路径已恢复（或请求在客户端重试后到达新 leader），随后 2ms 回调成功。故障后任务同样成功。
4. **resync 为 0 说明什么**：本次故障中 Scheduler 对 etcd 的 Watch 没有断开到触发重同步的程度，也没遇到 compact。compact 重同步路径由集成测试 `TestRegistrySnapshotWatchAndCompactionResync` 覆盖，不是本演练覆盖的。

**暴露的问题与教训（主动纠错，面试加分）**：

- **"Scheduler 选主任期切换 1 次"是测量口径错误**。**本次证据运行时使用的旧版脚本**第 150 行 `ACQ_BEFORE` 只统计了 `metrics_a_before.prom`（`scheduler-a` 是跟随者，从未 acquired，该 counter 行不存在），第 151 行 `ACQ_AFTER` 却统计了 a+b 两个实例之和（b 早就有 `acquired=1`），于是得到 `0 -> 1`。按证据：`metrics_b_before.prom` 与 `metrics_b_after.prom` 都是 `acquired 1`；`scheduler_logs.txt` 里只有 07:45:53.547 一次 `acquired leadership`（早于 07:45:58 的故障注入）；`scheduler-b` 全程 `leader=1`、`term_rev=4`。**结论：本次故障没有引起 Scheduler 选主切换**。历史证据 `summary.md`（及同目录 `timeline.log:15-16`）仍保留旧脚本输出的 `0 -> 1`（历史记录不改写）；但 `README.md:255`、`SKELETON.md:763` 与现行脚本 `hack/drills/03-etcd-raft-leader-failure.sh:150`（2026-12-28 已修复：`ACQ_BEFORE` 改为与 `ACQ_AFTER` 一样同时汇总 a+b，未来运行会得到 `no`）均已更正。写文档与面试时以指标和日志为准，并主动指出 summary 里的旧行。
- **本次只证明了"etcd 3 节点坏 1 个"的容错**，不能外推成"etcd 挂了 Scheduler 还能工作"：如果 2 个以上 etcd 成员不可用（失去法定人数），租约无法续期，`sess.Done()` 会取消任期，Leader 停摆，Watch 也收不到新的 DELETE 事件——此时已写入 PostgreSQL 的数据仍在（前提是 DB 本身正常），但不再产生新的派发与回收，直到 etcd 恢复法定人数。面试时把边界讲清楚比夸大可靠性更可信。
- **脚本观测项要同口径比较**：对比 before/after 指标时，要么都看单实例，要么都看同集合之和，不能混用。

**证据路径**：[summary.md](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md)、[timeline.log](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/timeline.log)、scheduler_logs.txt / sql_audit_events.txt / sql_executions.txt / etcd_status_before.json / etcd_status_after.json / metrics_*.prom（同目录）。

**面试怎么讲（30 秒版）**："演练 03 杀掉了 3 节点 etcd 的 Raft Leader etcd1。剩下 2 个节点仍有法定人数，2.096s 后 etcd0 在 term 3 当选，raftIndex 从 28 走到 31。对上层来说，scheduler-b 的 etcd 会话没有丢，所以并没有发生 Scheduler 切主——这里我要主动纠正一下证据目录里的 summary.md（旧脚本输出，历史记录未改写）：它写'选主任期切换 1 次'，是因为 before 只统计了跟随者 scheduler-a 的 counter，after 却统计了两个实例之和；实际 b 的 acquired 前后都是 1，脚本与 README/SKELETON 已更正。故障前和故障后创建的两个任务都 2ms 成功，不变量全 0。这个演练证明的是坏 1 个 etcd 成员的容错，不是 etcd 失去法定人数时的容错。"

**可能追问**：
- "如果杀 2 个 etcd 呢？"——失去法定人数，租约无法续期，Scheduler 会失权并停止四循环，Worker 注册也续不上；恢复后重新竞选。本次没有这个演练，不要伪造数据。
- "为什么不把任务状态放 etcd？"——etcd 适合小量元数据与协调（选主、注册表），不适合任务状态机、事务性认领与审计查询；PostgreSQL 的事务、约束、`FOR UPDATE SKIP LOCKED` 才是正确性载体。

## 6. 演练 04：PostgreSQL 主库切换（switchover）

**演练目的**：cron `@every 1s` 持续产生执行；停掉 primary 后用 `pg_promote` 把同步流复制备库提升为新主库。预期：pgx 多主机 DSN（`target_session_attrs=read-write`）自动把 Scheduler 切到新主；物化/派发/回收无需人工恢复；cron 持续成功、无 execution failed、无重复活跃 attempt、无重复物化（[04-postgres-primary-switch.sh:1-11](../hack/drills/04-postgres-primary-switch.sh)）。

**脚本步骤**（脚本行号）：`bootstrap_stack "04-postgres-primary-switchover"`（13）→ 开启同步复制：`synchronous_commit=on`、`synchronous_standby_names='*'`、`pg_reload_conf()`（每个 `ALTER SYSTEM` 单独一个 `-c`，因为 psql 多语句 `-c` 在一个隐式事务里会被拒绝，19-25）→ 等 `pg_stat_replication.sync_state='sync'` 并记录复制状态（26-34；[replication_before.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/replication_before.txt)：`walreceiver|172.20.0.9|streaming|sync|1|0/30606F0|0/30606F0`）→ 创建 cron 任务 `@every 1s`、`POST /ok`、`timeout_ms=1000`、`max_attempts=3`、退避 100/500ms、`Idempotency-Key: drill-04`（36-40）→ 等至少 3 条 succeeded（42-52）→ `T_STOP` 后 `docker compose ... stop -t 5 postgres-primary`（54-57）→ 通过 `psql_any` 从备库读故障时刻基线（59-64）→ `SELECT pg_promote(wait => true)` 并轮询 `pg_is_in_recovery()` 直到 `f`，算 `SWITCHOVER`（65-75）→ 等 succeeded 再增加 2 条，算 `RECOVERY`（77-87）→ `sleep 1.5` 后用**一条** SQL 取一致快照 total/succeeded/failed/pending+running（89-94）→ 采集证据（96-109）→ 断言（111-121）→ 不变量（117）→ `summary.md`（123-134）。

**时间线**：

| 时间 (UTC) | 事件 | 证据来源 |
|---|---|---|
| 07:46:36.628 / 36.969 | cron 任务 id=1 创建（`@every 1s`，`timeout_ms=1000`，`max_attempts=3`） | [create_schedule.json](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/create_schedule.json)、[timeline.log:6](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/timeline.log) |
| 07:46:37.006 → 07:46:42.025 | exec 1-6（`scheduled_at` 37~42）全部成功，attempt_count=1，duration 2~4ms，分布在 worker-a/worker-b | [sql_executions.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_executions.txt)、[sql_attempts.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_attempts.txt) |
| 07:46:42.528（容器时钟） | Scheduler 第一条 WARN：`materialize batch failed ... FATAL: terminating connection due to administrator command (SQLSTATE 57P01)` | [scheduler_logs.txt:14](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/scheduler_logs.txt) |
| 07:46:42.943（脚本） | `stopped postgres-primary (fault injected)` | timeline.log:8、[stop_primary.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/stop_primary.txt) |
| 07:46:42.528 → 49.259 | 共 **45 条 WARN**（28 条 materialize、13 条 claim、4 条 reclaim）：先是 57P01 / `57P03 the database system is shutting down`，接着 `connection refused` 与备库 `ValidateConnect failed: read only connection`；45.743 起出现 `dial error: timeout: context deadline exceeded`，45.798 起出现 `lookup postgres-primary ... no such host` | scheduler_logs.txt:14-58 |
| 07:46:47.802（脚本） | 从备库读到的故障时刻基线：`total=6 succeeded=6 failed=0 pending/running=0` | timeline.log:9 |
| 07:46:48.328 | 备库日志 `received promote request` | [postgres_replica_logs.txt:29](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/postgres_replica_logs.txt) |
| 07:46:49.249 → 49.314 | `redo done at 0/3067B80`、`selected new timeline ID: 2`、`archive recovery complete`、`database system is ready to accept connections` | postgres_replica_logs.txt:32-37 |
| 07:46:50.435（脚本） | `postgres-replica promoted to primary in 8.313s (pg_is_in_recovery=f)` | timeline.log:10、[pg_promote.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/pg_promote.txt) |
| 07:46:51.000 → 51.083 | exec 34：`scheduled_at=07:46:43`，`created_at=07:46:51.000459`，succeeded（worker-a，2ms）；exec 35：`scheduled_at=07:46:50`，`created_at=07:46:51.058463`，succeeded（worker-b，1ms） | sql_executions.txt、sql_attempts.txt |
| 07:46:52.262（脚本） | `materialization and dispatch resumed: succeeded=8 (was 6) 10.131s after stopping the primary` | timeline.log:11 |
| 07:46:52.009 → 07:47:02.022 | exec 36-46 继续每秒成功（`scheduler_logs.txt` 末条为 07:47:02.022 的 exec 46） | sql_executions.txt、scheduler_logs.txt |
| 07:46:55.173（脚本） | `after recovery: total=12 succeeded=12 failed=0 in-flight=0` | timeline.log:12 |
| 07:47:06.090（脚本） | 断言通过、不变量全 0、`drill 04 finished` | timeline.log:13-17 |

**终态与指标观察**：`promoted_role.txt` 为 `in_recovery=f, read_only=off`。`summary.md` 的终态是冻结在 07:46:55.173 的快照：total 6→12、succeeded 6→12、failed 0、in-flight 0。之后 cron 仍在每秒产出，所以同目录下各证据文件计数各不相同（采集时刻不同，**不是矛盾**）：`sql_executions.txt` 13 行（id 1-6、34-40）、`sql_attempts.txt` 14 行（fence 1-6、34-41）、`sql_attempt_status_counts.txt` `succeeded|15`、`sql_audit_summary.txt` 每类事件 16 条、`sql_audit_events.txt` 68 行（id 最大 77，最后一条 07:47:00.025 的 exec 44）、`metrics_leader_after.prom`（07:47:00 之后抓取）：`executions_created_total 18`、`executions_terminal_total{status="succeeded"} 18`、`dispatch_attempts_total{result="ok"} 18`、`dispatch_attempts_total{result="error"} 13`、`retries_scheduled_total 0`、`stale_results_total 0`、`materialize_duplicates_total 0`、`registry_resync_total 0`、`registry_workers 2`、`leader 1`、`term_changes{reason="acquired"} 1`（无 lost，全程未切主）、无 `reclaims_total` 序列（本次没有执行回收）。所有 attempts 都是 `attempt_no=1`、单 attempt、duration 1~4ms。

**为什么是这个结果（时间组成）**：

1. **8.313s 不是"PostgreSQL 切换本身耗时"**。`T_STOP` 在 `docker stop -t 5` 之前取值：`docker stop` 会发 SIGTERM 并最多等 5s 让 PostgreSQL 优雅关停；stop 返回后脚本还要从备库读故障时刻基线，再 `docker exec` 进备库发 `pg_promote`。备库日志显示 `received promote request`（48.328）到 `ready to accept connections`（49.314）只有约 **1.0s**，其中 redo 回放收尾 0.92s（48.328→49.249）。所以 8.313s ≈ 优雅停机等待 + 基线查询与 docker exec 开销 + 约 1s 提升 + 100ms 轮询。
2. **10.131s 恢复产出**：从 `T_STOP` 到观测到 2 条新成功执行（exec 34/35）。包含备库可写（8.313s）+ 检测 + Scheduler 连接新主库（`ValidateConnect` 只接受 `read_write`）+ 物化积压的 `scheduled_at=43` 并派发执行（exec 34 在 51.000 创建、51.028 成功）。
3. **为什么 failed=0**：故障瞬间 `pending/running=0`（停机前最后一条 exec 6 在 42.025 已成功），所以没有在途 attempt 被中断，**本次没有触发"回收重试"路径**（脚本注释里的那条预期路径本次没被走到，回收 CTE 由集成测试 `TestReclaimCTE` 覆盖）。真正受影响的是物化/派发停摆：45 条 WARN、13 次 `dispatch_attempts_total{result="error"}`，全部只是记录日志并等下一个 tick 重试，没有崩溃、没有产生重复。
4. **missed tick 去哪了**：停机窗口内 `scheduled_at` 为 07:46:44~49 的 cron 时刻没有产生 execution；恢复后 `sql_executions.txt` 里出现的是 `scheduled_at=43`（停机前已推进到但没来得及物化的积压）与 `scheduled_at=50`，随后 52、53…连续（51 也被跳过）。代码依据：cron 的 `Plan` 把 `scheduled_at` 设为被认领的 `next_run_at`，并把 `next_run_at` 设为 `NextCron(now)`（`internal/materializer/materializer.go:41-42,54-66`），即 misfire 策略是"跳过错失的时刻"，不补跑。exec id 7-33 未出现在表里，与失败/回滚事务也会消耗 identity 序列值一致（证据未直接记录原因，属推断）。
5. **同步复制下的前提与边界**：本演练在 `synchronous_commit=on`、`synchronous_standby_names='*'`、确认 `sync_state=sync` 之后才停主库，并且提升的就是这个同步备库，因此已提交的 6 条都在备库上（`replication_before.txt` 显示 `state=streaming, sync_state=sync, sent_lsn=replay_lsn=0/30606F0`；故障时刻从备库读出 6/6 与主库停机前一致）。这不是代码保证的：如果同步备库不可用、配置被改、提升的是异步备库，主库已提交但未复制的事务在切换后可能丢；同步复制也有可用性与延迟代价，生产的高可用和自动 failover 不在本项目代码范围内。脚本因此先开同步复制再做实验（19-34 行）。

**暴露的问题与教训**：

- **切换期间 Scheduler 没有切主**（`leader 1`、`acquired 1`、无 lost）：高可用靠的是 pgx 多主机 DSN + `target_session_attrs=read-write`。日志里备库被 `ValidateConnect failed: read only connection` 拒掉、提升后自动连上，全程无需人工干预。
- **cron + Idempotency-Key**：本演练的 cron 任务带了 `Idempotency-Key: drill-04`，但同一 schedule 持续产生执行且全部成功（`sql_audit_events.txt` 68 条事件覆盖 exec 1-6、34-44；`scheduler_logs.txt` 记录到 exec 46）——这是第 7.1 节 bug 修复后的直接佐证。
- **不要混用不同时刻的计数**：`summary.md` 的 6→12、`sql_executions.txt` 的 13 行、`metrics` 的 18 都是不同采集时刻的 cron 快照；面试报数时说明"截至某时刻"。
- **8.313s 的数字里包含 `docker stop -t 5` 的等待**，不要对面试官说成"PostgreSQL 故障切换需要 8 秒"。

**证据路径**：[summary.md](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md)、[timeline.log](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/timeline.log)、scheduler_logs.txt / postgres_replica_logs.txt / sql_executions.txt / sql_audit_events.txt / metrics_leader_after.prom / replication_before.txt（同目录）。

**面试怎么讲（30 秒版）**："演练 04 先开同步流复制，然后每秒触发的 cron 任务跑到第 6 次时用 `docker stop -t 5` 停掉主库、`pg_promote(wait=>true)` 提升备库。停机瞬间 pending/running 是 0，且提升的就是同步备库，所以 6 条已提交执行全在备库上，failed=0。切换期间 Scheduler 不切主，只是物化和派发持续报错重试，45 条 WARN、13 次 dispatch error，全部是日志级降级。8.313s 从发 stop 前算到备库可写，里面包含最多 5s 的优雅停机等待，备库自身 `received promote request` 到 ready 约 1 秒；10.131s 后补出积压的 43 秒执行并连续恢复每秒调度。停机窗口里的 44~49、51 秒按 misfire 策略跳过，不补跑；不变量全 0。"

**可能追问**：
- "为什么停机时没有队列积压丢失？"——已物化的 execution 都在 PostgreSQL 里（`pending`/`running`），不会因为 Scheduler 连不上数据库而丢；cron 的 schedule 行本身也有 `next_run_at`，恢复后按 misfire 策略推进。
- "如果停机时有 running 的 attempt 呢？"——Result 写不进去（`ApplyResult` 报错并记日志、等 exec-timeout 回收），attempt 留在 `running`，恢复后由回收 CTE 按 `exec_deadline` 回收重试；`exec_deadline` 是数据库时间，恢复后即使已经过期也会在第一个 tick 被选中。
- "为什么用 `pg_promote(wait => true)` 而不是 `pg_ctl promote`？"——这是在备库容器里通过 SQL 触发的提升；`wait => true` 等提升完成后才返回（`pg_promote.txt` 返回 `t`），随后脚本用 `pg_is_in_recovery()` 轮询确认。

## 7. 演练中发现并修复的两个真实 bug 与一个配置教训

这一节按"面试官爱听的 bug 故事"来组织：**现象 → 定位 → 根因 → 修复 → 如何防止回归**。先说清楚证据边界：两个真实缺陷和 "`timeout_ms` 配置教训" 都在 `README.md:259,317-321` 有过记录（README:259 只把前两个记为"两个真实缺陷"，第三个是配置教训，不是代码 bug），但修复前的失败现场没有保留在仓库里；下面的"根因"以当前代码和配置为据，"现象"以 README 文字 + 现存代码/证据为据。

### 7.1 cron 任务带 Idempotency-Key 时，只触发了一次

- **现象**（据 README:259 的描述还原）：演练 04 用 `Idempotency-Key: drill-04` 创建一个 cron 任务后，第一次执行正常，之后每次触发都没有产生 execution（被唯一索引"吞掉"）。
- **定位**（按当前代码推断的排查路径，非当时留存的现场记录）：修复前该场景下 `executions` 不会新增行，物化批次里 `tag.RowsAffected()==0` 会计入 `Duplicates` 并累加到 `materialize_duplicates_total`（`materializer.go:140-142`）——即"表里没有新行、Duplicates 在涨"。看 [materialize.go:88-99](../internal/store/postgres/materialize.go)：物化时用 `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key) VALUES (...) ON CONFLICT DO NOTHING`，返回 `tag.RowsAffected()==0` 就计为 `Duplicates`。
- **根因**：修复前，schedule 上的 `idempotency_key` 被透传给了**每一次** cron 触发的 execution。`executions` 上有部分唯一索引 `executions_idem_key_uq ON executions (idempotency_key) WHERE idempotency_key IS NOT NULL`（[0001_init.up.sql:60-61](../internal/store/migrations/0001_init.up.sql)）。第一次触发写入 `drill-04`，第二次触发撞唯一索引，`ON CONFLICT DO NOTHING` 静默丢弃，于是 cron 只执行了一次。
- **修复**：idempotency key 的语义是"schedule 创建幂等 + Once 任务的唯一执行标识"；cron 会触发多次，其 execution 不能继承该 key。现在只有 `sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil` 才把 key 写入 execution（`materialize.go:78-87`，注释写明了原因："otherwise executions_idem_key_uq would swallow every firing after the first"）。
- **如何防止回归**：集成测试 [test/integration/store_test.go:162-190](../test/integration/store_test.go)：创建带 key 的 cron，连续两轮物化，断言每轮 `claimed=1 created=1 duplicates=0`，最终该 schedule 有 2 条 execution；同一测试里还有直接插入重复 key 必须报 `23505 executions_idem_key_uq` 的断言（194-198 行）。演练 04 本次证据也佐证了修复后的行为：带 key 的 cron 持续成功（审计事件覆盖到 exec 44、日志到 exec 46）。
- **面试一两句话**："幂等键是给'创建请求'和'一次性任务'用的，不是给'每一次触发'用的；一旦透传到 cron 的每次 execution，唯一索引会把第二次以后全部吞掉，而且因为用了 `ON CONFLICT DO NOTHING`，失败是静默的——所以修完还补了 duplicates=0 的回归测试。"

### 7.2 pgx 多主机 DSN 没有 `connect_timeout=3`，主库宕机时连接卡约 2 分钟

- **现象**（README:259、317；SKELETON 同步记载）：多主机 DSN 不设置 `connect_timeout` 时，连接已停的主库会等待约 2 分钟的 TCP 超时才切到下一个主机；由此推断，切换期间的调度恢复会被拖到分钟级（推断，非仓库内实测）。
- **定位**：演练 04 停主库后，Scheduler 日志里 `claim for dispatch failed` / `materialize batch failed` 的报错内容从 `connection refused`（主库立刻拒绝）变成 `dial error: timeout: context deadline exceeded`——说明有一次连接尝试在网络上"黑洞"了，没有及时返回。当前证据里 07:46:45.743 出现该报错（停库后约 2.8s），而不是卡 120s 后恢复。
- **根因**：多主机 DSN 按顺序尝试每个主机；没有 connect timeout 时，连接一个不可达/不响应的地址要等操作系统级 TCP 超时（README 记为约 2 分钟）。根因不在 Go 代码，而在部署配置（DSN）。
- **修复**：所有 Scheduler、migrate 的 DSN 统一加 `connect_timeout=3`：compose 的 [docker-compose.yml:145](../deploy/compose/docker-compose.yml)、157、182 行，以及 kustomize 的 [secret.yaml:12](../deploy/kustomize/base/secret.yaml)（2026-12-28 已由单主机占位修正为多主机占位 DSN，并带 `target_session_attrs=read-write&connect_timeout=3`；但仍是 `CHANGE_ME` 占位与占位主机名，**未在真实集群验证**，生产必须替换为真实主机/凭据，如 ExternalSecret/SealedSecret）；README:317-318 给出生产示例。
- **如何防止回归**：配置模板（compose + kustomize）里固定带上该参数；README 生产注意写明"多主机 failover 必须加 `connect_timeout=3`"。诚实边界：仓库没有保留未加参数时卡 2 分钟的历史日志，"约 2 分钟"只能引用 README/SKELETON 文字；本次证据能佐证的是加了参数后 3 秒级超时、10.131s 恢复。
- **面试一两句话**："多主机 DSN 的故障切换时间不是只看数据库，也取决于客户端连接超时；没有 connect_timeout 时一个不响应的主库能把一次重试拖到 TCP 超时。修复是在 DSN 层统一加 `connect_timeout=3`，并且让 compose 与 kustomize 模板都带上它。"

### 7.3 配置教训：演练 02 的 `timeout_ms=6000` 与 5s Worker 租约太接近

- **现象**（README:321）：演练 02 最初用 `timeout_ms=6000`，执行超时先于死 Worker 被移出注册表到期；回收后的重试又派给了已经死掉的 `worker-a`，任务再次超时，最终耗尽 `max_attempts` 失败。
- **定位**：对比两个时间：`exec_deadline = ack_at + timeout_ms = ack + 6s`；死 Worker 从注册表消失需要 `租约到期（5s）+ Watch 事件到达 + 注册表更新 + 派发轮询`，本次实测同一时钟下约 5s、脚本口径 6.5~7s。6s 的 `exec_deadline` 落在"租约已过期但注册表还没移除"的窗口里。
- **根因**：重试的 Worker 选择来自**注册表快照**（`PickWorker` 只遍历 `d.reg.Snapshot()`，`dispatcher.go:57-80`），而不是"这次失败的 attempt 的 Worker 要排除"。只要死 Worker 还在注册表里，rendezvous hashing 就可能把它选回来。
- **修复**：把演练任务的 `timeout_ms` 调整为 `10000`（当前脚本 [02-worker-kill.sh:20](../hack/drills/02-worker-kill.sh)），即任务超时要"明显大于 `TICK_WORKER_LEASE_TTL`"，留出租约过期 + Watch 删除 + 派发的时间。本次证据（`timeout_ms=10000`）：07:45:20.127 死 Worker 已从注册表移除，07:45:21.164 回收，07:45:21.343 重试派给 `worker-b` 并成功。
- **如何防止回归 / 遗留缺口**：README:321 把"`timeout_ms` 应明显大于 `TICK_WORKER_LEASE_TTL`"写进了生产注意；但**代码里没有校验任务 `timeout_ms` 与 Worker 租约的关系**：API 只校验 `timeout_ms` 在 `(0, 86400000]`（`internal/api/api.go:167-168`，不传时默认 30000，`api.go:163`），DB 只约束 `timeout_ms > 0`，而 Scheduler 的配置结构里根本没有 Worker 租约 TTL 字段（`config.go:16-33`）。这是可以继续改进的点（例如把约束写进部署校验或在文档/CI 中提示；遗留缺口汇总见 [11 已知不足、诚实边界与演进设计](11-limitations-evolution.md)）。本次失败运行没有留下证据目录，引用时注明来源是 README。
- **面试一两句话**："死 Worker 从注册表消失有时延，这个时延由租约 TTL 决定；如果任务执行超时比它还短，回收后的重试可能又挑中同一个死 Worker。根子在'选 Worker 只看注册表'，所以修复是让 `timeout_ms` 明显大于租约 TTL（6s→10s），并写进生产注意；更彻底的方案是把最近失败的 Worker 临时排除，目前没有做。"

## 8. 综合专题

### 8.1 为什么切换过程中已落库的状态不丢、记录层面不产生双活 attempt？

- **已落库的状态不丢（有前提）**：任务进度全部是 PostgreSQL 里的行（`schedules.next_run_at`、`executions`、`attempts`、`audit_events`），Scheduler 内存里没有需要恢复的队列，所以 Scheduler 重启或切主不会带走这些行；前提是 PostgreSQL 本身持久化（复制/备份配置；演练 04 用同步复制验证了切主时已提交事务在备库上）。新 Leader 上台后重新从数据库认领 `status='pending' AND next_attempt_at <= now()` 的 execution（`dispatch.go:46-59`）。物化的"推进 schedule + 插入 execution"在同一个事务里（`materialize.go:38-103`），不会因崩溃留下推进了却没插入的半状态（注意 `ON CONFLICT DO NOTHING` 冲突路径会按设计推进 schedule 但不新增 execution，见 7.1）。**要主动说边界**：cron 错过的时刻按 misfire skip 不补跑（演练 04 的 44–49、51 秒）；执行语义是 at-least-once 的"至少尝试一次"，达到 `max_attempts` 后 execution 会进入终态 `failed`，不是"最终一定成功"。
- **不产生双活 attempt**，靠四层：
  1. **旧 Leader 先停手**：key lost 或租约失去 → termCtx 取消 → 四循环退出、在途 `handleAttempt` 返回（演练 01 中 0.2ms 内 `all four loops exited`）→ `runTerm` 返回后 Elector 才去重新竞选（`scheduler.go:79-82`）。这只是旧 Leader 感知失权后的行为；感知前仍有双写窗口。
  2. **认领互斥**：`ClaimForDispatch` 用 `FOR UPDATE SKIP LOCKED` + 把 execution 从 `pending` 改成 `running`（`dispatch.go:46-59`），两个事务不可能同时认领同一 execution。
  3. **新 Leader 不抢跑 + 数据库约束兜底**：execution 处于 `running` 时 `ClaimForDispatch` 不会选中它，必须先由回收 CTE 改回 `pending`，而回收要求 `exec_deadline <= now()`（`reclaim.go:31`）；即便前两层都失效，`attempts_one_active_uq` 也保证任一 execution 同时最多一条 `pending_ack`/`running` 的 attempt（`0001_init.up.sql:89-90`），第二条活跃 attempt 插不进去，`ClaimForDispatch` 整个事务回滚。
- **注意**："不产生双活 attempt"是**数据库记录层面**的保证；物理上旧 Worker 可能还在执行旧回调（见下节），系统对这种情况的处理是"让它的结果不算数"，而不是"阻止它执行"。

### 8.2 如果在 ACK 之后、结果之前切换会怎样？

这正是演练 01 的场景，逐步拆开：

```mermaid
sequenceDiagram
    participant L1 as scheduler-a（旧 Leader）
    participant W as worker-a
    participant DB as PostgreSQL
    participant L2 as scheduler-b（新 Leader）
    L1->>DB: ClaimForDispatch：attempt 1 pending_ack（fence 1）
    L1->>W: gRPC 流 Execute(fence_token=1, timeout_ms=24000)
    W-->>L1: Ack 帧
    L1->>DB: MarkAcked：running，exec_deadline = ack_at + 24s
    Note over L1: leader key 被删，termCtx 取消
    L1--xW: gRPC 流被取消，Worker 侧尽力中止 HTTP 回调
    L2->>L2: 四循环启动，加载注册表快照
    Note over L2,DB: exec_deadline 之前：execution 仍 running，不能派生 attempt 2
    L2->>DB: ReclaimExpired：attempt 1 → exec_timeout，execution → pending（退避）
    L2->>DB: ClaimForDispatch：attempt 2 pending_ack（fence 2）
    L2->>W: gRPC 流 Execute(fence_token=2)
    W-->>L2: Ack + Result（200）
    L2->>DB: ApplyResult：WHERE fence_token=2 AND status='running'
```

- 旧结果要么**写不进去**（调用随 termCtx 取消而报错或没写进库），要么**迟到被拒**（attempt 1 已被回收成 `exec_timeout`，`ApplyResult` 的 `WHERE fence_token=1 AND status='running'` 0 行命中，记 `stale_results_total`）。
- 代价是一个 `exec_deadline` 的等待（本例是 ACK+24s）加上回收延迟（通常到下一个 reclaimer tick，实测 70ms；有积压或 DB 慢时会更长，见 8.3）。这是有意的取舍：**用延迟换"不猜"**——系统无法知道旧 Worker 是否还在跑，只能等它超时；而且这个等待只保证数据库层面先结束旧 attempt，物理回调仍可能在旧 Worker 侧继续，不能承诺新旧回调不重叠。
- 如果是 **ACK 之前**切换（`pending_ack`）：等 `ack_deadline`（ACK 未到，演练栈 2s）后由回收 CTE 按 `ack_timeout` 关闭。
- 如果**结果已经提交**（`ApplyResult` 事务已 commit）再切换：execution 已是 `succeeded`，新 Leader 的回收只处理 `running` 的 execution，不会碰它；审计事件与终态在同一事务里，不会缺审计。

### 8.3 回收时间与 `exec_deadline` 的关系

- `exec_deadline = ack_at + timeout_ms`，在 `MarkAcked` 时写入（`dispatch.go:156-160`）。**没有额外加宽限期**，就是 `timeout_ms`。
- 回收发生在 `exec_deadline` 之后的 reclaimer tick 上：`deadline <= now()` 才命中（`reclaim.go:31`）。在没有积压（过期条数 ≤ `RecoveryBatch`）且 DB 正常时，延迟在 **(0, recovery_interval]** 内；演练栈 interval=200ms、单条过期，实测 01 为 70ms、02 为 37ms。默认 interval 是 1s（`config.go:58`），但**不存在固定的 1s 上界**：每次 tick 只跑一条 `LIMIT $1` 的回收 SQL（默认 `RecoveryBatch=100`，`config.go:59`），若同时过期 N 条，超出首批的 attempt 要等后续 tick（约 `ceil(N / RecoveryBatch)` 轮），SQL 慢时 ticker 还会丢 tick、DB 慢也会叠加延迟。
- 回收后 `finished_at - exec_deadline` 即 `ms_after_deadline`（`sql_attempts.txt` 里的 70、37）；`duration_ms` 在 `exec_timeout` 时等于 `now() - ack_at`（`reclaim.go:41-42`），所以是 24070、10037。回收日志里的 `actor_id` 是新 Leader 的实例名（演练 01 中为 `scheduler-b`），这也是"回收由新 Leader 完成"的直接证据。
- 若新 Leader 上台时 `exec_deadline` 早已过去（例如 Leader 长时间不可用），第一个 tick 会按 `fence_token` 顺序选中最多 `recovery_batch`（默认 100，`config.go:59`）条已过期的 attempt，其余留给后续 tick。

### 8.4 "没有重复执行"怎么证明？准确的说法是 at-least-once

- **系统提供的语义**：对已经物化、落库的 execution 提供 at-least-once（至少一次）的**尝试**语义——在系统可用且未达到 `max_attempts` 上限时，至少会被尝试执行一次；超时、失败或结果丢失会重试，耗尽后进入终态 `failed`。另有 **每次 execution 只有一个终态**、**已离开活跃态的旧 attempt 的迟到结果会被条件更新拒绝**（`WHERE fence_token=$1 AND status='running'` 0 行命中）。不变量 SQL 证明的是四个数据库不变量（无双活 attempt、无重复物化、无悬空 running、终态 attempt 必有审计），不是"外部回调只被调用一次"。也不保证每个 cron 名义时刻都产生 execution：misfire 策略是 skip（见 6 节的 44–49、51 秒）。
- **反例就藏在证据里**：演练 01 的 callback 日志 `call=1/1` 与 `call=2/1`——第一次慢回调确实到达了目标服务（随后在 4.66s 被取消而中止），重试又调用了第二次。如果目标服务不幂等，副作用可能发生两次。演练 02 里第一次 `/slow-once` 也打到了回调服务（脚本正是等 `"slow_once" >= 1` 才杀 Worker）。
- **系统如何帮助下游做到幂等**：gRPC `ExecuteRequest` 带 `fence_token` 与 `execution_id`（`api/proto/tick/v1/worker.proto`），审计事件可按 `fence_token` 追溯每次 attempt；但注意——回调 HTTP 请求本身**不会自动加 `fence_token` 请求头**（`dispatcher.go:195-204` 只透传 schedule 上的 `callback_headers`）。若要下游去重，需要在创建任务时通过 `callback.headers` 自行约定，或者下游用自己的业务幂等键。
- **正确说法**（面试直接照说）："它是 at-least-once，不是 exactly-once。我保证的是：同一 execution 同一时刻最多一个活跃 attempt（数据库唯一索引）；attempt 超时或失败才会重试，新 attempt 的 `fence_token` 更大；旧 attempt 被回收成终态之后，它的迟到结果会因 `WHERE fence_token=? AND status='running'` 0 行命中被拒绝并计入 `stale_results_total`，所以终态只会被写一次。但回调本身可能被执行多次（重试会重新回调；即使不重试，下游也可能已收到请求后被取消），所以要求下游按业务键幂等——当前回调不会自动携带 `execution_id` 或 `fence_token`，需要下游自己约定。"（如果面试官追问"怎么证明"，就指着 `sql_invariants.txt` 四项全 0 与 `sql_audit_events.txt` 的 actor 区分讲。）

## 9. 自测清单

1. 演练 01 的"1.060s 接管"和"约 8ms 交接"分别怎么来的？面试报哪个？

<details><summary>参考答案</summary>

1.060s 是脚本口径：`T_DELETE` 在 `etcdctl del` 执行前取值，`T_NEW` 是每 50ms 轮询另一实例 `tick_scheduler_leader==1` 第一次看到 1 的时刻，里面含 `docker exec` 往返与轮询延迟。调度器日志里 key lost（07:44:16.775324）到 `scheduler-b` `acquired leadership`（07:44:16.783375）约 8ms。两个都报，先报 1.060s 是端到端可复现口径，再说明日志口径的 8ms，并指出旧 Leader 四循环在 key lost 后 0.2ms 内退出。

</details>

2. 为什么 New Leader 上台不能立刻把旧 attempt 重试掉？

<details><summary>参考答案</summary>

因为旧 attempt 仍处于 `running`，execution 仍是 `running`：`ClaimForDispatch` 只认领 `status='pending'`，且 `attempts_one_active_uq` 不允许同一 execution 出现第二条活跃 attempt。新 Leader 只能等 `exec_deadline <= now()`，由回收 CTE 把旧 attempt 关成 `exec_timeout`、execution 改回 `pending`（或当 `attempt_count >= max_attempts` 时直接 `failed`）之后才能派发新 attempt。这个等待只保证**数据库记录层面**先结束旧 attempt，不能让旧 Worker 的物理回调立刻停下（取消是尽力而为），所以防物理双活要靠回调幂等或下游按业务键去重。

</details>

3. 演练 02 中 6.546s / 7.076s 和 5s 租约什么关系？为什么重试派给了 worker-b？

<details><summary>参考答案</summary>

5s 是 etcd 租约 TTL（`TICK_WORKER_LEASE_TTL=5s`）。Worker 被 SIGKILL 后续约停止，租约到期 key 自动删除。同一时钟下 Leader 日志显示 stream closed 07:45:15.169 → `worker removed` 07:45:20.127，约 4.96s，和 5s 吻合。脚本口径的 6.546s（etcd key 消失）与 7.076s（gauge 降为 1）还包含 `docker kill` 耗时、docker exec、100ms/50ms 轮询与时钟偏差。回收发生在 21.164，而 worker-a 在 20.127 已经从注册表移除；21.343 派发时 `PickWorker` 只在注册表快照里选，只剩 worker-b，所以派给了 worker-b。

</details>

4. 演练 03 的"选主任期切换 1 次"对吗？怎么用证据判断有没有切主？

<details><summary>参考答案</summary>

不对。**本次证据所用旧版脚本**的 `ACQ_BEFORE` 只统计了跟随者 `scheduler-a` 的 `metrics_a_before.prom`（它从未 acquired，没有该 counter 行），`ACQ_AFTER` 统计了 a+b 两个实例之和，于是得出 `0 -> 1`。**现行脚本第 150 行已于 2026-12-28 修正为同时汇总两个实例的 before 值（与 `ACQ_AFTER` 同口径），未来运行会得到 `no`；此处讲的是旧脚本产生的历史证据（`summary.md` 保留旧输出、不改写）**。证据：`scheduler-b` 的 `term_changes_total{reason="acquired"}` 在 before 与 after 都是 1；`scheduler_logs.txt` 只有 07:45:53.547 一次 `acquired leadership`（早于 07:45:58 的故障注入）；b 全程 `leader=1`。判断有没有切主，看同实例 before/after 的 `acquired`/`lost` 计数、leader gauge 和 `acquired leadership` 日志，而不是混用两个实例的求和。

</details>

5. 演练 04 的 8.313s 和 10.131s 分别包含什么？为什么 failed=0？

<details><summary>参考答案</summary>

8.313s 从 `T_STOP`（`docker stop -t 5 postgres-primary` 执行前）算到轮询看到 `pg_is_in_recovery()=f`：包含最多 5s 的优雅停机等待、从备库读基线的查询与 docker exec、备库提升本身约 1.0s（`received promote request` 07:46:48.328 → `ready to accept connections` 07:46:49.314）以及 100ms 轮询。10.131s 从 `T_STOP` 算到看到 2 条新成功执行（exec 34/35）。failed=0 是因为停机瞬间 `pending/running=0`，没有在途 attempt 被中断；演练先开了同步复制并提升的是同步备库，所以已提交的 6 条都在；停机期间只是物化/派发报错重试（45 条 WARN、13 次 dispatch error），恢复后积压的 `scheduled_at=43` 被补出并成功，44~49、51 的 cron 时刻按 misfire 策略跳过。

</details>

6. 四个不变量分别防什么？为什么说"四项为 0"不足以证明没有重复执行？如果只能再补一个故障演练，你补哪个、怎么设计？

<details><summary>参考答案</summary>

`active_attempts_per_execution` 防同一 execution 同时两个活跃 attempt（双活）；`duplicate_materialization` 防同一 schedule 同一计划时刻两条 execution（重复触发）；`execution_running_without_active_attempt` 防执行中却无活跃 attempt（悬空）；`terminal_attempt_missing_audit` 防终态 attempt 没有对应审计（状态改了没留痕）。这些是数据库记录层面的不变量；系统是 at-least-once，物理回调可能被调用多次（演练 01 的 callback `call=1/1` 与 `call=2/1`），只是旧 attempt 被回收成终态后的迟到结果会被条件更新拒绝，终态只写一次。所以还需要下游幂等。若只能再补一个演练，优先补"etcd 失去法定人数（杀 2/3）"，因为现有四个演练都假设 etcd 仍能工作；设计见 2.4：注入（`docker kill` 两个成员并用 `endpoint status` 确认失去 quorum）、观测（`leader`、`term_changes{reason="lost"}`、日志 `etcd session failed; retrying`、Worker lease failures）、断言（故障期间没有新的派发、恢复后重新选主与注册、4 项不变量为 0）、证据（沿用 timeline + SQL 快照 + metrics + 容器日志）。另一个可选项是切断 Scheduler–Worker 的 gRPC 网络来验证 `ack_timeout`。

</details>

7. 两个真实 bug 与一个配置教训分别是什么？修复点在哪一行？

<details><summary>参考答案</summary>

（1）真实 bug：cron 任务把 `Idempotency-Key` 透传给每次 execution，撞 `executions_idem_key_uq` 后被 `ON CONFLICT DO NOTHING` 静默吞掉——修复在 `internal/store/postgres/materialize.go:84-87`（仅 Once 透传），回归测试 `test/integration/store_test.go:162-190`。（2）真实 bug：pgx 多主机 DSN 未设 `connect_timeout`，连接已停主库会卡约 2 分钟——修复是在 compose 第 145/157/182 行与 `deploy/kustomize/base/secret.yaml:12` 统一加 `connect_timeout=3`。（3）配置教训（不是代码 bug）：演练 02 `timeout_ms=6000` 与 5s 租约过近，回收先于死 Worker 移出注册表，重试又派给死 Worker——修复为 `02-worker-kill.sh:20` 的 `timeout_ms=10000`，规则写入 README:321；代码尚未校验二者关系。README:259 也只把前两个记为"两个真实缺陷"。

</details>

8. 面试官说"你们这个就是定时任务，exactly-once 吗？"你怎么答？

<details><summary>参考答案</summary>

"不是 exactly-once，是 at-least-once（至少一次尝试）。已经物化并提交到 PostgreSQL 的状态记录，在调度器重启或切主时不会丢（前提是数据库本身持久化；演练里用同步复制保证切主时已提交事务在备库上）：物化有唯一约束防重，认领用 `FOR UPDATE SKIP LOCKED`，同一 execution 同时只能有一个活跃 attempt（部分唯一索引）；attempt 超时或失败会被回收重试，新 attempt 的 `fence_token` 更大，旧 attempt 被回收成终态后的迟到结果会因 `WHERE fence_token=$1 AND status='running'` 0 行命中被拒绝。但外部回调在重试时可能被调用多次，演练 01 的 callback 日志里就能看到两次调用；达到 `max_attempts` 后 execution 会终态 `failed`，cron 错过的时刻按 misfire 跳过——所以不能说'不丢任何任务'。回调方要按业务键幂等；`fence_token` 可在审计里追溯每次 attempt，但回调请求不会自动带它。"

</details>
