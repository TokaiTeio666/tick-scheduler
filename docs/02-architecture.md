# 02 架构设计与核心流程

> 一句话：**PostgreSQL 是唯一事实来源，etcd 只做「谁在干活、谁还活着」的协调，Scheduler 选主后跑四个循环，Worker 无状态地执行 HTTP 回调。**

## 读完这篇你能回答什么

- 画出完整架构图，说出 Scheduler、Worker、etcd、PostgreSQL、Prometheus/Grafana、Argo CD 各自负责什么、监听哪个端口、以什么形态部署。
- 讲清三个二进制（scheduler / worker / migrate）的启动顺序、依赖与失败行为。
- 讲清 etcd 选主为什么是「任期（term）」而不是一把锁，双主风险被哪几层约束住。
- 对比任期内四个循环（materializer / dispatcher / reclaimer / registry-watch）的并发模型、批大小、间隔与退出条件。
- 按时序说清一次任务从 `POST /v1/schedules` 到终态，每一步写哪张表、状态怎么变、哪个约束或锁在兜底。
- 画出 Schedule / Execution / Attempt 三个状态机，指出 SQL CHECK 如何固化状态与时间字段。
- 解释 gRPC 服务端流协议、Ack / Result 帧、五个错误码与整套超时体系。
- 面对「为什么不用消息队列」「为什么不用 K8s Service / K8s Lease 做发现与选主」「断网会不会双主」这类追问，给出有边界、不吹牛的回答。

---

## 1. 架构总览

### 1.1 架构图

```mermaid
flowchart TB
    C["Client / curl"] --> API
    subgraph S["Scheduler（N 副本，同一二进制）"]
        API["HTTP API :8080<br/>/v1/* /healthz /readyz /metrics"]
        EL["election<br/>Session + Campaign + Watch"]
        MAT["materializer ×4"]
        DISP["dispatcher<br/>sem 64 + gRPC Client"]
        REC["reclaimer"]
        REGW["registry-watch"]
        EL -->|termCtx| MAT
        EL -->|termCtx| DISP
        EL -->|termCtx| REC
        EL -->|termCtx| REGW
    end
    subgraph E["etcd 3 节点"]
        E1["/tick-scheduler/election/{leaseHex} = instance_id"]
        E2["/tick-scheduler/workers/{id} = {id, grpc_addr, ...}"]
    end
    subgraph P["PostgreSQL 主从"]
        T1[("schedules")]
        T2[("executions")]
        T3[("attempts")]
        T4[("audit_events")]
    end
    subgraph W["Worker（N 副本）"]
        GRPC["gRPC Execute :9091"]
        EXEC["Executor HTTP Client"]
        WM["metrics/healthz :9090"]
        REG["Registrar 5s 租约"]
    end
    CB["业务回调目标（HTTP）"]
    API --> T1 & T2 & T4
    MAT --> T1 & T2
    DISP --> T2 & T3 & T4
    REC --> T3 & T4
    EL <--> E1
    REGW <--> E2
    REG --> E2
    DISP -->|"服务端流 Ack / Result"| GRPC --> EXEC --> CB
```

读数要点：`EL -->|termCtx| ...` 表示四个循环只在**当选 Leader 的任期内**运行；`API` 不依赖 Leader，任何副本都能服务；任务数据只写 PostgreSQL，etcd 不存任务。

先练画图：[10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md) §4.1 给出了白板 6 步画法（一库 → 二主 → 三协调 → 四工 → 五回调 → 六横切），建议先照着画一遍，再读下面的组件表和时序。

### 1.2 组件职责表

| 组件 | 进程 / 端口 | 部署形态 | 职责 | 明确不负责 |
|---|---|---|---|---|
| Scheduler | `cmd/scheduler`；HTTP `:8080`（`TICK_API_ADDR`）；gRPC 客户端 | `tick-scheduler` Deployment，base/dev 2 副本、prod 3 副本；同一镜像 | 管理 API、`/healthz`、`/readyz`、`/metrics`；etcd 选主；Leader 任期内运行四个循环 | 不直接执行业务回调；非 Leader 副本不跑调度循环 |
| Worker | `cmd/worker`；gRPC `:9091`（`TICK_WORKER_GRPC_ADDR`）；metrics/healthz `:9090`（`TICK_METRICS_ADDR`） | `tick-worker` Deployment，base/dev 2 副本、prod 3 副本 | 5s 租约向 etcd 自注册；接收 gRPC 服务端流 `Execute`；HTTP 调业务回调并上报 Result | 不存任务状态、不重试、不选主；本身无状态 |
| etcd | 3 节点（compose 为 `etcd0/1/2`，`quay.io/coreos/etcd:v3.5.17`）；K8s 外部 `etcd.tick-infra.svc.cluster.local:2379` | 外部依赖 | 选主租约与 Leader Key；Worker 注册 key 与租约；给 Scheduler 提供 Watch | 不存 schedule / execution / attempt；不承担任务队列 |
| PostgreSQL | 主库 + 流复制备库（compose）；K8s 走 `TICK_DATABASE_URL` | 外部依赖；迁移由 `migrate` Job 执行 | 存 `schedules`、`executions`、`attempts`、`audit_events`、`schema_migrations`；唯一事实来源 | 不主动通知应用（应用轮询或在事务内写） |
| Prometheus / Grafana | Scheduler `:8080/metrics`、Worker `:9090/metrics`；抓取配置在 [prometheus.yml:4](../deploy/observability/prometheus/prometheus.yml)（`scrape_interval: 5s`，targets 为 `scheduler-a/b:8080` 与 `worker-a/b:9090`，面向本地 compose / VM 部署；compose 栈本身不启动 Prometheus / Grafana，K8s 侧 Deployment 用 `prometheus.io/scrape` 注解暴露指标） | `deploy/observability/`：3 条记录规则 + 12 条告警 + 4 个 Grafana Dashboard | 采集 23 个 `tick_*` 自定义指标；Dashboard 即代码 | 不参与调度决策 |
| Argo CD | `deploy/argocd/application.yaml`，指向 `deploy/kustomize/overlays/prod` | GitOps 清单；PreSync 迁移 Job + sync-wave | 交付顺序：迁移 Job（PreSync，wave -5）→ Namespace/ConfigMap/Secret（-1）→ Service（0）→ Scheduler+PDB（1）→ Worker+PDB（2）→ 监控 ConfigMap（3） | 仓库仅做清单与渲染校验，**未在真实 K8s 集群部署演练** |

Dockerfile 一个镜像同时打入 `scheduler`、`worker`、`migrate`（`/usr/local/bin/`），`CGO_ENABLED=0`，以非 root uid 10001 运行，`EXPOSE 8080 9090 9091`，默认 `CMD ["/usr/local/bin/scheduler"]`（[Dockerfile](../Dockerfile)）。compose 演练栈另有 callback 服务（`127.0.0.1:18080`）与 `migrate` 一次性服务（[docker-compose.yml](../deploy/compose/docker-compose.yml)）。

### 1.3 面试怎么答（架构 60 秒版）

> Scheduler 多副本，通过 etcd 的 Session + Campaign 选主，只有 Leader 在任期内跑四个循环：materializer 把到期 schedule 物化成 execution，dispatcher 认领 execution 并通过 gRPC 服务端流派给 Worker，reclaimer 回收 ACK 超时和执行超时，registry-watch 维护 Worker 注册表。Worker 用 5s 租约自注册，收到 Execute 流后先回 Ack 再发 HTTP 回调，最后回 Result。所有状态变更都落 PostgreSQL，正确性靠数据库唯一约束、`FOR UPDATE SKIP LOCKED` 和 `fence_token` 条件更新兜底，etcd 丢了任务数据还在；Prometheus/Grafana 做可观测，Argo CD 做 GitOps 交付。

> 术语先统一：`fence_token` 是 `attempts` 表的 `GENERATED ALWAYS AS IDENTITY` 主键，唯一标识一次 attempt（下称 attempt 栅栏令牌）。`MarkAcked` / `ApplyResult` 写库时用 `WHERE fence_token=$1 AND status=...` 做**等值 + 状态**的条件更新；它不是经典意义上由资源端比较 `token > last_token` 的 fencing token，也不栅栏外部 HTTP 副作用（详见第 9 节）。

---

## 2. 三个二进制与启动流程

| 二进制 | 入口 | 监听 | 外部依赖与启动行为 | 失败行为 |
|---|---|---|---|---|
| scheduler | [main.go](../cmd/scheduler/main.go) | HTTP `:8080` | PostgreSQL：必须 Ping 通，最多等 30s；etcd：启动不探测，选主循环每秒重试 | 配置/连接失败打印 `scheduler: <err>` 并 `os.Exit(1)`；HTTP 监听失败调用 `stop()` 触发退出 |
| worker | [main.go](../cmd/worker/main.go) | gRPC `:9091`、HTTP `:9090` | etcd：启动不阻塞，注册失败每 500ms 重试；回调目标在收到任务时才访问 | 配置/监听失败打印 `worker: <err>` 并退出；metrics 服务失败触发 `stop()` |
| migrate | [main.go](../cmd/migrate/main.go) | 无 | 仅 PostgreSQL；`TICK_DATABASE_URL` 必填；`TICK_MIGRATE_TIMEOUT` 默认 60s（Job/compose 设 120s） | 超时打印 `database not reachable within ...` 并退出 |

> 本节聚焦架构层面的依赖与失败行为；逐行启动顺序、`main.go` 依赖组装与关闭流程的代码走读见 [04 核心代码走读](04-code-walkthrough.md) §1（入口：三个二进制）与 §2（config）。

**Scheduler 启动顺序**（[cmd/scheduler/main.go:38-107](../cmd/scheduler/main.go)）：① `LoadScheduler`：`TICK_DATABASE_URL`、`TICK_ETCD_ENDPOINTS` 必填，其余默认值并校验（[config.go:47-83](../internal/config/config.go)）；② `slog` JSON logger（字段 `service=scheduler`、`instance_id`、`version`），`signal.NotifyContext` 建根 ctx；③ `pgxpool.New` 后 `waitPing(ctx, pool, 30s)`：单次 Ping 2s 超时，失败等 500ms，超时返回 `postgres not reachable: ...`（[cmd/scheduler/main.go:110-131](../cmd/scheduler/main.go)）；④ 建 etcd 客户端（`DialTimeout: 5s`），**不做启动连通性检查**，连不上由 `election.Run` 每秒重试（[election.go:59-68](../internal/election/election.go)）；⑤ 建 Prometheus registry / Metrics / Store，`scheduler.New` 只构造 elector 与四循环组件，`api.New` 注册路由；⑥ 并行启动 `sched.Run(ctx)`（阻塞在选主循环）与 `httpSrv.ListenAndServe()`；主 goroutine 等 `<-ctx.Done()`，收到信号后 5s 超时 `httpSrv.Shutdown`，再最多等 15s 让 `schedDone` 关闭（[cmd/scheduler/main.go:79-107](../cmd/scheduler/main.go)）。

**Worker 启动顺序**（[cmd/worker/main.go:35-128](../cmd/worker/main.go)）：① `LoadWorker`：`TICK_ETCD_ENDPOINTS` 必填，`TICK_WORKER_LEASE_TTL` 默认 5s 且 `>= 1s`，`AdvertiseAddr` 未设时取 `GRPCAddr`，以 `:` 开头则前置 `127.0.0.1`（[config.go:86-109](../internal/config/config.go)）；② 建 etcd 客户端（`DialTimeout: 5s`），启动 metrics/healthz 服务（`:9090`，只有 `/metrics` 与 `/healthz`，无 `/readyz`）；③ `net.Listen("tcp", cfg.GRPCAddr)`（默认 `:9091`），失败直接返回错误退出；④ 构造 HTTP Client（`MaxIdleConns: 256`、`MaxIdleConnsPerHost: 128`、`IdleConnTimeout: 90s`、`TLSHandshakeTimeout: 10s`、`ResponseHeaderTimeout: 0`，不设 `Client.Timeout`）、Executor、gRPC Server（`grpc.NewServer()`，无 TLS、无拦截器）；⑤ 并行 `go registrar.Run(ctx)` 与 `go grpcServer.Serve(lis)`，注册不阻塞 gRPC 服务（[cmd/worker/main.go:90-106](../cmd/worker/main.go)）；⑥ 收到信号后 `GracefulStop()` 最多等 5s，超时 `Stop()` 强停，metrics 服务 3s 超时 Shutdown；Registrar 随根 ctx 退出并 `sess.Close()` 撤销租约，etcd key 被删除。

**Migrate 启动顺序**（[cmd/migrate/main.go:23-64](../cmd/migrate/main.go)、[migrate.go:23-84](../internal/store/migrate.go)）：在超时 ctx 内循环 `pgxpool.New + Ping`（失败每 500ms 重试）；`store.Migrate` 取单连接先执行 `pg_advisory_lock(0x7469636b)`（`"tick"`；advisory lock 即 PostgreSQL 咨询锁，一种由应用自己申请与释放的命名互斥锁，不随事务自动释放）让并发迁移串行化，随后在事务外 `CREATE TABLE IF NOT EXISTS schema_migrations`，再按文件名顺序逐个检查未登记的嵌入二进制 `*.up.sql`：每个迁移文件在**独立事务**里执行 SQL 并 `INSERT INTO schema_migrations` 登记（advisory lock 与建表在事务外，多个迁移文件之间不保证整体原子回滚）。K8s 中作为 Argo CD `PreSync` Hook Job（`TICK_MIGRATE_TIMEOUT=120s`，`backoffLimit: 3`），保证新 Pod 启动前 schema 就绪（[migration-job.yaml](../deploy/kustomize/base/migration-job.yaml)）。

> 面试要点：Scheduler 对 PostgreSQL 强依赖、对 etcd 弱依赖；Worker 启动不阻塞在注册上；迁移自带 advisory lock，多副本/重试安全。项目自研了 `cmd/migrate` + 内嵌 SQL + `schema_migrations`，没有使用 golang-migrate。

---

## 3. 选主与任期（Leader Election & Term）

### 3.1 是什么

[election.go](../internal/election/election.go) 用 etcd clientv3 的 `concurrency.Session` + `concurrency.Election`：

- **Session**：`concurrency.NewSession(client, WithTTL(ttlSec), WithContext(ctx))`，TTL 取 `TICK_ELECTION_TTL`（默认 10s，compose 演练 3s），按秒取整且最小 1s（[election.go:51-59](../internal/election/election.go)）。库内部自动 KeepAlive。
- **Campaign**：`concurrency.NewElection(sess, prefix)` 后 `el.Campaign(ctx, instanceID)`，阻塞直到当选；失败只关闭 session、等 1s 重试（[election.go:70-81](../internal/election/election.go)）。
- **Leader Key**：etcd 的 `NewElection` 内部使用 `prefix + "/"` 前缀，key 形如 `<prefix>/<hex(leaseID)>`，value 是 `instanceID`。演练 01 证据里的真实 key 是 `/tick-scheduler/election/7b3fa2bb9b464f09`，value `scheduler-a`（[etcd_election_before.json](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/etcd_election_before.json)）。
- **任期（term）**：当选后构造 `TermInfo{InstanceID, Key: el.Key(), Rev: el.Rev()}`，从根 ctx 派生 `termCtx`，把 `termCtx` 与 `TermInfo` 交给 `onLeader`（即 `Scheduler.runTerm`）（[election.go:83-122](../internal/election/election.go)、[scheduler.go:61-83](../internal/scheduler/scheduler.go)）。

### 3.2 termCtx 的取消来源

| 来源 | 代码位置 | 触发条件 |
|---|---|---|
| 根 ctx 取消 | `context.WithCancel(ctx)` | 进程收到 SIGINT / SIGTERM |
| 租约丢失 | goroutine 等 `<-sess.Done()`（[election.go:89-96](../internal/election/election.go)） | KeepAlive 失败、租约过期或被撤销 |
| Leader Key 丢失 | `Watch(termCtx, el.Key())` 精确 Watch 自己的 key（[election.go:100-120](../internal/election/election.go)） | Watch 通道关闭 / `resp.Canceled` / key 被 DELETE / key 的 value 不再等于本实例 `instanceID` |

```go
// internal/election/election.go:88-115（节选）
termCtx, cancel := context.WithCancel(ctx)
go func() { // 租约丢失即取消任期
    select { case <-sess.Done(): cancel(); case <-termCtx.Done(): }
}()
keyWatch := e.client.Watch(termCtx, el.Key()) // 精确 Watch 自己的 Leader Key
go func() {
    for {
        select {
        case <-termCtx.Done(): return
        case resp, ok := <-keyWatch:
            if !ok || resp.Canceled { cancel(); return }
            for _, ev := range resp.Events {
                if ev.Type == clientv3.EventTypeDelete || string(ev.Kv.Value) != e.instanceID { cancel(); return }
            }
        }
    }
}()
```

`runTerm` 用同一个 `termCtx` 启动四个循环，**等 `termCtx.Done()` 后 `wg.Wait()` 等四个循环全部退出**才返回（[scheduler.go:61-83](../internal/scheduler/scheduler.go)）。`onLeader` 返回后 Elector 才收尾：`cancel()`、`Leader.Set(0)`、`TermChanges{reason="lost"}.Inc()`、2s 超时尽力 `el.Resign`、`sess.Close()`；根 ctx 未取消则立即重新竞选（[election.go:122-138](../internal/election/election.go)）。注意：优雅关停时 `onLeader` 返回后也会先记一次 `lost` 再检查 `ctx.Err()`（[election.go:124-136](../internal/election/election.go)）。

### 3.3 为什么是「任期」而不是一把锁

- **是什么**：不是「抢到锁 → 干一次活 → 放锁」，而是「当选产生任期 → 任期拥有一个 context → 任期里启动的所有工作都绑定它 → 任期结束（取消/丢失/退出）时全部被同时叫停」。
- **为什么**：Leader 的活是四个长期循环加一堆在途 goroutine，不是一次临界区操作。只用锁防不住「锁过期了但旧进程还在跑循环」的僵尸 Leader（zombie leader）；把租约生命周期映射成 context，就能让「失去领导权」和「停止一切 Leader 工作」成为同一个信号。
- **不这样会怎样**：etcd 里旧租约已过期、新 Leader 已当选，旧 Leader 还在 dispatch，可能两个实例同时扫描、重复派发；`runTerm` 不 `wg.Wait()` 就重新参选，旧循环也会与新任期重叠。
- **代码怎么防**：① `sess.Done()` 与 Leader Key Watch 两条路径都 `cancel(termCtx)`；② `runTerm` 等四循环全退才返回，Elector 因此不会在旧循环还跑时重新 Campaign（[scheduler.go:57-60](../internal/scheduler/scheduler.go)）；③ 退出前先 `Resign` 让继任者立刻接手；④ 根 ctx 取消时 `sess.Close()` 撤销租约。

### 3.4 双主风险被什么约束住

诚实地说：**DB 里没有 leader epoch / term 字段，系统不保证任意时刻只有一个 Scheduler 进程访问数据库**；真正被强制的是数据不变量。约束分四层：

| 层 | 机制 | 能挡住什么 | 挡不住什么（边界） |
|---|---|---|---|
| 1. 租约 | Session TTL（默认 10s / 演练 3s），进程崩溃或与 etcd 失联时 key 到期被删 | 死掉的 Leader 长期占位 | 租约到期前的窗口（TTL 即容忍窗口） |
| 2. 主动取消 | `sess.Done()` + Watch 自己的 Leader Key，被删/改写/流断立刻 `cancel(termCtx)` | 已感知 key 丢失的旧 Leader 继续干活 | 旧 Leader 完全连不上 etcd 时只能等会话超时 |
| 3. 排空 | `runTerm` 等四循环退出；Dispatcher `defer wg.Wait()` 等所有 `handleAttempt` 返回；`callCtx` 派生自 termCtx 会取消 gRPC 流 | 旧任期的派发 goroutine 在新任期开始后还活着 | 已发到 Worker 的回调可能仍在执行（由 DB `exec_deadline` 回收） |
| 4. 数据库兜底 | `attempts_one_active_uq`；`MarkAcked`/`ApplyResult` 的 `WHERE fence_token=$1 AND status=...`；`executions ... FOR UPDATE`；`FOR UPDATE SKIP LOCKED`；`UNIQUE(schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` | 同一 execution 双活 attempt、旧结果覆盖新状态、重复物化、重复回收 | 两个实例可能同时执行无副作用的扫描 SQL，但不会破坏不变量 |

> 面试怎么答：选主不是「锁一下」，而是「租约 → 任期 context → 四循环全退 → 才辞任/重选」。我们承认 DB 里没有 leader epoch / 任期号，旧 Leader 在感知失权前可能短暂继续访问 DB；但即使新旧 Leader 短暂重叠，DB 唯一索引、`FOR UPDATE SKIP LOCKED` 与 `fence_token + 状态` 的条件更新也保证数据不变量（唯一约束挡同一 execution 的双活 attempt 与重复物化，条件更新挡 attempt 已离开活跃态后的迟到结果；它不会阻止旧 Leader 对仍活跃的 attempt 写入结果）。演练 01 验证了旧 Leader 在途派发随任期取消而中断，未完成 attempt 由新 Leader 在 `exec_deadline` 回收。

### 3.5 选主相关指标

`tick_scheduler_leader`（无 label 的 Gauge，注册后即以 0 导出、不必等 `Set`，[election.go:84,125](../internal/election/election.go)，演练 01 的 [metrics_follower_before.prom:129](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/metrics_follower_before.prom) 里从未当选的 follower 也已输出 `tick_scheduler_leader 0`）；带 label 的 GaugeVec / CounterVec 子序列（如 `loop_running{loop}`、`term_changes_total{reason}`）则在对应 label 第一次被使用时才出现；只有整个 target 不可达 / 未注册时序列才缺失。`tick_scheduler_term_changes_total{reason}`（`acquired` 每次当选 +1，`lost` 每次任期结束 +1 含优雅关停，[election.go:85,126](../internal/election/election.go)）；`tick_scheduler_loop_running{loop}` 只有 materializer / reclaimer / dispatcher 三个循环写，**registry-watch 不写**（见第 4 节）。告警例与边界（[tick-scheduler.rules.yaml](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）：`TickSchedulerNoLeader` 是 `sum(tick_scheduler_leader) == 0`（for 30s），如果所有 Scheduler 都挂了导致时间序列一起消失，`sum` 返回空向量、告警不会触发（规则里没有 `absent(tick_scheduler_leader)` 或 `up{job="tick-scheduler"} == 0` 兜底）；`TickSchedulerLeaderFlapping` 是 `sum(increase(tick_scheduler_term_changes_total{reason="acquired"}[10m])) > 3`（for 1m）；`TickSchedulerNoWorkers` 是 `(sum(tick_scheduler_leader) == 1) and on() (sum(tick_scheduler_registry_workers) == 0)`，仍是对跨实例 Gauge 求和，而 `registry_workers` 是 Gauge、旧 Leader 退位后不会清零（演练 01 的 `metrics_a_after.prom` 里旧 Leader 仍报 2），陈旧值可能掩盖「当前 Leader 的注册表为空」而漏报。

---

## 4. 任期内的四个循环

`runTerm` 用同一个 `termCtx` 并行启动四个循环（`mat.Run`、`rec.Run`、`disp.Run`、`reg.Run`），`termCtx.Done()` 后 `wg.Wait()` 等全部退出（[scheduler.go:65-82](../internal/scheduler/scheduler.go)）：

| 循环 | 并发模型 | 默认批大小 / 间隔 | 触发与节流 | 退出条件 | `loop_running` |
|---|---|---|---|---|---|
| materializer | 固定 4 个 goroutine（`MaterializerConcurrency=4`），各自循环，无共享信号量（[materializer.go:74-121](../internal/materializer/materializer.go)） | batch `200`；interval `200ms` | 每轮 `MaterializeOnce`；认领数 `>= batch` 立即下一轮不 sleep，否则睡 interval；出错也睡 interval；认领 >0 时最多每 500ms 刷新 backlog gauge | ctx 取消后结束当前批次退出，`wg.Wait()` 全部退出才返回 | `materializer` |
| dispatcher | 单主循环 + 信号量 64（`DispatchConcurrency`），每个认领项一个 goroutine 执行 `handleAttempt`（[dispatcher.go:84-162](../internal/dispatcher/dispatcher.go)） | batch `100`；ticker `50ms` | 注册表为空时不碰 DB、等 ticker；无 item 或认领出错时等 ticker；有 item 则逐个获取槽位后起 goroutine，发完立即回循环顶部（注释说「满批」，代码是任何非空都立即继续） | ctx 取消后主循环返回，`defer wg.Wait()` 等在途 `handleAttempt` 返回 | `dispatcher` |
| reclaimer | 单 goroutine，ticker 驱动（[reclaimer.go:36-52](../internal/reclaimer/reclaimer.go)） | batch `100`；interval `1s` | 启动后先等第一个 tick；每 tick 调 `ReclaimOnce`；失败记 Warn 等下一 tick | `ctx.Done()` 立即返回 | `reclaimer` |
| registry-watch | 单 goroutine，串行消费 Get 与 Watch（[registry.go:89-164](../internal/registry/registry.go)） | 前缀全量快照；Get 失败等 `500ms`；resync 前等 `100ms` | 常驻 Watch 实时更新内存注册表 | `ctx.Done()` 返回 nil | **无** |

容易说错的点：reclaimer 启动后第一次回收在 1s 后（compose 演练改为 200ms）；空队列或同时过期的 attempt 不超过 `RecoveryBatch`（默认 100，[config.go:59](../internal/config/config.go)）且 DB 正常时，单个 attempt 在过期后的第一个 tick 被回收，延迟通常落在 `[0, recovery_interval)`；同时过期超过 100 条时要约 `ceil(N / 100)` 个 tick，ticker 在 SQL 很慢时可能丢 tick，**没有固定的「1s」上界**；materializer 每个 goroutine 独立判断 `res.Claimed >= m.batch`（[materializer.go:114-116](../internal/materializer/materializer.go)），满批不 sleep；dispatcher 槽位满时主循环阻塞在 `sem <- struct{}{}`，不会提前认领下一批，在途 goroutine 数 `<= 64`；registry-watch 是唯一不设 `loop_running` 的循环（集成测试也只断言另外三个），它的状态看 `tick_scheduler_registry_workers`、`tick_scheduler_registry_resync_total` 与日志。

---

## 5. Worker 注册与发现

### 5.1 注册：5s 租约自注册

- **key**：`<TICK_WORKER_KEY_PREFIX><instance_id>`，默认前缀 `/tick-scheduler/workers/`，如 `/tick-scheduler/workers/worker-a`。
- **value**：JSON `{"id","grpc_addr","started_at","version"}`（[registrar.go:17-22](../internal/worker/registrar.go)）。`grpc_addr` 来自 `TICK_WORKER_ADVERTISE_ADDR`；K8s 设为 `<pod>.tick-worker.tick-scheduler.svc.cluster.local:9091`（借助 headless Service 的稳定 Pod DNS，[worker-deployment.yaml](../deploy/kustomize/base/worker-deployment.yaml)）。
- **写入**：`concurrency.NewSession(..., WithTTL(ttlSec))` 后 `client.Put(putCtx(3s), key, value, WithLease(sess.Lease()))`（[registrar.go:78-106](../internal/worker/registrar.go)）。key 绑定租约，进程崩溃或心跳停止后租约到期，etcd 自动删 key。
- **失败重试**：注册成功后阻塞在 `ctx.Done()` 或 `sess.Done()`；`sess.Done()` 返回 `etcd lease lost`，`Run` 记 `WorkerLeaseFailures++`、Warn，等 500ms 用新 session 重注册（[registrar.go:54-76](../internal/worker/registrar.go)）。优雅退出时 `sess.Close()` 撤销租约。
- **指标**：`tick_worker_registered`（0/1）与 `tick_worker_lease_keepalive_failures_total`（名字带 keepalive，实际语义是「注册失败或租约丢失次数」，不是每次心跳失败都计）。

### 5.2 发现：Snapshot + Watch + compact（历史版本压缩）重同步

Scheduler 侧 [registry.go](../internal/registry/registry.go) 维护内存 `map[string]Worker`（`sync.RWMutex` 保护，`Snapshot()` 返回按 ID 升序的拷贝）：

1. `Get(prefix, WithPrefix())` 拉全量快照，记录 header 的 `revision = R`；空 id、非法 JSON、空 `grpc_addr` 的条目跳过；`replace` 整体替换 map。
2. 调 `watchFn(ctx, rev)`，默认 `client.Watch(ctx, prefix, WithPrefix(), WithRev(rev))`（[registry.go:54-56](../internal/registry/registry.go)）。
3. 消费 Watch：`PUT` 解析后覆盖，`DELETE` 去掉前缀得到 worker id 后删除；每次变更更新 `tick_scheduler_registry_workers`。
4. 通道关闭（`!ok`，可能是 compact——etcd 压缩旧 revision 历史，导致从被压缩位置之前的 revision 开始的 Watch 收到 `ErrCompacted`——或流断）或 `resp.Canceled || resp.CompactRevision != 0`：等 100ms 后回到第 1 步全量重同步，`tick_scheduler_registry_resync_total++`（首次快照不计）。

**必须按代码讲清的语义**：Watch 传入的是 `WithRev(rev)`，即从快照 revision R 开始；etcd 的 `start_revision` 是包含式的，所以 R 的事件可能被重放一次（与快照重叠）。由于 PUT/DELETE 处理幂等，结果上没有 gap、不丢事件，只是可能重叠一次。旧版包注释与行内注释曾写「Watch from rev+1」，与实现不一致，已于 2026-12-28 修正为 `WithRev(R)`（[registry.go:1-4](../internal/registry/registry.go)、[registry.go:121](../internal/registry/registry.go)）；面试被追问「为什么不是 R+1」时，按「R 是包含式的、靠幂等容忍一次重放」回答，不要再说注释与实现不一致。

### 5.3 选 Worker：rendezvous hashing（最高随机权重哈希）

Dispatcher 每次认领前 `reg.Snapshot()`，用 `PickWorker(workers)`（[dispatcher.go:57-81](../internal/dispatcher/dispatcher.go)）。rendezvous hashing（最高随机权重哈希，HRW）不需要一致性哈希环：对每个候选 Worker 计算基于 executionID 与 Worker ID 的哈希分数，取最大者，每个 key 独立决定归属。

- 对每个 Worker 计算 `FNV-1a 64(executionID + ":" + workerID)` 再做 64 位混合 finalizer，取分数最大者；相同保留靠前的（ID 更小）。
- 只依赖 executionID 与存活 Worker 集合，结果确定；**移除**一台 Worker 时只有原本映射到它的 execution 重新分配；**新增**一台 Worker 时，它会把原先属于其他 Worker、但哈希分数更高的 execution 接管过来（被迁走的 execution 原先并不映射到新节点）。同一 execution 的重试会被稳定地选回同一 Worker，前提是注册表快照里的 Worker 集合没变；期间有 Worker 上下线，映射就会变。
- 快照为空时 Dispatcher 不认领；认领事务内若 `pick` 返回 `ok=false`，整批回滚返回 `ErrNoWorker`（[dispatch.go:90-99](../internal/store/postgres/dispatch.go)），保证不会认领了却没有目的地。

### 5.4 为什么不用 K8s Service 或静态配置

| 方案 | 问题 |
|---|---|
| 静态配置写 Worker 地址 | 扩缩容、崩溃、重启后地址失效；不知道哪台还活着；要人工改配置 |
| K8s Service（ClusterIP）做发现 | Service 只做四层负载均衡，Scheduler 不知道具体哪台 Worker 在执行，无法按 execution ID 做 rendezvous 路由与「无 Worker 就不认领」判定；依赖 kubelet/readiness 摘除 endpoint，且只适用于 K8s，本地 compose 演练不可用 |
| etcd 租约 + 前缀 Watch（本项目） | 5s 租约让失联 Worker 秒级被摘除（演练 02 实测 key 在 kill 后 6.546s 过期、注册表 7.076s 降为 1），Watch 实时推给 Leader；不绑定编排系统；headless Service 只负责给 Pod 稳定 DNS 名 |

### 5.5 追问：为什么不用 K8s Lease、StatefulSet 单副本、DB 行锁或 Redis 锁做选主

| 备选 | 不适合本项目的原因 |
|---|---|
| K8s Lease API（`coordination.k8s.io/v1` 的 Lease 对象） | 绑定 K8s API，本地 compose 演练栈没有 K8s API，选主逻辑要维护两套；Lease 只提供对象，抢锁、续租、失权回调仍需自己封装，而 etcd 的 `concurrency` 已封装 Session（自动 KeepAlive）与 Election（阻塞竞选、Watch 前驱 key） |
| StatefulSet 单副本 | 不需要选主，但单点：Pod 重建、节点故障、滚动升级期间无人调度，不能自动切换，与「Scheduler 多副本高可用」的目标相反 |
| DB 行锁 / advisory lock 选主 | 要自己设计租约、心跳、过期与失权检测，还要轮询；数据库没有 Watch 推送，切换依赖轮询间隔；数据库已是唯一事实来源，不需要再把协调压力压给它 |
| Redis 分布式锁 | 需要额外引入并运维 Redis，租约续期、失权通知、会话管理要自行拼装；本项目 Worker 注册本来就用 etcd 租约，选主与发现共用一套 etcd 更简单 |

### 5.6 面试怎么答（Worker 注册与发现 30 秒版）

> Worker 启动后用 etcd Session 建一个 5 秒租约，把 `{id, grpc_addr, started_at, version}` 写到 `/tick-scheduler/workers/<id>`；租约过期 key 自动删除，进程启动不阻塞在注册上，租约丢失后 500ms 重试。Leader 用 Get 拿全量快照，再从快照 revision 起 Watch 变更（从 R 起、`WithRev` 包含式，R 的事件可能重放一次，靠 PUT/DELETE 幂等容忍）；Watch 被 compact 或断开就等 100ms 全量重同步。Dispatcher 每轮用 rendezvous hashing 对 execution_id 和存活 Worker 集合选一个 Worker，注册表为空就不认领，认领事务里选不到就整批回滚，保证不会认领了却没有目的地。
>
> 追问预案：为什么不用 K8s Service / Lease 见 §5.4–§5.5；Watch 起点为什么是 R 见 §5.2；某台 Worker 下线只重映射原本属于它的 execution，新 Worker 上线则会从现有 Worker 接管一部分 key。

---

## 6. 端到端时序（核心）

### 6.1 时序图

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant S as Scheduler-Leader
    participant P as PostgreSQL
    participant E as etcd
    participant W as Worker
    participant CB as Callback
    Note over W,E: Worker 启动即注册：/tick-scheduler/workers/{id}，5s 租约
    C->>S: POST /v1/schedules + Idempotency-Key
    S->>P: INSERT schedules ... ON CONFLICT (idempotency_key) DO NOTHING
    alt 新建
        S-->>C: 201 Created + Location
    else 同 key 重放
        S->>P: SELECT ... WHERE idempotency_key = key
        S-->>C: 200 OK + Idempotent-Replayed: true
    end
    loop materializer（4 协程，每 200ms）
        S->>P: SELECT 到期 schedule FOR UPDATE SKIP LOCKED<br/>UPDATE schedules<br/>INSERT executions ON CONFLICT DO NOTHING
    end
    loop dispatcher（batch 100，信号量 64）
        S->>P: ClaimForDispatch：executions pending→running<br/>INSERT attempts(pending_ack, ack_deadline)
        S->>W: gRPC Execute(stream)：fence_token, callback, timeout_ms
        W-->>S: 首帧 Ack
        S->>P: MarkAcked：attempts pending_ack→running<br/>ack_at, exec_deadline = ack_at + timeout_ms
        W->>CB: HTTP 回调
        CB-->>W: 2xx / 非 2xx / 超时 / 网络错误
        W-->>S: 终帧 Result
        S->>P: ApplyResult：fence_token + status 条件更新<br/>attempts→succeeded/failed<br/>executions→succeeded/pending/failed
    end
    loop reclaimer（每 1s）
        S->>P: ReclaimExpired CTE：ack_deadline / exec_deadline 超时<br/>attempt→ack_timeout/exec_timeout，execution 重试或失败
    end
```

### 6.2 每一步在做什么

| 步 | 谁做什么 | 写哪张表 | 状态变化 | 关键约束 / 锁 |
|---|---|---|---|---|
| 1 | Client 调 `POST /v1/schedules`，带 `Idempotency-Key` 头（非空时覆盖 body 的 `idempotency_key`）；API 校验并填默认值：`timezone=UTC`、`callback.method=POST`、`timeout_ms=30000`、`max_attempts=3`、退避 `1000/60000`；once 要求 `run_at` 且 `next_run_at=run_at`；cron 要求 `cron_expr` 且 `next_run_at=NextCron(expr, tz, now)`（[api.go:90-218](../internal/api/api.go)） | 不写表 | — | cron 只支持 5 段 + 描述符（`@hourly`、`@every 1s`），不支持秒字段 6 段；`timeout_ms ∈ (0, 86400000]`；`max_attempts ∈ [1,100]` |
| 2 | `CreateSchedule` 执行 `INSERT INTO schedules ... status='active' ... ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING RETURNING ...`；无返回且 key 非空则按 key 查已有行，`replayed=true`，API 回 200 + `Idempotent-Replayed: true`；否则 201 + `Location`（[schedules.go:71-119](../internal/store/postgres/schedules.go)） | `schedules` | 新行 `status=active` | `schedules_idem_key_uq`；CHECK 约束 `kind` 与 `cron_expr`/`run_at` 互斥、`active` 必须有 `next_run_at`（[0001_init.up.sql:18-40](../internal/store/migrations/0001_init.up.sql)） |
| 3 | Materializer 单事务认领到期 schedule（`status='active' AND next_run_at <= now`），`Plan` 计算推进方案，更新 schedule，插 execution（[materialize.go:38-108](../internal/store/postgres/materialize.go)、[materializer.go:43-70](../internal/materializer/materializer.go)） | `schedules`、`executions` | once：`scheduled_at=run_at`，schedule → `completed`，`next_run_at=NULL`；cron：`scheduled_at=旧 next_run_at`，仍 `active`，`next_run_at=NextCron(expr, tz, now)`（跳过错过的周期）；execution → `pending` | `SELECT ... FOR UPDATE SKIP LOCKED`；`UNIQUE(schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING`；`executions_idem_key_uq`（仅 once 继承 key）；**本步不写审计** |
| 4 | Dispatcher 取注册表快照；非空则 `ClaimForDispatch`：认领 `status='pending' AND next_attempt_at <= now` 的 execution，置 `running` 且 `attempt_count+1`；rendezvous 选 Worker；任一条选不到整批回滚 `ErrNoWorker`；为每条插 attempt（`pending_ack`，`ack_deadline = dispatched_at + ack_timeout`）并写 `attempt.dispatched` 审计（[dispatch.go:39-146](../internal/store/postgres/dispatch.go)） | `executions`、`attempts`、`audit_events` | execution → `running`；新增 attempt → `pending_ack`；`fence_token` 由 IDENTITY 生成 | `FOR UPDATE SKIP LOCKED`；`attempts_one_active_uq`；`UNIQUE(execution_id, attempt_no)`；`CHECK (ack_deadline > dispatched_at)` |
| 5 | Dispatcher 从连接缓存取 gRPC 客户端（按地址懒建连、无 TLS），发起服务端流 `Execute`；客户端超时上界 `ack_timeout + timeout_ms + 5s`（[dispatcher.go:164-209](../internal/dispatcher/dispatcher.go)） | 不写表 | — | `callCtx` 上界是客户端侧保护、晚于 DB deadline，不写 DB、不是回收依据；它派生自任期 ctx，任期取消或流提前返回会取消 gRPC 流并把取消传到 Worker 的 `stream.Context()`，尽力中止在途 HTTP 回调；权威超时在 DB 的 `ack_deadline` / `exec_deadline` |
| 6 | Worker 收到请求**立即**发 Ack 帧；发送失败返回 `codes.Unavailable`，不执行回调；成功则 `WorkerInflight+1`，用 `timeout_ms` 给流 ctx 套 deadline，发 HTTP 回调（默认 POST、headers、body；响应体最多读 64 KiB 后丢弃），分类后发 Result 帧（[worker.go:140-167](../internal/worker/worker.go)） | 不写表 | — | 2xx → success；非 2xx → `http_non_2xx`；deadline / `net.Error.Timeout()` → `timeout`；其他请求错误 → `network_error` |
| 7 | Dispatcher 读首帧，只校验 `GetAck() != nil`（Ack 里的 token 只回显不校验），调用 `MarkAcked`：`UPDATE attempts SET status='running', ack_at, exec_deadline=ack_at+timeout WHERE fence_token=$1 AND status='pending_ack'`；命中写 `attempt.acked` 审计；未命中说明已被回收，`stale_results_total++` 并返回（[dispatcher.go:211-227](../internal/dispatcher/dispatcher.go)、[dispatch.go:151-177](../internal/store/postgres/dispatch.go)） | `attempts`、`audit_events` | attempt `pending_ack → running`，写 `ack_at`、`exec_deadline` | `WHERE fence_token=$1 AND status='pending_ack'` 条件更新（等值 + 状态）；CHECK 保证 `running` 必须有 `exec_deadline` 且 `exec_deadline > ack_at` |
| 8 | Dispatcher 继续读流直到 Result 帧（非 Result 帧跳过；Result 里的 `fence_token` 同样不回读，使用认领时的 `it.FenceToken`）。`ApplyResult` 单事务：先 `UPDATE attempts SET status=succeeded/failed, finished_at, http_status, error_code, duration_ms WHERE fence_token=$1 AND status='running'`；未命中 → 迟到结果，`stale_results_total++`；命中后锁 execution 行，按成功/失败/重试次数决定去向，写两条审计（[dispatcher.go:229-261](../internal/dispatcher/dispatcher.go)、[result.go:38-153](../internal/store/postgres/result.go)） | `attempts`、`executions`、`audit_events` | attempt → `succeeded`/`failed`；execution：成功 → `succeeded`；失败且 `attempt_count < max_attempts` → `pending` + `next_attempt_at = now() + base_ms * (0.5 + random()*0.5)`；失败耗尽 → `failed` | 条件更新 `fence_token + status='running'`（等值 + 状态，不比较大小）；`SELECT ... FROM executions ... FOR UPDATE OF e`；审计：成功 `attempt.succeeded + execution.succeeded`，失败 `attempt.failed + execution.retry_scheduled` 或 `+ execution.failed` |
| 9 | 重试：execution 回到 `pending` 带新的 `next_attempt_at`，Dispatcher 到期后再次认领，生成 `attempt_no+1` 和新 `fence_token` 的新 attempt（[dispatch.go:45-59](../internal/store/postgres/dispatch.go)） | — | 同上 | 旧 attempt 已是终态，新 attempt 才受 `attempts_one_active_uq` 约束 |
| 10 | 超时回收：Reclaimer 单条 CTE（Common Table Expression，公用表表达式，`WITH ... AS (...)`）认领 `pending_ack` 过 `ack_deadline` 或 `running` 过 `exec_deadline` 的 attempt，关闭 attempt、决定 execution 重试或终态失败、在 SQL 里算退避、写两条审计（[reclaim.go:23-104](../internal/store/postgres/reclaim.go)） | `attempts`、`executions`、`audit_events` | attempt → `ack_timeout`/`exec_timeout`；execution：`attempt_count >= max_attempts` → `failed`，否则 `pending` + `next_attempt_at` | `FOR UPDATE SKIP LOCKED`；条件 `x.status='running'` 防重复决定；审计 `attempt.<timeout_kind>` + `execution.retry_scheduled`（或 `execution.failed`） |
| 11 | 终态：`executions.status ∈ {succeeded, failed}` 后不再被认领；审计可查 `GET /v1/executions/{id}/audit`（固定最多 500 条）（[api.go:322-337](../internal/api/api.go)） | — | 终态 | `CHECK ((status IN ('succeeded','failed')) = (finished_at IS NOT NULL))` |

两个容易忽略的事实：**once 的 schedule 在物化时就变成 `completed`**，不是在执行成功时，`completed` 只表示「不会再产生新 execution」，结果看 `executions.status`；**Dispatcher 的放弃路径都不改库**，地址未知、建连失败、RPC 失败、没收到 Ack、流提前关闭、标记 Ack 失败、写结果失败都直接返回，留给 reclaimer 按 `ack_deadline` / `exec_deadline` 回收（[dispatcher.go:178-262](../internal/dispatcher/dispatcher.go)），正常路径同步推进，异常路径统一交给超时回收。

```go
// internal/store/postgres/result.go:57-66（节选）
err := tx.QueryRow(ctx, `UPDATE attempts
    SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
    WHERE fence_token = $1 AND status = 'running'
    RETURNING execution_id, attempt_no, worker_id`, ...).Scan(...)
if err == pgx.ErrNoRows {
    return nil // stale result: rejected by fencing guard
}
```

### 6.3 面试怎么答（一次执行 60 秒版）

> 创建任务只写 `schedules`：`Idempotency-Key` 走部分唯一索引，同 key 重放返回 200 和 `Idempotent-Replayed: true`。Leader 的 materializer 用 `FOR UPDATE SKIP LOCKED` 认领到期 schedule，同一事务里推进 `next_run_at`（once 则置 `completed`）并插入 `pending` execution，`UNIQUE(schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 防止重复物化。Dispatcher 认领 `pending` 的 execution：置 `running`、`attempt_count+1`，用 rendezvous 选 Worker，插入 `pending_ack` attempt（拿到 `fence_token`，写 `ack_deadline = dispatched_at + ack_timeout`），写 `attempt.dispatched` 审计。gRPC 流里 Worker 先回 Ack，Dispatcher 收到 Ack 才 `MarkAcked` 写 `ack_at` 和 `exec_deadline = ack_at + timeout_ms`；Worker 回调完回 Result，Dispatcher 用 `WHERE fence_token=$1 AND status='running'` 条件更新 attempt，再锁 execution 行决定 `succeeded`、退避重试到 `pending` 或 `failed`，并写两条审计。任何一步没 Ack 或没 Result，都由 reclaimer 的单条 CTE 按 `ack_deadline` / `exec_deadline` 回收；异常路径 Dispatcher 不直接改库，统一交给超时回收。

---

## 7. 状态机

### 7.1 Schedule 状态机

```mermaid
stateDiagram-v2
    [*] --> active: POST /v1/schedules
    active --> active: cron 物化，推进 next_run_at
    active --> completed: once 物化，next_run_at=NULL
    active --> paused: pause
    active --> canceled: cancel
    paused --> canceled: cancel
    completed --> [*]
    canceled --> [*]
```

| 迁移 | 触发者 | 条件 | SQL 位置 |
|---|---|---|---|
| → `active` | API 创建 | 新 schedule 默认 `active`，必须有 `next_run_at` | [schedules.go:94-100](../internal/store/postgres/schedules.go) |
| `active` → `active` | materializer（cron） | `next_run_at <= now`，重新计算下一次触发时间 | [materializer.go:54-66](../internal/materializer/materializer.go)、[materialize.go:73-77](../internal/store/postgres/materialize.go) |
| `active` → `completed` | materializer（once） | `next_run_at <= now`，`next_run_at` 置 NULL | [materializer.go:45-53](../internal/materializer/materializer.go) |
| `active` → `paused` | API pause | `WHERE id=$1 AND status='active'`，否则 409/404 | [schedules.go:142-153](../internal/store/postgres/schedules.go) |
| `active` / `paused` → `canceled` | API cancel | `WHERE id=$1 AND status IN ('active','paused')`，否则 409/404 | [schedules.go:156-167](../internal/store/postgres/schedules.go) |

终态：`completed`、`canceled`。当前**未实现 resume**，`paused` 不能回到 `active`。枚举是美式拼写 `canceled`（单 l），以代码与数据库 CHECK 为准（旧版 README 曾误拼成 `cancelled`，已于 2026-12-28 修正）。

### 7.2 Execution 状态机

```mermaid
stateDiagram-v2
    [*] --> pending: materializer 插入（next_attempt_at=now）
    pending --> running: dispatcher 认领（attempt_count+1）
    running --> succeeded: ApplyResult 成功
    running --> pending: ApplyResult 失败未耗尽 / 超时回收未耗尽
    running --> failed: ApplyResult 失败耗尽 / 超时回收耗尽
    succeeded --> [*]
    failed --> [*]
```

| 迁移 | 触发者 | 条件 | SQL 位置 |
|---|---|---|---|
| → `pending` | materializer | 新 execution；`next_attempt_at = now` | [materialize.go:88-91](../internal/store/postgres/materialize.go) |
| `pending` → `running` | dispatcher `ClaimForDispatch` | `status='pending' AND next_attempt_at <= now` | [dispatch.go:46-59](../internal/store/postgres/dispatch.go) |
| `running` → `succeeded` | dispatcher `ApplyResult` | Worker 上报 `success=true` | [result.go:89-104](../internal/store/postgres/result.go) |
| `running` → `pending`（重试） | dispatcher `ApplyResult` | `success=false` 且 `attempt_count < max_attempts`，写 `next_attempt_at` | [result.go:108-131](../internal/store/postgres/result.go) |
| `running` → `pending`（重试） | reclaimer `ReclaimExpired` | attempt 超时且 `attempt_count < max_attempts` | [reclaim.go:47-63](../internal/store/postgres/reclaim.go) |
| `running` → `failed`（终态） | dispatcher `ApplyResult` | `success=false` 且 `attempt_count >= max_attempts` | [result.go:133-147](../internal/store/postgres/result.go) |
| `running` → `failed`（终态） | reclaimer `ReclaimExpired` | attempt 超时且 `attempt_count >= max_attempts` | [reclaim.go:49-54](../internal/store/postgres/reclaim.go) |

终态：`succeeded`、`failed`。execution 在「被认领」时就变 `running`，不是等 Worker Ack；Ack 前的状态体现在 attempt 的 `pending_ack`。

### 7.3 Attempt 状态机

```mermaid
stateDiagram-v2
    [*] --> pending_ack: ClaimForDispatch 插入（ack_deadline）
    pending_ack --> running: MarkAcked（ack_at, exec_deadline）
    pending_ack --> ack_timeout: ack_deadline 到期，ReclaimExpired
    running --> succeeded: ApplyResult success=true
    running --> failed: ApplyResult success=false（execution 可重试）
    running --> exec_timeout: exec_deadline 到期，ReclaimExpired
    succeeded --> [*]
    failed --> [*]
    ack_timeout --> [*]
    exec_timeout --> [*]
```

| 迁移 | 触发者 | 条件 | SQL 位置 |
|---|---|---|---|
| → `pending_ack` | dispatcher | 认领 execution 时创建，`fence_token` 由 IDENTITY 生成，必须选到 Worker | [dispatch.go:104-118](../internal/store/postgres/dispatch.go) |
| `pending_ack` → `running` | dispatcher `MarkAcked` | 收到 Ack 帧；`WHERE fence_token=$1 AND status='pending_ack'` | [dispatch.go:156-160](../internal/store/postgres/dispatch.go) |
| `pending_ack` → `ack_timeout` | reclaimer | `ack_deadline <= now()` | [reclaim.go:26-46](../internal/store/postgres/reclaim.go) |
| `running` → `succeeded` | dispatcher `ApplyResult` | `WHERE fence_token=$1 AND status='running'` 且 `success=true` | [result.go:57-62](../internal/store/postgres/result.go) |
| `running` → `failed` | dispatcher `ApplyResult` | 同上且 `success=false`（execution 是否重试另算） | [result.go:57-62](../internal/store/postgres/result.go) |
| `running` → `exec_timeout` | reclaimer | `exec_deadline <= now()` | [reclaim.go:26-46](../internal/store/postgres/reclaim.go) |

终态：`succeeded`、`failed`、`ack_timeout`、`exec_timeout`。领域函数 `IsActiveAttempt` 判定 `pending_ack`/`running` 活跃，`IsTerminalAttempt` 判定四个终态（[domain.go:140-151](../internal/domain/domain.go)）。

### 7.4 SQL CHECK 如何固化状态与时间字段

[0001_init.up.sql](../internal/store/migrations/0001_init.up.sql) 把状态机合法性写进数据库，应用层写错会被 PostgreSQL 拒绝：

| 约束 | 行号 | 固化的事实 |
|---|---|---|
| `schedules.status IN ('active','paused','completed','canceled')` | :18 | schedule 状态全集 |
| `(kind='cron') = (cron_expr IS NOT NULL AND run_at IS NULL)`；`(kind='once') = (run_at IS NOT NULL AND cron_expr IS NULL)` | :31-32 | cron 与 once 的字段互斥 |
| `status <> 'active' OR next_run_at IS NOT NULL`；`status <> 'completed' OR next_run_at IS NULL` | :33-34 | 活跃任务一定有下次触发时间，完成的任务没有 |
| `executions.status IN (...)`；`pending` 必须有 `next_attempt_at`；`running` 必须 `attempt_count > 0`；终态与 `finished_at IS NOT NULL` 充要 | :47,55-57 | execution 状态与时间字段自洽 |
| `attempts.status IN ('pending_ack','running','succeeded','failed','ack_timeout','exec_timeout')` | :69-70 | attempt 状态全集 |
| `ack_deadline > dispatched_at`；`(status IN ('pending_ack','ack_timeout')) = (ack_at IS NULL)` | :81-82 | ACK 截止在派发之后；未 ACK 的两个状态没有 `ack_at`，其余必须有 |
| `(status IN ('running','succeeded','failed','exec_timeout')) = (exec_deadline IS NOT NULL)`；`exec_deadline > ack_at` | :83-84 | 一旦 ACK 就有执行截止时间（ACK 超时则没有），且晚于 ACK 时间 |
| `(status IN ('succeeded','failed','ack_timeout','exec_timeout')) = (finished_at IS NOT NULL)` | :85 | attempt 终态与完成时间充要 |
| `fence_token BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY` | :66 | 每次 attempt 的唯一标识（attempt 栅栏令牌），应用不能手工赋值；单库内唯一且通常递增、允许跳号（边界见 §9） |
| `UNIQUE (execution_id, attempt_no)` | :80 | 同一 execution 的尝试编号唯一 |
| 部分唯一索引 `attempts_one_active_uq (execution_id) WHERE status IN ('pending_ack','running')` | :89-90 | 同一 execution 至多一个活跃 attempt |
| `UNIQUE (schedule_id, scheduled_at)` | :54 | 同一 schedule 的同一计划时间只物化一次 |
| `schedules_idem_key_uq`、`executions_idem_key_uq`（均 `WHERE idempotency_key IS NOT NULL`） | :39-40、:60-61 | Idempotency-Key 去重 |

CHECK 保证任何一行在提交时自洽，但「先检查再写入」的并发竞争仍要靠唯一索引、条件更新 `WHERE` 和 `FOR UPDATE`；CHECK 是最后一道防线与自文档。

### 7.5 面试怎么答（三状态机与 CHECK 30 秒版）

> 三个状态机各管一件事：schedule 管「还会不会再触发」（active / paused / completed / canceled，当前未实现 resume）；execution 管「这一轮触发有没有结果」（pending / running / succeeded / failed，被认领就变 running）；attempt 管「这一次派发走到哪」（pending_ack / running / succeeded / failed / ack_timeout / exec_timeout）。关键点：execution 的 running 不等于 Worker 已 Ack，Ack 前的状态在 `attempt.pending_ack`；once 的 schedule 在物化时就变成 completed，不是等回调成功。数据库用 CHECK 把状态和时间字段绑死：running 的 attempt 必须有 `exec_deadline > ack_at`，终态 attempt 和 execution 必须有 `finished_at`，completed 的 schedule 不能有 `next_run_at`；应用写错状态会被 PostgreSQL 直接拒绝。CHECK 是最后一道防线和自文档，并发竞争仍要靠唯一索引、条件更新和 `FOR UPDATE`。

---

## 8. gRPC 协议、错误码与超时体系

### 8.1 服务与消息

协议在 [worker.proto](../api/proto/tick/v1/worker.proto)：

```proto
// api/proto/tick/v1/worker.proto:9-11
service WorkerService {
  rpc Execute(ExecuteRequest) returns (stream ExecuteEvent);
}
```

| 消息 / 字段 | 编号 | 类型 | 含义 |
|---|---|---|---|
| `ExecuteRequest.fence_token` / `execution_id` | 1 / 2 | int64 | attempt 的栅栏令牌（`attempts` 主键，IDENTITY 生成）；execution_id 仅用于日志/审计（回调不会自动带它给下游） |
| `ExecuteRequest.callback` / `timeout_ms` | 3 / 4 | `HttpCallback` / int64 | 回调定义（`method`、`url`、`headers`、`body`）；执行超时，Worker 用它给回调 context 设 deadline |
| `ExecuteEvent.event` / `Ack` | oneof / 1 | `Ack ack = 1` / `Result result = 2`；`Ack.fence_token` | 二选一的事件帧；Ack 是首帧，回显请求里的 token |
| `Result.fence_token` / `success` / `http_status` / `error_code` / `error_message` / `duration_ms` | 1-6 | int64 / bool / int32 / string / string / int64 | `fence_token` 回显请求 token；`success` 仅 HTTP 2xx 为 true；`http_status` 为响应状态码（未拿到响应为 0）；`error_code` 为 `"" \| http_non_2xx \| timeout \| network_error`；`error_message` 为错误描述（非 2xx 时为 `HTTP <code>`）；`duration_ms` 为 Worker 侧回调耗时 |

### 8.2 流式协议语义

- **服务端流**：客户端发一个 `ExecuteRequest`，服务端回 `stream ExecuteEvent`。Worker 先 `stream.Send(Ack)`（[worker.go:141-143](../internal/worker/worker.go)），执行回调，最后 `stream.Send(Result)`（[worker.go:159-166](../internal/worker/worker.go)）。
- **Ack 表示「已接收，开始执行」**，不是成功；它在回调和任何 HTTP 请求之前发出（Worker 的 `Execute` 没有业务校验，收到请求即回 Ack）。Ack 的 `Send` 失败时 Worker 返回 `codes.Unavailable`，不执行回调、不增加 inflight 指标。
- **Dispatcher 读法**：先读第一帧要求 `GetAck() != nil`，`MarkAcked` 后再循环读直到 `GetResult() != nil`，其他事件帧跳过（[dispatcher.go:211-261](../internal/dispatcher/dispatcher.go)）。Ack / Result 帧里的 `fence_token` 都只回显，Dispatcher 不比对它们，而是用自己认领时拿到的 `it.FenceToken` 去写库；真正的写库守卫是 `MarkAcked` / `ApplyResult` 的 SQL `WHERE fence_token=$1 AND status=...`（等值 + 状态条件，不是比较 token 大小）。
- **取消会传播到 Worker**：`callCtx` 派生自任期 ctx（`context.WithTimeout(ctx, ack_timeout+timeout_ms+5s)`，[dispatcher.go:192-193](../internal/dispatcher/dispatcher.go)）。任期取消或 `handleAttempt` 提前返回触发 `defer cancel()` 时，gRPC 流被取消，Worker 的 `stream.Context()` 随之取消，`Executor.Do` 用它构造 HTTP 请求（[worker.go:59-63](../internal/worker/worker.go)、[worker.go:147-152](../internal/worker/worker.go)），在途回调会被中止；演练 01 的 Worker 日志记录了 `outcome=network_error duration_ms=4661`（[worker_logs.txt:7](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/worker_logs.txt)）。这是尽力而为：下游可能已收到请求并产生副作用，DB 的 `ack_deadline` / `exec_deadline` 仍是回收与重试的权威。
- **断流 / 超时含义**：
  - 没收到 Ack（RPC 失败、首帧不是 Ack、超时）：不写库，attempt 留在 `pending_ack`，等 `ack_deadline` 被回收为 `ack_timeout`（日志 `ack not received; relying on ack-timeout recovery`）。注意 Ack 可能已经由 Worker 发出、只是在网络或流上丢失，所以「没收到 Ack」不能推断回调没执行，重试仍可能造成重复。
  - Ack 后流在 Result 前关闭（Worker 崩溃、旧 Leader 任期取消导致 `callCtx` 取消）：不写库，attempt 留在 `running`，等 `exec_deadline` 被回收为 `exec_timeout`（日志 `stream closed before result; relying on exec-timeout recovery`）。
  - `MarkAcked` / `ApplyResult` 用任期 context 而不是 `callCtx`，不受客户端上界超时影响（[dispatcher.go:218,240](../internal/dispatcher/dispatcher.go)）。
- **传输安全**：客户端用 `insecure.NewCredentials()`，服务端 `grpc.NewServer()` 无 TLS、无拦截器、无鉴权；适合集群内可信网络，不能直接暴露公网。

### 8.3 错误码表

| 错误码（`error_code` / attempt status） | 产生方 | 触发条件 | 落库位置 | 后续 |
|---|---|---|---|---|
| `""`（空） | Worker | HTTP 2xx，`success=true` | `attempts.error_code` 为 NULL，`status=succeeded` | execution → `succeeded`；指标 outcome `http_2xx` |
| `http_non_2xx` | Worker `Executor.Do` | 状态码不在 `[200,300)`，`error_message="HTTP <code>"` | `Result.error_code` → `attempts.error_code`；失败时写 `executions.last_error` | 按退避重试或终态失败 |
| `timeout` | Worker `classifyError` | 回调 ctx `DeadlineExceeded` 或 `net.Error.Timeout()` 为真（含 TLS 握手 10s 等） | 同上 | 同上 |
| `network_error` | Worker `Executor.Do` / `classifyError` | 构建请求失败，或非超时的 `client.Do` 错误（连接拒绝、DNS、EOF、流被取消等） | 同上 | 同上 |
| `ack_timeout` | Scheduler `ReclaimExpired` | attempt 停在 `pending_ack` 且 `ack_deadline <= now()`；**不由 Worker 上报** | `attempts.status`、`attempts.error_code` 均为 `ack_timeout`；`executions.last_error` | attempt 终态；execution 重试或 `failed` |
| `exec_timeout` | Scheduler `ReclaimExpired` | attempt 停在 `running` 且 `exec_deadline <= now()`；**不由 Worker 上报** | `attempts.status`、`attempts.error_code` 均为 `exec_timeout`；`executions.last_error` | 同上 |

领域常量在 [domain.go:43-47](../internal/domain/domain.go)。proto 的 `Result.error_code` 注释只列 Worker 侧三种错误码；`ack_timeout` / `exec_timeout` 只出现在数据库状态与审计。指标 `tick_worker_callback_total{outcome}` 的取值是 `http_2xx`、`http_non_2xx`、`timeout`、`network_error`。

### 8.4 超时体系

| 参数 / 时间点 | 默认值 | 起点 → 终点 | 作用 | 代码位置 |
|---|---|---|---|---|
| `TICK_ELECTION_TTL` | 10s（演练栈 3s） | Leader 失联 → etcd 删选举 key | 选主故障发现窗口；按秒取整，最小 1s | [config.go:53](../internal/config/config.go)、[election.go:51-54](../internal/election/election.go) |
| `TICK_ACK_TIMEOUT` | 5s（演练栈 2s） | `dispatched_at`（认领时刻）→ `ack_deadline` | 等 Worker 首帧 Ack 的期限 | [config.go:60](../internal/config/config.go)、[dispatch.go:101-102](../internal/store/postgres/dispatch.go) |
| `timeout_ms` | 30000 ms（API 默认；范围 `(0, 86400000]`） | `ack_at` → `exec_deadline` | 执行超时；同值经 `ExecuteRequest.timeout_ms` 传给 Worker 设回调 deadline | [api.go:163-169](../internal/api/api.go)、[dispatch.go:156-160](../internal/store/postgres/dispatch.go)、[worker.go:60-64](../internal/worker/worker.go) |
| 客户端调用上界 | `ack_timeout + timeout_ms + 5s` | RPC 发起 → `callCtx` 到期 | 客户端侧保护、晚于 DB deadline，不写库、不是回收依据；但 `callCtx` 派生自任期 ctx，任期取消 / 流提前返回会取消 gRPC 流并把取消传到 Worker 的 `stream.Context()`，尽力中止在途 HTTP 回调；DB 的 `ack_deadline` / `exec_deadline` 才是权威超时 | [dispatcher.go:192](../internal/dispatcher/dispatcher.go) |
| `TICK_WORKER_LEASE_TTL` | 5s（必须 `>= 1s`） | Worker 心跳停止 → etcd 删注册 key | Worker 故障发现窗口 | [config.go:91,105-107](../internal/config/config.go)、[registrar.go:79-83](../internal/worker/registrar.go) |
| `TICK_RECOVERY_INTERVAL` | 1s（演练栈 200ms）；批大小 `TICK_RECOVERY_BATCH` 默认 100 | 超时到期 → 被 reclaimer 实际回收 | 空队列或当批过期条数 ≤ `RecoveryBatch` 时，过期后的下一个 tick 回收（通常落在 `[0, interval)`）；同时过期超过 100 条要 `ceil(N/100)` 个 tick，ticker 可能丢 tick、DB 慢也会叠加，**没有固定的 1s / 1 个 interval 上界** | [config.go:58-59](../internal/config/config.go)、[reclaimer.go:40-51](../internal/reclaimer/reclaimer.go)、[reclaim.go:33](../internal/store/postgres/reclaim.go) |
| HTTP 传输层 | `TLSHandshakeTimeout=10s`、`ResponseHeaderTimeout=0` | — | 业务超时完全由回调 context 控制 | [cmd/worker/main.go:79-86](../cmd/worker/main.go) |

```text
认领 dispatched_at ──ack_timeout(5s)──▶ ack_deadline ──▶ reclaimer 标 ack_timeout，重试或失败
收到 Ack ack_at    ──timeout_ms(30s)──▶ exec_deadline ──▶ reclaimer 标 exec_timeout，重试或失败
Worker 被杀/失联   ──lease TTL(5s)───▶ etcd 删 key ──Watch──▶ 注册表移除该 Worker
Leader 被杀/失联   ──election TTL(10s)▶ 选举 key 过期 ──Campaign──▶ 新 Leader 当选
```

**演练 02 的教训（必须能讲）**：Worker 被 `kill -9` 后，Leader 要等两件事才会把重试派给别的 Worker：① etcd 租约过期（5s）；② Watch 收到删除事件并更新注册表。若任务的 `timeout_ms` 比这还短，`exec_deadline` 先到、attempt 先被回收，此时死 Worker 还在注册表里，rendezvous 可能再次选中它。当前证据里的通过运行使用 `timeout_ms=10000`（`max_attempts=2`），实测 Worker 的 etcd key 在 kill 后 6.546s 过期、Leader 注册表在 7.076s 降为 1，attempt 2 由存活 `worker-b` 成功（[summary.md](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md)）。README 还记载了早期 `timeout_ms=6000` 与 5s 租约过近导致重试又派给已死 `worker-a`、改为 10000 后修复的经过（[README.md:321](../README.md)；仓库只保留 10000 的通过证据，6000 的失败运行没有证据文件）。所以生产上 `timeout_ms` 应明显大于 `TICK_WORKER_LEASE_TTL`，给租约过期与 Watch 传播留余量。

面试追问「`ack_timeout` 和 `timeout_ms` 能不能互换」：不能。`ack_timeout` 保护「认领后有没有 Worker 接单」，此时业务还没开始；`timeout_ms` 保护「接单后回调有没有在期限内完成」。前者过期得到 `ack_timeout`，后者过期得到 `exec_timeout`，都会触发重试，但语义和排障方向不同。

### 8.5 面试怎么答（gRPC 与超时体系 60 秒版）

> 协议是服务端流：Scheduler 发一个 `ExecuteRequest`，Worker 在一条流上先回 Ack、回调完再回 Result，一条连接把「接单」和「完成」拆成两个可判定时间点。Ack 在任何回调之前发出，Send 失败返回 `codes.Unavailable` 且不执行回调；但 Ack 丢失不代表回调没执行，所以无 Ack 重试同样可能重复，at-least-once 没有「最多重复一次」的上界。超时分两段：`ack_deadline = dispatched_at + ack_timeout`（默认 5s）保护「认领后有没有 Worker 接单」，`exec_deadline = ack_at + timeout_ms`（默认 30s）保护「接单后回调有没有在期限内完成」，同一个 `timeout_ms` 也传给 Worker 给 HTTP 回调设 deadline。Dispatcher 的 `callCtx` 上界是 `ack_timeout + timeout_ms + 5s`，只做客户端侧保护、不是回收依据，但它派生自任期 ctx，取消会沿 gRPC 流传到 Worker 并尽力中止在途回调；真正决定重试和终态的是 DB 的两个 deadline，由 reclaimer 用单条 CTE 回收（默认每 1s 一批、每批 100 条，所以回收延迟不是固定的 1s 上界）。Worker 侧把回调结果分为成功、`http_non_2xx`、`timeout`、`network_error`，回收侧产生 `ack_timeout` / `exec_timeout`。边界要主动说：gRPC 无 TLS、无鉴权、无拦截器，只适合集群内可信网络。

---

## 9. 关键设计决策（ADR 风格）

> ADR（Architecture Decision Record，架构决策记录）：每条按「决策 → 备选 → 为什么选 → 代价与边界 → 代码位置」记录；面试讲设计取舍时照这个结构说。

| 决策 | 备选方案 | 为什么选它 | 代价 / 边界 | 代码位置 |
|---|---|---|---|---|
| PostgreSQL 作为唯一事实来源 | 内存状态 / Redis / etcd 存任务 | 状态机、唯一约束、条件更新守卫、审计在同一事务提交，宕机恢复只信 DB；演练可直接查表验证不变量 | 所有循环都要访问 DB，DB 是吞吐与可用性瓶颈；需要主从与切主能力 | [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql) |
| DB 轮询 + `FOR UPDATE SKIP LOCKED` | 消息队列（Kafka / RabbitMQ 等） | 少一个中间件；任务状态与消息不分离，没有「DB 成功但消息丢了」的双写问题；多实例并行认领不互相阻塞 | 有轮询延迟（200ms / 50ms）；DB 压力随规模上升；没有 MQ 的削峰能力 | [materialize.go:41-46](../internal/store/postgres/materialize.go)、[dispatch.go:45-59](../internal/store/postgres/dispatch.go) |
| etcd 只做协调（选主 + Worker 注册） | etcd 存任务 / ZooKeeper / DB 行锁选主 / K8s Lease / Redis 锁 | etcd 擅长租约与 Watch，故障检测秒级；任务数据在 PG，etcd 丢数据不丢任务；compose 与 K8s 都能跑（与其他选主方案对比见 §5.5） | etcd 需 3 节点运维；etcd 失去多数派时不能选主/注册新 Worker（演练 03 只杀 1 个节点、仍有法定人数，已有 Leader 与注册表继续工作） | [election.go](../internal/election/election.go)、[registrar.go](../internal/worker/registrar.go) |
| gRPC 服务端流（Ack 帧 + Result 帧） | 单向 RPC / HTTP 回调 Scheduler / 队列异步回传 | 一条长连接串起「派发 → 确认接单 → 执行结果」；Ack 让 Scheduler 算出 `exec_deadline`；断流天然对应超时回收；`callCtx` 取消会传到 Worker 中止在途回调 | 无 TLS、无鉴权、无流控调优；Worker 需长连接，取消回调是尽力而为，旧回调可能仍在跑，由 DB 超时兜底 | [worker.proto](../api/proto/tick/v1/worker.proto)、[worker.go:140-167](../internal/worker/worker.go) |
| attempt 栅栏令牌（`attempts.fence_token` IDENTITY） | 不加 token / 时间戳 / 应用生成 UUID | `fence_token` 是每次 attempt 的唯一标识（`GENERATED ALWAYS AS IDENTITY` 主键），调度器认领时拿到、写入审计可追溯；写路径用 `WHERE fence_token=$1 AND status='pending_ack'/'running'` 做等值 + 状态的条件更新，attempt 已被回收或终态后旧 Worker 的迟到 Ack/Result 匹配 0 行被拒 | 不是经典 fencing token 协议（没有 `token > last_token` 比较），也不栅栏外部 HTTP 副作用；Worker 只回显 token、不因新 token 取消旧回调；单库 IDENTITY 唯一且通常递增但允许跳号，异步复制主从切换时序列理论上可能回退，不要宣称绝对单调；旧结果被拒是因为 attempt 已离开活跃态或 token 不匹配 | [0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)、[dispatch.go:156-160](../internal/store/postgres/dispatch.go)、[result.go:57-62](../internal/store/postgres/result.go) |
| at-least-once 尝试语义 + 下游幂等 | 追求 exactly-once | 超时场景「执行了但结果没回来」不可区分，只能重试；DB 侧保证不重复物化、不双活 attempt、attempt 离开活跃态后不接收旧结果；在依赖可用且未达 `max_attempts` 前，每个已落库 execution 至少被尝试一次 | 回调可能被调用 0 到多次（次数受 `max_attempts` 与故障次数约束，没有「最多一次」上界），达到 `max_attempts` 会终态 `failed`（不保证最终成功）；请求不会自动带 execution_id 或幂等键，副作用去重需业务自带 key；cron misfire 为 skip、不补跑；失败分类不区分永久错误，非 2xx 也重试到 `max_attempts`；「不丢」只指已提交到 PostgreSQL 的状态记录，数据库自身持久性取决于复制/备份配置 | [dispatcher.go:178-262](../internal/dispatcher/dispatcher.go)、[result.go:108-147](../internal/store/postgres/result.go) |
| 单 Leader 运行全部调度循环 | 每个副本都参与调度，DB 锁竞争 | 避免无谓争抢与重复扫描；一个任期 context 取消四个循环，语义清晰；切换交给 etcd 选主 | 只有 Leader 扫描，吞吐受单实例限制；选主期间有短暂空窗；无 DB 级 leader epoch | [scheduler.go:61-83](../internal/scheduler/scheduler.go) |
| Idempotency-Key 仅 once 透传到 execution | 所有任务都透传 / 不透传 | schedule 级去重防重复创建；once 的 execution 继承 key 防重复物化；cron 若继承 key，`executions_idem_key_uq` 会吞掉第一次之后所有触发（演练 04 暴露并修复的真实缺陷） | cron 多次触发只靠 `UNIQUE(schedule_id, scheduled_at)` 按计划时间去重；请求头非空时覆盖 body 的 key | [materialize.go:78-91](../internal/store/postgres/materialize.go)、[test/integration/store_test.go:162-190](../test/integration/store_test.go) |
| 四个循环分离（materialize / reclaim / dispatch / registry-watch） | 一个循环串行做所有事 / 合并 dispatch 与 reclaim | 节奏不同：物化、派发、回收的频率与并发需求各异；一环变慢不阻塞其他环；指标日志可按 loop 区分 | 共享一个 Leader 与一个 `termCtx`；注册表循环没有 `loop_running` 指标；配置项较多 | [scheduler.go:74-77](../internal/scheduler/scheduler.go) |
| Worker 租约自注册（5s） | 静态配置 / K8s Service 发现 / 注册中心 API | 秒级感知 Worker 宕机；Watch 让 Leader 实时更新路由表；不绑定编排系统；headless Service 只提供稳定 DNS 名 | 租约 TTL 与任务超时要匹配（演练 02 教训）；重启会得到新 ID（K8s 用 `POD_NAME` 保持稳定）；etcd 故障时新 Worker 无法注册 | [registrar.go:78-106](../internal/worker/registrar.go)、[registry.go:89-164](../internal/registry/registry.go) |

---

## 10. 故障场景总览

实测数字来自 `hack/drills/evidence/` 下 2026-12-28 的 run-all 证据；完整时间线、证据文件与口径拆解见 [05 高可用机制与故障演练](05-high-availability-drills.md)。本节只保留与架构机制对应的 4 类已演练故障；其余故障路径在上文对应章节展开。

| 故障 | 架构机制 | 实测结果（run-all 证据） | 详见 |
|---|---|---|---|
| Leader 宕机 / Leader Key 被删 | 旧 Leader：Watch 或 `sess.Done()` 取消 `termCtx`，四循环退出，在途 gRPC 流以 `context canceled` 结束，`leader=0`、`loop_running=0`；另一副本当选，新 Leader 继续调度，在 `exec_deadline` 回收旧 attempt 并重试 | 演练 01：`scheduler-b` 1.060s 接管；attempt 1 在 ACK 后 24.070s（`exec_deadline` 后 70ms）被回收为 `exec_timeout`；attempt 2（`fence_token` 2）由 `worker-a` 成功；审计 `actor_id`：ACK 为 `scheduler-a`，回收/成功为 `scheduler-b`；不变量全 0 | [05 §3](05-high-availability-drills.md)、[summary.md](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md) |
| Worker 宕机（SIGKILL） | etcd 停止续约，租约到期删 Worker key；Leader 的 Watch 收到 DELETE，注册表移除该 Worker；在途 attempt 停在 `running`，`exec_deadline` 到期回收为 `exec_timeout`；重试只派给注册表快照里仍存在的 Worker（不保证进程一定存活） | 演练 02：key 在 kill 后 6.546s 过期，注册表 7.076s 后降为 1；attempt 1 `exec_timeout`，attempt 2（`fence_token` 2）由 `worker-b` 成功；不变量全 0 | [05 §4](05-high-availability-drills.md)、[summary.md](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md) |
| etcd Raft Leader 宕机 | 杀掉 Raft Leader `etcd1` 后，剩余 2 个节点互相可达仍构成多数派（quorum，法定人数），选出新 Raft Leader；Scheduler 的 etcd 客户端重连存活节点；本次 Session 未丢失，Scheduler Leader 未切换，注册表未触发全量重同步 | 演练 03：2.096s 选出新 Leader `etcd0`（term 2→3）；kill 后 2.719s 首次检查控制面即健康（1 个 Scheduler Leader + 2 个已注册 Worker）；`scheduler-b` 全程 Leader（证据目录 `summary.md` 至今仍保留旧脚本输出的 `0 -> 1 acquisitions`，是旧脚本只统计单实例前值的误算，脚本已修复、README/SKELETON 已更正，不要讲成 Scheduler 换主）；故障前/后任务均 `succeeded`；`registry_resync` 为 0；不变量全 0 | [05 §5](05-high-availability-drills.md)、[summary.md](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md) |
| PostgreSQL 主库故障 / 切主 | materializer / dispatcher / reclaimer 的 SQL 失败记 Warn，按各自 interval/tick 重试、不退出；pgx 多主机 DSN 通过 `target_session_attrs=read-write` 跳过只读备库，主库提升后自动连上新主；cron 错过的 tick 按 misfire 策略跳过不补发；单事务失败整体回滚 | 演练 04：停主库→备库可写 8.313s（含 `docker stop -t 5` 的优雅关停等待，不等于 PG 切换本身耗时）；停机后 10.131s 恢复产出成功执行；total/succeeded 6→12，failed 0，终态 in-flight 0；Leader 日志 45 条 WARN，`materialize_duplicates_total=0`；cron 的 tick 07:46:44–49 与 07:46:51 未产生 execution（misfire skip），恢复后先补出 `scheduled_at` 07:46:43 与 07:46:50 两条积压，随后 52、53…连续；不变量全 0 | [05 §6](05-high-availability-drills.md)、[summary.md](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) |

未做专项演练的故障路径（ACK 丢失 / 未到达、回调超时、重复投递、迟到结果、etcd 整体不可用）的机制见 §6.2、§7、§8.4 与 [03 数据模型与正确性不变量](03-data-model-correctness.md)、[05 高可用机制与故障演练](05-high-availability-drills.md)：Dispatcher 的异常路径不直接改库（没收到 Ack 见 [dispatcher.go:211-215](../internal/dispatcher/dispatcher.go)），统一交给 `ack_deadline` / `exec_deadline` 回收；Ack 丢失时 Worker 可能已经发了 Ack 并执行回调，重试同样可能造成重复，没有「最多重复一次」的上界，重复次数受 `max_attempts` 与故障次数约束；回收后新 attempt 用新的 `fence_token`，旧 attempt 的迟到结果因已离开活跃态被条件更新拒绝。系统对已落库的 execution 提供 at-least-once 的**尝试**语义，达到 `max_attempts` 仍可终态 `failed`，cron misfire 为 skip、不补跑；「不丢」指已提交到 PostgreSQL 的状态记录，数据库自身的持久性取决于复制/备份配置。etcd 整个集群不可用时（无专项演练），从代码看 Scheduler 的 `NewSession`/`Campaign` 每秒重试、Worker 注册每 500ms 重试、注册表 Get 失败每 500ms 重试（[election.go:59-81](../internal/election/election.go)、[registrar.go:54-76](../internal/worker/registrar.go)、[registry.go:95-105](../internal/registry/registry.go)）；已当选的 Leader 在租约到期前仍按原注册表工作，租约丢失后取消任期停止调度。此时不能选出新 Leader，这是 etcd 作为协调层的可用性边界。

---

## 11. 自测清单

> 每题先自己口述一遍再展开对照；建议按「是什么 → 为什么这么设计 → 不这样会怎样 → 代码/证据在哪」组织答案。

1. **白板画出架构，说出每个组件监听的端口和它「不负责」什么。**

<details><summary>参考答案</summary>

Scheduler 监听 HTTP `:8080`（`/v1/*`、`/healthz`、`/readyz`、`/metrics`），不直接执行回调，只有 Leader 跑四个循环但 API 任何副本都能服务；Worker 监听 gRPC `:9091` 与 metrics/healthz `:9090`，不存任务状态、不重试、不选主；etcd 3 节点只存选举 key 与 Worker key，不存任务；PostgreSQL 存四张业务表 + `schema_migrations`，是唯一事实来源；Prometheus/Grafana 抓 `:8080/metrics` 与 `:9090/metrics`，不参与调度；Argo CD 用 PreSync 迁移 Job + sync-wave 交付 prod overlay，未在真实集群部署。

</details>

2. **Scheduler 启动时 PostgreSQL 连不上会怎样？etcd 连不上呢？**

<details><summary>参考答案</summary>

PostgreSQL 是强依赖：`waitPing` 每 500ms 重试（单次 Ping 2s 超时），30s 内连不上返回 `postgres not reachable: ...`，进程退出码 1。etcd 是弱依赖：启动只创建客户端（`DialTimeout: 5s`），不做 Ping；`election.Run` 里 `NewSession` 失败记 Warn、等 1s 重试；HTTP API 照常启动，但没当上 Leader 就不跑调度循环。

</details>

3. **为什么选举要用「任期 context」而不是普通分布式锁？双主风险靠什么兜底？**

<details><summary>参考答案</summary>

Leader 的活是四个长期循环 + 在途 goroutine，不是一次临界区操作。任期 context 把「失去领导权」（`sess.Done()` 或 Watch 到自己的 Leader Key 被删/改写）与「停止全部 Leader 工作」绑定成同一个信号；`runTerm` 等四个循环全退才返回，Elector 才 Resign/Close 并重新竞选，旧任期不会与新任期重叠。

兜底：租约 TTL、主动取消、排空（含 Dispatcher 的 `wg.Wait()`）、DB 约束（`attempts_one_active_uq`、`fence_token + 状态` 条件更新、`FOR UPDATE SKIP LOCKED`、`UNIQUE(schedule_id, scheduled_at)`）。诚实边界：DB 没有 leader epoch / 任期号字段，旧 Leader 在感知失权前可能短暂继续访问 DB，不保证任意时刻只有一个实例访问 DB；但数据不变量不会被破坏（唯一约束挡双活 attempt 和重复物化，`fence_token + 状态` 条件更新挡已离开活跃态 attempt 的迟到结果，不会阻止旧 Leader 对仍活跃的 attempt 写入结果）。

</details>

4. **四个循环的并发模型、默认批大小和间隔？哪个没有 loop_running 指标？**

<details><summary>参考答案</summary>

materializer 是 4 个 goroutine 各自循环，batch 200、interval 200ms，满批不 sleep，backlog gauge 最多每 500ms 刷新，有 `loop_running{loop="materializer"}`；dispatcher 是单主循环 + 信号量 64 的在途 goroutine，每轮认领 batch 100，空闲/出错用 50ms ticker 等待，有 item 立即继续，有 `loop_running{loop="dispatcher"}`；reclaimer 是单 goroutine ticker，interval 1s、batch 100，启动后先等第一个 tick，有 `loop_running{loop="reclaimer"}`；registry-watch 是单 goroutine 拉快照 + 消费 Watch，Get 失败等 500ms，resync 前等 100ms，**没有** `loop_running` 指标。回收延迟不是固定 1s 上界：过期条数 ≤ 100 时下一个 tick 回收，超过 100 条要 `ceil(N/100)` 个 tick，ticker 还可能丢 tick。

</details>

5. **按时序讲清一次 cron 任务从创建到终态，指出每一步写哪张表。**

<details><summary>参考答案</summary>

① `POST /v1/schedules` 校验并算 `next_run_at=NextCron(expr, tz, now)`，`INSERT schedules ... ON CONFLICT (idempotency_key) DO NOTHING`，重放 200 + `Idempotent-Replayed: true`，新建 201 + `Location`；② materializer `SELECT ... FOR UPDATE SKIP LOCKED` 认领到期 schedule，`UPDATE schedules` 按 `now` 重算 `next_run_at`（cron 保持 active，跳过错过周期），`INSERT executions (status='pending', next_attempt_at=now)` 且 `ON CONFLICT DO NOTHING`，不写审计；③ dispatcher `ClaimForDispatch` 把 execution 置 `running`、`attempt_count+1`，rendezvous 选 Worker，`INSERT attempts(pending_ack, ack_deadline)` 并写 `attempt.dispatched` 审计；④ gRPC `Execute` 中 Worker 先回 Ack，Dispatcher `MarkAcked` 把 attempt 置 `running` 并写 `ack_at`/`exec_deadline` 与 `attempt.acked` 审计；⑤ Worker 回调后回 Result，`ApplyResult` 用 `WHERE fence_token=$1 AND status='running'` 条件更新 attempt 为 `succeeded`/`failed`，成功则 execution → `succeeded` 并写 `attempt.succeeded + execution.succeeded`，失败未耗尽则 execution → `pending` + `next_attempt_at` 并写 `attempt.failed + execution.retry_scheduled`，耗尽则 `failed` 并写 `attempt.failed + execution.failed`；⑥ 超时未收到 Ack/Result 由 `ReclaimExpired` 单条 CTE 把 attempt 置 `ack_timeout`/`exec_timeout`，execution 转 `pending` 或 `failed`，写两条审计；⑦ execution 到 `succeeded`/`failed` 即终态，cron schedule 保持 `active` 直到被 cancel。

</details>

6. **Registry 的 Watch 起点是 revision R 还是 R+1？有什么影响？**

<details><summary>参考答案</summary>

代码是 `rev := resp.Header.Revision` 后 `Watch(..., WithRev(rev))`，即从 R 开始（包含 R）；etcd 的 `start_revision` 是包含式的，R 的事件可能被重放一次（与快照重叠），但 PUT/DELETE 处理幂等，不丢事件。旧版包注释与行内注释曾写 R+1，与实现不一致，已于 2026-12-28 修正为 `WithRev(R)` 口径（[registry.go:1-4](../internal/registry/registry.go)、[registry.go:121](../internal/registry/registry.go)）。面试应按代码回答，并说明「等价于至少一次的事件重放，靠幂等处理兜底」。

</details>

7. **Ack 丢失、Worker 被杀、回调超时分别走到哪个状态？靠什么超时回收？**

<details><summary>参考答案</summary>

Ack 丢失：attempt 停在 `pending_ack` 无 `ack_at`，`ack_deadline = dispatched_at + ack_timeout` 到期，reclaimer 置 `ack_timeout`，execution 按重试次数转 `pending`（退避）或 `failed`。Worker 被杀：租约到期 key 被删、注册表移除，在途 attempt 停在 `running`，`exec_deadline` 到期置 `exec_timeout`，重试派给存活 Worker（演练 02 的 `timeout_ms=10000` 与 5s 租约就是为此配合）。回调超时：Worker 自己分类为 `timeout` 并回 Result，`ApplyResult` 把 attempt 置 `failed`，execution 重试或失败；若 Result 也没送达，则同 Worker 被杀由 `exec_deadline` 回收。三者都靠 reclaimer 的 tick 回收，延迟取决于到期时的 tick 与当批过期条数（默认 interval 1s、batch 100），没有固定的 1s 上界。

</details>

8. **为什么说系统是 at-least-once？下游要怎么配合？**

<details><summary>参考答案</summary>

系统对已落库的 execution 提供 at-least-once 的**尝试**语义：在依赖可用且未达到 `max_attempts` 之前，失败、超时或结果不确定都会重试；达到上限后可以是终态 `failed`，所以不保证最终成功。超时场景下「回调已执行但结果没回来」无法与「回调没执行」区分，只能重试，同一 execution 的回调可能执行 0 到多次（受 `max_attempts` 与故障次数约束）。数据库保证同一 `(schedule_id, scheduled_at)` 只物化一次、同一 execution 至多一个活跃 attempt、attempt 已离开活跃态后旧 attempt 的迟到结果写不进去（`WHERE fence_token=$1 AND status=...` 等值 + 状态条件更新）；但数据库管不到外部 HTTP 副作用，且回调不会自动带 execution_id 或幂等键，所以业务要在配置的 URL、header 或 body 里自带幂等键并在下游去重。

</details>

---

相关文档：[01 项目速览、简历口径与介绍稿](01-project-overview.md) · [03 数据模型与正确性不变量](03-data-model-correctness.md) · [04 核心代码走读](04-code-walkthrough.md) · [05 高可用机制与故障演练](05-high-availability-drills.md) · [06 性能基线、可观测性与审计](06-performance-observability.md) · [08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md)
