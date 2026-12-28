# tick-scheduler

分布式定时任务调度系统：**Scheduler（多副本、etcd 选主）+ Worker（gRPC 回调执行）+ PostgreSQL（唯一事实来源）**，支持失败重试与退避、Leader 故障切换、宕机回收、重复投递防护和完整的故障演练 / 性能基线 / 可观测性 / GitOps 交付。

> 设计文档（简历要点 → 落地设计）：[SKELETON.md](SKELETON.md)；面试备考拆解与学习路线：[docs/README.md](docs/README.md)

---

## 1. 架构一览

```text
             ┌────────────────────────────┐
  客户端 ───▶│ Scheduler (Deployment, N 副本)│
             │  API :8080                  │
             │  ├─ election   etcd 租约选主  │
             │  ├─ registry   Watch Worker  │
             │  ├─ materializer ×4          │
             │  ├─ dispatcher  gRPC 流式派发 │
             │  └─ reclaimer   超时回收 CTE  │
             └───────┬──────────────┬───────┘
                     │              │
          etcd (3 节点)       PostgreSQL 主从
        选主 / Worker 注册    schedules/executions/attempts/audit_events
                     │              ▲
                     │              │ 所有状态变更都在事务里落库
             ┌───────▼──────────────┴───────┐
             │ Worker (Deployment, N 副本)    │
             │  5s 租约自注册 + gRPC :9091     │
             │  执行 HTTP 回调 → 上报 Result  │
             └───────────────┬───────────────┘
                             ▼
                     业务 HTTP 回调目标
```

核心不变量（数据库约束兜底）：

| 不变量 | 实现 |
|---|---|
| 同一 execution 至多一个活跃 attempt | 部分唯一索引 `attempts_one_active_uq (execution_id) WHERE status IN ('pending_ack','running')` |
| 旧 Worker 的迟到结果不能覆盖新结果 | `fence_token`（`GENERATED ALWAYS AS IDENTITY`）单调递增，结果更新带 `WHERE fence_token=$1` 栅栏 |
| 同一时刻只物化一次 | `UNIQUE(schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` |
| 创建接口幂等 | `Idempotency-Key`：schedule 级去重；仅一次性（once）任务把 key 透传到 execution 去重，cron 每次触发各自独立 |
| 状态与时间字段自洽 | CHECK 约束绑定 status ↔ ack_at / ack_deadline / exec_deadline / finished_at |

---

## 2. 目录结构

```text
cmd/{scheduler,worker,migrate}       三个二进制入口
api/proto/tick/v1/worker.proto       Scheduler → Worker 的 gRPC 流式协议（Ack + Result）
gen/tick/v1/                         protoc 生成代码
internal/
  domain/       领域常量与结构体
  schedule/     cron 解析、时区、下次触发时间（robfig/cron）
  backoff/      指数退避 + Equal Jitter
  election/     etcd Session + Campaign + Leader Key Watch
  registry/     Worker 注册表（快照 + Watch + compact 重同步）
  materializer/ cron/once → executions 物化循环
  dispatcher/   rendezvous 选 Worker、认领执行、gRPC 派发、结果栅栏写入
  reclaimer/    超时回收循环（单条 CTE，FOR UPDATE SKIP LOCKED）
  scheduler/    选主后挂载 4 类循环
  worker/       gRPC Server + HTTP 回调执行器 + etcd 租约注册
  store/        pgx 存储、迁移、SQL 实现
  api/          HTTP 管理 API
  observability/Prometheus 指标
deploy/
  compose/            本地演练栈（etcd×3、PG 主从、callback、migrate、scheduler×2、worker×2）
  kustomize/{base,overlays/dev,overlays/prod}
  observability/      Prometheus 规则/配置 + Grafana 4 个 Dashboard（即代码）
  argocd/application.yaml
hack/
  callback-server.py              可控回调服务（/ok /fail /slow /slow-once /stats）
  drills/                         4 个故障演练脚本 + lib.sh + 证据
  bench/results/                  物化压测结果（压测源码在 test/bench/materialize）
scripts/ci/                       Dashboard 静态校验
test/{integration,bench}          集成测试（真实 PG + etcd）与基准
.github/workflows/{ci,release}.yml
```

---

## 3. 快速开始

前置：Go ≥ 1.27（`go.mod`）、Docker Desktop（或 Docker Engine + Compose v2）。

```bash
# 1) 启动整套演练栈（etcd×3 + PG 主从 + callback + migrate + scheduler×2 + worker×2）
docker compose -f deploy/compose/docker-compose.yml up --build -d
docker compose -f deploy/compose/docker-compose.yml ps

# 2) 创建一个每 5 秒触发一次的回调任务（API 在 scheduler-a / scheduler-b 的 18081 / 18082）
curl -sS -X POST http://127.0.0.1:18081/v1/schedules \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-1' \
  -d '{
    "name": "demo-every-5s",
    "kind": "cron",
    "timezone": "Asia/Shanghai",
    "cron_expr": "@every 5s",
    "callback": {"method": "POST", "url": "http://callback:18080/ok"},
    "timeout_ms": 5000,
    "max_attempts": 3,
    "backoff": {"base_ms": 1000, "max_ms": 30000}
  }'

# 3) 查看执行记录与审计事件
curl -sS 'http://127.0.0.1:18081/v1/executions?schedule_id=1&limit=10'
curl -sS  http://127.0.0.1:18081/v1/executions/1/audit

# 4) 指标
curl -sS http://127.0.0.1:18081/metrics | grep '^tick_'
curl -sS http://127.0.0.1:19101/metrics | grep '^tick_worker'

# 5) 清理
docker compose -f deploy/compose/docker-compose.yml down -v
```

> 回调 URL 在 compose 内部用容器名 `http://callback:18080/...`；从宿主机直接访问用 `http://127.0.0.1:18080/...`。
> cron 表达式支持标准 5 段（分 时 日 月 周）以及描述符（如 `@every 1s`、`@hourly`）；不支持含秒的 6 段表达式（每 5 秒触发请用 `@every 5s`）。

### 本地直接跑二进制

```bash
go build -o bin/ ./cmd/...
export TICK_DATABASE_URL='postgres://tick:tick@127.0.0.1:55433/tick?sslmode=disable'
export TICK_ETCD_ENDPOINTS='127.0.0.1:52379'      # 或本地 etcd
./bin/migrate
./bin/scheduler &
./bin/worker &
```

---

## 4. HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/schedules` | 创建任务。`Idempotency-Key` 头（或 body `idempotency_key`）可选；首次 201 + `Location`，重放 200 + `Idempotent-Replayed: true` |
| GET | `/v1/schedules/{id}` | 查询任务及其状态（`active` / `paused` / `completed` / `canceled`） |
| POST | `/v1/schedules/{id}/pause` | 暂停（cron 暂停后不再物化） |
| POST | `/v1/schedules/{id}/cancel` | 取消 |
| GET | `/v1/executions?schedule_id=&status=&limit=` | 执行列表 |
| GET | `/v1/executions/{id}` | 单条执行 + 所有 attempts（含 `fence_token`、状态、错误码） |
| GET | `/v1/executions/{id}/audit` | 该执行的完整审计事件 |
| GET | `/healthz` `/readyz` `/metrics` | 存活 / 就绪（DB ping）/ Prometheus |

创建 body 字段：

| 字段 | 说明 | 默认 |
|---|---|---|
| `name` | 名称 | 必填 |
| `kind` | `once` 或 `cron` | 必填 |
| `timezone` | IANA 时区 | `UTC` |
| `cron_expr` | 仅 `cron`：标准 5 段或 `@every` / `@hourly` 等描述符（不支持 6 段含秒） | — |
| `run_at` | 仅 `once`：RFC3339 时间 | — |
| `callback` | `{method,url,headers,body}`，method ∈ GET/POST/PUT/PATCH/DELETE，url 必须 http/https | method `POST` |
| `timeout_ms` | 单次执行超时 | `30000` |
| `max_attempts` | 最大尝试次数（含首次） | `3` |
| `backoff` | `{base_ms,max_ms}`，第 n 次重试前等待 `min(max, base·2^(n-1))` 再乘 0.5~1.0 随机（Equal Jitter） | `1000` / `60000` |

非 2xx 响应、超时、网络错误统一视为失败并按策略重试；错误码：`http_non_2xx`、`timeout`、`network_error`、`ack_timeout`、`exec_timeout`。

---

## 5. 配置（环境变量）

### Scheduler

| 变量 | 默认 | 说明 |
|---|---|---|
| `TICK_DATABASE_URL` | 必填 | 建议多主机 + `target_session_attrs=read-write`，**并加 `connect_timeout=3`**（见 §9） |
| `TICK_ETCD_ENDPOINTS` | 必填 | 逗号分隔，如 `etcd0:2379,etcd1:2379,etcd2:2379` |
| `TICK_INSTANCE_ID` | hostname-随机 | 选主与审计中的实例标识（K8s 用 Pod 名） |
| `TICK_ELECTION_PREFIX` | `/tick-scheduler/election` | 选主前缀 |
| `TICK_ELECTION_TTL` | `10s` | 选主租约 TTL |
| `TICK_WORKER_KEY_PREFIX` | `/tick-scheduler/workers/` | Worker 注册前缀 |
| `TICK_MATERIALIZER_CONCURRENCY` | `4` | 物化并发 worker 数 |
| `TICK_MATERIALIZER_BATCH` | `200` | 每轮物化批量 |
| `TICK_MATERIALIZER_INTERVAL` | `200ms` | 空闲轮询间隔（满载时立即继续） |
| `TICK_RECOVERY_INTERVAL` | `1s` | 回收循环间隔 |
| `TICK_RECOVERY_BATCH` | `100` | 每轮回收批量 |
| `TICK_ACK_TIMEOUT` | `5s` | 派发后等待 Worker Ack 的超时 |
| `TICK_DISPATCH_BATCH` | `100` | 每轮认领执行数 |
| `TICK_DISPATCH_CONCURRENCY` | `64` | 并发派发数 |
| `TICK_DISPATCH_INTERVAL` | `50ms` | 派发轮询间隔 |
| `TICK_API_ADDR` | `:8080` | HTTP 监听地址 |

### Worker

| 变量 | 默认 | 说明 |
|---|---|---|
| `TICK_ETCD_ENDPOINTS` | 必填 | etcd 地址 |
| `TICK_INSTANCE_ID` | hostname-随机 | Worker ID（注册 key 后缀） |
| `TICK_WORKER_LEASE_TTL` | `5s` | 租约 TTL（需 ≥1s；需大于心跳间隔以容忍抖动） |
| `TICK_WORKER_GRPC_ADDR` | `:9091` | gRPC 监听地址 |
| `TICK_WORKER_ADVERTISE_ADDR` | `127.0.0.1`+gRPC 端口 | 写入 etcd 的对外可达地址（K8s 用 Pod DNS） |
| `TICK_METRICS_ADDR` | `:9090` | Worker 指标/健康端口 |

---

## 6. 测试与性能基线

```bash
go test ./...                                # 单元测试
go test -race ./...                          # 竞态检测（Linux/macOS；Windows 需 gcc）
go vet ./...

# 集成测试需要真实 PostgreSQL 与 etcd（本地可用 compose 的 dev 容器或 CI 的 service）
export TICK_TEST_PG_DSN='postgres://tick:tick@127.0.0.1:55433/tick?sslmode=disable'   # compose 主库端口（备库 55434）
export TICK_TEST_ETCD_ENDPOINT='127.0.0.1:52379'   # compose 未把 etcd 映射到宿主机，需另起本地 etcd 或自行映射
go test -tags=integration -count=1 ./...
```

集成测试覆盖：物化一致性与幂等（含「cron + Idempotency-Key 多次触发各自独立」回归）、数据库约束、回收 CTE（ack 超时 / 执行超时 / 重试退避 / 重试耗尽）、结果写入栅栏与迟到结果拒绝、选主故障切换（删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管）、注册表 compact 后重同步、端到端 API（httptest 回调 + 真实 Worker + Scheduler）、双 Scheduler 选主切换与「至多一个活跃 attempt」。

### 物化性能基线

```bash
go run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json
```

2026-12-28 本机实测（Docker Desktop / WSL2，16 逻辑核）：

| 指标 | 结果 |
|---|---|
| schedules | 50,000（once 到期 / cron 逾期各半） |
| materializer 并发 × 批量 | 4 × 200 |
| 耗时 | 24.08 s |
| 吞吐 | **2,076.69 exec/s** |
| 单条物化 P99 | **5.23 ms** |
| 执行记录数 / 重复组 | 50,000 / **0**（`materialize_duplicates_total = 0`） |
| Idempotency 重放 | 重新提交同一 key 返回同一 schedule，未新增 execution |

完整数据：[hack/bench/results/local.json](hack/bench/results/local.json)。

---

## 7. 故障演练

```bash
bash hack/drills/01-scheduler-leader-failover.sh   # 或 make drill-1
bash hack/drills/02-worker-kill.sh
bash hack/drills/03-etcd-raft-leader-failure.sh
bash hack/drills/04-postgres-primary-switch.sh
bash hack/drills/run-all.sh                        # 依次跑全部；或 make drill-all
```

每个演练都会 `compose down -v && up --build -d` 重置栈、注入故障、采集 SQL / 指标 / 日志 / 时间线到 `hack/drills/evidence/<drill>/<UTC 时间戳>/`，并校验 4 项不变量 SQL（活跃 attempt 越界、重复物化、running 执行无活跃 attempt、终态 attempt 缺审计，全部必须为 0）。

| 演练 | 注入的故障 | 实测结果（2026-12-28） | 证据 |
|---|---|---|---|
| 01 Scheduler Leader 故障切换 | 删除 etcd 中的 Leader Key | `scheduler-b` **1.060s** 接管（简历基线 1.21s）；旧 Leader 循环全停（`loop_running=0, leader=0`）；执行 1 超时后由新 Leader 回收（exec_deadline 后 **70ms**，基线 24.3s）并重试成功；审计 `actor_id` 区分 ack=scheduler-a、reclaim/success=scheduler-b；attempt 1→2 栅栏 `fence_token` 单调 | `hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/` |
| 02 Worker 强杀 | `kill -9` 正在执行回调的 `worker-a` | etcd 注册 key 在 **6.546s** 过期（5s 租约），注册表 7.076s 后降为 1；attempt 1 按 `exec_timeout` 回收，attempt 2 由存活 `worker-b` 成功；不变量 0 | `hack/drills/evidence/02-worker-kill/20261228T074452Z/` |
| 03 etcd Raft Leader 故障 | 杀掉 3 节点 etcd 集群的 Raft Leader `etcd1` | 新 Raft Leader `etcd0` 在 **2.096s** 选出（term 2→3）；2.719s 后控制面恢复（1 Scheduler Leader + 2 Worker）；期间 Scheduler 未发生选主切换（`scheduler-b` 全程 Leader；证据目录 `summary.md` 的 `0 -> 1 acquisitions` 是旧脚本只累计单实例前值的误算，脚本已修正），故障前后创建的任务均成功执行；不变量 0 | `hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/` |
| 04 PostgreSQL 主切换 | 开启同步流复制后停掉主库、`pg_promote` 提升备库 | 切换（停主库→备库可写）**8.313s**；停机后 **10.131s** 恢复产出成功执行；故障时 total/succeeded=6/6，恢复后 12/12，failed=0，in-flight=0；不变量 0 | `hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/` |

> 当前提交的证据来自一次完整的 `hack/drills/run-all.sh` 运行（4/4 PASS，80s / 41s / 37s / 57s，汇总见 `hack/drills/evidence/run-all-20261228T074331Z/summary.md`）。本地反复调试产生的旧目录可以删除。
> 演练过程中发现并修复的两个真实缺陷：(1) cron 任务带 `Idempotency-Key` 时 key 被透传到每次 execution，导致后续触发被唯一索引吞掉（已改为仅 once 透传 + 集成回归测试）；(2) pgx 多主机 DSN 未设置 `connect_timeout` 时，连接已停主库会等待约 2 分钟的 TCP 超时（已在 DSN 统一加 `connect_timeout=3`）。

---

## 8. 可观测性

- **指标**：Scheduler 暴露 `tick_scheduler_*`（leader、term_changes、loop_running、materialize_batch_seconds、materialize_item_seconds、executions_created_total、materialize_duplicates_total、due_schedules、pending_executions、dispatch_attempts_total、reclaims_total、retries_scheduled_total、executions_terminal_total、stale_results_total、attempt_duration_seconds、registry_workers、registry_resync_total、db_tx_seconds）；Worker 暴露 `tick_worker_*`（registered、lease_keepalive_failures_total、inflight、callback_seconds、callback_total）。
- **Prometheus**：`deploy/observability/prometheus/prometheus.yml`（配置校验通过）+ `rules/tick-scheduler.rules.yaml`（3 条记录规则 + 12 条告警：NoLeader、LeaderFlapping、NoWorkers、RegistryResyncSpike、ReclaimSpike、StaleResults、DuplicateMaterialization、DispatchErrors、PendingBacklog、HighFailureRate、WorkerLeaseFailures、WorkerNotRegistered）。
- **Grafana**：4 个 Dashboard（调度总览、派发与回收、物化压测、Worker 运行时），带 provisioning 配置；指标目录由 `scripts/ci/validate_dashboards.py` 自动从 `internal/observability/metrics.go` 解析并校验 Dashboard 中引用的每个 `tick_*` 指标真实存在。
- **审计**：每次关键状态变更写 `audit_events`（`attempt.dispatched/acked/succeeded/failed/ack_timeout/exec_timeout`、`execution.succeeded/failed/retry_scheduled`），带 `actor_id` 记录是哪个 Scheduler 实例做的决策。

```bash
promtool check rules deploy/observability/prometheus/rules/*.yaml
promtool check config deploy/observability/prometheus/prometheus.yml
./scripts/ci/validate-dashboards.sh
```

---

## 9. 部署与 CI/CD

### CI（`.github/workflows/ci.yml`，push / PR）

1. `unit`：gofmt 检查、`go vet`、`go build`、`go test`
2. `race`：`go test -race`（Linux runner）
3. `integration`：PostgreSQL 15 service + Docker 启动 etcd v3.5.17，`go test -tags=integration -race`
4. `manifests`：`kustomize build` dev/prod 并校验 Argo CD hook / sync-wave 注解；`promtool check rules/config`；Dashboard 校验脚本

### 发布（`.github/workflows/release.yml`）

推送 `v*` tag → Buildx 构建多阶段 `Dockerfile`（golang:1.27 → alpine，非 root 10001，含 scheduler/worker/migrate）→ 推送 `ghcr.io/tokaiteio666/tick-scheduler:<tag>`（如 `:v0.1.1`）、`:sha-<7 位短 SHA>`（如 `:sha-3e83a6a`）与 `:latest`。

```bash
git tag v0.1.1 && git push origin v0.1.1
```

**已验证记录（2026-12-28）**

| 项 | 结果 |
|---|---|
| CI（`main` @ `3e83a6a`） | 4 个 job 全绿：vet+unit、race、integration（PG15 + etcd v3.5.17）、manifests（kustomize/promtool/dashboards）— run [#52253883862](https://github.com/TokaiTeio666/tick-scheduler/actions/runs/52253883862) |
| 首轮 CI | 暴露脚本缺少可执行位（`./scripts/ci/validate-dashboards.sh: Permission denied`），在 `0e95abd` 修复 |
| Release（tag `v0.1.1`） | run [#52253893450](https://github.com/TokaiTeio666/tick-scheduler/actions/runs/52253893450) 成功；镜像 `ghcr.io/tokaiteio666/tick-scheduler:v0.1.1` / `:sha-3e83a6a` / `:latest`，digest `sha256:5a35619a588b6c157c708fd3eb273cf29b62fe946a0974620a48ac2f6d0ddb70` |

### Kustomize / Argo CD

```bash
kustomize build deploy/kustomize/overlays/dev  | less
kustomize build deploy/kustomize/overlays/prod | less
```

- `base`：Namespace、ConfigMap、Secret（占位符，生产请用 ExternalSecret/SealedSecret 替换）、Service（含 headless `tick-worker` 供 Pod DNS 注册）、Deployment（scheduler/worker，非 root、只读根文件系统、探针）、PDB、迁移 Job。
- Argo CD 注解：迁移 Job 为 `PreSync` Hook + `sync-wave: "-5"`（先迁移）；scheduler `sync-wave: "1"`；worker `sync-wave: "2"`；可观测性 ConfigMap `sync-wave: "3"`。
- `overlays/dev`：镜像 tag `dev`，scheduler/worker 各 2 副本；`overlays/prod`：tag `v0.1.1`，各 3 副本。
- `deploy/argocd/application.yaml`：指向 `overlays/prod` 的 Argo CD Application（auto-sync + prune + selfHeal），**仅提供清单与渲染校验，未在真实集群部署**。

### 生产注意

- **DB 连接串**：多主机 failover 必须加 `connect_timeout=3`，否则连接失败的主库会卡住约 2 分钟（见 §7 实测）。示例：
  `postgres://user:pass@pg-primary:5432,pg-replica:5432/tick?sslmode=require&target_session_attrs=read-write&connect_timeout=3`
- 迁移 Job 使用 advisory lock，多副本并发执行安全。
- 生产环境为同步复制。
- Worker 宕机后的重试只会派给「注册表快照里仍存在」的 Worker（不保证进程一定存活），因此任务的 `timeout_ms` 应明显大于 `TICK_WORKER_LEASE_TTL`（留出 etcd 租约过期 + Leader 收到 Watch 删除事件的时间）：演练 02 中 `timeout_ms=6000` 与 5s 租约过近，执行超时先于死 Worker 被移出注册表，重试又派给了已死的 `worker-a`；调整为 `10000` 后，attempt 2 由存活的 `worker-b` 执行。

---

## 10. 关键实现位置速查

| 关注点 | 文件 |
|---|---|
| 选主 + Leader Key Watch + 任期 context | `internal/election/election.go` |
| Worker 注册表（快照/Watch/compact 重同步） | `internal/registry/registry.go` |
| 物化 `FOR UPDATE SKIP LOCKED` + 幂等 key 处理 | `internal/store/postgres/materialize.go` |
| 认领 + 派发 + Ack（fence_token 生成） | `internal/store/postgres/dispatch.go` |
| 结果写入栅栏 + 重试退避 | `internal/store/postgres/result.go` |
| 回收单条 CTE（ack_timeout / exec_timeout、双审计事件） | `internal/store/postgres/reclaim.go` |
| 表结构与全部约束 | `internal/store/migrations/0001_init.up.sql` |
| gRPC 协议 | `api/proto/tick/v1/worker.proto` |
| 指标目录 | `internal/observability/metrics.go` |

---

## 11. 已知边界 / 后续可做

- 未实现 `resume`（暂停后恢复）与列表分页游标；`pause/cancel` 已实现。
- 重试退避仅按次数指数退避，未做按错误类型的差异化策略。
- 未做任务创建的鉴权（仅 demo 级 API）。
- Argo CD 仅清单与渲染验证，未在真实 K8s 集群中安装演练。
- `go test -race` 仅能在 CI（Linux）验证，Windows 本地无 gcc 时跳过该目标。
