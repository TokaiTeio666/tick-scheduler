# 11 已知不足、诚实边界与演进设计

> 适用读者：准备中国大厂后端 / 基础架构 / 云原生岗位面试、工程基础偏初级的求职者。目标：面对「这不够生产级」「如果让你继续做」「你觉得自己项目有什么不足」这类问题，能坦诚、有结构地接住，并清楚哪些话不能说。
>
> 事实基准：2026-12-28 仓库当前工作区。优先级为源码、测试、演练证据、CI 配置 > [README.md](../README.md) > [SKELETON.md](../SKELETON.md)。README §11 只列了 5 条边界（[README.md:341-347](../README.md)），本文是它的完整版；凡本文标「推断」的条目都是读代码推导的风险，不是仓库里观测到的事件，面试引用时要说明。

**术语约定**：**at-least-once（至少一次执行）**指失败或结果不确定时允许任务被再次执行，回调副作用可能重复；**exactly-once（恰好一次执行）**指无论故障如何副作用只发生一次，本项目不承诺；**SSRF（Server-Side Request Forgery，服务端请求伪造）**指诱导服务端向攻击者指定的内网地址发请求；**mTLS（mutual TLS，双向 TLS）**指客户端与服务端互验证书的加密通信；**DAG（Directed Acyclic Graph，有向无环图）**是带依赖且不能成环的任务编排；**DLQ（Dead Letter Queue，死信队列）**存放重试耗尽或不可处理的消息供检查与重放；**outbox（事务性发件箱）**是在业务同一数据库事务里写一条待发送记录、再由中继进程投递到消息队列的模式；**keyset pagination（键集分页）**是用上一页最后一条的 id 当游标翻页，避免 OFFSET 越翻越慢；**OpenTelemetry（OTel，可观测性标准）**统一采集 trace / metrics / logs，本项目未引入；**Alertmanager** 是 Prometheus 生态里负责告警分组、路由、抑制、静默的组件，仓库未配置；**consistent hashing（一致性哈希）**是实例增减时只迁移少量 key 的分片算法，rendezvous hashing 是其中一种；**token bucket（令牌桶）**按固定速率发令牌、请求消耗令牌的限流算法；**timing wheel（时间轮）**是用环形槽位按时间推进触发定时任务的结构；**HMAC（Hash-based Message Authentication Code，基于哈希的消息认证码）**用共享密钥对消息签名，接收方据此校验来源与完整性。

---

## 读完这篇你能回答什么

- 用一张表说清哪些是「已验证」、哪些是「未验证 / 不支持」，以及每一条的证据在哪。
- 被说「这不够生产级」时，用「承认边界 → 区分面试项目与生产系统 → 展示已覆盖的正确性核心 → 给出补齐路线」四步接住，并给出一段可直接口述的回答。
- 说出 README §11 之外、代码里真实存在但没写的边界：无 DLQ、无 DAG、无数据保留、pause/cancel 不停止在途 execution、无租户/配额、SSRF、gRPC/etcd 无认证、混合时钟、Worker 无并发上限、连接缓存不释放等。
- 针对 6 道演进设计题（多租户配额、分片与多 Leader、事件驱动混合架构、misfire 与重试增强、生产级交付、回调安全）各讲出目标、方案、取舍和与现有代码的衔接点。
- 说出 3 个如果重做会改、3 个会保留的设计决策及理由。
- 背下「不要说的话」红线清单，知道简历数字与实测不一致时怎么处理。
- 知道本文之外去哪查：验证范围看 [01 项目速览、简历口径与介绍稿](01-project-overview.md)，故障证据看 [05 高可用机制与故障演练](05-high-availability-drills.md)，性能口径看 [06 性能基线、可观测性与审计](06-performance-observability.md)。

---

## 1. 诚实边界总述：已验证 vs 未验证

### 1.1 一张表看清验证范围

| 类别 | 状态 | 依据（2026-12-28） | 面试口径 |
|---|---|---|---|
| 核心正确性设计与测试 | 已验证 | 仓库 29 个测试函数（19 单元 + 10 集成，集成用真实 PostgreSQL 15 与 etcd）；CI 4 个 job：unit / race / integration / manifests（[ci.yml:11-126](../.github/workflows/ci.yml)）；README 记录 `main@3e83a6a` 的 CI run #52253883862 全绿（[README.md:299](../README.md)） | 「测试与 CI 覆盖了不变量路径；CI run 号是 README 已验证记录，仓库内可离线核对测试与配置」 |
| 四类故障演练 | 已验证（单机 compose） | 一次完整 `run-all`：4/4 PASS，80 / 41 / 37 / 57 s（[run-all summary](../hack/drills/evidence/run-all-20261228T074331Z/summary.md)）；每类演练 4 项不变量 `violations=0`（如 [04 的 sql_invariants.txt](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/sql_invariants.txt)） | 「在本机 Docker Desktop / WSL2 的 compose 栈上演练，不是生产环境；每类故障都校验了 4 项不变量为 0」 |
| 物化性能基线 | 已验证（仅物化路径） | 50,000 条到期 schedule、4 materializer × batch 200、24.08 s、2,076.69 exec/s、单条物化 P99 5.23 ms、重复 0（[local.json:3-15](../hack/bench/results/local.json)）；只测物化，不含派发/回调/回收 | 「只代表物化路径的一个本机场景；P99 是直方图插值；不能说系统整体吞吐」 |
| CI 与镜像发布 | 已验证（README 记录） | tag `v0.1.1` 触发 release 工作流推 GHCR，镜像 `v0.1.1` / `sha-3e83a6a` / `latest` 与 digest（[README.md:301](../README.md)；[release.yml:29-48](../.github/workflows/release.yml)） | 「CI 全绿、v0.1.1 镜像已发；`v0.1.1` 与 `sha-3e83a6a` 两个 tag 由 `release.yml` 显式产生并推送到 GHCR，`:latest` 见 README 已验证记录，`release.yml` 未显式配置 latest 规则、仓库内无法离线复核（推测来自 metadata-action 默认行为）」 |
| Kustomize / promtool / Dashboard 校验 | 仅渲染与静态校验 | manifests job 对 dev/prod 做 `kustomize build` 并 grep Argo CD 注解，跑 `promtool check rules/config` 与 Dashboard 校验（[ci.yml:92-126](../.github/workflows/ci.yml)） | 「清单能渲染、规则语法通过、Dashboard 引用的指标名对齐；不等于在集群里运行过」 |
| 真实 Kubernetes 集群部署（含 Argo CD 同步） | 未验证 | [application.yaml](../deploy/argocd/application.yaml) 只是清单；README 自认未在真实集群部署（[README.md:313](../README.md)、[346](../README.md)） | 「没有上过真实 K8s 集群，Argo CD 只准备了 Application 清单」 |
| 生产流量与规模 | 未验证 | 无生产环境与生产流量；只有物化压测，派发 / 回调 / 回收没有吞吐基准；全部是本机单机环境 | 「没有线上数据，不能报线上 QPS / SLA；我只有 5 万物化基线，且只覆盖一条路径」 |
| 安全认证与隔离 | 未实现 | API、gRPC、etcd 均无鉴权或 TLS（[api.go:33-45](../internal/api/api.go)、[dispatcher.go:170](../internal/dispatcher/dispatcher.go)、[worker.go:170-174](../internal/worker/worker.go)、[cmd/scheduler/main.go:57-61](../cmd/scheduler/main.go)）；回调 URL 只校验 http/https（[api.go:145-148](../internal/api/api.go)）；无速率限制、无多租户 | 「这是 demo 级安全，不是生产级；上生产先补鉴权、TLS、回调出站白名单」 |
| PostgreSQL 高可用自动化 | 未验证 / 未自动化 | 演练 04 运行时才开启同步复制并手工 `pg_promote`（[04 脚本:22-25](../hack/drills/04-postgres-primary-switch.sh)、[65](../hack/drills/04-postgres-primary-switch.sh)）；K8s base 的 DSN 已于 2026-12-28 改为多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位（仍是 `CHANGE_ME`、未在真实集群验证，[secret.yaml:12](../deploy/kustomize/base/secret.yaml)）；README.md:320「生产为同步复制」是运维要求，不是仓库事实 | 「演练证明应用能自动重连、10.131 s 恢复产出；切主是脚本手工做的，没有 Patroni 这类自动 failover」 |
| etcd 生产集群与 TLS | 未验证 | compose 是 3 节点无认证无 TLS（[docker-compose.yml:14-70](../deploy/compose/docker-compose.yml)）；客户端配置无证书字段；go.mod 用 client v3.7.5（[go.mod:9-10](../go.mod)），compose 与 CI 用 etcd v3.5.17 | 「3 节点 Raft 故障演练过；生产 etcd 的 TLS / RBAC 还没做，版本组合也没验证过」 |
| 可观测性闭环 | 部分 | 23 个指标、3 条记录规则、12 条告警、4 个 Dashboard（[rules](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)、[metrics.go](../internal/observability/metrics.go)）；compose 不启动 Prometheus/Grafana；仓库无 Alertmanager 配置；无 tracing | 「指标和规则有、语法校验过；但没有告警送达、值班路由和处置闭环，也没有 tracing」 |
| 跨平台 race | 部分 | race 只在 Linux CI 跑（`race` 与 `integration` 两个 job 都带 `-race`，[ci.yml:36-46](../.github/workflows/ci.yml)、[89-90](../.github/workflows/ci.yml)）；README.md:206 写 Windows 需 gcc，README.md:347 承认本地 Windows 无 gcc 时跳过 | 「Windows 本地没跑，race 以 Linux CI 为准；不说自己本地全量跑过」 |

### 1.2 「面试项目」和「生产系统」的差别应该怎么表述

一句话定位：**production-inspired, not production-ready（按生产思路设计，但还不是生产就绪）**。展开成三层：

1. **验证范围不同**：本项目的可复现验证是单机 Docker Compose 演练栈、Linux CI、GHCR 镜像和 Kustomize 渲染；生产系统需要真实多节点集群、跨可用区、生产流量、容量规划与长期运行。
2. **能力重心不同**：项目把力气花在「正确性核心」上——数据库不变量、at-least-once 语义、fencing、单 CTE 回收、任期取消、故障演练；生产系统还需要「运维外壳」——安全认证、多租户与配额、数据保留、Tracing 与告警闭环、真实部署与回滚。
3. **失效率和后果不同**：演练栈里进程被杀可以重来；生产里任何缺口都对应数据风险、成本或合规问题，所以面试要把「我知道缺什么、先补什么」讲出来，而不是回避。

可用话术：「我把它定位成用生产思路做的工程样本，不是生产就绪的服务。生产级的部分是正确性设计：PostgreSQL 是唯一事实来源，约束和条件更新兜底，4 类故障演练留了证据；没做的是生产外围：鉴权与 TLS、回调出站安全、多租户配额、数据保留、真实集群部署和告警闭环。好处是我能明确说出每一项缺口的代码位置和补齐顺序。」

要避开的两个极端：不要说「就是个玩具/课设」（贬低了自己的工作量与可验证结果）；也不要说「已经能上生产，就差加监控」（不诚实，且一追问就穿）。

---

## 2. 已知边界清单（大表）

下表每一行都写明核实依据。汇报顺序建议：**先总述「功能、安全、容量、交付、证据」五类，再展开面试官关心的那一类**。

### 2.1 功能与语义边界

| 边界 | 现状与证据 | 影响 | 面试官可能怎么问 | 推荐回答（话术） | 演进方向 |
|---|---|---|---|---|---|
| 未实现 `resume`（暂停后恢复） | 路由只有 create/get/pause/cancel 等（[api.go:35-44](../internal/api/api.go)）；状态转换只有 active→paused、active/paused→canceled（[schedules.go:142-167](../internal/store/postgres/schedules.go)）；README.md:343 已承认 | 暂停后只能取消；若将来恢复时只把 status 改回 active，旧 `next_run_at` 会立刻满足 `next_run_at <= now`（[materialize.go:43](../internal/store/postgres/materialize.go)），触发一次旧时刻物化 | 「暂停后还能恢复吗？」 | 「没实现，现在暂停后只能取消。补的时候不能只改状态：cron 要在同一事务里按当前时间重算 `next_run_at`，否则会补一次旧时刻的物化。」 | `POST /v1/schedules/{id}/resume`，paused→active，事务内重算 `next_run_at` 并写审计 |
| `pause`/`cancel` 不停止在途 execution，无 execution 级取消 | `PauseSchedule`/`CancelSchedule` 只改 schedules.status（[schedules.go:142-167](../internal/store/postgres/schedules.go)）；`ClaimForDispatch` 领取 SQL 不检查 schedule 状态（[dispatch.go:45-59](../internal/store/postgres/dispatch.go)） | 暂停/取消后，已生成 pending 的 execution 仍会被派发，重试也继续；没有 `POST /v1/executions/{id}/cancel` | 「取消了任务，排队中的还会跑吗？」 | 「会。目前只保证不再产生新 execution；已生成的和重试中的照常执行。这是语义缺口不是并发 bug；生产要把 cancel 定义成取消 pending、对 running 发取消信号。」 | cancel 时把该 schedule 的 pending execution 置终态并写审计；加 execution 级取消与 Worker 流取消 |
| 执行列表无分页游标 | `GET /v1/executions` 只有 `schedule_id`/`status`/`limit`（[api.go:291-320](../internal/api/api.go)）；SQL `ORDER BY id DESC LIMIT`，无 before/after（[queries.go:80-85](../internal/store/postgres/queries.go)）；审计固定 `LIMIT 500`（[api.go:328](../internal/api/api.go)） | 最多看最近 500 条，历史翻不到；按 `status` 过滤没有专用索引 | 「执行记录多了怎么翻页？」 | 「目前只有 limit 截断，没有游标。我会用 keyset 分页：传 `before_id`，查询 `id < before_id`，配合 `(schedule_id, id DESC)` 索引，返回 `next_cursor`。」 | 加 before/after 游标、联合索引；审计查询同样分页 |
| 无修改、删除、列表 schedules 接口 | [api.go:35-44](../internal/api/api.go) 无 PUT/PATCH/DELETE，也没有 `GET /v1/schedules` 列表 | 改 cron、URL、超时只能新建任务；旧任务无法清理；排障只能按 id 查 | 「能改 cron 或删除任务吗？」 | 「没有，这是没做的功能面。生产要加带乐观锁（version 或 updated_at 条件更新）的修改、软删除和列表分页，并写审计。」 | 增加 `version` 列、PUT/PATCH、软删除与列表 |
| misfire 固定 `skip`，不补跑 | `Plan` 用物化时刻的 `now` 调 `NextCron`（[materializer.go:58-66](../internal/materializer/materializer.go)），只生成一条旧 `scheduled_at` 的 execution；单测 [plan_test.go:55-69](../internal/materializer/plan_test.go)；SKELETON.md:721。另：API 未校验 `NextCron` 是否返回零值（[api.go:209-214](../internal/api/api.go)） | 停机期间的周期不补，对账靠业务自己发现；永不触发的 cron 表达式可能反复物化（推断，依赖 cron 库行为） | 「停机一小时，恢复后会补跑 60 次吗？」 | 「不会，策略是 skip：只生成一条，`scheduled_at` 保留旧时刻，`next_run_at` 直接跳到 now 之后。这避免补跑风暴但会漏跑；要补跑得加 `misfire_policy` 和上限。」 | 每 schedule 配 skip / fire_once / catchup、grace 与上限（见第 4.4 节）；创建时校验 Next 非零 |
| 无按错误类型退避；4xx 也重试 | Worker 只分 `http_non_2xx`/`timeout`/`network_error`（[worker.go:106-124](../internal/worker/worker.go)）；结果写入与回收套同一公式（[result.go:108-117](../internal/store/postgres/result.go)、[reclaim.go:50-53](../internal/store/postgres/reclaim.go)）；API 不限 `backoff.base_ms/max_ms` 上限（[api.go:177-189](../internal/api/api.go)） | 400/404 这类永久错误也重试到 `max_attempts`；极大 backoff 值在 Go `d *= 2` 与 SQL `power` / `make_interval` 上有溢出风险（推断） | 「400 也会重试吗？退避怎么定？」 | 「会，目前不区分可重试和不可重试，这是已知简化。生产要细化错误码、4xx（除 408/429）不重试，按错误类型选策略，并给 `max_ms` 设上限、SQL 里 clamp 指数。」 | 细化 error_code/retryable；结果写入按 retryable 分支；退避上限 |
| 无死信队列（DLQ）与重放 | 重试耗尽的终态 `failed` 只留在 executions（[result.go:133-146](../internal/store/postgres/result.go)）；无 DLQ 表、状态或 replay API（表只有 4 张：[0001_init.up.sql:9-105](../internal/store/migrations/0001_init.up.sql)） | 失败任务无法一键重放，人工改库或重建任务会丢上下文 | 「重试都失败的任务怎么处理？」 | 「现在只有 `failed` 状态、`last_error` 和审计，没有 DLQ 和重放。生产要单独建 `dead_letters` 表存 payload 与错误，提供 replay 接口并写审计。」 | `dead_letters` 表 + 列表/重放 API，与保留策略联动（见 4.4） |
| 无任务依赖 / DAG | schedules 表无 parent / depends_on 字段（[0001_init.up.sql:9-35](../internal/store/migrations/0001_init.up.sql)），一次只触发一个 HTTP 回调 | 多步流程只能由业务回调自己触发下游，依赖拓扑与失败补偿不在调度系统内 | 「能编排 A 完成后再跑 B 吗？」 | 「不能，项目定位是单任务定时触发。要支持需要 workflow 与依赖表、防环校验、完成事件触发下游，还要处理跨分片；现在是业务侧串联。」 | `workflow` / `edges` 表、拓扑校验、完成事件触发（可复用 outbox） |
| 无 dry-run | 创建请求字段没有 dry_run（[api.go:63-74](../internal/api/api.go)）；cron 与时区只在写库前做语法校验（[api.go:191-215](../internal/api/api.go)） | 创建前无法预览未来 N 次触发时间，也无法试算回调 | 「创建前能先看下次触发时间吗？」 | 「没有 dry-run。校验已经在写库前做了，但只校验语法；加一个 `/v1/schedules/preview` 不落库、返回接下来几次触发时间，成本很低。」 | `POST /v1/schedules:preview`（`dry_run=true`），复用 `buildCreateInput` 与 `NextCron` |
| 无 Web UI | 仓库只有 JSON API 与 Grafana Dashboard JSON，无前端代码 | 建任务、查执行只能 curl/API；看运行状态靠 Grafana | 「有管理界面吗？」 | 「没有。项目聚焦调度内核和可观测性，UI 不在范围；建任务用 API，看运行用 Grafana。要加先补 API 的分页与鉴权。」 | 只读控制台或接入内部运维平台 |
| 无执行/审计/调度数据保留与清理 | 业务代码无 `DELETE FROM`/`TRUNCATE`，无分区、无 TTL（迁移 [0001_init.up.sql:9-105](../internal/store/migrations/0001_init.up.sql) 只建表和索引）；每次尝试约 3–4 条审计，单 execution 最多约 400 条（`max_attempts` 上限 100，[api.go:174](../internal/api/api.go)） | 4 张表永久增长；按 2,076.69 exec/s 满速算，一天约 1.79 亿 execution（量级推算） | 「表会一直涨吗？怎么归档？」 | 「会涨，目前没有清理，这是上线前必须补的。方案是按 `scheduled_at` / `occurred_at` 分区，保留窗口外 detach 归档到对象存储，审计单独存，查询走分区裁剪。」 | 时间分区 + retention job + 对象存储归档；审计与业务表分离 |
| Idempotency-Key 不比对请求体、无过期、全局唯一 | `CreateSchedule` 唯一索引冲突后直接回查返回旧任务（[schedules.go:94-117](../internal/store/postgres/schedules.go)）；索引为全局 `(idempotency_key)`（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)、[60-61](../internal/store/migrations/0001_init.up.sql)）；e2e 专门用不同 body 验证重放（[e2e_test.go:168-179](../test/integration/e2e_test.go)） | 同 key 不同 body 会静默返回旧任务；key 永久占用唯一索引；没有租户隔离 | 「同 key 换 body 会怎样？」 | 「返回旧任务，不报错。现在只做去重、没存请求指纹；生产要存请求哈希，不一致返回 409，唯一键改成 `(tenant_id, idempotency_key)` 并加过期清理。」 | 存 `request_hash`、租户复合唯一、TTL 清理 |
| 无执行创建审计与 schedule 生命周期审计 | `audit_events.execution_id` 为 NOT NULL 外键（[0001_init.up.sql:99](../internal/store/migrations/0001_init.up.sql)）；事件固定 9 种（[domain.go:51-61](../internal/domain/domain.go)），无 `execution.created`，也无 schedule.created/paused/canceled；物化不写审计（[materialize.go:88-99](../internal/store/postgres/materialize.go)） | 无法回答「谁在什么时候创建、暂停、取消了任务」；审计只能围绕 execution | 「能审计任务是谁创建、什么时候暂停的吗？」 | 「目前不能。审计表挂在 execution 上，9 种事件全是 attempt / execution 级。要做得把 `execution_id` 改成可空、加 schedule 维度和操作者身份，再补 schedule 生命周期事件。」 | 审计模型加 subject_type / subject_id 与调用方身份，补事件类型 |
| 不支持 6 段含秒 cron（旧版 README 示例有误，已修正） | parser 只开 `cron.Minute / cron.Hour / cron.Dom / cron.Month / cron.Dow / cron.Descriptor`（[schedule.go:17-19](../internal/schedule/schedule.go)）；测试明确断言 6 段报错（[schedule_test.go:84-91](../internal/schedule/schedule_test.go)）；旧版 README.md:100,120,155 曾写支持 6 段，已于 2026-12-28 修正为 `@every 5s` 示例与「标准 5 段 + 描述符，不支持 6 段含秒」 | 按 6 段表达式（如旧版 README 的 `*/5 * * * * *`）创建会被 400 拒绝；每秒任务只能用 `@every 1s` | 「支持每秒一次的 cron 吗？」 | 「不支持 6 段含秒表达式，只支持 5 段 + `@every 1s` 等描述符（旧版 README 曾写错 6 段，已修正）；代码和测试以 5 段为准。」 | 如确需，parser 加 `cron.Second` 并补测试与文档；当前不做 |

**边界快问快答（只看问题，答案用上表「推荐回答」列自测）**：① 暂停后还能恢复吗？② 取消了任务，排队中的还会跑吗？③ 执行记录多了怎么翻页？④ 能改 cron 或删除任务吗？⑤ 停机一小时，恢复后会补跑 60 次吗？⑥ 400 也会重试吗？退避怎么定？⑦ 重试都失败的任务怎么处理？⑧ 能编排 A 完成后再跑 B 吗？⑨ 创建前能先看下次触发时间吗？⑩ 有管理界面吗？⑪ 表会一直涨吗？怎么归档？⑫ 同 key 换 body 会怎样？⑬ 能审计任务是谁创建、什么时候暂停的吗？⑭ 支持每秒一次的 cron 吗？

### 2.2 安全、容量与工程交付边界

| 边界 | 现状与证据 | 影响 | 面试官可能怎么问 | 推荐回答（话术） | 演进方向 |
|---|---|---|---|---|---|
| 管理 API 无鉴权、无 TLS；gRPC 与 etcd 也无认证/TLS | 路由无中间件（[api.go:33-45](../internal/api/api.go)）；HTTP 服务器明文（[cmd/scheduler/main.go:73-77](../cmd/scheduler/main.go)）；gRPC 客户端 `insecure`（[dispatcher.go:170](../internal/dispatcher/dispatcher.go)），服务端 `grpc.NewServer()` 无拦截器（[worker.go:170-174](../internal/worker/worker.go)）；etcd 客户端只配 Endpoints/DialTimeout（[cmd/scheduler/main.go:57-61](../cmd/scheduler/main.go)）；README.md:345 只承认创建未鉴权 | 能连到 Service/Pod 就能建任务、读回调配置、直连 Worker 9091 触发任意 HTTP 回调 | 「API 怎么做鉴权？」 | 「完全没做：API、gRPC、etcd 都没有认证或 TLS，比 README 说的『创建未鉴权』范围更大。生产要在网关做 OIDC/JWT + RBAC，内部 gRPC 上 mTLS，etcd 开 TLS + RBAC。」 | API 网关 + RBAC；gRPC mTLS + interceptor；etcd TLS/RBAC；Secret 外置 |
| 无多租户、配额与限流 | schedules 无 tenant 字段（[0001_init.up.sql:9-35](../internal/store/migrations/0001_init.up.sql)）；API 无 rate limit；幂等唯一索引全局（[0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql)） | 单个调用方可建大量 `@every 1s` 任务打满 DB / Worker；资源不能公平分配，数据不能按租户隔离 | 「多团队共用怎么隔离和限流？」 | 「现在没有租户概念也没有配额，一个调用方就能把 DB 打满。演进是 `tenant_id` + 配额令牌桶 + 公平调度，我在第 4.1 节展开。」 | tenant_id、配额表、令牌桶、按租户轮转（见 4.1） |
| 回调安全：SSRF、任意 header、跟随重定向、允许 userinfo | URL 只校验 scheme 与 host（[api.go:145-148](../internal/api/api.go)）；Worker 直接 `client.Do`（[worker.go:85](../internal/worker/worker.go)），headers 原样 `Set`（[worker.go:82-84](../internal/worker/worker.go)）；未设 `CheckRedirect`（Go 默认最多 10 跳）；Transport 用 `ProxyFromEnvironment`（[cmd/worker/main.go:79-86](../cmd/worker/main.go)） | Worker 可被当作内网 / 云元数据探测代理；回调头可带任意凭据；302→200 会被记为成功（与 README.md:162 字面不符） | 「回调 URL 能填 127.0.0.1 吗？」 | 「能。这是当前最大的安全缺口：只查了 http/https，没有出网白名单，headers 也可以任意设。生产要出站代理 + 解析后 IP 校验防 DNS rebinding + 禁重定向 + header 白名单或 Secret 引用。」 | 出站代理 + IP 校验 + 禁重定向（见 4.6） |
| 回调凭据明文入库，查询接口原样返回 | `GET /v1/schedules/{id}` 直接返回完整 `callback_url`/`callback_headers`/`callback_body`/`idempotency_key`（[api.go:228-244](../internal/api/api.go)、[domain.go:81-89](../internal/domain/domain.go)）；headers/body 原样存 JSONB（[0001_init.up.sql:22-23](../internal/store/migrations/0001_init.up.sql)） | 无鉴权时等于公开回调凭据；审计和日志也可能带出 Authorization 等信息 | 「回调的 token 怎么存？会返回吗？」 | 「原样存库、查询也原样返回。生产要把 header 里的敏感值改成 Secret 引用、查询接口脱敏，必要时加列加密。」 | Secret 引用 / KMS、响应脱敏、加密列 |
| 单 Leader 物化与派发瓶颈 | 一个任期只有一个实例跑四个循环（[scheduler.go:61-83](../internal/scheduler/scheduler.go)），无分片、无多 Leader；只有物化有基准 2,076.69 exec/s（[local.json](../hack/bench/results/local.json)），派发、结果、回收无基准 | 调度写路径全压在一个 Pod；加 Scheduler 副本只增加 API 与参选者，不增加调度吞吐 | 「只有一个 Leader 扛所有调度，撑不住怎么办？」 | 「目前是单 Leader，扩容副本不会提升调度吞吐；实测只有物化路径。扩展方向是按 `schedule_id` 分片多 Leader，或事件驱动化，见第 4.2、4.3 节。」 | 分片多 Leader / 无 Leader 化 / 事件驱动 |
| DB 轮询压力与空事务 | 默认物化 4×200ms、派发 50ms、回收 1s（[config.go:55-64](../internal/config/config.go)）；每轮即使 0 行也 `Begin/Commit`（[store.go:34-44](../internal/store/postgres/store.go)）；派发空轮询还多一次 `Stats`（[dispatcher.go:133-136](../internal/dispatcher/dispatcher.go)）；合计约 41 个空事务/秒 | 空闲也持续占用 DB 连接与 CPU；端到端延迟下限由轮询间隔决定；演练 compose 把间隔调到 50/20/200ms | 「空闲时也一直查库吗？延迟从哪来？」 | 「是，默认合计约 41 个空事务/秒；延迟也来自轮询：物化最多 200ms、派发最多 50ms、回收 1s。改善方向是 LISTEN/NOTIFY 或 outbox 唤醒 + 低频兜底。」 | LISTEN/NOTIFY、outbox + MQ、自适应间隔（见 4.3） |
| 调度依赖 Leader/进程时钟（混合时钟源） | 物化到期判断与下一次 `next_run_at` 计算用进程 `time.Now()`（[materializer.go:125-126](../internal/materializer/materializer.go)、[materialize.go:43,69](../internal/store/postgres/materialize.go)；创建接口同样用进程时间算 `next_run_at`：[api.go:97,209](../internal/api/api.go)）；`ack_deadline`/`exec_deadline` 由 Leader 进程时间写入（[dispatch.go:101-102,151-160](../internal/store/postgres/dispatch.go)、[dispatcher.go:217-218](../internal/dispatcher/dispatcher.go)），回收却用 DB `now()` 比较（[reclaim.go:30-31](../internal/store/postgres/reclaim.go)）；派发与重试的 `next_attempt_at` 判定和写入都走 DB `now()`（[dispatch.go:49](../internal/store/postgres/dispatch.go)、[reclaim.go:51-53](../internal/store/postgres/reclaim.go)、[result.go:113](../internal/store/postgres/result.go)）；代码和文档未声明 | 两个时钟域会漂移。deadline 由 Leader 进程时间写入、用 DB `now()` 判定：Leader 时钟比 DB 快 Δ，deadline 相对 DB 被写晚 Δ，超时回收延后；慢 Δ，deadline 被写早 Δ，回收器提前判超时，引发额外重试和重复执行。物化的到期比较（`next_run_at <= $1`）用 Leader 的 `now`，而 `next_run_at` 由创建节点和后续 Leader 各自的进程时间算出：同一时钟域内节奏随该时钟整体平移，跨节点写入时按两端时钟差提前或延后。隐含前提是 NTP 同步 | 「调度依赖谁的时钟？时钟漂移会怎样？」 | 「依赖混合时钟：deadline 由 Leader 进程时间写入、回收用 DB `now()` 判定，派发与重试的 `next_attempt_at` 走 DB 时间，cron 的 `next_run_at` 由创建它的实例和物化的 Leader 各自进程时间参与计算，所以 NTP 是隐含前提。方向要分开讲：Leader 时钟比 DB 快，deadline 被写晚、超时延后；慢则提前回收、多出重试。物化看 `next_run_at` 由哪台机器的时钟写入，同一时钟域内整体平移，跨节点时按两端时钟差提前或延后。我会统一用 DB `now()` 或注入 Clock。」 | 统一 DB 时间或注入 Clock；监控时钟偏差；测试注入假时间（见第 5 节） |
| 配置校验缺口与连接池未显式配置 | `validate()` 只校验四个 batch/concurrency 和三个时长（[config.go:75-83](../internal/config/config.go)）；未校验 `TICK_DISPATCH_INTERVAL`、`TICK_DISPATCH_CONCURRENCY`、`TICK_MATERIALIZER_INTERVAL`：`TICK_DISPATCH_INTERVAL<=0` 会让 `time.NewTicker` panic（[dispatcher.go:92](../internal/dispatcher/dispatcher.go)），`TICK_DISPATCH_CONCURRENCY<0` 让 `make(chan)` panic、为 0 时 `sem <-` 永久阻塞、派发停摆（[dispatcher.go:88,148-152](../internal/dispatcher/dispatcher.go)），`TICK_MATERIALIZER_INTERVAL<=0` 变忙循环（[materializer.go:146-154](../internal/materializer/materializer.go)）；env 解析失败静默用默认值（[config.go:141-162](../internal/config/config.go)）；`pgxpool.New` 无 MaxConns（[cmd/scheduler/main.go:48](../cmd/scheduler/main.go)） | 配错会启动崩溃或空转；连接池依赖库默认值，多副本可能逼近 PostgreSQL `max_connections` | 「配置写错会怎样？连接池多大？」 | 「部分配置没校验，比如 dispatch interval 为 0 会 panic；env 解析失败静默回退默认值；连接池也没显式设。生产要先补齐校验、启动 fail-fast，并显式配置 PoolConfig。」 | 全量校验与 fail-fast；显式 `ParseConfig`/MaxConns；解析失败报错 |
| Worker 无并发上限/背压；Dispatcher gRPC 连接缓存只增不减 | 每个 `Execute` 流直接做回调，无信号量（[worker.go:140-167](../internal/worker/worker.go)）；`conns` map 按地址缓存后从不删除或关闭，`Dispatcher` 无 Close（[dispatcher.go:35-36,164-176](../internal/dispatcher/dispatcher.go)） | 突发流量下 Worker 的 goroutine、连接、内存无界；Worker Pod 换 IP 后旧连接泄漏；拨号慢会占住派发并发槽（默认 64） | 「Worker 会被打垮吗？连接会泄漏吗？」 | 「Worker 没有并发上限，只有 inflight 指标；Dispatcher 的 gRPC 连接按地址只增不减。生产要加 Worker 并发上限与背压，Dispatcher 做连接池和空闲回收。」 | Worker 信号量 + 队列 / 背压；连接缓存 TTL/Close；gRPC keepalive |
| 无 OpenTelemetry tracing；API 无访问日志/请求 ID；500 与 `/readyz` 回显底层错误 | go.mod 无 OTel 依赖（[go.mod](../go.mod)）；只有 metrics 与 slog（[cmd/scheduler/main.go:42](../cmd/scheduler/main.go)）；`Server.logger` 赋值后从未使用（[api.go:27,34](../internal/api/api.go)）；500 与 `/readyz` 直接写 `err.Error()`（[api.go:106-108](../internal/api/api.go)、[346-348](../internal/api/api.go)） | 跨 Scheduler→Worker→业务回调无法串联 trace；API 出问题没有日志；错误文本泄露内部主机/库名（演练日志里出现过） | 「链路怎么追踪？API 有日志吗？」 | 「没有 tracing，API 的 logger 字段也没用上，只有指标和 slog。我会先加 API 中间件：访问日志、request_id、通用错误；再接 OpenTelemetry，把 trace 上下文透传到 gRPC 和回调头。」 | API 中间件 + request ID；OTel span + W3C traceparent；错误脱敏 |
| 无真实集群部署；Argo CD 仅清单；K8s base DSN 仍是未验证占位 | [application.yaml](../deploy/argocd/application.yaml) 只是清单；README.md:313,346 自认未在真实集群部署；CI 只做 `kustomize build` 与注解 grep（[ci.yml:110-120](../.github/workflows/ci.yml)）；[secret.yaml:12](../deploy/kustomize/base/secret.yaml) 已于 2026-12-28 改为多主机 + `target_session_attrs=read-write&connect_timeout=3` 的占位（对齐 README.md:172,317-318），但仍是 `CHANGE_ME`、未在真实集群验证 | 探针、PDB、Argo 同步顺序、RBAC、NetworkPolicy 都未在集群验证；占位主机名与凭据未替换前不能直接部署 | 「真部署到 K8s 了吗？Argo CD 跑过吗？」 | 「没有，只有清单和渲染校验；base 的 DSN 已补成多主机 + `target_session_attrs=read-write` 的占位，但仍是 `CHANGE_ME`、没在真实集群验证过。我会先用 kind/k3d + Argo 做 staging 演练，再替换成真实凭据（ExternalSecret）并补 NetworkPolicy。」 | staging 集群 + Argo 实跑；替换占位 DSN / ExternalSecret；NetworkPolicy / RBAC / ServiceMonitor（见 4.5） |
| `go test -race` 仅 Linux CI 验证 | CI `race` 与 `integration` 两个 job 在 ubuntu 上跑 `-race`（[ci.yml:36-46](../.github/workflows/ci.yml)、[89-90](../.github/workflows/ci.yml)）；README.md:206 写 Windows 需 gcc，README.md:347 承认本地 Windows 无 gcc 时跳过 | 本地 Windows 开发没有 race 覆盖，并发问题依赖 CI 发现 | 「本地跑过 race 吗？」 | 「Windows 本地需要 gcc，没跑；race 在 Linux CI 的 race 和 integration job 里跑，后者也是 `-race`。我不会说自己本地全量跑过 race。」 | devcontainer / WSL2 本地跑；CI 保持门禁 |
| 告警无闭环：有规则无 Alertmanager；compose 不起 Prometheus/Grafana | 规则文件有 3 条记录规则与 12 条告警（[rules](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)）；仓库无 Alertmanager 配置或路由；compose 只有业务、PG、etcd、callback（[docker-compose.yml](../deploy/compose/docker-compose.yml)）；K8s 只有 rules / dashboard 的 ConfigMap（[deploy/observability/kustomization.yaml](../deploy/observability/kustomization.yaml)），无 Prometheus / Grafana / ServiceMonitor 资源 | 规则语法可校验，但告警不会真的送达；Dashboard 指标名校验不等于线上面板可用 | 「告警会真的发出来吗？」 | 「没有。仓库有 12 条规则并用 promtool 校验过语法，但没有 Alertmanager 配置，compose 也不启动 Prometheus/Grafana；送达、分组、静默和处置闭环都未验证。」 | Prometheus Operator / ServiceMonitor + Alertmanager 路由 + runbook 链接 + 演练验证 |
| 迁移工程边界：自研 runner、无 checksum、无 down 入口 | [migrate.go:23-84](../internal/store/migrate.go) 用 `pg_advisory_lock` 串行、按文件名排序执行并记 `schema_migrations`，无 checksum / dirty 状态；`0001_init.down.sql` 存在但无代码引用；当前只有 1 个迁移 | 改已执行过的迁移不会报错；回滚只能手工；大表迁移锁表时间长（推断） | 「数据库迁移怎么做的？能回滚吗？」 | 「自研 runner + advisory lock，幂等、可并发，但没有 checksum 和 down 执行入口，回滚靠人工。生产会用成熟工具或补 checksum 与 expand-contract 流程，大表索引用 `CREATE INDEX CONCURRENTLY`。」 | 补 checksum 与 down；迁移只增量、先兼容后清理 |
| 协议健壮性：Result 回传的 fence_token 被忽略；首帧非 Ack 直接放弃；Worker 不因新 fence 取消旧回调 | Dispatcher 用自己手里的 `it.FenceToken` 写库，不读 `r.FenceToken`（[dispatcher.go:235-248](../internal/dispatcher/dispatcher.go)；proto 字段见 [worker.proto:39](../api/proto/tick/v1/worker.proto)）；首帧不是 Ack 就返回，等 ack_timeout 回收（[dispatcher.go:211-215](../internal/dispatcher/dispatcher.go)）；Worker 只回显 token，不做 fence 比较（[worker.go:140-167](../internal/worker/worker.go)） | 对当前 Worker 实现无害；但「Worker 回传 token 会被校验」是错误说法；旧回调的取消只依赖 gRPC 流关闭 | 「Worker 回传的 fence_token 你们怎么校验？」 | 「不校验，也不该信任回传值：Leader 用的是自己认领时拿到的本地 token。Worker 只回显；fence 只在写库路径生效。」 | 校验回显一致性并计指标；协议加错误帧；Worker 支持按 token 取消旧回调（可选） |
| 重试可能再选到刚死的 Worker；注册表存活不等于进程存活 | etcd 租约 5s，演练 02 实测 key 6.546 s 过期、注册表 7.076 s 降为 1（[summary.md](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md)）；`PickWorker` 只哈希 `executionID + workerID`，不含 attempt 号（[dispatcher.go:57-80](../internal/dispatcher/dispatcher.go)）；旧版 README.md:321 的「只会派给仍存活的 Worker」表述不严谨，已于 2026-12-28 改为「只会派给『注册表快照里仍存在』的 Worker（不保证进程一定存活）」 | `timeout_ms` 若小于「租约剩余 + Watch 延迟」，回收后的重试仍会挑到刚死的 Worker；能打挂 Worker 的任务会稳定回到同一 Worker，直到它被摘除 | 「重试会不会又派给挂了的 Worker？」 | 「会，只要它还在注册表快照里。演练 02 里回收比 key 过期早 133 ms，余量很薄；`timeout_ms` 要明显大于租约 TTL + Watch 延迟，或者派发时排除刚失败的 Worker。」 | 感知租约剩余时间 / 缩短 TTL；派发排除最近失败的 Worker（带冷却）；校验 `timeout_ms` 下界 |

---

## 3. 「如果面试官说这不够生产级」应对框架

### 3.1 四步：承认边界 → 区分定位 → 展示正确性核心 → 给出补齐路线

| 步骤 | 做什么 | 话术要点 | 禁忌 |
|---|---|---|---|
| 1. 承认边界 | 直接承认，不辩解 | 「您说得对，它现在不是生产就绪的。」 | 不要嘴硬说「其实也能上生产」 |
| 2. 区分定位 | 说明这是带完整证据链的工程样本，不是托管服务 | 「我按生产思路验证了正确性，但验证范围是单机 compose、CI、镜像和渲染校验。」 | 不要贬低成「就是个玩具」 |
| 3. 展示正确性核心 | 讲清哪些东西是生产也需要的 | 「PostgreSQL 是唯一事实来源，数据库不变量兜底，at-least-once + fencing，4 类故障演练 4/4 PASS、不变量 0。」 | 不要变成功能清单背诵 |
| 4. 给出补齐路线 | 按 P0/P1/P2 排，带落点与验收 | 「先安全和配置底座，再可观测与数据保留，再语义与容量，最后规模化。」 | 不要只说「加监控、加机器」 |

### 3.2 按优先级排的补齐路线

这张 P0/P1/P2 表是全套文档的优先级权威表；[08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) 与 [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) 里同主题的回答只给口述要点，展开以本表为准，避免几处各改一版。

| 优先级 | 补什么 | 依据 / 落点 | 验收方式 |
|---|---|---|---|
| P0 安全 | API 鉴权与 TLS、gRPC 与 etcd 的 mTLS/认证、回调出站白名单与 SSRF 防护、Secret 外置、查询接口脱敏 | [api.go:33-45](../internal/api/api.go)、[145-148](../internal/api/api.go)、[dispatcher.go:170](../internal/dispatcher/dispatcher.go)、[worker.go:170-174](../internal/worker/worker.go)、[secret.yaml:12](../deploy/kustomize/base/secret.yaml) | 未授权请求 401/403；SSRF 用例矩阵（回环、私网、元数据地址、重定向）全部拒绝；mTLS 握手成功与失败用例 |
| P0 配置与正确性 | 替换 K8s base 占位 DSN（已含多主机与 `target_session_attrs=read-write`）、统一时钟、配置校验 fail-fast、显式连接池配置 | [secret.yaml:12](../deploy/kustomize/base/secret.yaml)、[config.go:75-83](../internal/config/config.go)、[dispatch.go:101-102](../internal/store/postgres/dispatch.go) 与 [reclaim.go:30-31](../internal/store/postgres/reclaim.go) | 渲染产物为真实多主机 DSN（非 `CHANGE_ME` 占位）；非法配置启动报错；注入假时钟的边界单测 |
| P1 数据与可观测 | 分区、保留与归档、API 访问日志与 request_id、OpenTelemetry、Alertmanager 闭环 | 迁移（[0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)）、[api.go:27](../internal/api/api.go)、[go.mod](../go.mod)、[rules](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml) | 表大小稳定；一次请求能在 trace 里串起 Scheduler→Worker→回调；演练故障能触发告警并送达 |
| P1 语义与健壮性 | `resume`、分页、错误分类与 DLQ、pause/cancel 在途语义、Worker 并发上限、连接缓存回收 | 第 2 节各行 | 对应集成测试、单测与故障演练 |
| P2 规模化 | 多租户与配额、分片多 Leader / 事件驱动、DAG、Web UI | 4.1–4.3 节 | 多租户隔离测试 + 多机压测（含派发、结果、回收） |
| P2 交付 | 真实 staging 集群 + Argo CD 实跑 + NetworkPolicy + 备份恢复演练 | [application.yaml](../deploy/argocd/application.yaml)、[ci.yml](../.github/workflows/ci.yml) | 在 staging 集群上跑通 4 类演练与迁移、回滚 |

### 3.3 一段可直接口述的示例回答

> 「您说得对，它现在不是生产就绪的。我把它定位成 production-inspired 的工程样本：核心正确性路径是按生产思路做的——PostgreSQL 是唯一事实来源，数据库约束保证一个 execution 同时至多一个活跃 attempt、幂等键不产生第二条、旧结果写不回去，再用 4 类故障演练和 4 项不变量 SQL 验证，4/4 PASS、不变量全是 0。生产外围我明确没补：API、gRPC、etcd 都没有鉴权和 TLS，回调 URL 没有 SSRF 防护，没有多租户和配额，数据没有保留清理，也没在真实 K8s 集群部署，告警只有规则没有送达闭环。如果给我排期，我会先做 P0：安全上先补 API 鉴权、回调出站白名单和 gRPC/etcd 的 mTLS，配置上替换 K8s 占位 DSN、统一时钟和配置校验；再做 P1 的数据保留、Tracing、告警闭环和 resume、错误分类、DLQ 这些语义；最后才按 `schedule_id` 分片做水平扩展。每补一项我都会先在 staging 集群和故障演练里验证，而不是直接上生产。」

被追问「这只是个 demo 吧」或「AI 写的吧」时，30 秒应答：「它不是功能演示的玩具：正确性路径有数据库约束、29 个测试函数和 4 类故障演练的证据，4 项不变量 SQL 校验全是 0，这些都能在仓库里复核；但它也确实没到生产级，安全、多租户、真实集群和告警闭环我列了 P0/P1/P2 和验收方式。代码实现阶段有 AI 辅助，需求拆解、表结构、取舍和验收口径是我定的——您可以挑任意文件追问，比如回收 CTE、fencing token 或选主循环，我讲给您听。」不要说「每一行都是我手写的」，也不要只回一句「不是玩具」就结束。

### 3.4 三个高频追问

- **「如果只让你先修一样？」**：先修回调出站安全（SSRF 防护 + API 鉴权），因为当前任何能访问 Service 的人都能让 Worker 访问内网，风险最大且最容易被利用。
- **「为什么当初不做 / 为什么不做成生产级？」**：不要辩解或拿「时间不够」当结论，按四步法给出 P0/P1/P2 顺序与验收方式（3.2 节）。项目定位是验证正确性核心与工程闭环，时间盒花在了不变量、回收、选主与演练上；安全、多租户、真实部署属于生产外壳，我主动列成已知缺口并排了顺序，而不是假装做完。
- **「怎么证明你补完了？」**：staging 集群实际部署 + 自动化用例（鉴权、SSRF 矩阵、时钟注入、分页、DLQ）+ 重跑 4 类演练 + 验证告警能送达；不靠口头承诺。

---

## 4. 演进设计题

每题按「目标 → 方案（组件/数据结构/流程）→ 取舍 → 与现有代码如何衔接」展开。回答时先说目标，再说方案，最后主动讲取舍；面试官往往顺着取舍继续追问。本节是系统设计类演进题的深挖版：[08 面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) 中同主题题目以口述要点为主，方案细节以本节为准；4.4 的 misfire / 错误分类 / DLQ 与 [09 面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) 的对应题互为补充。

### 4.1 多租户与配额 / 限流

**目标**：让多个团队共用一套系统时数据隔离、资源公平，单个租户不能打满 DB、Scheduler 或 Worker。

**方案**：

- **数据模型**：`schedules` 与 `executions` 增加 `tenant_id TEXT NOT NULL`（executions 冗余一份，供列表过滤与分片）；所有查询强制带 `tenant_id`。幂等唯一索引从全局改为 `UNIQUE (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL`（替换 [0001_init.up.sql:39-40](../internal/store/migrations/0001_init.up.sql) 与 [60-61](../internal/store/migrations/0001_init.up.sql)）。
- **身份来源**：鉴权中间件解析 JWT / OIDC claim 里的 `tenant_id` 放进请求 context，handler 只从 context 取，不接受请求体传入；审计 `actor_id` 拆成「调用方主体 + Scheduler 实例」。
- **配额**：新表 `tenant_quotas(tenant_id PK, max_schedules, max_pending, max_creates_per_min, max_dispatch_per_sec, max_concurrent_executions)`；创建任务时在事务里检查在用数量；限流用 **token bucket** 令牌桶，进程内桶做快速路径、DB 或 Redis 做全局计数；超限返回 429 与 `Retry-After`。
- **公平调度**：`MaterializeBatch` 与 `ClaimForDispatch` 在 SQL 里按 `tenant_id` 分区取数（窗口函数 `row_number() OVER (PARTITION BY tenant_id ORDER BY next_run_at, id)` 取每个租户前 K 条），防止一个热点租户占满整批；物化也按租户轮转。
- **Worker 侧**：派发时带上租户标识，Worker 可按租户限并发；缓存与连接池按租户隔离或设上限。

**取舍**：单库 + `tenant_id` 实现最轻，隔离最弱（噪声邻居、误查、单库故障影响全部租户），必须靠配额和公平调度兜底；schema-per-tenant 或库-per-tenant 隔离强，但连接数、迁移、运维成本成倍增长，不适合作为第一步。配额计数全局化会引入热点，最终一致配额（允许少量超卖）换取性能是可接受的工程折中。

**与现有代码衔接**：新增迁移给 [schedules](../internal/store/migrations/0001_init.up.sql) 和 executions 加列并回填默认租户；`CreateSchedule` 的 `ON CONFLICT` 目标改为复合键（[schedules.go:94-100](../internal/store/postgres/schedules.go)）；[api.go:119-218](../internal/api/api.go) 的 `buildCreateInput` 加配额与字段校验；materialize / dispatch / reclaim 的 SQL 加 `tenant_id` 条件（[materialize.go:41-46](../internal/store/postgres/materialize.go)、[dispatch.go:45-59](../internal/store/postgres/dispatch.go)、[reclaim.go:26-35](../internal/store/postgres/reclaim.go)）；列表查询 [queries.go:66-100](../internal/store/postgres/queries.go) 强制租户过滤；指标不要给 `tenant_id` 打高基数 label。

### 4.2 水平扩展：分片（按 schedule_id 一致性哈希）与多 Leader / 无 Leader 化

**目标**：消除单 Leader 的调度吞吐瓶颈，让 Scheduler 副本增加时调度能力近似线性增长；实例上下线只迁移少量分片。

**方案**：

- **分片键与表结构**：取 `shard = hash(schedule_id) % S`（S 取 256 等固定值）；`schedules` 与 `executions` 都加 `shard SMALLINT NOT NULL`，建索引 `(shard, next_run_at) WHERE status='active'`、`(shard, status, next_attempt_at)`；同一 schedule 及其 executions 永远落在同一分片。
- **每分片一个 Leader**：把现在的全局选主前缀拆成每分片一个 key（如 `/tick-scheduler/election/shard/{i}`），每个 Scheduler 实例竞选并持有大约 `S / N` 个分片；持有分片的 term context 下只跑该分片的 materializer、dispatcher、reclaimer。用 **consistent hashing**（如 rendezvous hashing，按实例 ID 对 shard 哈希）决定「优先负责」的分片，尽量让再平衡只发生在变动的那部分分片。
- **Worker 注册表**：注册表是全局的，Registry Watch 改为每个实例各跑一份（现在只有 Leader 跑，[scheduler.go:77](../internal/scheduler/scheduler.go)），或者由一个独立 watch 服务缓存后共享。
- **多 Leader → 无 Leader 化的路线**：先做「每分片一个 Leader」。再进一步可以让所有实例都跑扫描、不再选举：`MaterializeBatch`、`ClaimForDispatch`、`ReclaimExpired` 都已经用 `FOR UPDATE SKIP LOCKED` + 条件更新 + 唯一索引，多实例并发跑同一分片不会重复物化、不会双活跃 attempt（回收与结果写入的竞争分析见 [03 数据模型与正确性不变量](03-data-model-correctness.md)）。代价是空轮询乘以实例数，所以「分片租约」比完全去中心更划算；如果做了 4.3 的唤醒机制，再考虑弱化 Leader。
- **为什么 SKIP LOCKED 不够**：它只保证不重复领取，不减少竞争和锁等待；分片把不同分片的行锁、事务与 CPU 分散开，才是吞吐扩展的来源。

**取舍**：分片增加再平衡、按分片监控、跨分片 DAG 与跨分片查询的复杂度；热点租户或单个高频 schedule 仍会落在一个分片上，需要配额（4.1）或二级拆分；无 Leader 化省掉选举，但每个实例都要 watch 注册表、都产生空轮询，DB 压力线性上升。共享 PostgreSQL 仍是最终瓶颈，分片解决的是 Scheduler 侧的锁竞争与串行度，连接池与 DB 规格要同步扩容。

**与现有代码衔接**：[election.go:50-139](../internal/election/election.go) 的 `Elector.Run` 把 prefix 参数化成 shard key，`TermInfo` 加 `Shard`；[scheduler.go:61-83](../internal/scheduler/scheduler.go) 改为按分片启动 term；[materialize.go:41-46](../internal/store/postgres/materialize.go)、[dispatch.go:45-59](../internal/store/postgres/dispatch.go)、[reclaim.go:26-35](../internal/store/postgres/reclaim.go) 的 SQL 加 `AND e.shard = $n`（在 executions 上冗余 shard 以利用索引）；[metrics.go](../internal/observability/metrics.go) 的 `loop_running` 等指标加分片维度（注意 label 基数不超过 S）；新增迁移回填 shard 并建索引。

### 4.3 事件驱动混合架构：Kafka / 延迟队列 + DB 兜底，或时间轮

**目标**：把「到点靠轮询才发现」的延迟（默认物化最多 200ms、派发最多 50ms）和空事务（约 41 个/秒）降下来，同时不加出「DB 写成功但消息丢了」或「消息到了但 DB 没写」的不一致。

**方案**（由轻到重三步走）：

1. **LISTEN / NOTIFY 唤醒**：物化提交后 `pg_notify('tick_due', ...)`；Dispatcher 用一条独立连接 `LISTEN tick_due`，收到后立刻执行现有 `ClaimForDispatch`；ticker 保留（例如 1s）做兜底。NOTIFY 不持久、payload 有限、断线会丢通知，所以只用于「唤醒」，不能代替轮询。
2. **transactional outbox + 消息队列**：新增 `outbox(id, execution_id, due_at, published_at)`；在 `materialize.go` 插入 execution 的同一事务里插 outbox；`result.go` 与 `reclaim.go` 设置重试 `next_attempt_at` 时同样写 outbox。中继（relay）扫描未发布记录发到 Kafka（按 `due_at` 分层延迟 topic，或按 schedule 分区保序），发布成功后回写 `published_at`。消费者收到消息**只当作唤醒信号**，仍然调用 `ClaimForDispatch`，由数据库的 `next_attempt_at <= now()`、状态机与唯一索引做最终裁决：消息重复无害、消息早到无效、消息丢失由低频轮询补。
3. **时间轮（timing wheel）**：在每个分片 Leader 进程内维护时间轮，启动时从 DB 加载 `next_run_at` 到槽位，到点触发物化/派发；只适合作为加速器，必须配合「DB 兜底 + 分片租约重建」，否则 Leader 切换会丢内存状态。

```mermaid
flowchart LR
  MAT["materialize / retry 事务"] -->|"同事务 INSERT"| OUT[("outbox")]
  OUT --> RELAY["relay 中继"]
  RELAY --> MQ["Kafka 延迟 topic / NOTIFY"]
  MQ -->|"唤醒，不是事实"| DIS["Dispatcher"]
  DIS --> CLAIM["ClaimForDispatch（DB 行锁 + 条件判定）"]
  TICK["低频 ticker 兜底"] --> CLAIM
  CLAIM --> DB[("PostgreSQL 唯一事实来源")]
```

**取舍**：NOTIFY 最便宜但只降空闲延迟、不保证送达；outbox 保证「写入与待发」原子，但增加写放大、relay 组件与 outbox 清理；Kafka 提升削峰与解耦能力，但带来运维成本、重复消息、分区键与顺序问题，且 Kafka 原生不擅长任意延迟，需要分层延迟 topic 或外部调度；时间轮省 DB 轮询，但内存占用大、Leader 切换要重建、只适合单分片单活。关键结论：**引入 MQ 不能自动得到 exactly-once**，状态机与唯一约束仍在 DB；DB 轮询不能真删，只是降频做兜底。

**与现有代码衔接**：[materialize.go:88-99](../internal/store/postgres/materialize.go) 事务里加 outbox INSERT；[dispatch.go:39-146](../internal/store/postgres/dispatch.go) 的 `ClaimForDispatch` 不变，作为唯一认领入口；[dispatcher.go:92-143](../internal/dispatcher/dispatcher.go) 的 ticker 循环改为「消息/notify channel + 低频 ticker」双输入；[result.go:110-116](../internal/store/postgres/result.go) 与 [reclaim.go:50-53](../internal/store/postgres/reclaim.go) 设置 `next_attempt_at` 后写 outbox；新增 `cmd/relay` 或在 Leader 内起 relay goroutine（注意 leader 切换与幂等发布）；[queries.go](../internal/store/postgres/queries.go) 加 outbox 扫描查询。上线顺序：先第 1 步（不改表），再 outbox + MQ。

### 4.4 misfire 策略与补跑、重试策略增强（错误分类、死信、最大退避）

**目标**：漏触发时有明确、可选择、有上限的语义；永久错误快速失败；失败任务可重放；退避不溢出。

**方案**：

- **misfire 策略**：`schedules` 增加 `misfire_policy`（`skip` / `fire_once` / `catchup`）、`misfire_grace`、`catchup_limit`。[materializer.go:43-70](../internal/materializer/materializer.go) 的 `Plan` 按策略分支：
  - `skip`（现状）：只生成一条，`scheduled_at = 旧 next_run_at`，`next_run_at = NextCron(now)`。
  - `fire_once`：`now - next_run_at <= grace` 才生成，超过 grace 记审计后跳到下一次。
  - `catchup`：从旧 `next_run_at` 起按 `NextCron` 逐步生成最多 `catchup_limit` 条（`UNIQUE (schedule_id, scheduled_at)` + `ON CONFLICT DO NOTHING` 天然幂等），超出部分跳过并记 missed 数量；补跑必须拆小批（每轮每 schedule 最多 K 条），并受租户配额限制，避免补跑风暴。
  - 每次 misfire 决策写一条审计（扩展 `domain.go` 事件类型），记录 missed 数量与时间范围。
- **错误分类**：`Result` 增加 `retryable`，或细化 `error_code` 为 `http_4xx`、`http_429`、`http_5xx`、`timeout`、`network_error`、`invalid_request`。默认 4xx（除 408、429）不可重试；[result.go:107-131](../internal/store/postgres/result.go) 在失败分支先看 retryable，不可重试直接置 `failed` 并写审计，不再等重试耗尽。回收的 `ack_timeout` / `exec_timeout` 默认可重试。
- **最大退避**：API 给 `backoff.max_ms` 设上限（例如 24 小时）并拒绝负数；Go 的 `BaseDelay` 与 SQL 的 `power(2, attempt_count-1)` 都 clamp 指数（如 `LEAST(attempt_count-1, 30)`），避免 int64 溢出或 `make_interval` 溢出（推断风险，见第 2 节）。
- **死信与重放**：新增 `dead_letters(id, execution_id, schedule_id, tenant_id, last_error, payload_snapshot, created_at, replayed_at)`；execution 进入终态 `failed` 时同事务（或由后台补偿任务）写入 DLQ；提供 `GET /v1/dead-letters` 与 `POST /v1/dead-letters/{id}/replay`，重放时创建新的 execution（新 `scheduled_at=now()`，避免撞旧 `UNIQUE(schedule_id, scheduled_at)`），设置 `replayed_at` 并写 `dlq.replayed` 审计。DLQ 同样受保留策略约束。

**取舍**：`catchup` 可能制造补跑洪峰，必须有 grace、每轮上限、租户配额三层闸门；错误分类要改 proto，按「新增字段、老 Worker 默认 retryable」保持向后兼容；DLQ 增加表、API 与运维面，但比人工改库可控；重放会产生新的执行记录，业务仍要按 execution_id 幂等。

**与现有代码衔接**：新迁移 `0002_...` 给 schedules 加列（现有 runner 按文件名排序执行，[migrate.go:47-51](../internal/store/migrate.go)）；`Plan` 的签名增加 policy 参数；[api.go:119-218](../internal/api/api.go) 的 `buildCreateInput` 校验新字段与 `backoff.max_ms`；[worker.go:115-124](../internal/worker/worker.go) 的 `classifyError` 扩展；[result.go:107-131](../internal/store/postgres/result.go) 加 retryable 分支；新增 `internal/store/postgres/deadletters.go` 与 [domain.go:51-61](../internal/domain/domain.go) 事件常量；`catchup` 要改物化循环的批量语义，保持现有单事务大小受控。

### 4.5 生产级交付：真实 K8s 部署、PG HA、etcd 集群、Tracing、告警闭环

**目标**：从「清单可渲染」走到「真实集群可部署、可切换、可观测、可告警、可回滚」。

部署清单与发布流程的细节见 [07 测试、CI/CD 与部署交付](07-engineering-delivery.md)，指标、告警规则与 Dashboard 见 [06 性能基线、可观测性与审计](06-performance-observability.md)；下面只讲目标、取舍和与现有代码的衔接，不重复展开清单字段。

**方案**：

- **真实 K8s 与 Argo CD**：先用 kind / k3d 搭 staging 集群，让 [application.yaml](../deploy/argocd/application.yaml) 真正 sync（先 dev overlay 再 prod 形态），验证 PreSync 迁移 Job 与 sync-wave 顺序；补 `ServiceAccount` 与最小 RBAC、`NetworkPolicy`（只允许 Scheduler→PG/etcd/Worker 9091、Worker→etcd 与出站代理、Prometheus→metrics）、topologySpreadConstraints / anti-affinity、`ServiceMonitor`（需 Prometheus Operator）；readiness 不能只 ping DB（[api.go:343-350](../internal/api/api.go)），至少区分「DB 可达」与「etcd session / 选主状态」，避免 DB 正常但 etcd 不通时被当成完全健康。
- **替换 K8s 占位 DSN**：[secret.yaml:12](../deploy/kustomize/base/secret.yaml) 已于 2026-12-28 改为多主机 `target_session_attrs=read-write&connect_timeout=3` 的占位（对齐 [README.md:317-318](../README.md)），但仍是 `CHANGE_ME`、未在真实集群验证；生产用 ExternalSecret / SealedSecret 从 Vault 或云 Secret Manager 注入真实主机/凭据，不把明文写进 Git。
- **PostgreSQL HA**：Patroni 3 节点 + etcd/DCS（或云托管 PG）+ 同步复制（`synchronous_commit=on`、`synchronous_standby_names`）；应用侧多主机 DSN 自动连向可写主库；显式 `pgxpool.ParseConfig` 设置 `MaxConns`/`MinConns`（避免默认连接数在多副本下逼近 `max_connections`）；备份（如 pgBackRest / WAL 归档）与定期恢复演练。要能讲出同步复制的代价：同步备库不可用时写入会等待或降级，可用性取决于 `synchronous_commit` 配置。
- **etcd 集群**：3 或 5 节点，启用 TLS + RBAC；[config.go](../internal/config/config.go) 增加证书配置，[cmd/scheduler/main.go:57-61](../cmd/scheduler/main.go) 与 [cmd/worker/main.go:46-50](../cmd/worker/main.go) 的 `clientv3.Config` 加 TLS 字段；巡检 compact / defrag 并监控（registry 已在 watch 被 compact 时重同步，[registry.go:133-141](../internal/registry/registry.go)）；核对 client v3.7.5 与 server v3.5.17 的兼容性，或对齐版本。
- **Tracing 与日志**：引入 OpenTelemetry SDK + OTLP exporter，在物化、认领、gRPC `Execute`、Worker 回调、结果写入、回收处建 span；通过 gRPC metadata 传播 trace 上下文，Worker 在回调请求中注入 W3C Trace Context 的 `traceparent` 头（可配置开关，避免与业务头冲突）；错误与超时全采、正常请求按比例采样。同时给 API 加访问日志与 `request_id` 中间件，500 返回通用错误 + request_id，细节只写日志（替换 [api.go:106-108](../internal/api/api.go) 的 `err.Error()` 回显）。
- **告警闭环**：部署 Alertmanager 并配置路由（critical 电话 / 值班，warning IM）、抑制、静默；每条告警挂 runbook（[06 性能基线、可观测性与审计](06-performance-observability.md) 有示例）；补 SLO 告警（回调成功率、派发延迟、pending 积压时长）；在 staging 注入故障验证告警能触发、能恢复，而不是只看 `promtool` 语法通过。
- **发布与迁移**：Deployment 滚动升级 + PDB（[pdb.yaml](../deploy/kustomize/base/pdb.yaml)）；迁移走 expand-contract（先加列/索引，再切换读写代码，最后清理），大表索引用 `CREATE INDEX CONCURRENTLY`；镜像补 digest 锁定、签名与漏洞扫描（当前仓库无 Trivy / SBOM）。

**取舍**：同步复制提升零丢失保证，但增加写延迟并引入「同步备库故障影响写入」的可用性取舍；3 节点 etcd 容忍 1 节点故障，5 节点容错更高但成本更高；Tracing 全量采集有性能与存储成本，采样会丢部分细节；托管 PG 省运维但有成本与厂商锁定；staging 集群能验证部署路径，但仍不等同于生产流量与长期运行。

**与现有代码衔接**：`deploy/kustomize` 新增 NetworkPolicy、RBAC、ServiceMonitor、Alertmanager 清单；替换 [secret.yaml:12](../deploy/kustomize/base/secret.yaml) 的占位 DSN；[config.go](../internal/config/config.go) 加 etcd TLS 与连接池配置；[cmd/scheduler/main.go:48](../cmd/scheduler/main.go) 改用 `pgxpool.ParseConfig`；[dispatcher.go:170](../internal/dispatcher/dispatcher.go) 与 [worker.go:170-174](../internal/worker/worker.go) 加 TLS 凭证与 interceptor；`internal/observability` 加 OTel 初始化；[cmd/worker/main.go:79-86](../cmd/worker/main.go) 的回调 Transport 注入 trace 头；[api.go](../internal/api/api.go) 加中间件。

### 4.6 回调可靠性：业务侧幂等键、签名、mTLS、SSRF 防护、出站代理

**目标**：在 at-least-once 前提下让业务能可靠去重、能验证回调来源，同时阻止 Worker 被用来访问内网。

**方案**：

- **执行级幂等标识**：Worker 发起回调时自动注入 `X-Tick-Execution-Id`（同一 execution 的多次重试不变，[result.go:108-116](../internal/store/postgres/result.go)）、`X-Tick-Attempt-No`、`X-Tick-Fence-Token`（每次 attempt 不同，[0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)）和 `Idempotency-Key: <execution_id>`。业务应按 execution_id 做唯一约束或去重表，而不是按 fence_token；系统头不允许用户同名覆盖。注意当前 proto 注释写 `execution_id`「仅用于日志/审计」（[worker.proto:15](../api/proto/tick/v1/worker.proto)），[worker.go:147-152](../internal/worker/worker.go) 也没把它传给回调，需要升级为正式契约。
- **签名**：用 HMAC-SHA256 对「method + path + body hash + 时间戳 + execution_id」签名，头形如 `X-Tick-Signature: t=<unix>,v1=<hex>`；密钥按租户存 Secret / KMS，schedule 只存 key id；接收方校验时间窗（如 5 分钟）防重放，支持双 key 轮换。
- **mTLS**：Scheduler→Worker 的 gRPC 先上双向 TLS；Worker→业务回调可选 mTLS（按租户/目标配客户端证书）；证书由 cert-manager 或内部 CA 签发轮换，和 NetworkPolicy 一起构成零信任边界。
- **SSRF 防护**：两层做。API 层拒绝 userinfo、非标准端口（按需放开）、非法 scheme；Worker 出站层在 DNS 解析后校验所有 A/AAAA 地址不在回环、私网、链路本地、未指定、组播与云元数据网段（可用 `net/netip` 判断），并固定已校验的 IP 去连接以防 DNS rebinding；禁止自动重定向，若允许则每跳重新校验（设置 `CheckRedirect`）；明确配置出站代理（如 Squid / Envoy）并设置 `Transport.Proxy`，而不是盲从 `ProxyFromEnvironment`；按租户配置域名白名单。NetworkPolicy 只允许 Worker 访问出站代理。
- **凭据与脱敏**：header 里的敏感值改成 Secret 引用（如 `Authorization: secret://tenant/xxx`），DB 不存明文；`GET /v1/schedules/{id}` 对 `callback_headers`、`callback_body` 做脱敏投影（[api.go:228-244](../internal/api/api.go) 目前原样返回）。
- **可靠性细节**：保留响应体读取上限（64 KiB，[worker.go:97](../internal/worker/worker.go)）；设置 `MaxConnsPerHost`；给 Worker 加并发上限与背压；错误分类与重试见 4.4。

**取舍**：HMAC 与 mTLS 都需要业务侧配合、证书与密钥轮换，落地成本高；出站代理增加一跳与高可用要求；从「任意 URL、任意 header」的易用性收紧到白名单是必然代价；自动注入系统头会改变回调请求形状，应做成开关并按版本发布；DNS pinning 与多 IP / CDN 目标要小心兼容。

**与现有代码衔接**：[worker.go:58-97](../internal/worker/worker.go) 构造请求处注入头、签名、设置 `CheckRedirect`；[dispatcher.go:195-205](../internal/dispatcher/dispatcher.go) 的 `ExecuteRequest` 已有 `ExecutionId` 字段，Worker 需把它传进 `Executor.Do`（当前 [worker.go:147-152](../internal/worker/worker.go) 只传 Callback）；[api.go:145-148](../internal/api/api.go) 的 URL 校验扩展；新增 `internal/outbound` 做 IP 校验与自定义 `DialContext`；[config.go](../internal/config/config.go) 加代理、密钥引用、mTLS 配置；`deploy/` 加 NetworkPolicy 与证书资源；补 `internal/worker` 直接单测（目前只有 e2e 的 timeout 用例覆盖）。

---

## 5. 如果重做：3 个会改 + 3 个会保留

| 类别 | 决策 | 理由（证据） |
|---|---|---|
| 会改 1 | **时钟统一**：所有 deadline 与 `next_run_at` 计算统一用数据库 `now()`，或注入可替换的 `Clock` 接口 | 现在物化用进程时间（[materialize.go:43,69](../internal/store/postgres/materialize.go)）、回收用 DB 时间（[reclaim.go:30-31](../internal/store/postgres/reclaim.go)），隐式依赖 NTP；统一后偏差可控、边界单测可以注入假时钟 |
| 会改 2 | **从第一版就用「唤醒 + DB 兜底」替代固定高频轮询** | 默认配置约 41 个空事务/秒，延迟由 50ms / 200ms 轮询决定；先用 LISTEN/NOTIFY 或 outbox + 低频 ticker，改动小且不触碰正确性模型 |
| 会改 3 | **把租户、鉴权、回调出站策略和生命周期语义（pause/cancel 对在途 execution、execution 级取消）在 v1 就定进数据模型与 API 契约** | 这些要改表结构、API 与 proto，后补成本最高；现在完全无 auth、无 tenant，cancel 也不处理 pending（[dispatch.go:45-59](../internal/store/postgres/dispatch.go)） |
| 会保留 1 | **PostgreSQL 唯一事实来源 + 不变量下放数据库**（部分唯一索引、CHECK、IDENTITY 的 fence_token、`UNIQUE (schedule_id, scheduled_at)`） | 崩溃后只信 DB；即使新旧 Leader 重叠也由约束与行锁兜底；证据见 [0001_init.up.sql:1-105](../internal/store/migrations/0001_init.up.sql) 与 4 项不变量为 0 |
| 会保留 2 | **gRPC 服务端流两段式（先 Ack 后 Result）+ at-least-once + fence_token 条件更新** | Ack 与执行超时解耦，Worker 无状态；`WHERE fence_token = $1 AND status = 'running'`（[result.go:57-62](../internal/store/postgres/result.go)）简单有效；明确不追求 exactly-once |
| 会保留 3 | **单条 CTE 回收 + 任期 context 先等循环退出再 resign** | 一个事务内完成分类、关闭 attempt、决定重试、算退避、写双审计（[reclaim.go:25-78](../internal/store/postgres/reclaim.go)）；感知失权（Session 结束或 Leader Key 被删）后取消 `termCtx` 并等四个循环退出（[election.go:88-137](../internal/election/election.go)、[scheduler.go:61-83](../internal/scheduler/scheduler.go)），避免已知失权后继续派发；若旧 Leader 在网络分区中尚未感知失权，仍可能短暂运行，正确性由数据库不变量兜底 |

另外会保留的工程习惯：**演练即代码**——4 个脚本 + 证据目录 + 不变量 SQL（`hack/drills/`），这让「我说它高可用」变成可复核的结果；以及「文档与代码不一致时以代码为准」的核对习惯（例如 6 段 cron 与演练 03 的口径错误都是这样发现并在 2026-12-28 修正的）。

---

## 6. 不要说的话（红线清单）

| 不能说 | 事实与证据 | 应该怎么说 |
|---|---|---|
| 「做到了 exactly-once」 | 系统是 at-least-once：Worker 执行后被杀、Leader 在 Ack 后失主、ACK 超时误判、结果落库时 DB 不可用都会导致重试重复；fence 只保证旧结果写不回去 | 「at-least-once；数据库保证不重复物化、同一 execution 至多一个活跃 attempt、旧结果被拒，业务副作用用 execution_id 幂等去重」 |
| 「生产验证过 / 支撑百万任务 / 线上 QPS 多少」 | 无生产环境和生产流量；README.md:313,346 自认未上集群；只有 5 万条物化基线 | 「没上过生产；可复现的是 5 万条到期 schedule 的物化基线 2,076.69 exec/s，只覆盖物化路径」 |
| 「我做过生产压测 / 部署过 K8s 集群 / 线上跑了几个月」 | 没有真实集群部署与生产压测经历；演练和 bench 都在本机 Docker Desktop / WSL2；K8s 只到清单与渲染校验 | 「我没有真实集群部署和生产压测经历；做的是本机 compose 上的 4 类故障演练与 5 万物化 bench，K8s 只做到清单和渲染校验，下一步是 kind/k3d staging」 |
| 「用了 Kafka / RabbitMQ」或「用了 testcontainers / golang-migrate」 | go.mod 无 MQ；MQ 只在第 4.3 节演进里出现；testcontainers 与 golang-migrate 只存在于 SKELETON 早期技术栈草稿（[SKELETON.md:85-86](../SKELETON.md)），实际是环境变量注入真实 PG/etcd（[helpers_test.go:30-43](../test/integration/helpers_test.go)）与自研 runner（[migrate.go:23-84](../internal/store/migrate.go)） | 「当前没有 MQ；集成测试用真实 PG 和 etcd；迁移是自研 runner」 |
| 「SKELETON 里列的都算已实现」（如 `execution.created`、`resume`、`reclaim.sql`、`test/fault/`、ServiceMonitor、迁移 Job 带子命令） | 这些是早期设计稿的假设或过时描述；§16.1 已更正一部分（testcontainers、`execution.created`、`resume`，[SKELETON.md:733-744](../SKELETON.md)），`reclaim.sql` 与集成测试名也已于 2026-12-28 同步修正（[SKELETON.md:702](../SKELETON.md)、[705](../SKELETON.md)），其余以代码为准：没有 `reclaim.sql`，回收 SQL 在 [reclaim.go](../internal/store/postgres/reclaim.go)；审计只有 9 种事件（[domain.go:51-61](../internal/domain/domain.go)）；仓库没有 `test/fault/` | 「SKELETON 是设计稿，落地差异看 §16.1 和代码；我只讲代码里存在的文件与事件」 |
| 「实现了 resume / 分页 / DAG / DLQ / dry-run / Web UI」 | 见第 2 节；[api.go:35-44](../internal/api/api.go) 只有 10 条路由 | 「没做，这是已知边界；要做的话我的方案是第 4 节里讲的」 |
| 「支持 6 段含秒 cron」 | parser 只开 5 段 + 描述符（[schedule.go:17-19](../internal/schedule/schedule.go)），测试断言 6 段报错（[schedule_test.go:84-91](../internal/schedule/schedule_test.go)）；旧版 README.md:120 曾写错，已于 2026-12-28 改为不支持 6 段 | 「只支持 5 段 + `@every 1s`；旧版 README 曾写错 6 段，已修正，以代码和测试为准」 |
| 「etcd 挂掉 Raft Leader 时 Scheduler 切换了任期」 | 演练 03 证据显示 `scheduler-b` 故障前后一直是 Leader，`acquired` 前后都是 1；历史证据 `summary.md` 里的 `yes (0 -> 1 acquisitions ...)` 是旧脚本前值只统计 A 实例、后值却把 A+B 相加造成的误算（历史记录不改写）；脚本 [03 脚本:150-153](../hack/drills/03-etcd-raft-leader-failure.sh) 已修正为同时汇总 A+B，README.md:255 与 SKELETON.md:763 已更正 | 「Raft 在 2.096 s 内选出新 Leader（term 2→3），2.719 s 控制面恢复，故障前后任务都成功；这次实测没有发生 Scheduler 换主（旧证据 summary 的 0→1 是脚本误算）」 |
| 「PG 主从自动切换 / 同步复制由代码保证」 | 演练 04 是手工 `pg_promote`（[04 脚本:65](../hack/drills/04-postgres-primary-switch.sh)）；同步复制是演练运行时才开（[04 脚本:22-25](../hack/drills/04-postgres-primary-switch.sh)）；README.md:320 是运维要求；base Secret 已于 2026-12-28 改为多主机占位 DSN（仍 `CHANGE_ME`、未在真实集群验证） | 「演练里手工切主、应用通过多主机 DSN 自动重连，10.131 s 后恢复产出；生产要靠 Patroni 这类组件，代码不保证」 |
| 「重试一定避开死 Worker / 注册表里存活就是进程存活」 | 演练 02 回收发生在 key 过期前 133 ms；`PickWorker` 只按 executionID + workerID 哈希、不含 attempt 号（[dispatcher.go:57-80](../internal/dispatcher/dispatcher.go)） | 「重试只保证派给注册表快照里仍存在的 Worker；`timeout_ms` 要明显大于租约 TTL + Watch 延迟」 |
| 「四个循环都有 `loop_running` 指标」 | 只有 materializer、reclaimer、dispatcher 打点（[materializer.go:75](../internal/materializer/materializer.go)、[reclaimer.go:37](../internal/reclaimer/reclaimer.go)、[dispatcher.go:85](../internal/dispatcher/dispatcher.go)）；registry-watch 没有（[scheduler.go:77](../internal/scheduler/scheduler.go)） | 「三个循环有指标；四个循环都退出靠 `wg.Wait()`（[scheduler.go:81](../internal/scheduler/scheduler.go)）」 |
| 「Argo CD 已经上了 prod / 在真实 K8s 跑过」 | [application.yaml](../deploy/argocd/application.yaml) 只是清单；README.md:313,346 明确未在真实集群部署 | 「只有 Application 清单和 Kustomize 渲染校验，没有真实集群运行」 |
| 「告警闭环已经做好」 | 规则文件有 12 条 alert，但没有 Alertmanager 配置、路由或接收人；compose 也不启动 Prometheus/Grafana | 「有规则并通过 promtool 语法校验；告警送达、路由、静默与处置闭环没做」 |
| 「P99 5.23 ms 是端到端延迟 / 系统吞吐 2,076/s」 | 只测了物化路径，P99 是 Prometheus 直方图桶线性插值，计时不含事务提交；派发、回调、回收没有基准 | 「5.23 ms 只是本机物化单条延迟的直方图插值；2,076.69 exec/s 只是物化吞吐」 |
| 「所有回调头都安全 / Host 能改 / 302 一定会失败」 | headers 原样 `Set`（[worker.go:82-84](../internal/worker/worker.go)），未设 `CheckRedirect` 默认跟随重定向；Go 不允许通过 Header 覆盖 Host，但 Authorization/Cookie 可以 | 「URL 只校验 scheme/host，headers 任意设，重定向默认跟随；这是已知安全缺口」 |
| 「只有『创建任务没鉴权』一个安全问题」 | API、gRPC、etcd 都无认证/TLS；回调无 SSRF 防护；无速率限制与多租户 | 「范围比 README 写的『创建未鉴权』更大：数据面、控制面都没有认证，回调也没有出站限制」 |
| 「每一行都是我手写的，所有文件细节我都看过」 | 个人项目，代码实现有 AI 辅助（口径见 [01 项目速览、简历口径与介绍稿](01-project-overview.md)）；没读过的文件细节答不上来 | 「架构、表结构、验收口径由我主导，实现阶段有 AI 辅助；关键路径我能指到文件和行号，没看过的我会直接说需要查」 |

### 6.1 简历数字与实测不一致时的处理原则

1. **正文与简历只用 2026-12-28 实测**：物化 2,076.69 exec/s、P99 5.23 ms、演练 01 接管 1.060 s、`exec_deadline` 后 70 ms、演练 02 key 过期 6.546 s / 注册表 7.076 s、演练 03 Raft 新 Leader 2.096 s / 控制面 2.719 s、演练 04 切换 8.313 s / 10.131 s 恢复产出。旧简历基线数字本文不复述，只在 [01 项目速览、简历口径与介绍稿](01-project-overview.md) 的 §9.1「实测数据 vs 简历原始基线」里做对比；不写进简历，不在其他文档里当结论。
2. **旧简历已经投递时**：坦诚说「旧数字是早期基线，2026-12-28 按同口径复测得到新数字，环境和实现都变了，以仓库证据为准」；不要包装成「优化了 X%」。
3. **不混用口径**：旧简历基线里的秒级回收数字与 24.070 s 不是同一测量口径（对比见 01 §9.1，本文不重复旧数字），不要把它说成 SLA；`timeout_ms=24000` 是任务自己的超时参数，回收发生在 `exec_deadline` 后 70 ms，别把这个 24 s 说成系统恢复开销。
4. **被追问数字时答三问**：在什么环境测的 → 测的是哪条路径 → 数字怎么算的。答不上来的数字就不报。
5. **不引用无法复核的历史叙述**：旧版 README 曾写「~17–18 ms 取消任期」，已于 2026-12-28 删改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」，仓库里没有 17–18 ms 的记录；`timeout_ms=6000` 那次失败运行也没有历史日志，不主动引用。被问到就说「仓库里能复核的是 1.060 s 接管和 CI 里的 `< 3s / < 4s` 断言」。

---

## 7. 自测清单

**Q1. 面试官说「这不够生产级」，请用四步法回答，并说出 P0 的前两项。**

<details><summary>参考答案</summary>

1. 承认边界：「您说得对，现在不是生产就绪。」
2. 区分定位：「这是 production-inspired 的工程样本，验证范围是单机 compose、Linux CI、GHCR 镜像和 Kustomize 渲染，不是生产集群与生产流量。」
3. 展示正确性核心：「PostgreSQL 唯一事实来源，数据库约束保证至多一个活跃 attempt、幂等不重复物化、旧结果被拒；4 类故障演练 4/4 PASS，4 项不变量为 0；语义是 at-least-once。」
4. 补齐路线：P0 先安全（API 鉴权 + TLS、gRPC/etcd mTLS、回调出站白名单/SSRF、Secret 外置）与配置正确性（替换 K8s 占位 DSN、统一时钟、配置校验 fail-fast、显式连接池）；P1 数据保留、API 日志、Tracing、Alertmanager 闭环、resume/错误分类/DLQ；P2 多租户、分片多 Leader/事件驱动、真实 staging 集群。
</details>

**Q2. README §11 只列了 5 条边界。再说出 6 条代码里真实存在但 README 没写的边界，并各给一条证据。**

<details><summary>参考答案</summary>

任选 6 条即可：无死信队列与重放（无 DLQ 表/API）；无 DAG、dry-run、Web UI；无执行/审计数据保留（业务代码无 DELETE，无分区）；`pause`/`cancel` 不停止在途 execution（[dispatch.go:45-59](../internal/store/postgres/dispatch.go) 不检查 schedule 状态）；无多租户/配额/限流；回调 SSRF 与任意 header（[api.go:145-148](../internal/api/api.go)、[worker.go:82-85](../internal/worker/worker.go)）；gRPC/etcd 无认证/TLS（[dispatcher.go:170](../internal/dispatcher/dispatcher.go)、[cmd/scheduler/main.go:57-61](../cmd/scheduler/main.go)）；混合时钟源（[materialize.go:43](../internal/store/postgres/materialize.go) vs [reclaim.go:30-31](../internal/store/postgres/reclaim.go)）；Worker 无并发上限（[worker.go:140-167](../internal/worker/worker.go)）；Dispatcher 连接缓存不释放（[dispatcher.go:164-176](../internal/dispatcher/dispatcher.go)）；配置缺校验会 panic/忙循环（[config.go:75-83](../internal/config/config.go)）；registry-watch 无 `loop_running` 指标；旧版 6 段 cron 文档错误（已修正）；演练 03 的「任期切换 1 次」口径 bug（旧证据 summary 保留旧输出，脚本与 README/SKELETON 已修正）。
</details>

**Q3. 如果按 `schedule_id` 做水平扩展，怎么设计？现有 `SKIP LOCKED` 和唯一索引起什么作用？**

<details><summary>参考答案</summary>

分片键 `shard = hash(schedule_id) % S`，schedules 与 executions 加 `shard` 列及相关索引；每个分片在 etcd 上单独选主，一个 Scheduler 实例持有多个分片，每个分片 term 内只跑该分片的物化/派发/回收；用 rendezvous / 一致性哈希决定优先负责的分片，减少上下线迁移；撤销全局 Leader，但 Worker 注册表 watch 要改为每实例一份或共享缓存。现有 `FOR UPDATE SKIP LOCKED`、条件更新和 `attempts_one_active_uq` 已经保证同一分片即使被两个实例同时扫也不会重复物化或双活跃 attempt，所以分片的价值是分散锁竞争、提升吞吐，而不是修补正确性。取舍：再平衡、跨分片 DAG/查询、热点租户与单 schedule 热点、共享 DB 仍是最终瓶颈。
</details>

**Q4. 为什么说「时钟」是正确性边界？你会怎么改？**

<details><summary>参考答案</summary>

物化的到期判断与下一次 `next_run_at` 计算用 Scheduler 进程 `time.Now()`（[materializer.go:125-126](../internal/materializer/materializer.go)、[materialize.go:43,69](../internal/store/postgres/materialize.go)；创建接口同样用进程时间：[api.go:97,209](../internal/api/api.go)），`ack_deadline`/`exec_deadline` 由 Leader 进程时间写入（[dispatch.go:101-102,151-160](../internal/store/postgres/dispatch.go)、[dispatcher.go:217-218](../internal/dispatcher/dispatcher.go)），而回收的到期判断（`ack_deadline <= now()` / `exec_deadline <= now()`）、派发认领（`next_attempt_at <= now()`）和重试 `next_attempt_at` 都用数据库 `now()`（[reclaim.go:30-31,51-53](../internal/store/postgres/reclaim.go)、[dispatch.go:49](../internal/store/postgres/dispatch.go)、[result.go:113](../internal/store/postgres/result.go)）。两个时钟域方向不同：Leader 时钟比 DB 快 Δ，deadline 相对 DB 被写晚 Δ，回收器更晚判超时（容忍时间变长）；慢 Δ，deadline 被写早 Δ，回收器会提前判超时，多出重试和重复执行。物化则取决于 `next_run_at` 由哪台机器写入——同一时钟域内节奏随该时钟整体平移；创建节点与 Leader 时钟不一致时，按两端时钟差提前或延后。隐含依赖 NTP。改法：所有时间比较与写入统一用数据库 `now()`，或在 Go 层注入 `Clock` 接口并在 SQL 里统一用 DB 时间，单测注入假时钟；同时监控节点与 DB 的时钟偏差。
</details>

**Q5. 事件驱动（outbox + Kafka / 时间轮）怎么做才不会破坏正确性？为什么不能说「用了 MQ 就有 exactly-once」？**

<details><summary>参考答案</summary>

DB 仍是唯一事实来源：物化插入 execution 的同一事务写 outbox，relay 把 outbox 发到 Kafka 延迟 topic 或让 LISTEN/NOTIFY 发唤醒；消费者收到消息只调用 `ClaimForDispatch`，是否可执行完全由 DB 的 `next_attempt_at <= now()`、状态机、行锁与唯一索引决定。消息重复无害、早到无效、丢失由低频 ticker 兜底；时间轮只是内存加速器，需要从 DB 重建并配合分片租约。MQ 会重复投递、乱序、丢失，所以它只能降低延迟与削峰，不能把至少一次变成恰好一次；副作用唯一仍要业务按 execution_id 幂等。
</details>

**Q6. 「如果重做」的 3 个会改、3 个会保留分别是什么？**

<details><summary>参考答案</summary>

会改：① 时钟统一（DB now() 或注入 Clock，消除混合时钟与 NTP 隐式依赖）；② 从第一版就用唤醒 + DB 兜底替代固定高频轮询（约 41 空事务/秒、50/200ms 延迟）；③ 把租户、鉴权、回调出站策略、pause/cancel 在途语义与 execution 级取消在 v1 定进数据模型和 API 契约。

会保留：① PostgreSQL 唯一事实来源 + 不变量下放数据库（部分唯一索引、CHECK、IDENTITY fence_token、`UNIQUE(schedule_id, scheduled_at)`）；② gRPC 服务端流两段式（Ack / Result）+ at-least-once + fence_token 条件更新；③ 单条 CTE 回收 + 任期 context 等四个循环退出再 resign。还会保留「演练即代码」的工程习惯。
</details>

**Q7. 下面这些说法哪些是红线？各给出正确替代。**（exactly-once、生产验证、6 段 cron、PG 自动切主、重试一定避开死 Worker、四循环都有 loop_running、Argo CD 已上 prod、告警闭环已做）

<details><summary>参考答案</summary>

全部是红线。替代说法分别是：系统是 at-least-once，靠下游按 execution_id 幂等；没有生产流量，只有本机 5 万物化基线；只支持 5 段 cron 与 `@every 1s`（旧版 README 曾写错 6 段示例，已修正）；演练 04 是手工 `pg_promote`、应用靠多主机 DSN 自动重连，不是自动 failover；重试只看注册表快照，`timeout_ms` 要明显大于租约 TTL + Watch 延迟；`loop_running` 只有 materializer / reclaimer / dispatcher 三个，registry-watch 没有；Argo CD 只有清单与渲染校验，没有真实集群部署；告警只有 12 条规则和 promtool 校验，没有 Alertmanager 与闭环。
</details>

**Q8. 回调安全你会怎么设计？至少覆盖幂等、签名、mTLS、SSRF 四件事。**

<details><summary>参考答案</summary>

幂等：回调自动注入 execution 级标识（`X-Tick-Execution-Id`、`X-Tick-Attempt-No`、`X-Tick-Fence-Token`），重试复用 execution_id，业务按 execution_id 去重；不要把 fence_token 当业务幂等键。签名：HMAC-SHA256 对 method/path/body hash/timestamp/execution_id 签名，密钥按租户放 KMS/Secret，接收方校验时间窗并支持密钥轮换。mTLS：Scheduler↔Worker 的 gRPC 用双向 TLS，Worker→业务回调按需 mTLS，证书自动轮换。SSRF：出站代理 + 解析后 IP 校验（拒绝回环、私网、链路本地、元数据地址）+ 固定已校验 IP 防 DNS rebinding + 禁止或逐跳校验重定向 + 租户域名白名单 + NetworkPolicy 只放行代理；同时把回调 header 里的敏感值改成 Secret 引用、查询接口脱敏、日志不回显内部错误。
</details>
